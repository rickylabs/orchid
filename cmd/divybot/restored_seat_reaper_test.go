package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type restoredHerdrState struct {
	Workspaces            []map[string]any            `json:"workspaces"`
	Agents                []map[string]any            `json:"agents"`
	Panes                 map[string][]map[string]any `json:"panes"`
	ProcessInfo           map[string]map[string]any   `json:"process_info"`
	FailWorkspaceList     bool                        `json:"fail_workspace_list,omitempty"`
	FailAgentList         bool                        `json:"fail_agent_list,omitempty"`
	FailPaneList          bool                        `json:"fail_pane_list,omitempty"`
	FailProcInfo          bool                        `json:"fail_proc_info,omitempty"`
	FailProcInfoAfter     int                         `json:"fail_proc_info_after,omitempty"`
	ProcInfoCount         int                         `json:"proc_info_count,omitempty"`
	FailClose             bool                        `json:"fail_close,omitempty"`
	CloseDeletesThenFails bool                        `json:"close_deletes_then_fails,omitempty"`
	Closed                []string                    `json:"closed,omitempty"`
	Calls                 [][]string                  `json:"calls,omitempty"`
}

func writeRestoredHerdrFixture(t *testing.T, home string, state restoredHerdrState) string {
	t.Helper()
	stateFile := filepath.Join(home, "herdr-restored-state.json")
	if err := os.WriteFile(stateFile, goalJSON(state), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/usr/bin/env python3
import json, sys

path = ` + strconv.Quote(stateFile) + `
with open(path) as f:
    st = json.load(f)

args = sys.argv[1:]
st.setdefault("calls", []).append(args)

# Strip optional --session <name> prefix
cmd = list(args)
while len(cmd) >= 2 and cmd[0] == "--session":
    cmd = cmd[2:]

def save():
    with open(path, "w") as f:
        json.dump(st, f)

# Forbid any client attach that would trigger Herdr native restoration.
if not cmd or cmd[0] in ("attach", "--remote") or (len(cmd) >= 2 and cmd[1] == "attach"):
    save()
    print(json.dumps({"error": {"code": "forbidden_attach", "message": "client attach forbidden"}}))
    sys.exit(1)

if cmd[:2] == ["workspace", "list"]:
    save()
    if st.get("fail_workspace_list"):
        sys.exit(1)
    print(json.dumps({"result": {"type": "workspace_list", "workspaces": st.get("workspaces", [])}}))
    sys.exit(0)

if cmd[:2] == ["agent", "list"]:
    save()
    if st.get("fail_agent_list"):
        sys.exit(1)
    print(json.dumps({"result": {"type": "agent_list", "agents": st.get("agents", [])}}))
    sys.exit(0)

if cmd[:2] == ["agent", "get"] and len(cmd) >= 3:
    target = cmd[2]
    save()
    for a in st.get("agents", []):
        if a.get("pane_id") == target or a.get("name") == target:
            print(json.dumps({"result": {"type": "agent_info", "agent": a}}))
            sys.exit(0)
    print(json.dumps({"error": {"code": "agent_not_found", "message": "no agent"}}))
    sys.exit(1)

if cmd[:2] == ["pane", "list"]:
    save()
    if st.get("fail_pane_list"):
        sys.exit(1)
    ws = None
    if "--workspace" in cmd:
        idx = cmd.index("--workspace")
        if idx + 1 < len(cmd):
            ws = cmd[idx + 1]
    panes = st.get("panes", {}).get(ws, []) if ws is not None else [p for ps in st.get("panes", {}).values() for p in ps]
    print(json.dumps({"result": {"type": "pane_list", "panes": panes}}))
    sys.exit(0)

if cmd[:2] == ["pane", "process-info"]:
    st["proc_info_count"] = st.get("proc_info_count", 0) + 1
    save()
    after = st.get("fail_proc_info_after", 0)
    if st.get("fail_proc_info") or (after > 0 and st["proc_info_count"] > after):
        sys.exit(1)
    pane = None
    if "--pane" in cmd:
        idx = cmd.index("--pane")
        if idx + 1 < len(cmd):
            pane = cmd[idx + 1]
    info = st.get("process_info", {}).get(pane)
    if info is None:
        print(json.dumps({"error": {"code": "pane_not_found", "message": "missing pane"}}))
        sys.exit(1)
    print(json.dumps({"result": {"type": "pane_process_info", "process_info": info}}))
    sys.exit(0)

if cmd[:2] == ["workspace", "close"] and len(cmd) >= 3:
    ws = cmd[2]
    if st.get("fail_close"):
        save()
        sys.exit(1)
    before = st.get("workspaces", [])
    after = [w for w in before if w.get("workspace_id") != ws]
    if len(after) == len(before):
        save()
        print(json.dumps({"error": {"code": "workspace_not_found", "message": "workspace not found"}}))
        sys.exit(1)
    st["workspaces"] = after
    st.setdefault("panes", {}).pop(ws, None)
    st["agents"] = [a for a in st.get("agents", []) if a.get("workspace_id") != ws]
    st.setdefault("closed", []).append(ws)
    save()
    if st.get("close_deletes_then_fails"):
        sys.exit(1)
    print(json.dumps({"result": {"type": "ok"}}))
    sys.exit(0)

if cmd[:2] == ["workspace", "get"] and len(cmd) >= 3:
    ws = cmd[2]
    save()
    for w in st.get("workspaces", []):
        if w.get("workspace_id") == ws:
            print(json.dumps({"result": {"type": "workspace_info", "workspace": w}}))
            sys.exit(0)
    print(json.dumps({"error": {"code": "workspace_not_found", "message": "workspace not found"}}))
    sys.exit(1)

save()
sys.exit(1)
`
	if err := os.WriteFile(filepath.Join(bin, "herdr"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return stateFile
}

func readRestoredHerdrState(t *testing.T, path string) restoredHerdrState {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st restoredHerdrState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func assertNoHerdrAttach(t *testing.T, st restoredHerdrState) {
	t.Helper()
	for _, call := range st.Calls {
		for _, arg := range call {
			if arg == "attach" || arg == "--remote" {
				t.Fatalf("forbidden herdr attach call recorded: %v", call)
			}
		}
	}
}

func installStubGH(t *testing.T, openIssuesJSON string) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
case "$1 $2" in
  "issue list")
    printf '%s\n' ` + shq(openIssuesJSON) + `
    exit 0
    ;;
  "issue view")
    printf '%s\n' '{"id":"I_fixture","number":7,"title":"fixture","body":"","labels":[{"name":"work"}],"state":"OPEN"}'
    exit 0
    ;;
  "issue comment")
    printf '%s\n' '{}'
    exit 0
    ;;
  "pr list")
    printf '%s\n' '[]'
    exit 0
    ;;
esac
printf '%s\n' '[]'
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func restoredEmptyHerdrFixture(j *Job) restoredHerdrState {
	return restoredHerdrState{
		Workspaces: []map[string]any{{
			"workspace_id":  j.Workspace,
			"label":         j.Label,
			"agent_status":  "unknown",
			"pane_count":    1,
			"tab_count":     1,
			"active_tab_id": "t1",
			"focused":       false,
			"number":        1,
		}},
		Agents: []map[string]any{},
		Panes: map[string][]map[string]any{
			j.Workspace: {{
				"pane_id":      j.Pane,
				"terminal_id":  "restored-terminal-after-reboot",
				"workspace_id": j.Workspace,
				"tab_id":       "t1",
				"focused":      false,
				"agent":        nil,
				"agent_status": "unknown",
				"cwd":          j.Workdir,
				"revision":     1,
			}},
		},
		ProcessInfo: map[string]map[string]any{
			j.Pane: {
				"pane_id":                     j.Pane,
				"shell_pid":                   4242,
				"foreground_process_group_id": 4242,
				"foreground_processes": []map[string]any{{
					"pid":  4242,
					"name": "bash",
				}},
			},
		},
	}
}

func setupRestoredCodexFixture(t *testing.T, mode string, herdrState *restoredHerdrState) (*Coord, *Job, Host, string) {
	t.Helper()
	c, j, h, _, _, _ := nativeCapacityFixture(t, mode)
	j.Label = fmt.Sprintf("codex-%d", j.Issue)
	j.HerdrScope = &herdrScope{Session: "default"}
	j.TerminalID = "pre-reboot-terminal"
	c.st.nativeRunInbox = c.cfg.Inbox
	c.st.nativeRuns = &nativeRunWatch{generation: "fixture-gen", subs: map[chan struct{}]struct{}{}}
	c.cfg.Targets = []Target{{Label: "work", Repo: j.Repo, Agent: "codex", Disabled: true}}
	c.cfg.Governor.MaxActive = 8
	if err := c.st.save(); err != nil {
		t.Fatal(err)
	}
	st := restoredEmptyHerdrFixture(j)
	if herdrState != nil {
		st = *herdrState
	}
	stateFile := writeRestoredHerdrFixture(t, h.Home, st)
	installStubGH(t, `[{"id":"I_7","number":7,"title":"fixture","labels":[{"name":"work"},{"name":"harness"}]}]`)
	return c, j, h, stateFile
}

func TestRestoredDeadSeatReapedAtStartupAndTick(t *testing.T) {
	t.Run("codex-remote-control-startup", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		c.st.SourceBindings = map[int]*sourceBinding{
			j.Issue: {Repo: j.Repo, Issue: 99, Comment: int64(j.Issue), Launched: true},
		}
		j.Home = &dispatchIssue{Repo: j.Repo, Number: 99}
		// Keep private receipt home consistent with source binding.
		receiptPath := filepath.Join(c.cfg.Matrix.ReceiptRoot, j.DispatchKey, "record", "dispatch.json")
		var disp dispatchBinding
		if err := readPrivateActionJSON(receiptPath, &disp); err != nil {
			t.Fatal(err)
		}
		disp.Issue = *j.Home
		if err := os.WriteFile(receiptPath, goalJSON(disp), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}

		var logs bytes.Buffer
		old := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(old)

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != nil {
			t.Fatalf("restored dead codex seat retained job and capacity; logs:\n%s", logs.String())
		}
		if got := c.activeByAccount()["codex"]; got != 0 {
			t.Fatalf("governor codex active=%d, want 0", got)
		}
		reloaded := loadState(c.st.path)
		if reloaded.Jobs[j.Issue] != nil {
			t.Fatal("reloaded state still tracks restored dead seat")
		}
		if reloaded.LaunchBlocks[j.Issue].Reason != "agent_disappeared" || reloaded.reserveLaunch(j.Issue) {
			t.Fatalf("launch block not durably fenced as agent_disappeared: %+v", reloaded.LaunchBlocks[j.Issue])
		}
		term, ok := reloaded.NativeTerminals[j.DispatchKey]
		if !ok || term.Reason != "ended_unobserved" || term.Record.Phase != "completed" || term.Record.CompletedAt == "" {
			t.Fatalf("fenced terminal end not persisted: ok=%v term=%+v", ok, term)
		}
		if reloaded.NativeTerminalKeys[j.Issue] != j.DispatchKey {
			t.Fatalf("native terminal key index missing: %+v", reloaded.NativeTerminalKeys)
		}
		reloaded.nativeRuns = &nativeRunWatch{generation: "after-restart", subs: map[chan struct{}]struct{}{}}
		lookup := reloaded.lookupNativeRunsLocked([]nativeRunQuery{{strconv.Itoa(j.Issue), j.Label}}, c.cfg.Inbox)
		if len(lookup.Records) != 1 || lookup.Records[0].Phase != "completed" || len(lookup.Missing) != 0 {
			t.Fatalf("native census incomplete after reaping restored seat: %+v", lookup)
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("empty restored workspace not closed cleanly: closed=%v workspaces=%v", hst.Closed, hst.Workspaces)
		}
	})

	t.Run("codex-remote-control-periodic-tick", func(t *testing.T) {
		c, j, h, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		// Simulate fleet watcher reporting host up with 0 live agents after host reboot.
		c.fleet = newHerdrFleet(context.Background(), map[string]Host{h.observerKey(): h}, supervisionWakeTiming{})
		c.fleet.publish(h.observerKey(), []AgentInfo{}, true)

		c.tick(context.Background())

		if c.st.Jobs[j.Issue] != nil {
			t.Fatal("periodic tick did not reap restored dead codex seat")
		}
		if got := c.activeByAccount()["codex"]; got != 0 {
			t.Fatalf("periodic tick left codex active=%d", got)
		}
		reloaded := loadState(c.st.path)
		if reloaded.LaunchBlocks[j.Issue].Reason != "agent_disappeared" {
			t.Fatalf("periodic tick did not fence launch_blocks as agent_disappeared: %+v", reloaded.LaunchBlocks[j.Issue])
		}
		if _, ok := reloaded.NativeTerminals[j.DispatchKey]; !ok {
			t.Fatal("periodic tick did not persist fenced terminal end")
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("periodic tick did not close empty restored workspace: %v", hst.Closed)
		}
	})

	t.Run("claude-remote-control-reboot-without-session-end-hook", func(t *testing.T) {
		c, j, h, _ := setupRestoredCodexFixture(t, "unloaded", nil)
		j.Agent = "claude"
		j.Label = "claude-7"
		// Capture a real exited process identity (as after host reboot without SessionEnd hook).
		cmd := exec.Command("true")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		_ = cmd.Wait()
		j.RemoteControl.ClaudeProcess = &claudeProcess{PID: pid, Start: "1"}
		// Update receipt source to claude so binding verification matches.
		receiptPath := filepath.Join(c.cfg.Matrix.ReceiptRoot, j.DispatchKey, "record", "dispatch.json")
		var disp dispatchBinding
		if err := readPrivateActionJSON(receiptPath, &disp); err != nil {
			t.Fatal(err)
		}
		disp.Source = "claude"
		if err := os.WriteFile(receiptPath, goalJSON(disp), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}
		stateFile := writeRestoredHerdrFixture(t, h.Home, restoredEmptyHerdrFixture(j))

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != nil {
			t.Fatal("restored dead claude remote-control seat was not reaped after reboot")
		}
		reloaded := loadState(c.st.path)
		if reloaded.LaunchBlocks[j.Issue].Reason != "agent_disappeared" {
			t.Fatalf("claude launch block missing: %+v", reloaded.LaunchBlocks[j.Issue])
		}
		if _, ok := reloaded.NativeTerminals[j.DispatchKey]; !ok {
			t.Fatal("claude fenced terminal end not persisted")
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("claude empty restored workspace not closed: %v", hst.Closed)
		}
	})

	t.Run("ordinary-non-rc-seat", func(t *testing.T) {
		c := nativeRunFixture(t)
		j := c.st.Jobs[701]
		j.Workspace = "ws-ordinary-701"
		j.Pane = "ws-ordinary-701:p1"
		j.Workdir = "/fixture/issue-701"
		j.HerdrScope = &herdrScope{Session: "default"}
		j.SpawnedAt = time.Now().Add(-time.Hour)
		home := t.TempDir()
		h := Host{Name: j.Host, Home: home, SSH: "localhost", Capacity: 4}
		c.hosts[j.Host] = h
		c.cfg.Hosts = []Host{h}
		c.cfg.Targets = []Target{{Label: "work", Repo: j.Repo, Agent: "codex", Disabled: true}}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}
		stateFile := writeRestoredHerdrFixture(t, home, restoredEmptyHerdrFixture(j))
		installStubGH(t, `[]`)

		c.runOnce(context.Background())

		if c.st.Jobs[701] != nil {
			t.Fatal("restored dead ordinary seat was not reaped")
		}
		reloaded := loadState(c.st.path)
		if reloaded.LaunchBlocks[701].Reason != "agent_disappeared" {
			t.Fatalf("ordinary seat launch_blocks not fenced as agent_disappeared: %+v", reloaded.LaunchBlocks[701])
		}
		if term, ok := reloaded.NativeTerminals[j.DispatchKey]; !ok || term.Reason != "ended_unobserved" {
			t.Fatalf("ordinary seat terminal end not persisted: ok=%v term=%+v", ok, term)
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("ordinary seat empty restored workspace not closed: %v", hst.Closed)
		}
	})

	t.Run("reboot-pool-13-codex-over-cap-8", func(t *testing.T) {
		c := nativeRunFixture(t)
		delete(c.st.Jobs, 701)
		delete(c.st.SourceBindings, 701)
		home := t.TempDir()
		h := Host{Name: "fixture-host", Home: home, SSH: "localhost", Capacity: 16}
		c.hosts[h.Name] = h
		c.cfg.Hosts = []Host{h}
		c.cfg.Governor.MaxActive = 8
		c.cfg.Targets = []Target{{Label: "work", Repo: "example/project", Agent: "codex", Disabled: true}}

		herdrSt := restoredHerdrState{
			Workspaces:  []map[string]any{},
			Agents:      []map[string]any{},
			Panes:       map[string][]map[string]any{},
			ProcessInfo: map[string]map[string]any{},
		}
		for i := 1; i <= 13; i++ {
			n := 800 + i
			ws := fmt.Sprintf("ws-%d", n)
			pane := fmt.Sprintf("ws-%d:p1", n)
			j := &Job{
				Issue:           n,
				Host:            h.Name,
				Agent:           "codex",
				Label:           fmt.Sprintf("codex-%d", n),
				Workspace:       ws,
				Pane:            pane,
				Workdir:         fmt.Sprintf("/fixture/issue-%d", n),
				Repo:            "example/project",
				HerdrScope:      &herdrScope{Session: "default"},
				DispatchKey:     fmt.Sprintf("%064x", n),
				NativeSessionID: fmt.Sprintf("thread-%d", n),
				SpawnedAt:       time.Now().Add(-2 * time.Hour),
			}
			c.st.Jobs[n] = j
			herdrSt.Workspaces = append(herdrSt.Workspaces, map[string]any{
				"workspace_id": ws, "label": j.Label, "agent_status": "unknown",
				"pane_count": 1, "tab_count": 1, "active_tab_id": "t1", "focused": false, "number": i,
			})
			herdrSt.Panes[ws] = []map[string]any{{
				"pane_id": pane, "terminal_id": fmt.Sprintf("restored-%d", n), "workspace_id": ws,
				"tab_id": "t1", "focused": false, "agent": nil, "agent_status": "unknown",
				"cwd": j.Workdir, "revision": 1,
			}}
			herdrSt.ProcessInfo[pane] = map[string]any{
				"pane_id": pane, "shell_pid": 5000 + i, "foreground_process_group_id": 5000 + i,
				"foreground_processes": []map[string]any{},
			}
		}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}
		if got := c.activeByAccount()["codex"]; got != 13 {
			t.Fatalf("precondition failed: active codex=%d, want 13", got)
		}
		stateFile := writeRestoredHerdrFixture(t, home, herdrSt)
		installStubGH(t, `[]`)

		c.runOnce(context.Background())

		if got := c.activeByAccount()["codex"]; got != 0 {
			t.Fatalf("after reboot recovery, active codex=%d, want 0", got)
		}
		reloaded := loadState(c.st.path)
		if len(reloaded.Jobs) != 0 {
			t.Fatalf("expected 0 jobs remaining, got %d", len(reloaded.Jobs))
		}
		if len(reloaded.LaunchBlocks) != 13 || len(reloaded.NativeTerminals) != 13 {
			t.Fatalf("expected 13 launch blocks and 13 terminals, got blocks=%d terminals=%d", len(reloaded.LaunchBlocks), len(reloaded.NativeTerminals))
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 13 || len(hst.Workspaces) != 0 {
			t.Fatalf("expected all 13 empty workspaces closed, closed=%d remaining=%d", len(hst.Closed), len(hst.Workspaces))
		}
	})
}

func TestRestoredDeadSeatKeepsLiveSeat(t *testing.T) {
	t.Run("live-working-agent", func(t *testing.T) {
		c, j, _, _ := setupRestoredCodexFixture(t, "valid", nil)
		liveSt := restoredHerdrState{
			Workspaces: []map[string]any{{
				"workspace_id": j.Workspace, "label": j.Label, "agent_status": "working",
				"pane_count": 1, "tab_count": 1, "active_tab_id": "t1", "focused": false, "number": 1,
			}},
			Agents: []map[string]any{{
				"agent": "codex", "name": j.Label, "agent_status": "working",
				"pane_id": j.Pane, "workspace_id": j.Workspace, "terminal_id": j.TerminalID,
				"cwd": j.Workdir, "interactive_ready": true, "revision": 2,
			}},
			Panes: map[string][]map[string]any{
				j.Workspace: {{
					"pane_id": j.Pane, "terminal_id": j.TerminalID, "workspace_id": j.Workspace,
					"tab_id": "t1", "focused": false, "agent": "codex", "agent_status": "working",
					"cwd": j.Workdir, "revision": 2,
				}},
			},
			ProcessInfo: map[string]map[string]any{
				j.Pane: {
					"pane_id": j.Pane, "shell_pid": 4242, "foreground_process_group_id": 9001,
					"foreground_processes": []map[string]any{{"pid": 9001, "name": "codex"}},
				},
			},
		}
		stateFile := writeRestoredHerdrFixture(t, c.hosts[j.Host].Home, liveSt)

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || c.activeByAccount()["codex"] != 1 {
			t.Fatal("live working seat was wrongly reaped")
		}
		if len(c.st.LaunchBlocks) != 0 || len(c.st.NativeTerminals) != 0 {
			t.Fatal("live working seat gained launch block or terminal end")
		}
		hst := readRestoredHerdrState(t, stateFile)
		if len(hst.Closed) != 0 {
			t.Fatalf("live workspace was closed: %v", hst.Closed)
		}
	})

	t.Run("live-process-despite-unknown-screen-status", func(t *testing.T) {
		c, j, _, _ := setupRestoredCodexFixture(t, "unloaded", nil)
		// Workspace and pane report unknown/no agent (screen flicker), BUT codex process is running.
		flickerSt := restoredEmptyHerdrFixture(j)
		flickerSt.ProcessInfo[j.Pane] = map[string]any{
			"pane_id":                     j.Pane,
			"shell_pid":                   4242,
			"foreground_process_group_id": 9001,
			"foreground_processes":        []map[string]any{{"pid": 9001, "name": "codex"}},
		}
		stateFile := writeRestoredHerdrFixture(t, c.hosts[j.Host].Home, flickerSt)

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || len(c.st.LaunchBlocks) != 0 {
			t.Fatal("seat with live foreground codex process was wrongly reaped")
		}
		if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
			t.Fatal("workspace with live foreground process was closed")
		}
	})

	t.Run("active-codex-daemon-thread-kept", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "active", nil)

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || len(c.st.LaunchBlocks) != 0 || len(c.st.NativeTerminals) != 0 {
			t.Fatal("seat with ACTIVE canonical Codex thread was wrongly reaped")
		}
		if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
			t.Fatal("workspace with active Codex daemon thread was closed")
		}
	})

	t.Run("unreadable-herdr-pane-or-process-kept", func(t *testing.T) {
		for _, failKind := range []string{"pane-list", "proc-info"} {
			t.Run(failKind, func(t *testing.T) {
				c, j, _, _ := setupRestoredCodexFixture(t, "unloaded", nil)
				st := restoredEmptyHerdrFixture(j)
				if failKind == "pane-list" {
					st.FailPaneList = true
				} else {
					st.FailProcInfo = true
				}
				stateFile := writeRestoredHerdrFixture(t, c.hosts[j.Host].Home, st)

				c.runOnce(context.Background())

				if c.st.Jobs[j.Issue] != j || len(c.st.LaunchBlocks) != 0 {
					t.Fatalf("unreadable %s caused reaping", failKind)
				}
				if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
					t.Fatalf("unreadable %s closed workspace", failKind)
				}
			})
		}
	})

	t.Run("live-claude-process-kept", func(t *testing.T) {
		c, j, h, _ := setupRestoredCodexFixture(t, "unloaded", nil)
		j.Agent = "claude"
		j.Label = "claude-7"
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "stat"))
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(string(raw)[strings.LastIndex(string(raw), ")")+1:])
		j.RemoteControl.ClaudeProcess = &claudeProcess{PID: cmd.Process.Pid, Start: fields[19]}
		receiptPath := filepath.Join(c.cfg.Matrix.ReceiptRoot, j.DispatchKey, "record", "dispatch.json")
		var disp dispatchBinding
		if err := readPrivateActionJSON(receiptPath, &disp); err != nil {
			t.Fatal(err)
		}
		disp.Source = "claude"
		if err := os.WriteFile(receiptPath, goalJSON(disp), 0600); err != nil {
			t.Fatal(err)
		}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}
		stateFile := writeRestoredHerdrFixture(t, h.Home, restoredEmptyHerdrFixture(j))

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || len(c.st.LaunchBlocks) != 0 {
			t.Fatal("claude seat with live native process was wrongly reaped")
		}
		if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
			t.Fatal("claude workspace with live native process was closed")
		}
	})
}

func TestRestoredDeadSeatKeepsRegisteringLaunchInGraceWindow(t *testing.T) {
	t.Run("within-spawn-grace-window", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		j.SpawnedAt = time.Now().Add(-30 * time.Second)
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || c.activeByAccount()["codex"] != 1 {
			t.Fatal("registering launch inside grace window was reaped early")
		}
		if len(c.st.LaunchBlocks) != 0 || len(c.st.NativeTerminals) != 0 {
			t.Fatal("registering launch inside grace window gained launch block or terminal end")
		}
		if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
			t.Fatalf("registering launch workspace was closed: %v", hst.Closed)
		}
	})

	t.Run("herdr-launch-pending", func(t *testing.T) {
		c, j, _, _ := setupRestoredCodexFixture(t, "unloaded", nil)
		st := restoredEmptyHerdrFixture(j)
		st.Agents = []map[string]any{{
			"agent": nil, "name": j.Label, "agent_status": "unknown",
			"pane_id": j.Pane, "workspace_id": j.Workspace, "terminal_id": "starting-terminal",
			"launch_pending": true, "revision": 1,
		}}
		stateFile := writeRestoredHerdrFixture(t, c.hosts[j.Host].Home, st)

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || len(c.st.LaunchBlocks) != 0 {
			t.Fatal("launch_pending seat was reaped early")
		}
		if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
			t.Fatal("launch_pending workspace was closed")
		}
	})

	t.Run("in-flight-launch-attempt", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		c.trackAttempt(&launchAttempt{key: j.DispatchKey, p: attemptProgress{Issue: dispatchIssue{Repo: j.Repo, Number: j.Issue}}}, "codex")

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || len(c.st.LaunchBlocks) != 0 {
			t.Fatal("seat with in-flight launch attempt was reaped")
		}
		if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
			t.Fatal("in-flight launch workspace was closed")
		}
	})

	t.Run("run-mode-seat-kept", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		j.RunMode = true
		j.RemoteControl = nil
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != j || len(c.st.LaunchBlocks) != 0 {
			t.Fatal("run-mode job was reaped as restored dead seat")
		}
		if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
			t.Fatal("run-mode workspace was closed")
		}
	})
}

func TestRestoredDeadSeatNeverResumesHeldOrClosedRuns(t *testing.T) {
	t.Run("closed-inbox-teardown-closes-restored-workspace", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		// Inbox issue is closed; teardown must cleanly close the restored empty workspace without requiring a live agent.
		if !c.teardown(context.Background(), j.Issue, j, "teardown") {
			t.Fatal("teardown failed to close restored empty workspace for closed issue")
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("closed issue left restored empty workspace open: closed=%v", hst.Closed)
		}
		if term, ok := c.st.NativeTerminals[j.DispatchKey]; !ok || term.Reason != "retired" {
			t.Fatalf("closed issue did not preserve retired terminal fact: ok=%v term=%+v", ok, term)
		}
	})

	t.Run("held-blocked-run-closed-and-never-resumed", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		j.GoalDelivery = "blocked"
		j.GoalRecovery = &goalRecovery{State: recoveryExhausted}
		c.st.LaunchBlocks = map[int]launchBlock{j.Issue: {Reason: "goal-prompt-unconfirmed", Notified: true}}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != nil {
			t.Fatal("held restored dead seat retained job and capacity")
		}
		reloaded := loadState(c.st.path)
		if got := reloaded.LaunchBlocks[j.Issue]; got != (launchBlock{Reason: "goal-prompt-unconfirmed", Notified: true}) || reloaded.reserveLaunch(j.Issue) {
			t.Fatalf("held run lost or altered launch fence: %+v", got)
		}
		if _, ok := reloaded.NativeTerminals[j.DispatchKey]; !ok {
			t.Fatal("held run lost terminal fact")
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("held run restored empty workspace stayed open (risk of native restore on attach): %v", hst.Closed)
		}
	})

	t.Run("completed-run-restored-workspace-closed", func(t *testing.T) {
		c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
		c.st.CompletedRuns = map[int]completedRun{
			j.Issue: {DispatchKey: j.DispatchKey, NativeSessionID: j.NativeSessionID, Phase: "close-failed"},
		}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}

		c.runOnce(context.Background())

		if c.st.Jobs[j.Issue] != nil {
			t.Fatal("completed run with restored dead workspace remained stuck in Jobs")
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("completed run restored empty workspace stayed open: %v", hst.Closed)
		}
	})

	t.Run("untracked-closed-run-workspace-closed-manual-kept", func(t *testing.T) {
		c := nativeRunFixture(t)
		j := c.st.Jobs[701]
		j.HerdrScope = &herdrScope{Session: "default"}
		j.Workdir = "/fixture/issue-701"
		// Record terminal end and remove tracked job (already closed run).
		c.st.mu.Lock()
		if err := c.recordNativeEndLocked(701, j, "retired"); err != nil {
			t.Fatal(err)
		}
		delete(c.st.Jobs, 701)
		if err := c.st.saveLocked(); err != nil {
			t.Fatal(err)
		}
		c.st.mu.Unlock()

		home := t.TempDir()
		h := Host{Name: j.Host, Home: home, SSH: "localhost", Capacity: 4}
		c.hosts[j.Host] = h
		c.cfg.Hosts = []Host{h}
		c.cfg.Targets = []Target{{Label: "work", Repo: j.Repo, Agent: "codex", Disabled: true}}

		herdrSt := restoredHerdrState{
			Workspaces: []map[string]any{
				{
					"workspace_id": "ws-closed-701", "label": "codex-701", "agent_status": "unknown",
					"pane_count": 1, "tab_count": 1, "active_tab_id": "t1", "focused": false, "number": 1,
				},
				{
					"workspace_id": "ws-manual", "label": "operator-shell", "agent_status": "unknown",
					"pane_count": 1, "tab_count": 1, "active_tab_id": "t2", "focused": false, "number": 2,
				},
			},
			Agents: []map[string]any{},
			Panes: map[string][]map[string]any{
				"ws-closed-701": {{
					"pane_id": "ws-closed-701:p1", "terminal_id": "restored-closed", "workspace_id": "ws-closed-701",
					"tab_id": "t1", "focused": false, "agent": nil, "agent_status": "unknown",
					"cwd": "/fixture/issue-701", "revision": 1,
				}},
				"ws-manual": {{
					"pane_id": "ws-manual:p1", "terminal_id": "manual-term", "workspace_id": "ws-manual",
					"tab_id": "t2", "focused": false, "agent": nil, "agent_status": "unknown",
					"cwd": "/home/operator", "revision": 1,
				}},
			},
			ProcessInfo: map[string]map[string]any{
				"ws-closed-701:p1": {"pane_id": "ws-closed-701:p1", "shell_pid": 4001, "foreground_process_group_id": 4001, "foreground_processes": []map[string]any{}},
				"ws-manual:p1":     {"pane_id": "ws-manual:p1", "shell_pid": 4002, "foreground_process_group_id": 4002, "foreground_processes": []map[string]any{}},
			},
		}
		stateFile := writeRestoredHerdrFixture(t, home, herdrSt)
		installStubGH(t, `[]`)

		c.runOnce(context.Background())

		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != "ws-closed-701" {
			t.Fatalf("expected only closed run workspace closed, closed=%v", hst.Closed)
		}
		if len(hst.Workspaces) != 1 || hst.Workspaces[0]["workspace_id"] != "ws-manual" {
			t.Fatalf("unrelated manual workspace was not preserved: %v", hst.Workspaces)
		}
	})

	t.Run("adopt-refuses-held-or-closed-run", func(t *testing.T) {
		for _, mode := range []string{"launch-block", "native-terminal", "closed-source"} {
			t.Run(mode, func(t *testing.T) {
				c := nativeRunFixture(t)
				j := c.st.Jobs[701]
				c.cfg.Targets = []Target{{Label: "work", Repo: j.Repo, Agent: "codex"}}
				delete(c.st.Jobs, 701)
				switch mode {
				case "launch-block":
					c.st.LaunchBlocks = map[int]launchBlock{701: {Reason: "agent_disappeared"}}
				case "native-terminal":
					c.st.NativeTerminalKeys = map[int]string{701: j.DispatchKey}
				case "closed-source":
					c.st.SourceBindings = map[int]*sourceBinding{701: {Repo: j.Repo, Issue: 7, Comment: 701, Closed: "stopped"}}
				}
				ref := agentRef{Host: j.Host, Agent: "codex", Status: "idle", Pane: "p1", Workspace: "w1", Cwd: "/fixture/issue-701"}
				if _, ok := c.adopt(701, Issue{Number: 701, Labels: []string{"work"}}, map[int]agentRef{701: ref}); ok {
					t.Fatalf("adopt resumed %s run", mode)
				}
			})
		}
	})

	t.Run("workspace-close-failure-keeps-fence-and-retries", func(t *testing.T) {
		c, j, h, _ := setupRestoredCodexFixture(t, "unloaded", nil)
		st := restoredEmptyHerdrFixture(j)
		st.FailClose = true
		stateFile := writeRestoredHerdrFixture(t, h.Home, st)

		c.reapRestoredDeadSeats(context.Background())

		// Close failed: job stays tracked so the empty workspace will be retried,
		// while launch_blocks and fenced terminal end are already durable.
		if c.st.Jobs[j.Issue] != j {
			t.Fatal("failed workspace close dropped job tracking before workspace was closed")
		}
		reloaded := loadState(c.st.path)
		if reloaded.LaunchBlocks[j.Issue].Reason != "agent_disappeared" {
			t.Fatalf("failed workspace close lost launch block: %+v", reloaded.LaunchBlocks[j.Issue])
		}
		if term, ok := reloaded.NativeTerminals[j.DispatchKey]; !ok || term.Reason != "ended_unobserved" {
			t.Fatalf("failed workspace close lost fenced terminal end: ok=%v term=%+v", ok, term)
		}

		// Now allow workspace close and verify next pass completes cleanly without rewriting terminal clock.
		firstAt := reloaded.NativeTerminals[j.DispatchKey].Record.CompletedAt
		st.FailClose = false
		writeRestoredHerdrFixture(t, h.Home, st)

		c.reapRestoredDeadSeats(context.Background())

		if c.st.Jobs[j.Issue] != nil || c.activeByAccount()["codex"] != 0 {
			t.Fatal("retry pass did not release capacity after workspace close succeeded")
		}
		reloaded = loadState(c.st.path)
		if reloaded.NativeTerminals[j.DispatchKey].Record.CompletedAt != firstAt {
			t.Fatal("retry pass rewrote immutable terminal timestamp")
		}
		hst := readRestoredHerdrState(t, stateFile)
		assertNoHerdrAttach(t, hst)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
			t.Fatalf("retry pass did not close empty workspace: %v", hst.Closed)
		}
	})
}

func TestRestoredDeadSeatProductionWiring(t *testing.T) {
	for _, target := range []struct{ file, fn, call string }{
		{"main.go", "run", "reapRestoredDeadSeats"},
		{"native_run_socket.go", "runOnce", "reapRestoredDeadSeats"},
		{"main.go", "tick", "reapRestoredDeadSeatsWithStatus"},
		{"main.go", "teardownConfirmed", "releaseRestoredSeatForTeardown"},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), target.file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != target.fn {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == target.call {
						found = true
					}
				}
				return true
			})
		}
		if !found {
			t.Fatalf("restored dead-seat control disconnected: %s %s -> %s", target.file, target.fn, target.call)
		}
	}

	// Ensure restored_seat_reaper.go never invokes any Herdr attach command.
	reaperFile, err := parser.ParseFile(token.NewFileSet(), "restored_seat_reaper.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(reaperFile, func(node ast.Node) bool {
		lit, ok := node.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		if val == "attach" || val == "--remote" {
			t.Fatalf("restored_seat_reaper.go must never invoke herdr attach (%q)", val)
		}
		return true
	})
}

func setupRestoredClaudeRCFixture(t *testing.T) (*Coord, *Job, Host) {
	t.Helper()
	c, j, h, _ := setupRestoredCodexFixture(t, "unloaded", nil)
	j.Agent = "claude"
	j.Label = "claude-7"
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait()
	j.RemoteControl.ClaudeProcess = &claudeProcess{PID: pid, Start: "1"}
	receiptPath := filepath.Join(c.cfg.Matrix.ReceiptRoot, j.DispatchKey, "record", "dispatch.json")
	var disp dispatchBinding
	if err := readPrivateActionJSON(receiptPath, &disp); err != nil {
		t.Fatal(err)
	}
	disp.Source = "claude"
	if err := os.WriteFile(receiptPath, goalJSON(disp), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.st.save(); err != nil {
		t.Fatal(err)
	}
	return c, j, h
}

func TestRestoredDeadSeatCloseTookEffectButReportedError(t *testing.T) {
	t.Run("claude-rc-recovers-and-fails-closed-on-inventory-error", func(t *testing.T) {
		c, j, h := setupRestoredClaudeRCFixture(t)
		st := restoredEmptyHerdrFixture(j)
		st.CloseDeletesThenFails = true
		stateFile := writeRestoredHerdrFixture(t, h.Home, st)

		// Pass 1: workspace close deletes the workspace in Herdr, then reports failure
		// (simulating timeout mid-close or saved-machine empty output on error).
		c.reapRestoredDeadSeats(context.Background())

		if c.st.Jobs[j.Issue] != j {
			t.Fatal("pass 1 dropped job even though close reported an error")
		}
		reloaded := loadState(c.st.path)
		if reloaded.LaunchBlocks[j.Issue].Reason != "agent_disappeared" {
			t.Fatalf("pass 1 did not persist agent_disappeared launch block: %+v", reloaded.LaunchBlocks[j.Issue])
		}
		term, ok := reloaded.NativeTerminals[j.DispatchKey]
		if !ok || term.Reason != "ended_unobserved" {
			t.Fatalf("pass 1 did not persist ended_unobserved terminal fact: ok=%v term=%+v", ok, term)
		}
		firstAt := term.Record.CompletedAt
		hst := readRestoredHerdrState(t, stateFile)
		if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace || len(hst.Workspaces) != 0 {
			t.Fatalf("fixture precondition failed: workspace was not actually deleted in Herdr: closed=%v ws=%v", hst.Closed, hst.Workspaces)
		}

		// Negative control 1: workspace inventory failure must fail closed and retain job.
		hst.FailWorkspaceList = true
		hst.FailAgentList = false
		writeRestoredHerdrFixture(t, h.Home, hst)
		c.reapRestoredDeadSeats(context.Background())
		if c.st.Jobs[j.Issue] != j || c.activeByAccount()["claude"] != 1 {
			t.Fatal("released job when workspace inventory failed")
		}

		// Negative control 2: agent inventory failure must fail closed and retain job.
		hst.FailWorkspaceList = false
		hst.FailAgentList = true
		writeRestoredHerdrFixture(t, h.Home, hst)
		c.reapRestoredDeadSeats(context.Background())
		if c.st.Jobs[j.Issue] != j || c.activeByAccount()["claude"] != 1 {
			t.Fatal("released job when agent inventory failed")
		}

		// Negative control 3: a replacement workspace with the same label must fail closed.
		hst.FailAgentList = false
		hst.Workspaces = []map[string]any{{
			"workspace_id": "ws-replacement", "label": j.Label, "agent_status": "working", "pane_count": 1,
		}}
		writeRestoredHerdrFixture(t, h.Home, hst)
		c.reapRestoredDeadSeats(context.Background())
		if c.st.Jobs[j.Issue] != j || c.activeByAccount()["claude"] != 1 {
			t.Fatal("released job when another workspace still holds the same label")
		}

		// Recovery pass: successful workspace+agent inventory proves workspace ID and label absent.
		hst.Workspaces = []map[string]any{}
		hst.Agents = []map[string]any{}
		writeRestoredHerdrFixture(t, h.Home, hst)
		key := h.forJob(j).observerKey()
		c.reapRestoredDeadSeatsWithStatus(context.Background(), map[int]agentRef{}, map[string]bool{key: true})

		if c.st.Jobs[j.Issue] != nil || c.activeByAccount()["claude"] != 0 {
			t.Fatalf("already-ended agent_disappeared Claude RC seat remained stuck after workspace disappeared: job=%v active=%d", c.st.Jobs[j.Issue], c.activeByAccount()["claude"])
		}
		reloaded = loadState(c.st.path)
		if reloaded.Jobs[j.Issue] != nil {
			t.Fatal("reloaded state still retains recovered job")
		}
		if reloaded.LaunchBlocks[j.Issue].Reason != "agent_disappeared" {
			t.Fatalf("launch block altered during recovery: %+v", reloaded.LaunchBlocks[j.Issue])
		}
		if reloaded.NativeTerminals[j.DispatchKey].Record.CompletedAt != firstAt {
			t.Fatal("recovery pass rewrote immutable terminal timestamp")
		}
		assertNoHerdrAttach(t, readRestoredHerdrState(t, stateFile))
	})

	t.Run("claude-rc-preexisting-block-and-completed-run-observed", func(t *testing.T) {
		c, j, h := setupRestoredClaudeRCFixture(t)
		wantBlock := launchBlock{Reason: "goal-prompt-unconfirmed", Notified: true}
		c.st.LaunchBlocks = map[int]launchBlock{j.Issue: wantBlock}
		c.st.CompletedRuns = map[int]completedRun{
			j.Issue: {DispatchKey: j.DispatchKey, NativeSessionID: j.NativeSessionID, Phase: "close-failed"},
		}
		if err := c.st.save(); err != nil {
			t.Fatal(err)
		}
		st := restoredEmptyHerdrFixture(j)
		st.CloseDeletesThenFails = true
		stateFile := writeRestoredHerdrFixture(t, h.Home, st)

		c.reapRestoredDeadSeats(context.Background())
		if c.st.Jobs[j.Issue] != j {
			t.Fatal("pass 1 dropped job despite close error")
		}

		// Pass 2: workspace ID and label absent -> recovers, advances CompletedRuns to observed,
		// and preserves pre-existing launch block verbatim.
		c.reapRestoredDeadSeats(context.Background())
		if c.st.Jobs[j.Issue] != nil || c.activeByAccount()["claude"] != 0 {
			t.Fatalf("pre-existing blocked Claude RC seat stuck after workspace disappeared: job=%v active=%d", c.st.Jobs[j.Issue], c.activeByAccount()["claude"])
		}
		reloaded := loadState(c.st.path)
		if got := reloaded.LaunchBlocks[j.Issue]; got != wantBlock {
			t.Fatalf("pre-existing launch block altered: got %+v, want %+v", got, wantBlock)
		}
		if got := reloaded.CompletedRuns[j.Issue].Phase; got != "observed" {
			t.Fatalf("completed run fence phase = %q, want observed", got)
		}
		assertNoHerdrAttach(t, readRestoredHerdrState(t, stateFile))
	})

	t.Run("close-refuses-absent-when-same-label-exists", func(t *testing.T) {
		c, j, h := setupRestoredClaudeRCFixture(t)
		st := restoredHerdrState{
			Workspaces: []map[string]any{{
				"workspace_id": "ws-other", "label": j.Label, "agent_status": "working", "pane_count": 1,
			}},
			Agents: []map[string]any{},
		}
		writeRestoredHerdrFixture(t, h.Home, st)
		if err := c.closeRestoredWorkspace(context.Background(), h.forJob(j), j.Workspace, j.Label, j.Pane, j.Issue); err == nil {
			t.Fatal("closeRestoredWorkspace treated missing workspace ID as absent even though same label exists")
		}
	})

	t.Run("close-command-gets-fresh-bounded-context", func(t *testing.T) {
		reaperFile, err := parser.ParseFile(token.NewFileSet(), "restored_seat_reaper.go", nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		closeUsesFreshCtx := false
		reapPassesOuterCtx := false
		for _, decl := range reaperFile.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fn.Name.Name == "closeRestoredWorkspace" {
				timeouts := 0
				ast.Inspect(fn.Body, func(node ast.Node) bool {
					if call, ok := node.(*ast.CallExpr); ok {
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithTimeout" {
							timeouts++
						}
					}
					return true
				})
				closeUsesFreshCtx = timeouts >= 2
			}
			if fn.Name.Name == "reapOneRestoredDeadSeat" {
				ast.Inspect(fn.Body, func(node ast.Node) bool {
					if call, ok := node.(*ast.CallExpr); ok {
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "closeRestoredWorkspace" && len(call.Args) > 0 {
							if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == "ctx" {
								reapPassesOuterCtx = true
							}
						}
					}
					return true
				})
			}
		}
		if !closeUsesFreshCtx || !reapPassesOuterCtx {
			t.Fatalf("closeRestoredWorkspace does not isolate herdr workspace close on a fresh bounded context: closeUsesFreshCtx=%v reapPassesOuterCtx=%v", closeUsesFreshCtx, reapPassesOuterCtx)
		}
	})
}

func TestRestoredDeadSeatPaneProcessEmpty(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	cases := []struct {
		name string
		info *herdrPaneProcessInfo
		want bool
	}{
		{name: "nil-info", info: nil, want: false},
		{name: "null-shell-and-fg-empty-list", info: &herdrPaneProcessInfo{PaneID: "p1"}, want: false},
		{name: "null-fg-group-empty-list", info: &herdrPaneProcessInfo{PaneID: "p1", ShellPID: intPtr(4242)}, want: false},
		{name: "null-shell-pid", info: &herdrPaneProcessInfo{PaneID: "p1", ForegroundProcessGroup: intPtr(4242)}, want: false},
		{name: "shell-pid-1", info: &herdrPaneProcessInfo{PaneID: "p1", ShellPID: intPtr(1), ForegroundProcessGroup: intPtr(1)}, want: false},
		{name: "shell-pid-0", info: &herdrPaneProcessInfo{PaneID: "p1", ShellPID: intPtr(0), ForegroundProcessGroup: intPtr(0)}, want: false},
		{name: "fg-differs-from-shell", info: &herdrPaneProcessInfo{PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(9001)}, want: false},
		{
			name: "bash-script-argv",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Argv: []string{"bash", "script.sh"}}},
			},
			want: false,
		},
		{
			name: "bash-script-cmdline",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Cmdline: "/bin/bash /tmp/run.sh"}},
			},
			want: false,
		},
		{
			name: "bash-login-plus-script",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Argv: []string{"bash", "-l", "script.sh"}}},
			},
			want: false,
		},
		{
			name: "bash-e-script",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Argv: []string{"bash", "-e", "script.sh"}}},
			},
			want: false,
		},
		{
			name: "bash-double-dash-script",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Argv: []string{"bash", "--", "script.sh"}}},
			},
			want: false,
		},
		{
			name: "bash-c-command",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Argv: []string{"bash", "-c", "codex"}}},
			},
			want: false,
		},
		{
			name: "non-shell-process",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "codex"}},
			},
			want: false,
		},
		{
			name: "idle-shell-empty-list",
			info: &herdrPaneProcessInfo{PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242)},
			want: true,
		},
		{
			name: "idle-shell-name-only",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash"}},
			},
			want: true,
		},
		{
			name: "idle-login-shell-argv",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Argv: []string{"-bash"}}},
			},
			want: true,
		},
		{
			name: "idle-zsh-login-interactive-flags",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "zsh", Argv: []string{"/bin/zsh", "-l", "-i"}, Cmdline: "/bin/zsh -l -i"}},
			},
			want: true,
		},
		{
			name: "idle-bash-long-flags-cmdline",
			info: &herdrPaneProcessInfo{
				PaneID: "p1", ShellPID: intPtr(4242), ForegroundProcessGroup: intPtr(4242),
				ForegroundProcesses: []herdrPaneProcess{{PID: 4242, Name: "bash", Cmdline: "/bin/bash --login --norc"}},
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := paneProcessEmpty(tc.info); got != tc.want {
				t.Fatalf("paneProcessEmpty(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestRestoredDeadSeatReconnectSweepRetriesAfterScanFailure(t *testing.T) {
	c := nativeRunFixture(t)
	j := c.st.Jobs[701]
	j.HerdrScope = &herdrScope{Session: "default"}
	j.Workdir = "/fixture/issue-701"
	c.st.mu.Lock()
	if err := c.recordNativeEndLocked(701, j, "retired"); err != nil {
		t.Fatal(err)
	}
	delete(c.st.Jobs, 701)
	if err := c.st.saveLocked(); err != nil {
		t.Fatal(err)
	}
	c.st.mu.Unlock()

	home := t.TempDir()
	h := Host{Name: j.Host, Home: home, SSH: "localhost", Capacity: 4}
	c.hosts[j.Host] = h
	c.cfg.Hosts = []Host{h}
	dispatch, ok := h.forHerdrRole("dispatch")
	if !ok {
		t.Fatal("missing dispatch scope")
	}
	key := dispatch.observerKey()

	herdrSt := restoredHerdrState{
		FailWorkspaceList: true,
		Workspaces: []map[string]any{{
			"workspace_id": "ws-closed-701", "label": "codex-701", "agent_status": "unknown",
			"pane_count": 1, "tab_count": 1, "active_tab_id": "t1", "focused": false, "number": 1,
		}},
		Agents: []map[string]any{},
		Panes: map[string][]map[string]any{
			"ws-closed-701": {{
				"pane_id": "ws-closed-701:p1", "terminal_id": "restored-closed", "workspace_id": "ws-closed-701",
				"tab_id": "t1", "focused": false, "agent": nil, "agent_status": "unknown",
				"cwd": "/fixture/issue-701", "revision": 1,
			}},
		},
		ProcessInfo: map[string]map[string]any{
			"ws-closed-701:p1": {"pane_id": "ws-closed-701:p1", "shell_pid": 4001, "foreground_process_group_id": 4001, "foreground_processes": []map[string]any{}},
		},
	}
	stateFile := writeRestoredHerdrFixture(t, home, herdrSt)

	// Tick 1: host reconnects (up=true), but workspace inventory fails transiently.
	c.reapRestoredDeadSeatsWithStatus(context.Background(), map[int]agentRef{}, map[string]bool{key: true})
	if hst := readRestoredHerdrState(t, stateFile); len(hst.Closed) != 0 {
		t.Fatalf("workspace closed despite failed inventory: %v", hst.Closed)
	}

	// Tick 2: host stays up (NO down/up cycle) and Herdr inventory now succeeds.
	herdrSt.FailWorkspaceList = false
	writeRestoredHerdrFixture(t, home, herdrSt)
	c.reapRestoredDeadSeatsWithStatus(context.Background(), map[int]agentRef{}, map[string]bool{key: true})

	hst := readRestoredHerdrState(t, stateFile)
	assertNoHerdrAttach(t, hst)
	if len(hst.Closed) != 1 || hst.Closed[0] != "ws-closed-701" {
		t.Fatalf("reconnect sweep did not retry after transient scan failure: closed=%v workspaces=%v", hst.Closed, hst.Workspaces)
	}
}

func TestRestoredDeadSeatPreservesExistingLaunchBlock(t *testing.T) {
	for _, block := range []launchBlock{
		{Reason: "assignment_ended", Notified: true},
		{Reason: "goal-prompt-unconfirmed", Notified: true},
	} {
		t.Run("preserve-"+block.Reason, func(t *testing.T) {
			c, j, _, stateFile := setupRestoredCodexFixture(t, "unloaded", nil)
			c.st.LaunchBlocks = map[int]launchBlock{j.Issue: block}
			if err := c.st.save(); err != nil {
				t.Fatal(err)
			}

			c.reapRestoredDeadSeats(context.Background())

			if c.st.Jobs[j.Issue] != nil {
				t.Fatal("reap did not release restored dead seat")
			}
			reloaded := loadState(c.st.path)
			if got := reloaded.LaunchBlocks[j.Issue]; got != block {
				t.Fatalf("existing launch block overwritten: got %+v, want %+v", got, block)
			}
			hst := readRestoredHerdrState(t, stateFile)
			if len(hst.Closed) != 1 || hst.Closed[0] != j.Workspace {
				t.Fatalf("workspace not closed: %v", hst.Closed)
			}
		})
	}

	t.Run("rollback-preserves-preexisting-block", func(t *testing.T) {
		for _, block := range []launchBlock{
			{Reason: "agent_disappeared", Notified: false},
			{Reason: "goal-prompt-unconfirmed", Notified: true},
		} {
			t.Run(block.Reason, func(t *testing.T) {
				c, j, h := setupRestoredClaudeRCFixture(t)
				c.st.LaunchBlocks = map[int]launchBlock{j.Issue: block}
				if err := c.st.save(); err != nil {
					t.Fatal(err)
				}
				// First pane process-info succeeds (pre-reserve); second fails (post-reserve restoredSeatEmpty),
				// triggering rollbackBlockLocked.
				st := restoredEmptyHerdrFixture(j)
				st.FailProcInfoAfter = 1
				writeRestoredHerdrFixture(t, h.Home, st)

				c.reapRestoredDeadSeats(context.Background())

				if c.st.Jobs[j.Issue] != j {
					t.Fatal("job dropped despite post-reserve failure")
				}
				reloaded := loadState(c.st.path)
				got, ok := reloaded.LaunchBlocks[j.Issue]
				if !ok || got != block {
					t.Fatalf("rollback deleted or altered pre-existing launch block: ok=%v got=%+v want=%+v", ok, got, block)
				}
			})
		}
	})
}
