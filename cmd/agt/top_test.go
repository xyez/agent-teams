package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-teams/internal/adapter"
	"agent-teams/internal/hub"
	"agent-teams/internal/tmux"
)

func TestOverviewCursorWaitsForCompleteEventAndSkipsLargePayload(t *testing.T) {
	events := "id: 5\ndata: {}\n\n" +
		"id: 7\ndata: " + strings.Repeat("a", 3000000) + "\n\n" +
		"id: 10\ndata: {}\n"
	updates := make(chan overviewUpdate, 1)
	notify := func(seq int64) { notifyOverview(updates, overviewUpdate{seq: seq}) }
	if cursor := scanUpdates(strings.NewReader(events), 4, notify); cursor != 7 {
		t.Fatalf("cursor %d, want last complete event 7", cursor)
	}
	if update := <-updates; update.seq != 7 {
		t.Fatalf("notification %d, want 7", update.seq)
	}
	if cursor := scanUpdates(strings.NewReader("id: 8\ndata: {}\n\n"), 9, notify); cursor != 9 || len(updates) != 0 {
		t.Fatalf("older event changed cursor to %d or emitted a notification", cursor)
	}
}

type overviewTestTransport func(*http.Request) (*http.Response, error)

func (t overviewTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t(r)
}

type overviewTestOutput chan string

func (w overviewTestOutput) Write(data []byte) (int, error) {
	line := string(data)
	if strings.Contains(line, "离线") || strings.Contains(line, "seq=6") {
		w <- line
	}
	return len(data), nil
}

func TestOverviewReportsOfflineAndResumesLastCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cursors := make(chan string, 10)
	out := make(overviewTestOutput, 10)
	var snapshot atomic.Int32
	snapshot.Store(4)
	var connections int
	transport := overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		if strings.HasSuffix(r.URL.Path, "/events/subscribe") {
			connections++
			cursors <- r.Header.Get("Last-Event-ID")
			switch connections {
			case 1:
				body = "id: 5\ndata: {}\n\n"
			case 2:
				status = http.StatusServiceUnavailable
			default:
				snapshot.Store(6)
				reader, writer := io.Pipe()
				go func() {
					_, _ = io.WriteString(writer, "id: 6\ndata: {}\n\n")
					<-r.Context().Done()
					_ = writer.Close()
				}()
				return &http.Response{StatusCode: status, Body: reader}, nil
			}
		} else {
			body = fmt.Sprintf(`{"workspace":{"key":"w"},"seq":%d}`, snapshot.Load())
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	a := app{workspace: 1, in: strings.NewReader(""), out: out, client: &client{http: &http.Client{Transport: transport}}}
	done := make(chan error, 1)
	go func() { done <- a.top(ctx, nil) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("top: %v", err)
		}
	}()
	waitLine := func(match string) {
		t.Helper()
		for {
			select {
			case line := <-out:
				if strings.Contains(line, match) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("top did not show %q", match)
			}
		}
	}
	waitLine("Hub 离线 · event stream HTTP 503")
	for _, want := range []string{"4", "5", "5"} {
		select {
		case got := <-cursors:
			if got != want {
				t.Fatalf("Last-Event-ID = %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatal("top did not reconnect")
		}
	}
	waitLine("seq=6")
}

func TestOverviewRecoversInitialSnapshotWithoutAnEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out := make(overviewTestOutput, 10)
	var snapshots int
	transport := overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/events/subscribe") {
			reader, writer := io.Pipe()
			go func() {
				<-r.Context().Done()
				_ = writer.Close()
			}()
			return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
		}
		snapshots++
		if snapshots == 1 {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"workspace":{"key":"w"},"seq":6}`))}, nil
	})
	a := app{workspace: 1, in: strings.NewReader(""), out: out, client: &client{http: &http.Client{Transport: transport}}}
	done := make(chan error, 1)
	go func() { done <- a.top(ctx, nil) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("top: %v", err)
		}
	}()
	for _, expected := range []string{"Hub 离线", "seq=6"} {
		select {
		case line := <-out:
			if !strings.Contains(line, expected) {
				t.Fatalf("top output %q, expected %q", line, expected)
			}
		case <-ctx.Done():
			t.Fatalf("top did not show %q", expected)
		}
	}
}

func TestOverviewRoleWindowRequiresExpectedGenerationAndPane(t *testing.T) {
	const workspace, role, generation = 1, 5, 2
	entry := hub.DashboardRole{
		Role:     hub.Role{ID: role, CurrentGeneration: generation},
		Instance: &hub.CurrentInstance{Generation: generation, InstanceSpec: hub.InstanceSpec{Pane: "%7"}},
	}
	current := tmux.RoleTarget(workspace, role)
	stage := stageWindow(workspace, role, generation+1)
	windows := map[string]tmux.Binding{
		current: {Window: "@1", Pane: "%7", Generation: tmux.GenerationBinding(workspace, role, generation)},
		stage:   {Window: "@2", Generation: tmux.GenerationBinding(workspace, role, generation+2)},
	}
	if got := overviewRoleWindow(workspace, entry, windows); got != (overviewRole{window: "@1", pane: "%7"}) {
		t.Fatalf("mismatched candidate took precedence: %+v", got)
	}
	windows[stage] = tmux.Binding{Window: "@2", Pane: "%8", Generation: tmux.GenerationBinding(workspace, role, generation+1)}
	if got := overviewRoleWindow(workspace, entry, windows); got != (overviewRole{window: "@2", pane: "%8", pending: true}) {
		t.Fatalf("valid candidate was not offered: %+v", got)
	}
	delete(windows, stage)
	windows[current] = tmux.Binding{Window: "@1", Pane: "%8", Generation: tmux.GenerationBinding(workspace, role, generation)}
	if got := overviewRoleWindow(workspace, entry, windows); got.window != "" {
		t.Fatalf("current pane without the registered ID offered: %+v", got)
	}
}

func TestOverviewListsStartupAndNativePermissionWaits(t *testing.T) {
	var output strings.Builder
	a := app{out: &output}
	dashboard := hub.Dashboard{Roles: []hub.DashboardRole{
		{Role: hub.Role{ID: 1, Name: "lead"}},
		{Role: hub.Role{ID: 2, Name: "docs"}, Instance: &hub.CurrentInstance{InstanceSpec: hub.InstanceSpec{Status: "waiting"}}},
	}}
	a.showTopView(dashboard, map[int64]overviewRole{1: {pending: true}}, overviewState{role: 1})
	_, waiting, found := strings.Cut(output.String(), "待您处理\n")
	if !found || !strings.Contains(waiting, "待完成启动  lead") || !strings.Contains(waiting, "原生确认  docs") ||
		strings.Contains(waiting, "\n  无\n") {
		t.Fatalf("missing human action: %s", output.String())
	}
}

func TestOverviewRefreshOnlyWhileLocalAttachmentIsPending(t *testing.T) {
	for _, tc := range []struct {
		name     string
		instance *hub.CurrentInstance
		target   overviewRole
		want     bool
	}{
		{"attached", &hub.CurrentInstance{}, overviewRole{window: "@1"}, false},
		{"candidate", &hub.CurrentInstance{}, overviewRole{window: "@2", pending: true}, true},
		{"unattached", &hub.CurrentInstance{}, overviewRole{}, true},
		{"no instance", nil, overviewRole{}, false},
		{"offline", &hub.CurrentInstance{InstanceSpec: hub.InstanceSpec{Status: "offline"}}, overviewRole{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dashboard := hub.Dashboard{Roles: []hub.DashboardRole{{Role: hub.Role{ID: 1}, Instance: tc.instance}}}
			if got := overviewNeedsRefresh(dashboard, map[int64]overviewRole{1: tc.target}); got != tc.want {
				t.Fatalf("refresh = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOverviewPollsOnlyUntilAttached(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed=%v", delayed), func(t *testing.T) {
			dir := t.TempDir()
			owner := filepath.Join(dir, "hub.db")
			log := filepath.Join(dir, "calls")
			row := fmt.Sprintf("agt\tlead\t@1\t%%1\t0\t123\t%s\t%s\t%s\t%%1\t\t900\n",
				tmux.RoleTarget(1, 1), tmux.GenerationBinding(1, 1, 1), owner)
			script := "#!/bin/sh\nprintf 'call\\n' >> '" + log + "'\nprintf '%s' '" + row + "'\n"
			if delayed {
				ready := filepath.Join(dir, "ready")
				script = strings.Replace(script, "printf '%s'", "if [ ! -f '"+ready+"' ]; then : > '"+ready+"'; exit 0; fi\nprintf '%s'", 1)
			}
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			transport := overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/events/subscribe") {
					reader, writer := io.Pipe()
					go func() { <-r.Context().Done(); _ = writer.Close() }()
					return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
				}
				body := fmt.Sprintf(`{"workspace":{"id":1,"root_path":%q},"seq":1,"roles":[{"role":{"id":1,"current_generation":1},"instance":{"generation":1,"pane":"%%1","status":"idle"}}]}`, dir)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			a := app{workspace: 1, db: owner, in: strings.NewReader(""), out: io.Discard, client: &client{http: &http.Client{Transport: transport}}}
			duration, wantCalls := 2300*time.Millisecond, 1
			if delayed {
				duration, wantCalls = 4300*time.Millisecond, 2
			}
			ctx, cancel := context.WithTimeout(context.Background(), duration)
			defer cancel()
			if err := a.top(ctx, nil); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if calls := strings.Count(string(raw), "call\n"); calls != wantCalls {
				t.Fatalf("tmux list-panes called %d times, want %d", calls, wantCalls)
			}
		})
	}
}

func TestOverviewTaskPanelAndDetails(t *testing.T) {
	var output strings.Builder
	a := app{out: &output}
	dashboard := hub.Dashboard{
		Roles: []hub.DashboardRole{{Role: hub.Role{ID: 1, Name: "dev"}}, {Role: hub.Role{ID: 2, Name: "verify"}}},
		Tasks: []hub.Task{
			{ID: 7, State: "delivered", OwnerRoleID: 1, ReviewerRoleID: 2, Handoff: json.RawMessage(`{"title":"任务\n标题\u001b","goal":"目标详情","acceptance":"验收详情","context_refs":["docs/contract.md","背景\n路径\u001b"],"owned_paths":["internal/worker/"]}`), DeliveryRef: sql.NullString{String: "交付\n证据", Valid: true}},
			{ID: 8, ParentTaskID: 7, State: "blocked", OwnerRoleID: 99, Handoff: json.RawMessage(`{"goal":"后备目标"}`), BlockReason: sql.NullString{String: "阻塞详情", Valid: true}},
			{ID: 9, State: "open", OwnerRoleID: 1, Handoff: json.RawMessage(`[]`)},
		},
		RecentTasks: []hub.Task{{ID: 6, State: "closed", OwnerRoleID: 1, Handoff: json.RawMessage(`{"title":"已完成"}`)}},
	}
	a.showOverview(dashboard, nil, 0, false)
	for _, want := range []string{"任务\n", "#7 · delivered · dev -> verify · 任务 标题", "#8 · 子#7 · blocked · #99 · 后备目标", "#9 · open · dev · 无", "#6 · closed · dev · 已完成"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing %q in %s", want, output.String())
		}
	}
	if strings.Contains(output.String(), "\x1b") || strings.Contains(output.String(), "目标详情") || strings.Contains(output.String(), "docs/contract.md") {
		t.Fatalf("unsafe or expanded default: %s", output.String())
	}
	output.Reset()
	a.showTaskPanel(overviewTasks(dashboard, 0), overviewRoleNames(dashboard), 7, true)
	for _, want := range []string{"目标：目标详情", "验收：验收详情", "交付：交付 证据", "上下文引用：docs/contract.md, 背景 路径", "独占路径：internal/worker/"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing detail %q in %s", want, output.String())
		}
	}
	if strings.Contains(output.String(), "阻塞：阻塞详情") {
		t.Fatal("nonselected task was expanded")
	}
	output.Reset()
	a.showTaskPanel(overviewTasks(dashboard, 0), overviewRoleNames(dashboard), 8, true)
	if !strings.Contains(output.String(), "阻塞：阻塞详情") || strings.Contains(output.String(), "目标：目标详情") {
		t.Fatal(output.String())
	}
	output.Reset()
	a.showTaskPanel([]hub.Task{{ID: 10, Pool: "dev", State: "open", OwnerRoleID: 1}, {ID: 11, Pool: "dev", State: "claimed", OwnerRoleID: 1, ClaimGeneration: sql.NullInt64{Int64: 1, Valid: true}}}, overviewRoleNames(dashboard), 0, false)
	for _, want := range []string{"#10 · open · 池:dev", "#11 · claimed · dev"} {
		if !strings.Contains(output.String(), want) {
			t.Fatal(output.String())
		}
	}
	output.Reset()
	a.showOverview(hub.Dashboard{}, nil, 0, false)
	if !strings.Contains(output.String(), "任务\n  无\n") {
		t.Fatal(output.String())
	}
}

func TestOverviewTaskPanelOnceAndToggleWithoutRoles(t *testing.T) {
	for _, once := range []bool{true, false} {
		t.Run(fmt.Sprint(once), func(t *testing.T) {
			transport := overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/events/subscribe") {
					reader, writer := io.Pipe()
					go func() { <-r.Context().Done(); _ = writer.Close() }()
					return &http.Response{StatusCode: 200, Body: reader}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"tasks":[{"ID":7,"State":"open","Handoff":{"title":"标题","goal":"展开目标"}}]}`))}, nil
			})
			var output strings.Builder
			a := app{workspace: 1, in: strings.NewReader("\tdq"), out: &output, client: &client{http: &http.Client{Transport: transport}}}
			var args []string
			if once {
				args = []string{"--once"}
			}
			if err := a.top(context.Background(), args); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "#7 · open") {
				t.Fatal(output.String())
			}
			if once && strings.Contains(output.String(), "展开目标") {
				t.Fatal("once expanded details")
			}
			if !once && strings.Count(output.String(), "目标：展开目标") != 1 {
				t.Fatal(output.String())
			}
		})
	}
}

func TestTaskSummaryBoundsRunesAndCleansControls(t *testing.T) {
	if got := taskSummary("\x1b\n 目标\t详情\r", 4); got != "目标 详…" {
		t.Fatalf("summary %q", got)
	}
	if got := taskSummary(strings.Repeat("中", 201), 200); got != strings.Repeat("中", 200)+"…" {
		t.Fatalf("rune summary: %q", got)
	}
}

func TestOverviewDefaultRoleViewAndFullTaskSentence(t *testing.T) {
	sentence := strings.Repeat("完整目标", 35) + "必须保留句尾验收条件"
	dashboard := hub.Dashboard{Roles: []hub.DashboardRole{{Role: hub.Role{ID: 1, Name: "dev"}}}, Tasks: []hub.Task{{ID: 99, OwnerRoleID: 1, State: "open", Handoff: json.RawMessage(fmt.Sprintf(`{"goal":%q}`, sentence))}}}
	transport := overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/events/subscribe") {
			reader, writer := io.Pipe()
			go func() { <-r.Context().Done(); _ = writer.Close() }()
			return &http.Response{StatusCode: 200, Body: reader}, nil
		}
		raw, _ := json.Marshal(dashboard)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	for _, once := range []bool{false, true} {
		var output strings.Builder
		a := app{workspace: 1, in: strings.NewReader("q"), out: &output, client: &client{http: &http.Client{Transport: transport}}}
		var arguments []string
		if once {
			arguments = []string{"--once"}
		}
		if err := a.top(context.Background(), arguments); err != nil {
			t.Fatal(err)
		}
		if once {
			if !strings.Contains(output.String(), sentence) {
				t.Fatalf("task goal was truncated: %s", output.String())
			}
		} else if !strings.Contains(output.String(), ">[角色] | [任务]") || strings.Contains(output.String(), sentence) || strings.Contains(output.String(), "#99") {
			t.Fatalf("default is not a role-only view: %s", output.String())
		}
	}
}

func TestOverviewTabStateKeepsSelectionsAndRoleFilter(t *testing.T) {
	dashboard := hub.Dashboard{Roles: []hub.DashboardRole{{Role: hub.Role{ID: 1, Name: "dev"}}, {Role: hub.Role{ID: 2, Name: "verify"}}, {Role: hub.Role{ID: 3, Name: "other"}}}, Tasks: []hub.Task{
		{ID: 11, OwnerRoleID: 1, ReviewerRoleID: 2, State: "delivered"}, {ID: 12, OwnerRoleID: 3, ReviewerRoleID: 1, State: "claimed"}, {ID: 13, OwnerRoleID: 3, ReviewerRoleID: 2, State: "open"},
	}, RecentTasks: []hub.Task{{ID: 10, OwnerRoleID: 1, State: "closed"}}}
	state := overviewState{}
	state.reconcile(dashboard)
	state.key(dashboard, 'j')
	state.key(dashboard, 'd')
	state.key(dashboard, 't')
	if !state.tasks || state.role != 2 || state.filterRole != 2 || state.task != 11 || !state.roleDetail {
		t.Fatal(state)
	}
	tasks := overviewTasks(dashboard, state.filterRole)
	if len(tasks) != 2 || tasks[0].ID != 11 || tasks[1].ID != 13 {
		t.Fatal(tasks)
	}
	state.key(dashboard, 'j')
	state.key(dashboard, 'd')
	state.key(dashboard, '\t')
	state.key(dashboard, 'k')
	if state.tasks || state.role != 1 || state.task != 13 || !state.roleDetail || !state.taskDetail {
		t.Fatal(state)
	}
	state.key(dashboard, '\t')
	if state.filterRole != 2 || state.task != 13 {
		t.Fatal(state)
	}
	state.key(dashboard, 't')
	if state.filterRole != 0 || state.task != 13 || state.key(dashboard, '1') {
		t.Fatal(state)
	}
	// A task moving to recent completion or changing list position retains its ID.
	state.task = 11
	dashboard.Tasks = dashboard.Tasks[1:]
	dashboard.RecentTasks = append(dashboard.RecentTasks, hub.Task{ID: 11, OwnerRoleID: 1, State: "closed"})
	state.reconcile(dashboard)
	if state.task != 11 {
		t.Fatal(state)
	}
	dashboard.RecentTasks = nil
	state.reconcile(dashboard)
	if state.task != 12 {
		t.Fatal(state)
	}
	state.filterRole = 2
	state.role = 2
	dashboard.Roles = dashboard.Roles[:1]
	state.reconcile(dashboard)
	if state.filterRole != 0 || state.role != 1 {
		t.Fatal(state)
	}
	state.reconcile(hub.Dashboard{})
	for _, key := range []byte{'j', 'k', 'd', 't', '\t'} {
		state.key(hub.Dashboard{}, key)
	}
	if state.task != 0 || state.role != 0 {
		t.Fatal(state)
	}
}

func TestOverviewTaskEnterUsesLatestSameTaskID(t *testing.T) {
	for _, tc := range []struct {
		name, state                         string
		reviewer                            int64
		removeTask, removeReviewer, offline bool
		wantWindow                          string
	}{
		{name: "fresh delivered targets reviewer", state: "delivered", reviewer: 2, wantWindow: "@2"},
		{name: "no reviewer targets owner", state: "delivered", wantWindow: "@1"},
		{name: "closed targets owner", state: "closed", reviewer: 2, wantWindow: "@1"},
		{name: "removed task does not open replacement", removeTask: true},
		{name: "removed reviewer does not open owner", state: "delivered", reviewer: 2, removeReviewer: true},
		{name: "offline snapshot does not open stale target", offline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "tmux.log")
			owner := filepath.Join(dir, "db")
			rows := fmt.Sprintf("agt\tdev\t@1\t%%1\t0\t101\tw1-r1\t1/1/1\t%s\t%%1\t\t900\nagt\tverify\t@2\t%%2\t0\t102\tw1-r2\t1/2/1\t%s\t%%2\t\t900\n", owner, owner)
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + log + "'\ncase \"$*\" in *list-panes*) printf '%s' '" + rows + "' ;; esac\n"
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			dashboard := hub.Dashboard{Workspace: hub.Workspace{ID: 1, Root: dir}, Roles: []hub.DashboardRole{
				{Role: hub.Role{ID: 1, CurrentGeneration: 1}, Instance: &hub.CurrentInstance{Generation: 1, InstanceSpec: hub.InstanceSpec{Pane: "%1", Status: "idle"}}},
				{Role: hub.Role{ID: 2, CurrentGeneration: 1}, Instance: &hub.CurrentInstance{Generation: 1, InstanceSpec: hub.InstanceSpec{Pane: "%2", Status: "idle"}}},
			}, Tasks: []hub.Task{{ID: 11, OwnerRoleID: 1, ReviewerRoleID: 2, State: "claimed"}}}
			var snapshots int
			transport := overviewTestTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/events/subscribe") {
					reader, writer := io.Pipe()
					go func() { <-r.Context().Done(); _ = writer.Close() }()
					return &http.Response{StatusCode: 200, Body: reader}, nil
				}
				snapshots++
				if snapshots > 1 {
					if tc.offline {
						return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
					}
					dashboard.Tasks = []hub.Task{{ID: 99, OwnerRoleID: 1, State: "open"}}
					if !tc.removeTask {
						dashboard.Tasks = append(dashboard.Tasks, hub.Task{ID: 11, OwnerRoleID: 1, ReviewerRoleID: tc.reviewer, State: tc.state})
					}
					if tc.removeReviewer {
						dashboard.Roles = dashboard.Roles[:1]
					}
				}
				raw, _ := json.Marshal(dashboard)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})
			var output strings.Builder
			a := app{db: owner, workspace: 1, in: strings.NewReader("\t\nq"), out: &output, client: &client{http: &http.Client{Transport: transport}}}
			if err := a.top(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			selected := strings.Contains(string(raw), "select-window")
			if tc.wantWindow == "" {
				if selected {
					t.Fatalf("unexpected jump: %s", raw)
				}
			} else if !strings.Contains(string(raw), "select-window -t =agt:"+tc.wantWindow) {
				t.Fatalf("wrong target: %s", raw)
			}
		})
	}
}

func TestOverviewHandoffPointersIgnoreInvalidTypes(t *testing.T) {
	for _, raw := range []string{`{"title":"保留标题","goal":"保留目标","acceptance":"保留验收","context_refs":3,"owned_paths":"legacy"}`, `{"title":"保留标题","goal":"保留目标","acceptance":"保留验收","context_refs":[],"owned_paths":[]}`} {
		var output strings.Builder
		a := app{out: &output}
		a.showTaskPanel([]hub.Task{{ID: 1, State: "open", Handoff: json.RawMessage(raw)}}, nil, 1, true)
		for _, want := range []string{"保留标题", "目标：保留目标", "验收：保留验收"} {
			if !strings.Contains(output.String(), want) {
				t.Fatal(output.String())
			}
		}
		if strings.Contains(output.String(), "上下文引用：") || strings.Contains(output.String(), "独占路径：") {
			t.Fatal(output.String())
		}
	}
}

func TestOverviewOpenDiscussions(t *testing.T) {
	var dashboard hub.Dashboard
	err := json.Unmarshal([]byte(`{"discussions":[{"id":8,"topic":"choose\npath\u001b","participant_count":3,"completed_participants":2,"post_count":7}]}`), &dashboard)
	if err != nil {
		t.Fatal(err)
	}
	for _, once := range []bool{true, false} {
		for _, present := range []bool{true, false} {
			var out strings.Builder
			a := app{out: &out}
			d := dashboard
			if !present {
				d = hub.Dashboard{}
			}
			if once {
				a.showOverview(d, nil, 0, false)
			} else {
				a.showTopView(d, nil, overviewState{})
			}
			got := out.String()
			if present {
				for _, want := range []string{"讨论", "#8", "choose path", "2/3", "7"} {
					if !strings.Contains(got, want) {
						t.Fatalf("missing %q: %s", want, got)
					}
				}
				if strings.Contains(got, "choose\npath") || strings.ContainsRune(got, '\x1b') {
					t.Fatalf("unclean topic: %q", got)
				}
			} else if strings.Contains(got, "讨论") {
				t.Fatalf("empty discussion section: %s", got)
			}
		}
	}
}

func TestOverviewRestartConfirmation(t *testing.T) {
	d := hub.Dashboard{Roles: []hub.DashboardRole{{Role: hub.Role{ID: 7, Name: "dev"}}, {Role: hub.Role{ID: 8, Name: "other"}}}}
	s := overviewState{role: 7}
	for _, key := range []byte{'r', 'R'} {
		if !s.key(d, key) || !strings.Contains(s.notice, "dev") {
			t.Fatal(s)
		}
		args := s.confirmRestart('y')
		want := "--role 7"
		if key == 'R' {
			want += " --resume"
		}
		if strings.Join(args, " ") != want {
			t.Fatal(args)
		}
	}
	s.key(d, 'r')
	if s.confirmRestart('n') != nil {
		t.Fatal("cancel started recycle")
	}
	s.key(d, 'R')
	d.Roles = d.Roles[1:]
	s.reconcile(d)
	if s.restart != 0 {
		t.Fatal("confirmation moved to another role")
	}
	s.tasks = true
	if s.key(d, 'r') || s.key(d, 'R') {
		t.Fatal("restart in task tab")
	}
}

func TestOverviewRestartWorkspaceConfig(t *testing.T) {
	dir := t.TempDir()
	a := app{workspace: 2, db: filepath.Join(dir, "db"), socket: filepath.Join(dir, "hub.sock"), config: filepath.Join(dir, "workspace.json")}
	requireCLI(t, os.WriteFile(a.config, []byte(`{"key":"one","root_path":"/one"}`), 0600))
	a.client = &client{http: &http.Client{Transport: overviewTestTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/v1/workspaces":
			body = fmt.Sprintf(`[{"id":2,"key":"two","root_path":%q,"config":{}}]`, dir)
		case "/v1/workspaces/2/roles":
			body = "[]"
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	done := make(chan string, 1)
	// Stop at role selection, before starting any native process.
	a.restartOverviewRole(context.Background(), []string{"--role", "7"}, done)
	if got := <-done; !strings.Contains(got, `role "7" is not in workspace 2`) {
		t.Fatal(got)
	}
	a.configExplicit = true
	a.restartOverviewRole(context.Background(), []string{"--role", "7", "--resume"}, done)
	if got := <-done; !strings.Contains(got, "workspace config key/root does not match") {
		t.Fatal(got)
	}
}

func TestOverviewRestartUnknown(t *testing.T) {
	instance := &hub.CurrentInstance{}
	d := hub.Dashboard{Roles: []hub.DashboardRole{{Role: hub.Role{ID: 7, Name: "dev"}, Instance: instance}}}
	s := overviewState{role: 7}
	for _, status := range []string{"unknown", "busy", "idle"} {
		instance.Status = status
		for _, key := range []byte{'r', 'R'} {
			s.key(d, key)
			if status == "unknown" && (!strings.Contains(s.notice, "unknown") || !strings.Contains(s.notice, "已停止")) {
				t.Fatal(s.notice)
			}
			args := strings.Join(s.confirmRestart('y'), " ")
			if strings.Contains(args, "--confirm-stopped") != (status == "unknown") || strings.Contains(args, "--resume") != (key == 'R') {
				t.Fatalf("%s %c: %s", status, key, args)
			}
		}
	}
}

func TestOverviewDeadPaneStatus(t *testing.T) {
	entry := hub.DashboardRole{Role: hub.Role{ID: 7, CurrentGeneration: 2}, Instance: &hub.CurrentInstance{Generation: 2, InstanceSpec: hub.InstanceSpec{Status: "idle", Pane: "%7"}}}
	windows := map[string]tmux.Binding{tmux.RoleTarget(1, 7): {Window: "@7", Pane: "%7", Dead: true, Generation: tmux.GenerationBinding(1, 7, 2)}}
	var out strings.Builder
	a := app{out: &out}
	a.showOverviewRoles(hub.Dashboard{Roles: []hub.DashboardRole{entry}}, map[int64]overviewRole{7: overviewRoleWindow(1, entry, windows)}, nil, 0, false)
	if !strings.Contains(out.String(), "已退出") || strings.Contains(out.String(), "idle") {
		t.Fatal(out.String())
	}
}

func TestOverviewContextText(t *testing.T) {
	input, window, total := int64(95000), int64(258000), int64(151000)
	percent := 12.5
	for _, tc := range []struct {
		sample *adapter.ContextSample
		want   string
	}{
		{nil, "—"},
		{&adapter.ContextSample{Percent: &percent, InputTokens: &input}, "12.5%"},
		{&adapter.ContextSample{InputTokens: &input, ContextWindow: &window}, "37% (95k/258k)"},
		{&adapter.ContextSample{InputTokens: &input, TotalTokens: &total}, "95k"},
		{&adapter.ContextSample{TotalTokens: &total}, "151k"},
	} {
		if got := contextText(tc.sample); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestOverviewLiveUnknownModel(t *testing.T) {
	entry := hub.DashboardRole{Role: hub.Role{ID: 7, Name: "dev", CLI: "codex"}, Model: "model-v1", Instance: &hub.CurrentInstance{InstanceSpec: hub.InstanceSpec{Status: "unknown"}}}
	d := hub.Dashboard{Roles: []hub.DashboardRole{entry}}
	var out strings.Builder
	a := app{out: &out}
	for target, want := range map[overviewRole]string{{window: "@1", pane: "%1"}: "待同步", {}: "unknown", {dead: true}: "已退出"} {
		out.Reset()
		a.showOverviewRoles(d, map[int64]overviewRole{7: target}, overviewRoleNames(d), 0, false)
		if !strings.Contains(out.String(), "dev (codex · model-v1)  "+want) {
			t.Errorf("want %s: %s", want, out.String())
		}
	}
}

func TestOverviewCards(t *testing.T) {
	if topCell("研发", 6) != "研发  " || topCell("dev", 6) != "dev   " || topCell("中英文", 4) != "中… " {
		t.Fatal("CJK cell padding or truncation")
	}
	input, window := int64(127500), int64(258000)
	d := hub.Dashboard{Workspace: hub.Workspace{Key: "研发"}, Discussions: []hub.DashboardDiscussion{{Topic: "确认范围"}}, Tasks: []hub.Task{{ID: 9, State: "open", Handoff: json.RawMessage(`{"title":"功能","goal":"交付目标"}`)}}}
	d.RecentActivity = []hub.DashboardActivity{{RoleName: "研发", Summary: "领取 #244"}}
	for i, name := range []string{"研发", "dev", "很长的角色名称需要截断"} {
		d.Roles = append(d.Roles, hub.DashboardRole{Role: hub.Role{ID: int64(i + 1), Name: name, CLI: "codex"}, Model: "model-v1", Instance: &hub.CurrentInstance{InstanceSpec: hub.InstanceSpec{Status: "idle"}}, Context: &adapter.ContextSample{InputTokens: &input, ContextWindow: &window}})
	}
	var out strings.Builder
	for _, width := range []int{108, 37, 12} {
		for _, tasks := range []bool{false, true} {
			out.Reset()
			screen := topScreen{out: &out, width: width}
			screen.draw(d, nil, overviewState{role: 1, roleDetail: true, tasks: tasks, task: 9, taskDetail: true}, nil)
			view := out.String()
			if strings.Contains(view, "\x1b") || !strings.Contains(view, "╭") || !strings.Contains(view, "╯") {
				t.Fatalf("plain cards: %s", view)
			}
			if width == 108 {
				want := []string{"角色", "引擎与模型", "状态", "上下文", "动态", "▸", "● idle", "████░░░░ 49% (128k/258k)", "进行中讨论", "待您处理", "最近动态", "研发 领取 #244", "角色详情"}
				if tasks {
					want = []string{"任务", "▸ #9", "任务详情", "交付目标"}
				}
				for _, v := range want {
					if !strings.Contains(view, v) {
						t.Errorf("missing %q: %s", v, view)
					}
				}
			}
			for _, line := range strings.Split(strings.TrimSuffix(view, "\n"), "\n") {
				n := 0
				for _, r := range line {
					n++
					if r >= 0x4e00 && r <= 0x9fff || r == '：' {
						n++
					}
				}
				if n != width || strings.HasPrefix(line, "│") && !strings.HasSuffix(line, "│") {
					t.Fatalf("width %d, got %d: %q", width, n, line)
				}
			}
		}
	}
}

func TestOverviewTerminalColors(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	if topColor(true) {
		t.Fatal("NO_COLOR must disable color even when empty")
	}
	requireCLI(t, os.Unsetenv("NO_COLOR"))
	if topColor(false) || !topColor(true) {
		t.Fatal("color requires an interactive terminal")
	}
	var out strings.Builder
	s := topScreen{out: &out, width: 100, color: topColor(true)}
	for _, tc := range []struct {
		percent float64
		code    string
	}{{59, "92"}, {60, "93"}, {80, "91"}} {
		text, style := topContext(&adapter.ContextSample{Percent: &tc.percent})
		if !strings.HasPrefix(s.paint(style, text), "\x1b["+tc.code+"m") || strings.Count(text, "█")+strings.Count(text, "░") != 8 {
			t.Fatalf("%v: %s %q", tc.percent, style, text)
		}
	}
	d := hub.Dashboard{Roles: []hub.DashboardRole{{Role: hub.Role{ID: 1, Name: "开发", CLI: "agy"}}}}
	s.draw(d, nil, overviewState{role: 1, notice: "重启完成：dev"}, nil)
	for _, part := range []string{"\x1b[1;44;96m▸", "\x1b[1;92m 重启完成", "\x1b[1;96mTab"} {
		if !strings.Contains(out.String(), part) {
			t.Fatalf("missing %q: %q", part, out.String())
		}
	}
}

func TestOverviewActivity(t *testing.T) {
	now := time.Now()
	d := hub.Dashboard{Roles: []hub.DashboardRole{
		{Role: hub.Role{ID: 1, Name: "dev"}},
		{Role: hub.Role{ID: 2, Name: "guard"}, Instance: &hub.CurrentInstance{InstanceSpec: hub.InstanceSpec{Status: "idle"}}, LastActiveAt: now.Add(-3 * time.Minute).Format(time.RFC3339)},
	}, Tasks: []hub.Task{{OwnerRoleID: 1, ID: 226, State: "claimed", Handoff: json.RawMessage(`{"title":"d4实训烟测"}`), ClaimedAt: sql.NullString{Valid: true, String: now.Add(-8 * time.Minute).Format(time.RFC3339)}}},
		RecentActivity: []hub.DashboardActivity{{HappenedAt: now.Format(time.RFC3339), RoleName: "guard", Summary: "结单 #244"}}}
	var out strings.Builder
	a := app{out: &out}
	a.showTopView(d, nil, overviewState{})
	for _, want := range []string{"#226 d4实训烟测 · 8m", "3m前", "最近动态", now.Format("15:04") + " guard 结单 #244"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %s: %s", want, out.String())
		}
	}
}
