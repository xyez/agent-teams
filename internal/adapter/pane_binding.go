package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var tmuxPaneID = regexp.MustCompile(`^%[0-9]+$`)

func HasPaneEnv() bool {
	socket, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
	return filepath.IsAbs(socket) && tmuxPaneID.MatchString(os.Getenv("TMUX_PANE"))
}

// ResolveBinding gives explicit generation bindings priority. An unbound
// native client can discover its current adopted binding without restarting.
func ResolveBinding(ctx context.Context) (Binding, bool, error) {
	if os.Getenv("AGT_ROLE_ID") != "" {
		b, err := BindingFromEnv()
		return b, err == nil, err
	}
	if !HasPaneEnv() {
		return Binding{}, false, nil
	}
	socket, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
	pane := os.Getenv("TMUX_PANE")
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tmux", "-u", "-S", socket, "display-message", "-p", "-t", pane,
		"#{pane_id}\t#{pane_pid}\t#{pid}\t#{@agt_pane}\t#{@agt_hub_socket}")
	out, err := cmd.Output()
	if err != nil {
		return Binding{}, false, nil
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\n"), "\t")
	if len(fields) != 5 || fields[0] != pane || fields[3] != pane || !filepath.IsAbs(fields[4]) {
		return Binding{}, false, nil
	}
	hubSocket := fields[4]
	if explicit := os.Getenv("AGT_HUB_SOCKET"); explicit != "" && explicit != hubSocket {
		return Binding{}, false, nil
	}
	panePID, paneErr := strconv.ParseInt(fields[1], 10, 64)
	serverPID, serverErr := strconv.ParseInt(fields[2], 10, 64)
	if paneErr != nil || serverErr != nil || panePID < 1 || serverPID < 1 {
		return Binding{}, false, nil
	}
	path := "http://agt/v1/panes/" + strings.Replace(pane, "%", "%25", 1) +
		"/binding?pane_pid=" + fields[1] + "&server_pid=" + fields[2]
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Binding{}, false, err
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", hubSocket)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return Binding{}, false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Binding{}, false, nil
	}
	binding := Binding{}
	if err := json.NewDecoder(resp.Body).Decode(&binding); err != nil {
		return Binding{}, false, errors.New("invalid AGT pane binding response")
	}
	binding.Socket = hubSocket
	if err := binding.Validate(); err != nil {
		return Binding{}, false, err
	}
	return binding, true, nil
}
