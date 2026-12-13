package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// roleConfigFile retains unknown configuration and role fields while sharing
// the existing atomic save path across commander role mutations.
type roleConfigFile struct {
	path   string
	mode   os.FileMode
	values map[string]json.RawMessage
	roles  []map[string]json.RawMessage
}

func (h *Hub) loadRoleConfig(ctx context.Context, workspace int64) (*roleConfigFile, error) {
	ws, err := h.Workspace(ctx, workspace)
	if err != nil {
		return nil, err
	}
	var metadata struct {
		Path string `json:"config_path"`
	}
	if err := json.Unmarshal(ws.Config, &metadata); err != nil {
		return nil, err
	}
	if metadata.Path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(metadata.Path) {
		return nil, fmt.Errorf("config_path must be absolute: %s", metadata.Path)
	}
	data, err := os.ReadFile(metadata.Path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(metadata.Path)
	if err != nil {
		return nil, err
	}
	file := &roleConfigFile{path: metadata.Path, mode: info.Mode().Perm()}
	if err := json.Unmarshal(data, &file.values); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(file.values["roles"], &file.roles); err != nil {
		return nil, err
	}
	return file, nil
}

func (file *roleConfigFile) findRole(name string) (int, error) {
	for i, role := range file.roles {
		var current string
		if err := json.Unmarshal(role["name"], &current); err != nil {
			return -1, err
		}
		if current == name {
			return i, nil
		}
	}
	return -1, nil
}

// syncRoleConfig persists only supplied fields after the DB has committed.
func (h *Hub) syncRoleConfig(ctx context.Context, workspace int64, name string, update RoleUpdate) (bool, error) {
	file, err := h.loadRoleConfig(ctx, workspace)
	if err != nil || file == nil {
		return false, err
	}
	index, err := file.findRole(name)
	if err != nil {
		return false, err
	}
	if index < 0 {
		return false, fmt.Errorf("role %q not found in %s", name, file.path)
	}
	role := file.roles[index]
	if update.Model != nil {
		role["model"], _ = json.Marshal(*update.Model)
	}
	if update.CLI != nil {
		role["cli"], _ = json.Marshal(*update.CLI)
	}
	if update.Pools != nil {
		role["pools"], _ = json.Marshal(*update.Pools)
	}
	if update.PolicyFiles != nil {
		role["policy_files"], _ = json.Marshal(*update.PolicyFiles)
	}
	if update.Duties != nil {
		role["duties"], _ = json.Marshal(*update.Duties)
	}
	if update.ReviewRole != nil {
		role["review_role"], _ = json.Marshal(*update.ReviewRole)
	}
	if update.Mode != nil {
		role["mode"], _ = json.Marshal(*update.Mode)
	}
	if len(update.Subscriptions) > 0 {
		role["subscriptions"] = update.Subscriptions
	}
	if err := file.save(); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Hub) syncRoleCreated(ctx context.Context, workspace int64, name string, metadata json.RawMessage) (bool, error) {
	file, err := h.loadRoleConfig(ctx, workspace)
	if err != nil || file == nil {
		return false, err
	}
	index, err := file.findRole(name)
	if err != nil {
		return false, err
	}
	if index >= 0 {
		return false, fmt.Errorf("role %q already exists in %s", name, file.path)
	}
	var role map[string]json.RawMessage
	if err := json.Unmarshal(metadata, &role); err != nil {
		return false, err
	}
	file.roles = append(file.roles, role)
	if err := file.save(); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Hub) syncRoleDeleted(ctx context.Context, workspace int64, name string) (bool, error) {
	file, err := h.loadRoleConfig(ctx, workspace)
	if err != nil || file == nil {
		return false, err
	}
	index, err := file.findRole(name)
	if err != nil {
		return false, err
	}
	if index < 0 {
		return true, nil
	}
	file.roles = append(file.roles[:index], file.roles[index+1:]...)
	if err := file.save(); err != nil {
		return false, err
	}
	return true, nil
}

func (file *roleConfigFile) save() error {
	roles, err := json.Marshal(file.roles)
	if err != nil {
		return err
	}
	file.values["roles"] = roles
	data, err := json.Marshal(file.values)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(file.path), ".agt-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err := temp.Write(append(data, '\n')); err != nil {
		return err
	}
	if err := temp.Chmod(file.mode); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), file.path)
}
