// Command agt-hub hosts the local HTTP control plane and durable deadline loop.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"agent-teams/internal/feishu"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

func main() {
	var config hub.ServerConfig
	var feishuPath, tmuxSocket string
	var observeAGY bool
	flag.StringVar(&config.Database, "db", "", "SQLite database path")
	flag.StringVar(&config.Socket, "socket", "", "managed Unix socket path")
	flag.StringVar(&config.Loopback, "http", "", "optional loopback IP:port")
	flag.StringVar(&feishuPath, "feishu-config", os.Getenv("AGT_FEISHU_CONFIG"), "optional independent Feishu Bot configuration JSON")
	flag.StringVar(&tmuxSocket, "tmux-socket", "", "managed tmux socket (default is the tmux default server)")
	flag.BoolVar(&observeAGY, "observe-agy", false, "recover AGY and unknown Claude reminders from verified native composer observations")
	flag.Parse()
	var explicitFeishuConfig bool
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "feishu-config" {
			explicitFeishuConfig = true
		}
	})
	var feishuPathErr error
	feishuPath, feishuPathErr = defaultFeishuConfig(feishuPath, explicitFeishuConfig)
	if observeAGY {
		config.AGYIdleProbe = func(ctx context.Context, workspace hub.Workspace, actor hub.Actor, paneID, client string) hub.AGYIdleScreen {
			session, err := tmux.SessionFromConfig(workspace.Config)
			if err != nil {
				return hub.AGYIdleScreen{}
			}
			manager, err := tmux.New(tmuxSocket, workspace.Root, config.Database, session)
			if err != nil {
				return hub.AGYIdleScreen{}
			}
			role := tmux.RoleTarget(actor.WorkspaceID, actor.RoleID)
			binding, err := manager.Lookup(ctx, role)
			if err != nil || binding.Dead || binding.Pane != paneID ||
				binding.Generation != tmux.GenerationBinding(actor.WorkspaceID, actor.RoleID, actor.Generation) {
				return hub.AGYIdleScreen{}
			}
			if client == "claude" {
				return hub.AGYIdleScreen{Frame: manager.ClaudeIdleEvidence(ctx, role, binding)}
			}
			frame, interrupted := manager.AGYIdleEvidence(ctx, role, binding)
			return hub.AGYIdleScreen{Frame: frame, Interrupted: interrupted}
		}
	}
	syscall.Umask(0077)
	if feishuPathErr != nil {
		log.Printf("Feishu bridge disabled: %v", feishuPathErr)
	} else if feishuPath != "" {
		worker, creator, err := feishuWorker(feishuPath)
		if err != nil {
			log.Printf("Feishu bridge disabled: %v", err)
		} else {
			config.Worker = worker
			config.FeishuCreateGroup = creator
		}
	}
	executable, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	config.RoleLifecycle = managedRoleLifecycle(executable, config.Database, config.Socket, tmuxSocket)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := hub.Serve(ctx, config); err != nil {
		log.Fatal(err)
	}
}

func feishuWorker(path string) (func(context.Context, *hub.Hub), hub.FeishuGroupCreator, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("Feishu configuration: %w", err)
	}
	defer file.Close()
	var config struct {
		feishu.Config
		AppID      string `json:"app_id"`
		SecretFile string `json:"app_secret_file"`
	}
	reader := json.NewDecoder(file)
	reader.DisallowUnknownFields()
	if err := reader.Decode(&config); err != nil {
		return nil, nil, fmt.Errorf("Feishu configuration: %w", err)
	}
	if err := reader.Decode(new(any)); err != io.EOF {
		return nil, nil, errors.New("Feishu configuration must contain one JSON object")
	}
	if strings.TrimSpace(config.AppID) == "" || config.SecretFile == "" {
		return nil, nil, errors.New("Feishu requires app_id and app_secret_file")
	}
	secretPath := config.SecretFile
	if !filepath.IsAbs(secretPath) {
		secretPath = filepath.Join(filepath.Dir(path), secretPath)
	}
	secretFile, err := os.ReadFile(secretPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read Feishu app secret: %w", err)
	}
	secret := strings.TrimSpace(string(secretFile))
	if secret == "" {
		return nil, nil, errors.New("Feishu app secret file is empty")
	}
	transport := feishu.NewLark(config.AppID, secret)
	return func(ctx context.Context, h *hub.Hub) {
			bridge := feishu.Bridge{Hub: h, Transport: transport, Config: config.Config}
			if err := bridge.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("Feishu bridge ended: %v", err)
			}
		}, func(ctx context.Context, name string) (string, error) {
			return transport.CreateTopicGroup(ctx, name, config.Operators)
		}, nil
}

// defaultFeishuConfig probes the XDG default only when neither flag nor
// environment supplied a path. Explicit empty flags intentionally disable it.
func defaultFeishuConfig(path string, explicit bool) (string, error) {
	if explicit || path != "" {
		return path, nil
	}
	directory, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	path = filepath.Join(directory, "agt", "feishu.json")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("Feishu configuration: %w", err)
	}
	return path, nil
}
