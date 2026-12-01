package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	restoredSeatGraceWindow = 3 * time.Minute
	restoredReapPerTick     = 32
	restoredCloseBudget     = 12 * time.Second
)

type herdrWorkspaceRow struct {
	ID          string `json:"workspace_id"`
	Label       string `json:"label"`
	AgentStatus string `json:"agent_status"`
	PaneCount   int    `json:"pane_count"`
}

type herdrAgentRow struct {
	Agent            string `json:"agent"`
	DisplayAgent     string `json:"display_agent"`
	AgentStatus      string `json:"agent_status"`
	PaneID           string `json:"pane_id"`
	WorkspaceID      string `json:"workspace_id"`
	Name             string `json:"name"`
	InteractiveReady bool   `json:"interactive_ready"`
	LaunchPending    bool   `json:"launch_pending"`
}

type herdrPaneRow struct {
	PaneID       string `json:"pane_id"`
	TerminalID   string `json:"terminal_id"`
	WorkspaceID  string `json:"workspace_id"`
	Agent        string `json:"agent"`
	DisplayAgent string `json:"display_agent"`
	AgentStatus  string `json:"agent_status"`
	Cwd          string `json:"cwd"`
}

type herdrPaneProcess struct {
	PID     int      `json:"pid"`
	Name    string   `json:"name"`
	Argv    []string `json:"argv"`
	Argv0   string   `json:"argv0"`
	Cmdline string   `json:"cmdline"`
}

type herdrPaneProcessInfo struct {
	PaneID                 string             `json:"pane_id"`
	ShellPID               *int               `json:"shell_pid"`
	ForegroundProcessGroup *int               `json:"foreground_process_group_id"`
	ForegroundProcesses    []herdrPaneProcess `json:"foreground_processes"`
}

func (h Host) herdrWorkspaceList(ctx context.Context) ([]herdrWorkspaceRow, bool) {
	out, err := h.herdr(ctx, "workspace", "list")
	if err != nil {
		return nil, false
	}
	raw, err := herdrUnwrap(out)
	var rows struct {
		Type       string              `json:"type"`
		Workspaces []herdrWorkspaceRow `json:"workspaces"`
	}
	if err != nil || len(raw) > 1024*1024 || decodeNativeJSON(raw, &rows) != nil || rows.Type != "workspace_list" || rows.Workspaces == nil {
		return nil, false
	}
	for _, ws := range rows.Workspaces {
		if ws.ID == "" {
			return nil, false
		}
	}
	return rows.Workspaces, ctx.Err() == nil
}

func (h Host) herdrAgentRows(ctx context.Context) ([]herdrAgentRow, bool) {
	out, err := h.herdr(ctx, "agent", "list")
	if err != nil {
		return nil, false
	}
	raw, err := herdrUnwrap(out)
	var rows struct {
		Type   string          `json:"type"`
		Agents []herdrAgentRow `json:"agents"`
	}
	if err != nil || len(raw) > 1024*1024 || decodeNativeJSON(raw, &rows) != nil || rows.Type != "agent_list" || rows.Agents == nil {
		return nil, false
	}
	return rows.Agents, ctx.Err() == nil
}

func (h Host) herdrWorkspacePanes(ctx context.Context, workspaceID string) ([]herdrPaneRow, bool) {
	if workspaceID == "" {
		return nil, false
	}
	out, err := h.herdr(ctx, "pane", "list", "--workspace", workspaceID)
	if err != nil {
		return nil, false
	}
	raw, err := herdrUnwrap(out)
	var rows struct {
		Type  string         `json:"type"`
		Panes []herdrPaneRow `json:"panes"`
	}
	if err != nil || len(raw) > 1024*1024 || decodeNativeJSON(raw, &rows) != nil || rows.Type != "pane_list" || rows.Panes == nil {
		return nil, false
	}
	return rows.Panes, ctx.Err() == nil
}

func (h Host) herdrPaneProcessInfo(ctx context.Context, paneID string) (*herdrPaneProcessInfo, bool) {
	if paneID == "" {
		return nil, false
	}
	out, err := h.herdr(ctx, "pane", "process-info", "--pane", paneID)
	if err != nil {
		return nil, false
	}
	raw, err := herdrUnwrap(out)
	var row struct {
		Type        string                `json:"type"`
		ProcessInfo *herdrPaneProcessInfo `json:"process_info"`
	}
	if err != nil || len(raw) > 1024*1024 || decodeNativeJSON(raw, &row) != nil || row.Type != "pane_process_info" || row.ProcessInfo == nil || row.ProcessInfo.PaneID != paneID {
		return nil, false
	}
	return row.ProcessInfo, ctx.Err() == nil
}

func isShellBaseName(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	base := strings.TrimPrefix(strings.ToLower(filepath.Base(strings.TrimPrefix(trimmed, "-"))), "-")
	switch base {
	case "sh", "bash", "zsh", "fish", "dash", "ash", "ksh", "mksh", "tcsh", "csh", "nu", "elvish", "pwsh":
		return true
	}
	return false
}

func isIdleShellFlag(arg string) bool {
	switch arg {
	case "-l", "-i", "-li", "-il", "--login", "--interactive", "--noprofile", "--norc", "--no-rcs":
		return true
	}
	return false
}

func isIdleShellProcess(p herdrPaneProcess) bool {
	if !isShellBaseName(p.Name) {
		return false
	}
	if p.Argv0 != "" && !isShellBaseName(p.Argv0) {
		return false
	}
	if len(p.Argv) > 0 {
		if !isShellBaseName(p.Argv[0]) {
			return false
		}
		for _, arg := range p.Argv[1:] {
			if !isIdleShellFlag(arg) {
				return false
			}
		}
	}
	if cmdline := strings.TrimSpace(p.Cmdline); cmdline != "" {
		fields := strings.Fields(cmdline)
		if len(fields) == 0 || !isShellBaseName(fields[0]) {
			return false
		}
		for _, arg := range fields[1:] {
			if !isIdleShellFlag(arg) {
				return false
			}
		}
	}
	return true
}

// paneProcessEmpty proves from Herdr's structured process-info that the pane's
// foreground process group is its own idle shell (ShellPID > 1 and
// ForegroundProcessGroup == ShellPID) with no non-shell or script process.
func paneProcessEmpty(info *herdrPaneProcessInfo) bool {
	if info == nil || info.ShellPID == nil || info.ForegroundProcessGroup == nil {
		return false
	}
	if *info.ShellPID <= 1 || *info.ForegroundProcessGroup <= 1 || *info.ForegroundProcessGroup != *info.ShellPID {
		return false
	}
	for _, proc := range info.ForegroundProcesses {
		if proc.PID != *info.ShellPID || !isIdleShellProcess(proc) {
			return false
		}
	}
	return true
}

// workspaceMatchesRestoredEmpty checks the workspace and agent inventories for
// one exact workspace+label reporting agent_status="unknown" and no live or
// launching agent row.
func workspaceMatchesRestoredEmpty(workspaces []herdrWorkspaceRow, agents []herdrAgentRow, workspaceID, label, paneID string) (herdrWorkspaceRow, bool) {
	if workspaceID == "" || label == "" {
		return herdrWorkspaceRow{}, false
	}
	var matched *herdrWorkspaceRow
	for i := range workspaces {
		ws := workspaces[i]
		if ws.ID == workspaceID {
			if matched != nil || ws.Label != label || ws.AgentStatus != "unknown" {
				return herdrWorkspaceRow{}, false
			}
			copy := ws
			matched = &copy
		} else if ws.Label == label {
			return herdrWorkspaceRow{}, false
		}
	}
	if matched == nil {
		return herdrWorkspaceRow{}, false
	}
	for _, a := range agents {
		if a.WorkspaceID != workspaceID && (paneID == "" || a.PaneID != paneID) && a.Name != label {
			continue
		}
		if a.LaunchPending || a.InteractiveReady || a.Agent != "" || a.DisplayAgent != "" || (a.AgentStatus != "" && a.AgentStatus != "unknown") {
			return herdrWorkspaceRow{}, false
		}
	}
	return *matched, true
}

// workspaceAndLabelAbsent proves from successful workspace and agent inventories
// that neither the captured workspace ID, its launch label, nor its pane exists.
func workspaceAndLabelAbsent(workspaces []herdrWorkspaceRow, agents []herdrAgentRow, workspaceID, label, paneID string) bool {
	if workspaceID == "" || label == "" {
		return false
	}
	for _, ws := range workspaces {
		if ws.ID == "" || ws.ID == workspaceID || ws.Label == label {
			return false
		}
	}
	for _, a := range agents {
		if a.WorkspaceID == workspaceID || a.Name == label || (paneID != "" && a.PaneID == paneID) {
			return false
		}
	}
	return true
}

// restoredWorkspacePanesEmpty proves that every pane in the workspace reports
// no agent, status "unknown", and zero non-shell foreground processes.
func (h Host) restoredWorkspacePanesEmpty(ctx context.Context, ws herdrWorkspaceRow, expectedIssue int) bool {
	panes, ok := h.herdrWorkspacePanes(ctx, ws.ID)
	if !ok {
		return false
	}
	if ws.PaneCount > 0 && len(panes) == 0 {
		return false
	}
	for _, p := range panes {
		if p.PaneID == "" || p.WorkspaceID != ws.ID {
			return false
		}
		if p.Agent != "" || p.DisplayAgent != "" || p.AgentStatus != "unknown" {
			return false
		}
		if expectedIssue > 0 && p.Cwd != "" {
			if n := issueFromCwd(p.Cwd); n != 0 && n != expectedIssue {
				return false
			}
		}
		info, ok := h.herdrPaneProcessInfo(ctx, p.PaneID)
		if !ok || !paneProcessEmpty(info) {
			return false
		}
	}
	return ctx.Err() == nil
}

// restoredSeatEmpty proves via non-attaching Herdr socket queries that the
// tracked seat's workspace exists as an empty restored layout with no running
// agent process. Unreadable or partial responses always fail closed.
func (h Host) restoredSeatEmpty(ctx context.Context, j *Job) bool {
	if j == nil || j.Workspace == "" || j.Label == "" {
		return false
	}
	workspaces, ok := h.herdrWorkspaceList(ctx)
	if !ok {
		return false
	}
	agents, ok := h.herdrAgentRows(ctx)
	if !ok {
		return false
	}
	ws, ok := workspaceMatchesRestoredEmpty(workspaces, agents, j.Workspace, j.Label, j.Pane)
	if !ok {
		return false
	}
	return h.restoredWorkspacePanesEmpty(ctx, ws, j.Issue)
}

func herdrErrorCode(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(ln, "{") {
			continue
		}
		var e herdrEnv
		if json.Unmarshal([]byte(ln), &e) == nil && e.Error != nil {
			return e.Error.Code
		}
	}
	return ""
}

// closeRestoredWorkspace re-verifies the workspace is still restored-empty (or
// already absent along with its label) and closes it via Herdr's non-attaching
// socket API using a fresh bounded context for the close command.
func (c *Coord) closeRestoredWorkspace(ctx context.Context, h Host, workspaceID, label, paneID string, expectedIssue int) error {
	if workspaceID == "" || label == "" {
		return errors.New("restored-workspace-identity-missing")
	}
	verifyCtx, verifyCancel := context.WithTimeout(ctx, runCapacityReadBudget)
	defer verifyCancel()
	workspaces, ok := h.herdrWorkspaceList(verifyCtx)
	if !ok {
		return errors.New("restored-workspace-inventory-unavailable")
	}
	present := false
	for _, ws := range workspaces {
		if ws.ID == workspaceID {
			present = true
			break
		}
		if ws.Label == label {
			return errors.New("restored-workspace-label-replaced")
		}
	}
	agents, ok := h.herdrAgentRows(verifyCtx)
	if !ok {
		return errors.New("restored-agent-inventory-unavailable")
	}
	if !present {
		if !workspaceAndLabelAbsent(workspaces, agents, workspaceID, label, paneID) {
			return errors.New("restored-workspace-absence-unconfirmed")
		}
		return nil
	}
	ws, ok := workspaceMatchesRestoredEmpty(workspaces, agents, workspaceID, label, paneID)
	if !ok || !h.restoredWorkspacePanesEmpty(verifyCtx, ws, expectedIssue) {
		return errors.New("restored-workspace-not-empty")
	}
	verifyCancel()

	closeCtx, closeCancel := context.WithTimeout(ctx, restoredCloseBudget)
	defer closeCancel()
	out, err := h.herdr(closeCtx, "workspace", "close", workspaceID)
	if err != nil {
		if herdrErrorCode(out) == "workspace_not_found" {
			return nil
		}
		return fmt.Errorf("restored workspace close: %v", err)
	}
	if _, unwrapErr := herdrUnwrap(out); unwrapErr != nil {
		if herdrErrorCode(out) == "workspace_not_found" {
			return nil
		}
		return unwrapErr
	}
	return nil
}

func (c *Coord) hasActiveLaunchAttempt(dispatchKey string, issue int) bool {
	c.attemptsMu.Lock()
	defer c.attemptsMu.Unlock()
	if dispatchKey != "" && c.attempts[dispatchKey] != nil {
		return true
	}
	if issue <= 0 {
		return false
	}
	for _, attempt := range c.attempts {
		if attempt == nil {
			continue
		}
		attempt.mu.Lock()
		num := attempt.p.Issue.Number
		attempt.mu.Unlock()
		if num == issue {
			return true
		}
	}
	return false
}

// releaseRestoredSeatForTeardown lets closed-inbox and operator-timeout
// teardown close an empty restored workspace cleanly without requiring a live
// agent occupant or attaching a client.
func (c *Coord) releaseRestoredSeatForTeardown(ctx context.Context, h Host, j *Job) string {
	if j == nil || j.Workspace == "" || j.Label == "" || j.RunMode {
		return ""
	}
	check, cancel := context.WithTimeout(ctx, runCapacityReadBudget)
	defer cancel()
	if !h.restoredSeatEmpty(check, j) {
		return ""
	}
	proof := "herdr-restored-empty-workspace"
	if j.RemoteControl != nil {
		before, id, err := loadNativeBindingReceipt(c.cfg.Matrix.ReceiptRoot, j.DispatchKey, j, c.cfg.Inbox, nil, j.Agent)
		if err != nil || id != j.RemoteControl.NativeSessionID {
			return ""
		}
		switch j.Agent {
		case "codex":
			if err := h.withCanonicalConnection(check, id, func(p *goalRPC) error { return p.releaseInactiveRemote(nil) }); err != nil {
				return ""
			}
			proof += ",codex-native-tree-unloaded"
		case "claude":
			if j.RemoteControl.ClaudeProcess != nil && !h.claudeProcessEnded(check, j) {
				return ""
			}
			proof += ",claude-native-process-ended"
		default:
			return ""
		}
		after, current, bindingErr := loadNativeBindingReceipt(c.cfg.Matrix.ReceiptRoot, j.DispatchKey, j, c.cfg.Inbox, nil, j.Agent)
		if bindingErr != nil || current != id || !reflect.DeepEqual(before.dispatch, after.dispatch) || check.Err() != nil {
			return ""
		}
	}
	cancel()
	if err := c.closeRestoredWorkspace(ctx, h, j.Workspace, j.Label, j.Pane, j.Issue); err != nil {
		return ""
	}
	return proof
}

// reapRestoredDeadSeats runs at startup (before governor priming and admission)
// so post-reboot restored empty workspaces release capacity, fence relaunch,
// persist terminal ends and close before any client attach can resume them.
func (c *Coord) reapRestoredDeadSeats(ctx context.Context) {
	c.reapRestoredSeats(ctx, nil, nil, true)
}

// reapRestoredDeadSeatsWithStatus runs in each periodic tick using the existing
// fleet snapshot so live seats and unreachable hosts incur zero extra probes.
func (c *Coord) reapRestoredDeadSeatsWithStatus(ctx context.Context, status map[int]agentRef, up map[string]bool) {
	c.reapRestoredSeats(ctx, status, up, false)
}

func (c *Coord) reapRestoredSeats(ctx context.Context, status map[int]agentRef, up map[string]bool, startup bool) {
	if c == nil || c.dry || c.st == nil || c.cfg == nil || ctx.Err() != nil {
		return
	}
	if c.reapScopeUp == nil {
		c.reapScopeUp = map[string]bool{}
	}
	type candidate struct {
		issue    int
		scopeKey string
		host     Host
	}
	byScope := map[string][]candidate{}
	scopeHosts := map[string]Host{}

	c.st.mu.Lock()
	hasUntrackedClosedOrHeld := c.hasUntrackedClosedOrHeldLocked(startup)
	for n, j := range c.st.Jobs {
		if j == nil || j.RunMode || j.Workspace == "" || j.Label == "" {
			continue
		}
		if time.Since(j.SpawnedAt) < restoredSeatGraceWindow {
			continue // bounded registering/launching grace window
		}
		if c.hasActiveLaunchAttempt(j.DispatchKey, n) {
			continue
		}
		if !startup {
			if ref, known := status[n]; known && jobRefMatches(ref, j) && ref.Agent != "" && ref.Status != "unknown" {
				continue
			}
		}
		base, ok := c.hosts[j.Host]
		if !ok {
			continue
		}
		scoped := base.forJob(j)
		key := scoped.observerKey()
		if !startup && up != nil && !up[key] {
			continue
		}
		byScope[key] = append(byScope[key], candidate{issue: n, scopeKey: key, host: scoped})
		scopeHosts[key] = scoped
	}
	c.st.mu.Unlock()

	// Collect dispatch scopes that need an untracked closed/held workspace sweep
	// (always at startup, or when a host reconnects after a reboot).
	sweepScopes := map[string]Host{}
	if hasUntrackedClosedOrHeld {
		for _, base := range c.hosts {
			dispatch, ok := base.forHerdrRole("dispatch")
			if !ok {
				continue
			}
			key := dispatch.observerKey()
			if startup {
				sweepScopes[key] = dispatch
				scopeHosts[key] = dispatch
				continue
			}
			isUp := up != nil && up[key]
			if !isUp {
				c.reapScopeUp[key] = false
				continue
			}
			if !c.reapScopeUp[key] || len(byScope[key]) > 0 {
				sweepScopes[key] = dispatch
				scopeHosts[key] = dispatch
			}
		}
	} else if !startup && up != nil {
		for _, base := range c.hosts {
			if dispatch, ok := base.forHerdrRole("dispatch"); ok {
				key := dispatch.observerKey()
				c.reapScopeUp[key] = up[key]
			}
		}
	}

	if len(byScope) == 0 && len(sweepScopes) == 0 {
		return
	}

	keys := make([]string, 0, len(scopeHosts))
	for k := range scopeHosts {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	reaped := 0
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		h := scopeHosts[key]
		scanHost := h
		scanHost.NativeJob = nil
		scanCtx, cancel := context.WithTimeout(ctx, runCapacityReadBudget)
		workspaces, wsOK := scanHost.herdrWorkspaceList(scanCtx)
		var agents []herdrAgentRow
		agentOK := false
		if wsOK {
			agents, agentOK = scanHost.herdrAgentRows(scanCtx)
		}
		cancel()
		if !wsOK || !agentOK {
			continue
		}

		cands := byScope[key]
		sort.Slice(cands, func(i, j int) bool { return cands[i].issue < cands[j].issue })
		for _, cand := range cands {
			if ctx.Err() != nil {
				return
			}
			if !startup && reaped >= restoredReapPerTick {
				break
			}
			c.st.mu.Lock()
			j := c.st.Jobs[cand.issue]
			c.st.mu.Unlock()
			if j == nil {
				continue
			}
			if workspaceAndLabelAbsent(workspaces, agents, j.Workspace, j.Label, j.Pane) {
				if c.finishEndedAbsentRestoredSeat(ctx, cand.issue, j, cand.host) {
					reaped++
				}
				continue
			}
			ws, ok := workspaceMatchesRestoredEmpty(workspaces, agents, j.Workspace, j.Label, j.Pane)
			if !ok {
				continue
			}
			if c.reapOneRestoredDeadSeat(ctx, cand.issue, j, cand.host, ws) {
				reaped++
			}
		}

		if dispatchHost, sweep := sweepScopes[key]; sweep {
			if c.closeUntrackedClosedRestoredWorkspaces(ctx, dispatchHost, workspaces, agents, startup) {
				c.reapScopeUp[key] = true
			}
		} else if startup {
			c.reapScopeUp[key] = true
		}
	}
}

// finishEndedAbsentRestoredSeat completes capacity release when a prior reap
// already proved native inactivity/unload and durably persisted the terminal
// end, workspace close took effect in Herdr while reporting an error, and a
// fresh successful inventory now proves both workspace ID and label absent.
func (c *Coord) finishEndedAbsentRestoredSeat(ctx context.Context, n int, j *Job, h Host) bool {
	c.st.mu.Lock()
	if c.st.Jobs[n] != j || j == nil || j.RunMode || j.RemoteCleanup != "" || j.RemoteStopOperation != "" || c.hasActiveLaunchAttempt(j.DispatchKey, n) {
		c.st.mu.Unlock()
		return false
	}
	if !c.st.nativeEndedLocked(j) {
		c.st.mu.Unlock()
		return false
	}
	block, hasBlock := c.st.LaunchBlocks[n]
	term := c.st.NativeTerminals[j.DispatchKey]
	copyJob := *j
	c.st.mu.Unlock()

	if !hasBlock {
		return false
	}
	if block.Reason == "agent_disappeared" {
		return c.finishRestoredSeatRelease(n, j, "herdr-workspace-and-label-absent,previously-fenced", true)
	}
	// A pre-existing launch block (e.g., goal-prompt-unconfirmed preserved by
	// reserve) also needs recovery if close took effect while reporting error,
	// but we re-verify vendor-native inactivity/unload so non-reaper terminal
	// paths (such as reconcile-completions) never bypass native proof.
	if block.Reason == "registration_incomplete" || block.Reason == "cockpit_stop" || term.Reason != "ended_unobserved" {
		return false
	}
	evidence := "herdr-workspace-and-label-absent,previously-fenced"
	if copyJob.RemoteControl != nil {
		check, cancel := context.WithTimeout(ctx, runCapacityReadBudget)
		defer cancel()
		before, id, err := loadNativeBindingReceipt(c.cfg.Matrix.ReceiptRoot, copyJob.DispatchKey, &copyJob, c.cfg.Inbox, nil, copyJob.Agent)
		if err != nil || id != copyJob.RemoteControl.NativeSessionID {
			return false
		}
		switch copyJob.Agent {
		case "codex":
			if err := h.withCanonicalConnection(check, id, func(p *goalRPC) error { return p.releaseInactiveRemote(nil) }); err != nil {
				return false
			}
			evidence = "herdr-workspace-and-label-absent,codex-native-tree-unloaded"
		case "claude":
			if !h.claudeSessionEnded(check, &copyJob) && (copyJob.RemoteControl.ClaudeProcess == nil || !h.claudeProcessEnded(check, &copyJob)) {
				return false
			}
			evidence = "herdr-workspace-and-label-absent,claude-native-process-ended"
		default:
			return false
		}
		after, current, bindingErr := loadNativeBindingReceipt(c.cfg.Matrix.ReceiptRoot, copyJob.DispatchKey, &copyJob, c.cfg.Inbox, nil, copyJob.Agent)
		if bindingErr != nil || current != id || !reflect.DeepEqual(before.dispatch, after.dispatch) || !h.remoteSeatAbsent(check, &copyJob) || check.Err() != nil {
			return false
		}
	}
	return c.finishRestoredSeatRelease(n, j, evidence, true)
}

func (c *Coord) finishRestoredSeatRelease(n int, j *Job, evidence string, requireEnded bool) bool {
	c.st.mu.Lock()
	if c.st.Jobs[n] != j || c.hasActiveLaunchAttempt(j.DispatchKey, n) {
		c.st.mu.Unlock()
		return false
	}
	if requireEnded {
		block, hasBlock := c.st.LaunchBlocks[n]
		if !c.st.nativeEndedLocked(j) || !hasBlock || block.Reason == "registration_incomplete" || block.Reason == "cockpit_stop" || j.RemoteCleanup != "" || j.RemoteStopOperation != "" {
			c.st.mu.Unlock()
			return false
		}
	}
	blockReason := c.st.LaunchBlocks[n].Reason
	if blockReason == "" {
		blockReason = "agent_disappeared"
	}
	priorCompleted, hadCompleted := c.st.CompletedRuns[n]
	if hadCompleted && priorCompleted.DispatchKey == j.DispatchKey && priorCompleted.Phase != "observed" {
		updated := priorCompleted
		updated.Phase = "observed"
		c.st.CompletedRuns[n] = updated
	}
	delete(c.st.Jobs, n)
	if c.st.saveLocked() != nil {
		c.st.Jobs[n] = j
		if hadCompleted {
			c.st.CompletedRuns[n] = priorCompleted
		}
		c.st.mu.Unlock()
		return false
	}
	c.st.mu.Unlock()

	c.clearRemoteControl(j)
	c.clearClaudeWorking(j)
	log.Printf("issue #%d: capacity released evidence=%s; launch fenced %s", n, evidence, blockReason)
	return true
}

func (c *Coord) reapOneRestoredDeadSeat(ctx context.Context, n int, j *Job, h Host, ws herdrWorkspaceRow) bool {
	c.st.mu.Lock()
	if c.st.Jobs[n] != j || j.RunMode || time.Since(j.SpawnedAt) < restoredSeatGraceWindow || c.hasActiveLaunchAttempt(j.DispatchKey, n) {
		c.st.mu.Unlock()
		return false
	}
	copyJob := *j
	record := c.st.nativeRunRecordLocked(n, j, c.cfg.Inbox)
	revision := ""
	if record != nil {
		revision = nativeEndRevision(*record, j)
	}
	c.st.mu.Unlock()

	check, cancel := context.WithTimeout(ctx, runCapacityReadBudget)
	defer cancel()

	if !h.restoredWorkspacePanesEmpty(check, ws, n) {
		return false
	}

	had, reserved := false, false
	rollbackBlockLocked := func() {
		if !reserved || had || c.st.Jobs[n] != j || c.st.nativeEndedLocked(j) {
			return
		}
		current := c.st.LaunchBlocks[n]
		if current == (launchBlock{Reason: "agent_disappeared"}) {
			delete(c.st.LaunchBlocks, n)
			if c.st.saveLocked() != nil {
				c.st.LaunchBlocks[n] = current
			}
		}
	}

	reserve := func() bool {
		c.st.mu.Lock()
		defer c.st.mu.Unlock()
		if c.st.Jobs[n] != j {
			return false
		}
		if record != nil {
			current := c.st.nativeRunRecordLocked(n, j, c.cfg.Inbox)
			if current == nil || nativeEndRevision(*current, j) != revision {
				return false
			}
		}
		_, had = c.st.LaunchBlocks[n]
		if !had {
			if c.st.LaunchBlocks == nil {
				c.st.LaunchBlocks = map[int]launchBlock{}
			}
			c.st.LaunchBlocks[n] = launchBlock{Reason: "agent_disappeared"}
		}
		if err := c.st.saveLocked(); err != nil {
			var saved stateSaveError
			if !had && !(errors.As(err, &saved) && saved.afterRename) {
				delete(c.st.LaunchBlocks, n)
			}
			return false
		}
		reserved = true
		return true
	}

	evidence := ""
	if copyJob.RemoteControl != nil {
		before, id, err := loadNativeBindingReceipt(c.cfg.Matrix.ReceiptRoot, copyJob.DispatchKey, &copyJob, c.cfg.Inbox, nil, copyJob.Agent)
		if err != nil || id != copyJob.RemoteControl.NativeSessionID {
			return false
		}
		switch copyJob.Agent {
		case "codex":
			if err := h.withCanonicalConnection(check, id, func(p *goalRPC) error { return p.releaseInactiveRemote(reserve) }); err != nil {
				c.st.mu.Lock()
				rollbackBlockLocked()
				c.st.mu.Unlock()
				return false
			}
			evidence = "herdr-restored-empty-workspace,codex-native-tree-unloaded"
		case "claude":
			if copyJob.RemoteControl.ClaudeProcess != nil && !h.claudeProcessEnded(check, &copyJob) {
				return false
			}
			if !reserve() {
				return false
			}
			evidence = "herdr-restored-empty-workspace,claude-native-process-ended"
		default:
			return false
		}
		after, current, bindingErr := loadNativeBindingReceipt(c.cfg.Matrix.ReceiptRoot, copyJob.DispatchKey, &copyJob, c.cfg.Inbox, nil, copyJob.Agent)
		if bindingErr != nil || current != id || !reflect.DeepEqual(before.dispatch, after.dispatch) || check.Err() != nil {
			c.st.mu.Lock()
			rollbackBlockLocked()
			c.st.mu.Unlock()
			return false
		}
	} else {
		if !reserve() {
			return false
		}
		evidence = "herdr-restored-empty-workspace"
	}

	if !reserved || !h.restoredSeatEmpty(check, &copyJob) || check.Err() != nil {
		c.st.mu.Lock()
		rollbackBlockLocked()
		c.st.mu.Unlock()
		return false
	}

	// Persist the fenced terminal assignment end before closing the workspace.
	c.st.mu.Lock()
	if c.st.Jobs[n] != j {
		c.st.mu.Unlock()
		return false
	}
	if record != nil {
		current := c.st.nativeRunRecordLocked(n, j, c.cfg.Inbox)
		if current == nil || nativeEndRevision(*current, j) != revision {
			rollbackBlockLocked()
			c.st.mu.Unlock()
			return false
		}
	}
	if c.recordNativeEndLocked(n, j, "ended_unobserved") != nil {
		rollbackBlockLocked()
		c.st.mu.Unlock()
		return false
	}
	blockReason := c.st.LaunchBlocks[n].Reason
	if blockReason == "" {
		blockReason = "agent_disappeared"
	}
	c.st.mu.Unlock()
	cancel()

	// Close the empty restored workspace cleanly via non-attaching socket API on
	// a fresh bounded context. If close fails, retain the job (now fenced & ended)
	// so the next pass retries or finishes release once absence is proven.
	if err := c.closeRestoredWorkspace(ctx, h, copyJob.Workspace, copyJob.Label, copyJob.Pane, n); err != nil {
		log.Printf("issue #%d: restored dead seat workspace close pending; launch fenced %s", n, blockReason)
		return false
	}

	return c.finishRestoredSeatRelease(n, j, evidence, false)
}

func (c *Coord) hasUntrackedClosedOrHeldLocked(startup bool) bool {
	for n := range c.st.NativeTerminalKeys {
		if c.st.Jobs[n] == nil {
			return true
		}
	}
	for n := range c.st.CompletedRuns {
		if c.st.Jobs[n] == nil {
			return true
		}
	}
	for n, b := range c.st.LaunchBlocks {
		if c.st.Jobs[n] == nil && (startup || b.Reason != "registration_incomplete") {
			return true
		}
	}
	for n, b := range c.st.SourceBindings {
		if c.st.Jobs[n] == nil && b != nil && b.Closed != "" {
			return true
		}
	}
	return false
}

func (c *Coord) untrackedClosedOrHeldLocked(n int, label string, h Host, startup bool) (bool, string) {
	if c.st.Jobs[n] != nil {
		return false, ""
	}
	if _, retrying := c.st.RetryFlights[n]; retrying {
		return false, ""
	}
	if key, ok := c.st.NativeTerminalKeys[n]; ok {
		if fact, found := c.st.NativeTerminals[key]; found && validNativeTerminal(fact) &&
			fact.Record.Label == label && fact.Record.Scope.Host == h.Name &&
			fact.Record.Scope.Session == herdrSession(h.HerdrSession) && fact.Record.Scope.Machine == h.HerdrMachine {
			return true, key
		}
	}
	if fence, ok := c.st.CompletedRuns[n]; ok {
		return true, fence.DispatchKey
	}
	if block, ok := c.st.LaunchBlocks[n]; ok && (startup || block.Reason != "registration_incomplete") {
		return true, ""
	}
	if b := c.st.SourceBindings[n]; b != nil && b.Closed != "" {
		return true, ""
	}
	return false, ""
}

func (c *Coord) closeUntrackedClosedRestoredWorkspaces(ctx context.Context, h Host, workspaces []herdrWorkspaceRow, agents []herdrAgentRow, startup bool) bool {
	dispatch, ok := h.forHerdrRole("dispatch")
	if !ok || !sameHerdrScope(h.herdrScope(), dispatch.herdrScope()) {
		return true
	}
	allClosed := true
	for _, ws := range workspaces {
		if ctx.Err() != nil {
			return false
		}
		if ws.AgentStatus != "unknown" {
			continue
		}
		m := nativeRunLabel.FindStringSubmatch(ws.Label)
		if len(m) != 3 {
			continue
		}
		n, err := strconv.Atoi(m[2])
		if err != nil || n <= 0 {
			continue
		}
		c.st.mu.Lock()
		known, dispatchKey := c.untrackedClosedOrHeldLocked(n, ws.Label, h, startup)
		c.st.mu.Unlock()
		if !known || c.hasActiveLaunchAttempt(dispatchKey, n) {
			continue
		}
		// If a private dispatch receipt exists for this run, require exact workspace ID match.
		if dispatchKey != "" && privateReceiptRoot(c.cfg.Matrix.ReceiptRoot) {
			var disp dispatchBinding
			path := filepath.Join(c.cfg.Matrix.ReceiptRoot, dispatchKey, "record", "dispatch.json")
			if readPrivateActionJSON(path, &disp) == nil && disp.Location != nil && disp.Location.WorkspaceID != "" && disp.Location.WorkspaceID != ws.ID {
				continue
			}
		}
		matched, ok := workspaceMatchesRestoredEmpty(workspaces, agents, ws.ID, ws.Label, "")
		if !ok {
			continue
		}
		check, cancel := context.WithTimeout(ctx, runCapacityReadBudget)
		empty := h.restoredWorkspacePanesEmpty(check, matched, n)
		cancel()
		if !empty {
			continue
		}
		if closeErr := c.closeRestoredWorkspace(ctx, h, ws.ID, ws.Label, "", n); closeErr == nil {
			log.Printf("issue #%d: closed restored empty workspace for closed/held run", n)
		} else {
			allClosed = false
		}
	}
	return allClosed && ctx.Err() == nil
}
