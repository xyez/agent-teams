package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Workspace struct {
	Profile       string   `json:"profile,omitempty"`
	Files         []string `json:"policy_files,omitempty"`
	OptionalFiles []string `json:"optional_policy_files,omitempty"`
}

type Role struct {
	Model        string   `json:"model,omitempty"`
	Ephemeral    bool     `json:"ephemeral,omitempty"`
	Pools        []string `json:"pools,omitempty"`
	ToolProfile  string   `json:"tool_profile,omitempty"`
	PolicyFiles  []string `json:"policy_files,omitempty"`
	Commander    bool     `json:"commander,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	ReviewRole   string   `json:"review_role,omitempty"`
	WorktreeRepo string   `json:"worktree_repo,omitempty"`
}

// ValidateModel accepts a CLI model identifier or an empty default selection.
func (r Role) ValidateModel() error {
	if strings.HasPrefix(r.Model, "-") || utf8.RuneCountInString(r.Model) > 128 ||
		strings.ContainsFunc(r.Model, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) {
		return fmt.Errorf("invalid model %q: at most 128 characters, no leading dash, whitespace or control characters", r.Model)
	}
	return nil
}

// ValidateToolProfile validates the native tool restriction profile.
func (r Role) ValidateToolProfile() error {
	switch r.ToolProfile {
	case "", "worker", "orchestrator":
		return nil
	default:
		return fmt.Errorf("invalid tool profile %q (expected worker or orchestrator)", r.ToolProfile)
	}
}

// OnDemand validates role scheduling metadata; an empty mode is persistent.
func (r Role) OnDemand() (bool, error) {
	switch r.Mode {
	case "", "persistent":
		return false, nil
	case "on_demand":
		return true, nil
	default:
		return false, fmt.Errorf("invalid role mode %q (expected persistent or on_demand)", r.Mode)
	}
}

type Source struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type Snapshot struct {
	Sources []Source `json:"sources"`
	SHA256  string   `json:"sha256"`
	Entry   string   `json:"entry,omitempty"`
}

func Load(root string, config json.RawMessage) (*Snapshot, []byte, error) {
	return LoadForRole(root, config, nil)
}

// LoadForRole adds optional profile policy and required role sources to the
// existing memory/workspace layers, preserving the source and digest contract.
func LoadForRole(root string, config, roleConfig json.RawMessage) (*Snapshot, []byte, error) {
	var settings Workspace
	if len(config) != 0 {
		if err := json.Unmarshal(config, &settings); err != nil {
			return nil, nil, err
		}
	}
	var role Role
	if len(roleConfig) > 0 {
		if err := json.Unmarshal(roleConfig, &role); err != nil {
			return nil, nil, err
		}
	}
	var templateRoot string
	if settings.Profile != "" {
		var err error
		templateRoot, err = TemplateDir(settings.Profile)
		if err != nil {
			return nil, nil, err
		}
	}
	type source struct {
		name     string
		optional bool
	}
	var sources []source
	if directory, err := os.UserConfigDir(); err == nil {
		directory, err = filepath.Abs(directory)
		if err != nil {
			return nil, nil, err
		}
		for _, name := range []string{"PREFERENCES.md", "GLOBAL_IDEAS.md"} {
			sources = append(sources, source{filepath.Join(directory, "agt", "memory", name), true})
		}
	}
	if templateRoot != "" {
		entries, err := os.ReadDir(filepath.Join(templateRoot, "policy"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
		for _, entry := range entries {
			if filepath.Ext(entry.Name()) == ".md" {
				sources = append(sources, source{filepath.Join(templateRoot, "policy", entry.Name()), true})
			}
		}
	}
	for _, name := range role.PolicyFiles {
		if relative, ok := strings.CutPrefix(name, "template:"); ok {
			if templateRoot == "" {
				return nil, nil, fmt.Errorf("template policy requires a workspace profile")
			}
			var err error
			name, err = templatePolicyPath(templateRoot, relative)
			if err != nil {
				return nil, nil, err
			}
		}
		sources = append(sources, source{name, false})
	}
	for _, name := range settings.Files {
		sources = append(sources, source{name, false})
	}
	for _, name := range settings.OptionalFiles {
		sources = append(sources, source{name, true})
	}
	var out bytes.Buffer
	snapshot := &Snapshot{}
	for _, source := range sources {
		name := source.name
		if name == "" {
			return nil, nil, fmt.Errorf("empty policy file path")
		}
		if !filepath.IsAbs(name) {
			name = filepath.Join(root, name)
		}
		path, err := filepath.EvalSymlinks(name)
		if source.optional && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return nil, nil, err
		}
		// Reject/skip non-regular paths before Open so a FIFO cannot block.
		info, err := os.Stat(path)
		if source.optional && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !info.Mode().IsRegular() {
			if source.optional {
				continue
			}
			return nil, nil, fmt.Errorf("policy must be a regular file: %s", path)
		}
		raw, err := readFile(path)
		if source.optional && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		snapshot.Sources = append(snapshot.Sources, Source{Path: path, SHA256: Digest(raw)})
		fmt.Fprintf(&out, "\n<!-- Project policy source: %q -->\n", path)
		out.Write(raw)
		out.WriteByte('\n')
	}
	if len(snapshot.Sources) == 0 {
		return nil, nil, nil
	}
	snapshot.SHA256 = Digest(out.Bytes())
	return snapshot, out.Bytes(), nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("policy must be a regular file: %s", path)
	}
	return io.ReadAll(f)
}

func Digest(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func (s Snapshot) Verify() error {
	raw, err := os.ReadFile(s.Entry)
	if err != nil {
		return err
	}
	if Digest(raw) != s.SHA256 {
		return fmt.Errorf("managed policy changed: %s", s.Entry)
	}
	return nil
}

// TemplateDir resolves a named profile under the user's XDG configuration root.
func TemplateDir(profile string) (string, error) {
	if !filepath.IsLocal(profile) || filepath.Base(profile) != profile || profile == "." {
		return "", fmt.Errorf("profile must be a single directory name: %q", profile)
	}
	directory, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(directory, "agt", "templates", profile))
}

func templatePolicyPath(directory, relative string) (string, error) {
	if !filepath.IsLocal(relative) {
		return "", fmt.Errorf("template policy path must stay inside its profile: %q", relative)
	}
	root, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(filepath.Join(directory, relative))
	if err != nil {
		return "", err
	}
	local, err := filepath.Rel(root, path)
	if err != nil {
		return "", err
	}
	if !filepath.IsLocal(local) {
		return "", fmt.Errorf("template policy escapes profile: %q", relative)
	}
	return path, nil
}
