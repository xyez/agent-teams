package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"

	"agent-teams/internal/hub"
)

func (a *app) feishu(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "create-group" {
		return fmt.Errorf("usage: agt feishu create-group [--name NAME]")
	}
	flags := flag.NewFlagSet("feishu create-group", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var name string
	flags.StringVar(&name, "name", "", "topic group name")
	if err := parse(flags, args[1:]); err != nil {
		return err
	}
	var result hub.FeishuGroupResult
	if err := a.client.call(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%d/feishu/create-group", a.workspace), map[string]string{"name": name}, &result); err != nil {
		return err
	}
	return json.NewEncoder(a.out).Encode(result)
}
