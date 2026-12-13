package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestUnboundOptionalServerAdvertisesNoTools(t *testing.T) {
	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"inbox_list"}}`,
	}, "\n")
	var out bytes.Buffer
	if err := Serve(context.Background(), strings.NewReader(requests), &out, Config{}); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&out)
	var init, list, call struct {
		Result struct {
			ProtocolVersion string
			Tools           json.RawMessage
		}
		Error *rpcError
	}
	for _, target := range []any{&init, &list, &call} {
		if err := decoder.Decode(target); err != nil {
			t.Fatal(err)
		}
	}
	if init.Error != nil || init.Result.ProtocolVersion != "2025-03-26" || list.Error != nil ||
		string(list.Result.Tools) != "[]" || call.Error == nil || call.Error.Code != -32601 {
		t.Fatalf("unexpected unbound responses: %+v %+v %+v", init, list, call)
	}
}
