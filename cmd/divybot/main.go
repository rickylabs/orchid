// Command divybot is the new orchid: a single-file GitHub-issue → PR swarm
// coordinator over a herdr fabric. It replaces the old multi-file orchid (SSH +
// tmux-shim + capture-pane + paste-buffer pokes + dashboard + clawpatrol) with a
// thin scheduler that drives each host's herdr server natively over SSH.
//
// Pipeline:  poll issues → governor-admit → push creds → herdr spawn (bare
// claude/codex) → inject goal → supervise via herdr agent_status → poll PRs and
// relay reviews/CI/conflicts via herdr send → teardown.
//
// Perception is herdr's native agent_status (idle|working|blocked|done|unknown),
// one structured call per host per tick — not a 5Hz scrape. Auth is centrally
// owned: the coordinator holds the canonical claude oauth + codex auth + gh token
// and pushes them to every host on spawn and on an interval (killing the
// per-host stale-credential 401/JWT class). No clawpatrol, no dashboard, no shim.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ============================ config ============================

type Config struct {
	NativeTerminalLimit     int                      `json:"native_terminal_limit,omitempty"`
	NativeRunSocket         string                   `json:"native_run_socket,omitempty"`
	RemoteControl           RemoteControlConfig      `json:"remote_control"`
	OwnerNativeGrantPort    *ownerNativePortConfig   `json:"owner_native_grant_port,omitempty"`
	Matrix                  MatrixConfig             `json:"matrix"`
	Routing                 RoutingConfig            `json:"routing,omitempty"`                    // repository-routing discovery (orchid#149)
	ActionRequestRoot       string                   `json:"action_request_root,omitempty"`        // separate private maildir mount
	ActionGoalBudgetCeiling int64                    `json:"action_goal_budget_ceiling,omitempty"` // operator ceiling for raise_budget
	Inbox                   string                   `json:"inbox"`                                // e.g. "denoland/divybot"
	BotLogin                string                   `json:"bot_login"`                            // PR author login (for review attribution)
	BotEmail                string                   `json:"bot_email"`                            // git committer email
	PollInterval            string                   `json:"poll_interval"`                        // e.g. "30s"
	BranchPrefix            string                   `json:"branch_prefix"`                        // e.g. "orch/divybot-"
	StateFile               string                   `json:"state_file"`                           // private state location
	NtfyTopic               string                   `json:"ntfy_topic"`                           // ntfy.sh topic for escalation (optional)
	Hosts                   []Host                   `json:"hosts"`
	Targets                 []Target                 `json:"targets"`
	Governor                Gov                      `json:"governor"`
	OpenCode                OpenCodeConfig           `json:"opencode,omitempty"`
	ProviderBudgets         *ProviderBudgetConfig    `json:"provider_budgets,omitempty"`
	UnmeteredTransports     UnmeteredTransportLimits `json:"unmetered_transports,omitempty"`
	Memory                  Mem                      `json:"memory"`
	// cockpit is the shared cockpit target list; copies of the config share it.
	cockpit *cockpitTargetSource
}

// Mem configures the git-backed shared memory. Reuses the inbox repo
// (denoland/divybot) on main, subtree memory/. Each host keeps a clone; claude's
// autoMemoryDirectory points at <clone>/memory so workers read the union and
// write locally. Robustness: the coordinator syncs hosts SERIALLY (one committer
// at a time → no push race), memory/.gitattributes sets `* merge=union` (concurrent
// writes MERGE, never override), and the repo subtree is memory-only so auth is
// never in the blast radius.
type Mem struct {
	Enabled  bool   `json:"enabled"`
	Repo     string `json:"repo"`     // default: inbox
	Branch   string `json:"branch"`   // default: main
	Dir      string `json:"dir"`      // subtree, default: memory
	Interval string `json:"interval"` // default: 5m
}

// Host is one reachable box on the tailnet running a herdr server. No "join": a
// host is usable iff it's on the tailnet and its herdr answers. Capabilities
// gate routing (a deno build needs a beefy box, not a phone).
type Host struct {
	NativeJob       *Job                 `json:"-"`
	RemoteControl   *RemoteControlConfig `json:"-"`
	OpenCodeCLI     *OpenCodeConfig      `json:"-"` // the shared opencode block: the host CLI binary
	CanonicalCodex  bool                 `json:"-"`
	RemoteRun       *remoteControlRun    `json:"-"`
	ShadowScope     *nativeShadowScope   `json:"-"`
	Acceptance      *codexAcceptance     `json:"-"`
	GoalReadiness   *goalReadinessShadow `json:"-"`                       // observe-only native readiness record
	Stages          *launchStageClock    `json:"-"`                       // per-launch stage evidence; nil is a no-op
	ClaudeLinks     *claudeLinkStore     `json:"-"`                       // Claude session links agreed by Claude's own bound records
	HerdrMachine    string               `json:"herdr_machine,omitempty"` // saved profile in the coordinator account
	HerdrSession    string               `json:"herdr_session,omitempty"` // expected session; default is default
	Name            string               `json:"name"`
	SSH             string               `json:"ssh"`                         // ssh target, e.g. "agent@host" or "localhost"
	Key             string               `json:"key"`                         // ssh key path; "" = default/agent
	Home            string               `json:"home"`                        // agent user $HOME (creds + socket)
	DiskWorkdirRoot string               `json:"disk_workdir_root,omitempty"` // persistent mount; missing mount keeps legacy root
	WorkdirRoot     string               `json:"workdir_root"`                // where issue worktrees live
	Capabilities    []string             `json:"capabilities"`                // e.g. ["build-deno","windows"]
	Capacity        int                  `json:"capacity"`                    // max concurrent agents
	// Agents restricts which agents may be PLACED on this host (empty = all).
	// codex's chatgpt-oauth TUI gets Cloudflare-challenged from datacenter IPs
	// (gcp/vultr), so codex is pinned to residential hosts (mac) via ["claude"]
	// on the datacenter boxes. claude auth is unaffected and runs anywhere.
	Agents []string `json:"agents"`
	// Herdr waits for interactive readiness separately from detecting the process.
	AgentStartTimeout string `json:"agent_start_timeout,omitempty"`

	// Optional private hook event directory inside this host's agent home.
	// Only a dispatched Claude pane inherits it.
	ClaudeChildEventRoot string `json:"claude_child_event_root,omitempty"`

	HerdrRoles map[string]herdrScope `json:"herdr_roles,omitempty"` // explicit role endpoints on this same host
}

// runsAgent reports whether this host is allowed to place the given agent.
func (h Host) runsAgent(agent string) bool {
	if len(h.Agents) == 0 {
		return true
	}
	agent = accountKey(agent)
	for _, a := range h.Agents {
		if accountKey(a) == agent {
			return true
		}
	}
	return false
}

// Target maps an inbox-issue label to a work repo + which agent runs it.
type Target struct {
	Label string `json:"label"` // inbox label, e.g. "deno"
	Repo  string `json:"repo"`  // e.g. "denoland/deno"
	Agent string `json:"agent"` // "claude" | "codex" (default claude)
	// Agents is an ordered agent-overflow preference. When set it overrides Agent:
	// admission spawns the issue on the FIRST listed agent whose account still has
	// governor budget, so work spills to an idle account when the preferred one is
	// throttled (e.g. ["claude","codex"] => prefer claude, fall to codex when
	// claude is capped). Empty => just [Agent]. Each account paces independently.
	Agents  []string `json:"agents"`
	NeedCap string   `json:"need_cap"` // required host capability, e.g. "build-deno"
	// AutoMerge enables divybot to squash-merge a worker's PR once it is non-draft,
	// MERGEABLE, and all CI checks pass — closing the green-PR → merge → fan-out
	// loop without a human. Opt-in per repo; only set it where divybot has merge
	// rights AND auto-merging bot PRs without human review is acceptable.
	AutoMerge bool `json:"automerge"`
	// Priority orders admission: higher-priority targets get their issues spawned
	// FIRST each tick, so a small high-value target (e.g. v8x) isn't starved
	// behind a large backlog (e.g. dactyl) when spawns are serialized. Default 0.
	Priority int `json:"priority"`
	// PromptHint is extra per-target scope guidance injected into the worker goal
	// (the {{scope.hint}} token). Use it to shape PR scope per target without
	// touching the shared prompt — e.g. dactyl wants whole-API-surface PRs while
	// v8x wants one-baseline-cell PRs.
	PromptHint string `json:"prompt_hint"`
	// Disabled pauses NEW spawns for this target (admission skips it). Existing
	// live jobs keep running + being supervised, and the issues are still polled
	// so they aren't torn down. Use to halt a target without losing in-flight work.
	Disabled bool `json:"disabled"`
	// MirrorAssignments opts this target into the assignment feeder: issues in
	// Repo assigned to bot_login are mirrored into a labelled inbox issue, which
	// then launches. Off by default, because bot_login may be the owner's own
	// account, and assigning yourself an issue must not launch an agent.
	MirrorAssignments bool `json:"mirror_assignments"`
	// cockpit marks a target the cockpit published; its Agents is an allow-list
	// and since is when agents were last turned on for the repository.
	cockpit bool
	since   time.Time
}

// Gov holds the quota-pacing knobs (the governor — paces against the Max
// subscription / codex plan so the swarm spends the budget evenly instead of
// blowing the window early). It reads each account's REAL rate-limit meter
// (claude's statusline rate_limits / codex's rollout token_count) and runs a
// burn-rate adaptive cap PER ACCOUNT, so claude and codex pace independently.
type Gov struct {
	Enabled       bool    `json:"enabled"`
	WeeklyCeiling float64 `json:"weekly_ceiling_pct"` // hard-pause new work at/above this used% (default 92)
	Slack         float64 `json:"slack_pct"`          // floor the cap to MinActive within this of the ceiling (default 8)
	MaxActive     int     `json:"max_active"`         // ceiling for the adaptive per-account cap (default 16)
	MinActive     int     `json:"min_active"`         // never fully stall while under budget (default 1)
	// Burn-rate estimator windows + sampling cadence (mirrors the old orchid
	// governor). RateWindow is the weekly-bucket burn lookback, FiveRateWindow
	// the 5h-bucket lookback, SampleInterval how often the live meter is read.
	RateWindow     string `json:"rate_window"`      // default 3h
	FiveRateWindow string `json:"five_rate_window"` // default 45m
	SampleInterval string `json:"sample_interval"`  // default 90s
}

func (g Gov) rateWindowDur() time.Duration     { return durOr(g.RateWindow, 3*time.Hour) }
func (g Gov) fiveRateWindowDur() time.Duration { return durOr(g.FiveRateWindow, 45*time.Minute) }
func (g Gov) sampleIntervalDur() time.Duration { return durOr(g.SampleInterval, 90*time.Second) }

func (c *Config) withDefaults() {
	c.NativeTerminalLimit = c.nativeTerminalRetentionLimit()
	c.RemoteControl.defaults()
	for i := range c.Hosts {
		c.Hosts[i].RemoteControl = &c.RemoteControl
		c.Hosts[i].OpenCodeCLI = &c.OpenCode
	}
	if c.PollInterval == "" {
		c.PollInterval = "30s"
	}
	if c.BranchPrefix == "" {
		c.BranchPrefix = "orch/divybot-"
	}
	if c.StateFile == "" {
		c.StateFile = "state.json"
	}
	if c.Governor.WeeklyCeiling == 0 {
		c.Governor.WeeklyCeiling = 92
	}
	if c.Governor.Slack == 0 {
		c.Governor.Slack = 8
	}
	if c.Governor.MaxActive == 0 {
		c.Governor.MaxActive = 16
	}
	if c.Governor.MinActive == 0 {
		c.Governor.MinActive = 1
	}
	for i := range c.Hosts {
		if c.Hosts[i].Capacity == 0 {
			c.Hosts[i].Capacity = 4
		}
	}
	if c.Memory.Repo == "" {
		c.Memory.Repo = c.Inbox
	}
	if c.Memory.Branch == "" {
		c.Memory.Branch = "main"
	}
	if c.Memory.Dir == "" {
		c.Memory.Dir = "memory"
	}
	if c.Memory.Interval == "" {
		c.Memory.Interval = "5m"
	}
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if strictJSON(b, &fields) != nil {
		return nil, fmt.Errorf("config object required")
	}
	if value, present := fields["native_terminal_limit"]; present && (string(value) == "null" || c.NativeTerminalLimit <= 0) {
		return nil, fmt.Errorf("native_terminal_limit must be a positive integer")
	}
	if i := invalidMirrorAssignments(fields["targets"]); i >= 0 {
		return nil, fmt.Errorf("targets[%d].mirror_assignments must be a JSON boolean", i)
	}
	if block, present := fields["remote_control"]; present {
		var raw map[string]json.RawMessage
		if string(block) == "null" || strictJSON(block, &c.RemoteControl) != nil || json.Unmarshal(block, &raw) != nil {
			return nil, fmt.Errorf("remote_control invalid")
		}
		for _, value := range raw {
			if string(value) == "null" {
				return nil, fmt.Errorf("remote_control invalid")
			}
		}
	}
	if block, present := fields["unmetered_transports"]; present {
		if string(block) == "null" || strictJSON(block, &c.UnmeteredTransports) != nil {
			return nil, fmt.Errorf("unmetered_transports invalid or unknown field")
		}
	}
	if block, present := fields["routing"]; present {
		if string(block) == "null" || strictJSON(block, &c.Routing) != nil || len(c.Routing.validate()) > 0 {
			return nil, fmt.Errorf("routing invalid or unknown field")
		}
	}
	if block, present := fields["owner_native_grant_port"]; present {
		var options ownerNativePortConfig
		if string(block) == "null" || ownerNativeStrictJSON(block, &options) != nil || !ownerNativePortOptionsValid(options) {
			return nil, fmt.Errorf("owner_native_grant_port invalid private boundary")
		}
		c.OwnerNativeGrantPort = &options
	}
	if block, present := fields["provider_budgets"]; present {
		c.ProviderBudgets, err = decodeProviderBudgetConfig(block)
		if err != nil {
			return nil, fmt.Errorf("provider_budgets invalid")
		}
	}
	c.withDefaults()
	if c.OpenCode.Binary != "" && !openCodeBinaryPath.MatchString(c.OpenCode.Binary) {
		return nil, fmt.Errorf("opencode.binary invalid")
	}
	if !c.UnmeteredTransports.valid() {
		return nil, fmt.Errorf("unmetered_transports requires agy max_active 0..256")
	}
	hostNames := map[string]bool{}
	for i, host := range c.Hosts {
		if host.Name != "" && hostNames[host.Name] {
			return nil, fmt.Errorf("hosts[%d].name duplicated", i)
		}
		hostNames[host.Name] = true
		if !host.validHerdrRoles() {
			return nil, fmt.Errorf("hosts[%d].herdr_roles invalid", i)
		}
		if strings.ContainsAny(host.HerdrMachine+host.HerdrSession, "\x00\r\n") || (host.HerdrMachine != "" && host.SSH == "") {
			return nil, fmt.Errorf("hosts[%d].herdr_machine invalid", i)
		}
		if host.DiskWorkdirRoot != "" && !validRemoteCwd(host.DiskWorkdirRoot) {
			return nil, fmt.Errorf("hosts[%d].disk_workdir_root invalid", i)
		}
		if _, err := host.agentStartBudget(); err != nil {
			return nil, fmt.Errorf("hosts[%d].agent_start_timeout invalid", i)
		}
		if !host.validClaudeChildEventRoot() {
			return nil, fmt.Errorf("hosts[%d].claude_child_event_root invalid", i)
		}
	}
	if c.ActionGoalBudgetCeiling < 0 || !goalNumber(c.ActionGoalBudgetCeiling) {
		return nil, fmt.Errorf("action_goal_budget_ceiling invalid")
	}
	return &c, nil
}

// ============================ state ============================

// tracker records what PR activity a job has already relayed, so we only forward
// NEW reviews/comments/CI to the worker each tick.
type tracker struct {
	Reviews       []string          `json:"reviews"`        // seen review IDs
	Comments      []string          `json:"comments"`       // seen review-thread comment IDs
	IssueComments []string          `json:"issue_comments"` // seen PR conversation comment IDs
	Checks        map[string]string `json:"checks"`         // check name → last conclusion
	HeadOID       string            `json:"head_oid"`       // last seen PR head commit
	Conflicted    bool              `json:"conflicted"`     // already relayed the current merge conflict
}

type Job struct {
	CapacityObservation     *runCapacityObservation  `json:"-"`
	GoalRecoveryObservation *goalRecoveryObservation `json:"goal_recovery_observation,omitempty"`
	GoalRecovery            *goalRecovery            `json:"goal_recovery,omitempty"`
	StartSHA                string                   `json:"start_sha,omitempty"` // verified launch checkout commit
	NativeSessionID         string                   `json:"native_session_id,omitempty"`
	HerdrAlerts             map[string]string        `json:"herdr_alerts,omitempty"`
	HerdrScope              *herdrScope              `json:"herdr_scope,omitempty"`
	TerminalID              string                   `json:"terminal_id,omitempty"`
	NativeRestoreTerminal   string                   `json:"-"` // in-memory resume registration for the current occupant
	RemoteCleanup           string                   `json:"remote_cleanup,omitempty"`
	RemoteStopOperation     string                   `json:"remote_stop_operation,omitempty"`
	RemoteControl           *remoteControlRun        `json:"remote_control,omitempty"`
	FinalReportManaged      bool                     `json:"final_report_managed,omitempty"`
	FinalDoneAt             time.Time                `json:"final_done_at,omitempty"`  // legacy, unread: an ended turn starts no failure grace
	FinalDoneSeq            uint64                   `json:"final_done_seq,omitempty"` // legacy, unread
	OwnerMismatchNotice     string                   `json:"owner_mismatch_notice,omitempty"`
	CompletionUnprovenSeq   *uint64                  `json:"completion_unproven_seq,omitempty"`
	CompletionCheckedAt     time.Time                `json:"completion_checked_at,omitempty"`
	CompletionCheckedSeq    uint64                   `json:"completion_checked_seq,omitempty"`
	GoalDelivery            string                   `json:"goal_delivery,omitempty"`        // pending|confirmed|blocked; separate from native goal ownership
	GoalDeliveryCommit      string                   `json:"goal_delivery_commit,omitempty"` // RC Codex on-time native commit marker
	NativeGoal              *dispatchGoal            `json:"native_goal,omitempty"`
	DispatchKey             string                   `json:"dispatch_key,omitempty"` // private launch receipt key
	Issue                   int                      `json:"issue"`
	Home                    *dispatchIssue           `json:"home,omitempty"` // a comment binding's source issue; nil = inbox issue
	Host                    string                   `json:"host"`
	Label                   string                   `json:"label"`             // display name (claude-<n>)
	Pane                    string                   `json:"pane"`              // herdr send/read target (pane id)
	Workdir                 string                   `json:"workdir,omitempty"` // exact checkout selected at launch
	Workspace               string                   `json:"workspace"`         // herdr teardown handle
	Target                  string                   `json:"target"`
	Repo                    string                   `json:"repo"`
	Branch                  string                   `json:"branch"`
	Agent                   string                   `json:"agent"`
	Title                   string                   `json:"title"`
	Goal                    string                   `json:"goal"`
	PR                      int                      `json:"pr"`
	SpawnedAt               time.Time                `json:"spawned_at"`
	// LaunchGeneration is the source generation whose clock sampled SpawnedAt at registration;
	// empty for adopted and legacy jobs, whose SpawnedAt is not a launch instant.
	LaunchGeneration string `json:"launch_generation,omitempty"`
	// TaskStart is the first certified accepted-turn instant (RC Codex native acceptance), set once.
	TaskStart *clockedInstant `json:"task_start,omitempty"`
	LastPoke  time.Time       `json:"last_poke"`
	// FanoutNudgedAt is when we nudged this job's worker (on its PR merge) to fan
	// out remaining work into sibling inbox issues. Teardown is deferred until the
	// worker files a sibling stub or fanoutGraceWindow elapses — a single tick is
	// far too short for the worker to wake, decide, and run gh issue create.
	FanoutNudgedAt time.Time `json:"fanout_nudged_at,omitempty"`
	// Overrides carries the parsed /swarm block (harness/model/effort/…) so a
	// respawn re-launches with the same configuration.
	Overrides Overrides `json:"overrides,omitempty"`
	// Deadline (from a /swarm "timeout:" key) tears the job down when passed.
	Deadline time.Time `json:"deadline,omitempty"`
	// RunMode: the agent is a non-interactive `opencode run` process, invisible
	// to herdr's agent detection — never declare it "gone"; supervise via the
	// PR path and the deadline instead.
	RunMode  bool         `json:"run_mode,omitempty"`
	OpenCode *openCodeRun `json:"opencode_run,omitempty"`
	Track    tracker      `json:"track"`
	// Misses counts consecutive ticks the agent was absent from a successful
	// fleetStatus while its host was up. herdr's agent detection is screen-scrape
	// based, so a live agent can transiently drop out of the list (mid-render,
	// herdr load, just after a coordinator restart). Dropping on a single miss
	// mass-respawns live agents on any such flicker; require deadMissThreshold
	// consecutive misses before declaring an agent truly gone. Reset on presence.
	LastMissAt time.Time `json:"last_miss_at,omitempty"`
	Misses     int       `json:"misses,omitempty"`
	// StopMisses counts teardown attempts, at least stopMissEvery apart, that
	// could not confirm the native stop or the paired seat and process absence.
	// Persisted, so a restart neither resets nor accelerates the bound.
	LastStopMissAt time.Time `json:"last_stop_miss_at,omitempty"`
	StopMisses     int       `json:"stop_misses,omitempty"`
}

type State struct {
	nativeTerminalLimit int
	nativeRunInbox      string
	nativeRuns          *nativeRunWatch
	CompletedRuns       map[int]completedRun          `json:"completed_runs,omitempty"`
	NativeTerminals     map[string]nativeTerminalFact `json:"native_terminals,omitempty"`
	NativeTerminalKeys  map[int]string                `json:"native_terminal_keys,omitempty"`
	MatrixNotices       map[int]string                `json:"matrix_notices,omitempty"`
	LaunchBlocks        map[int]launchBlock           `json:"launch_blocks,omitempty"`
	RetryFlights        map[int]retryFlight           `json:"retry_flights,omitempty"`
	mu                  sync.Mutex
	fs                  *stateFS     // test-only durability fault injection; nil uses the OS
	Jobs                map[int]*Job `json:"jobs"`
	// Continued counts how many CONTINUATION stubs we've re-filed per upstream ref
	// ("owner/repo#N"), so a never-closing upstream can't churn forever. Persisted.
	Continued map[string]int `json:"continued"`
	// QuotaSamples is the governor's per-account burn-rate time series (account =>
	// readings), persisted so the burn estimate survives a restart instead of
	// going blind for a full RateWindow. PrevCap is each account's last adaptive
	// cap, the slew anchor across ticks/restarts.
	QuotaSamples map[string][]QuotaSample `json:"quota_samples"`
	PrevCap      map[string]int           `json:"prev_cap"`
	// SourceBindings are /swarm comment launches keyed by comment ID; SourceCursors
	// is each target repository's comment read position. Both are persisted.
	SourceBindings map[int]*sourceBinding `json:"source_bindings,omitempty"`
	SourceCursors  map[string]time.Time   `json:"source_cursors,omitempty"`
	// SourceStarts is each repository's first scan time: nothing created before it
	// is a trigger. SourceScans is a listing in progress across ticks.
	SourceStarts map[string]time.Time  `json:"source_starts,omitempty"`
	SourceScans  map[string]sourceScan `json:"source_scans,omitempty"`
	path         string
}

func loadState(path string) *State {
	b, _ := os.ReadFile(path)
	return loadStateSnapshot(path, b)
}

func loadStateSnapshot(path string, b []byte) *State {
	s := &State{Jobs: map[int]*Job{}, Continued: map[string]int{}, QuotaSamples: map[string][]QuotaSample{}, PrevCap: map[string]int{}, path: path}
	if len(b) > 0 {
		var raw struct {
			CompletedRuns      map[int]completedRun          `json:"completed_runs,omitempty"`
			NativeTerminals    map[string]nativeTerminalFact `json:"native_terminals,omitempty"`
			NativeTerminalKeys map[int]string                `json:"native_terminal_keys,omitempty"`
			MatrixNotices      map[int]string                `json:"matrix_notices,omitempty"`
			Jobs               map[int]*Job                  `json:"jobs"`
			LaunchBlocks       map[int]launchBlock           `json:"launch_blocks,omitempty"`
			RetryFlights       map[int]retryFlight           `json:"retry_flights,omitempty"`
			Continued          map[string]int                `json:"continued"`
			QuotaSamples       map[string][]QuotaSample      `json:"quota_samples"`
			PrevCap            map[string]int                `json:"prev_cap"`
			Bindings           map[int]*sourceBinding        `json:"source_bindings,omitempty"`
			Cursors            map[string]time.Time          `json:"source_cursors,omitempty"`
			Starts             map[string]time.Time          `json:"source_starts,omitempty"`
			Scans              map[string]sourceScan         `json:"source_scans,omitempty"`
		}
		if json.Unmarshal(b, &raw) == nil {
			s.SourceBindings = raw.Bindings
			s.SourceCursors = raw.Cursors
			s.SourceStarts = raw.Starts
			s.SourceScans = raw.Scans
			s.CompletedRuns = raw.CompletedRuns
			s.NativeTerminals, s.NativeTerminalKeys = raw.NativeTerminals, raw.NativeTerminalKeys
			s.MatrixNotices = raw.MatrixNotices
			s.LaunchBlocks = raw.LaunchBlocks
			s.RetryFlights = raw.RetryFlights
			if raw.Jobs != nil {
				s.Jobs = raw.Jobs
			}
			if raw.Continued != nil {
				s.Continued = raw.Continued
			}
			if raw.QuotaSamples != nil {
				s.QuotaSamples = raw.QuotaSamples
			}
			if raw.PrevCap != nil {
				s.PrevCap = raw.PrevCap
			}
		}
	}
	return s
}

func (s *State) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

// saveLocked commits launch fences before an external effect can occur.
func (s *State) saveLocked() (saveErr error) {
	pruned := s.pruneNativeTerminalsLocked() // guard:terminal-retention-save
	defer func() {
		var saved stateSaveError
		if saveErr != nil && !(errors.As(saveErr, &saved) && saved.afterRename) {
			s.restoreNativeTerminalPruneLocked(pruned)
		}
		s.publishNativeRunCommit(saveErr == nil)
	}()
	b, err := json.MarshalIndent(struct {
		CompletedRuns      map[int]completedRun          `json:"completed_runs,omitempty"`
		NativeTerminals    map[string]nativeTerminalFact `json:"native_terminals,omitempty"`
		NativeTerminalKeys map[int]string                `json:"native_terminal_keys,omitempty"`
		MatrixNotices      map[int]string                `json:"matrix_notices,omitempty"`
		Jobs               map[int]*Job                  `json:"jobs"`
		Continued          map[string]int                `json:"continued"`
		QuotaSamples       map[string][]QuotaSample      `json:"quota_samples"`
		PrevCap            map[string]int                `json:"prev_cap"`
		LaunchBlocks       map[int]launchBlock           `json:"launch_blocks,omitempty"`
		RetryFlights       map[int]retryFlight           `json:"retry_flights,omitempty"`
		Bindings           map[int]*sourceBinding        `json:"source_bindings,omitempty"`
		Cursors            map[string]time.Time          `json:"source_cursors,omitempty"`
		Starts             map[string]time.Time          `json:"source_starts,omitempty"`
		Scans              map[string]sourceScan         `json:"source_scans,omitempty"`
	}{s.CompletedRuns, s.NativeTerminals, s.NativeTerminalKeys, s.MatrixNotices, s.Jobs, s.Continued, s.QuotaSamples, s.PrevCap, s.LaunchBlocks, s.RetryFlights, s.SourceBindings, s.SourceCursors, s.SourceStarts, s.SourceScans}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = s.fs.fileSync(f)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = s.fs.move(tmp, s.path); err != nil {
		return err
	}
	// The pathname now names the new state; later failures are durability-only.
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return stateSaveError{afterRename: true, err: err}
	}
	defer dir.Close()
	if err = s.fs.dirSync(dir); err != nil {
		return stateSaveError{afterRename: true, err: err}
	}
	return nil
}

// ============================ exec helpers ============================

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := commandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, p[2:])
	}
	return p
}

// ============================ herdr client ============================

func (h Host) isLocal() bool {
	return h.SSH == "" || h.SSH == "localhost" || h.SSH == "127.0.0.1"
}

func (h Host) has(cap string) bool {
	for _, c := range h.Capabilities {
		if c == cap {
			return true
		}
	}
	return false
}

func (h Host) agentHome() string {
	if h.Home != "" {
		return h.Home
	}
	if h.isLocal() {
		return "/root"
	}
	if i := strings.IndexByte(h.SSH, '@'); i > 0 {
		return "/home/" + h.SSH[:i]
	}
	return "/root"
}

func (h Host) validClaudeChildEventRoot() bool {
	root := h.ClaudeChildEventRoot
	if root == "" {
		return true
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || strings.ContainsAny(root, "\x00\r\n") {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(h.agentHome()), root)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func configureClaudeChildHookEnvironment(env map[string]string, host Host, agent string) {
	if agent == "claude" && host.ClaudeChildEventRoot != "" && host.validClaudeChildEventRoot() {
		env["HARNESS_CLAUDE_CHILD_EVENT_ROOT"] = host.ClaudeChildEventRoot
	}
}

func (h Host) sshBase() []string {
	a := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=accept-new", "-o", "ServerAliveInterval=30", "-o", "ServerAliveCountMax=3"}
	if h.Key != "" {
		a = append(a, "-i", expandHome(h.Key))
	}
	return a
}

// runRemote runs a shell command on the host (local = bash -c, remote = ssh).
func (h Host) runRemote(ctx context.Context, script string) (string, error) {
	if h.isLocal() {
		return run(ctx, "bash", "-c", script)
	}
	return run(ctx, "ssh", append(h.sshBase(), h.SSH, script)...)
}

// writeFile writes content to a path on the host via a quoted heredoc (no shell
// expansion of the body). Used to stage an opencode goal file the agent reads.
func (h Host) writeFile(ctx context.Context, path, content string) error {
	script := fmt.Sprintf("mkdir -p %s && cat > %s <<'__DIVYBOT_EOF__'\n%s\n__DIVYBOT_EOF__\n",
		shq(filepath.Dir(path)), shq(path), content)
	if out, err := h.runRemote(ctx, script); err != nil {
		return fmt.Errorf("writeFile %s: %v: %.80q", path, err, out)
	}
	return nil
}

type herdrEnv struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code, Message string
	} `json:"error"`
}

func herdrUnwrap(out string) (json.RawMessage, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(ln, "{") {
			continue
		}
		var e herdrEnv
		if json.Unmarshal([]byte(ln), &e) != nil {
			continue
		}
		if e.Error != nil {
			return nil, fmt.Errorf("herdr %s: %s", e.Error.Code, e.Error.Message)
		}
		return e.Result, nil
	}
	return nil, fmt.Errorf("no herdr json: %.160q", out)
}

type AgentInfo struct {
	HerdrScope       *herdrScope           `json:"herdr_scope,omitempty"`
	VendorEvent      *vendorLifecycleEvent `json:"native_lifecycle_event,omitempty"`
	TerminalID       string                `json:"terminal_id"`
	NativeLifecycle  bool                  `json:"screen_detection_skipped"`
	InteractiveReady bool                  `json:"interactive_ready"`
	AgentSession     json.RawMessage       `json:"agent_session"`
	Agent            string                `json:"agent"`
	AgentStatus      string                `json:"agent_status"`
	StateChangeSeq   uint64                `json:"state_change_seq"`
	CompletionSeq    uint64                `json:"completion_seq"`
	Cwd              string                `json:"cwd"`
	PaneID           string                `json:"pane_id"`
	WorkspaceID      string                `json:"workspace_id"`
	Label            string                `json:"label"`
	Name             string                `json:"name"`
}

func (h Host) agentList(ctx context.Context) ([]AgentInfo, error) {
	out, err := h.herdr(ctx, "agent", "list")
	if err != nil {
		return nil, fmt.Errorf("%v: %.160q", err, out)
	}
	raw, err := herdrUnwrap(out)
	if err != nil {
		return nil, err
	}
	var r struct {
		Agents []AgentInfo `json:"agents"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	for i := range r.Agents {
		a := &r.Agents[i]
		a.HerdrScope = h.herdrScope()
		if (a.Agent == "claude" && (a.AgentStatus == "idle" || a.AgentStatus == "done" || a.AgentStatus == "blocked")) || (a.Agent == "codex" && a.AgentStatus == "blocked") {
			a.VendorEvent = h.vendorLifecycle(ctx, *a)
		}
	}
	return r.Agents, nil
}

// agentStatusOf returns herdr's native detected status for one agent target
// (idle|working|blocked|done|unknown), "" on error. Agent-agnostic and reliable
// for claude AND opencode (both herdr-supported TUIs) — unlike scraping claude's
// "bypass permissions" footer, which is invisible to opencode's TUI.
func (h Host) agentInfoOf(ctx context.Context, target string) (AgentInfo, error) {
	out, err := h.herdr(ctx, "agent", "get", target)
	if err != nil {
		return AgentInfo{}, err
	}
	raw, err := herdrUnwrap(out)
	if err != nil {
		return AgentInfo{}, err
	}
	var r struct {
		Agent AgentInfo `json:"agent"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return AgentInfo{}, err
	}
	r.Agent.HerdrScope = h.herdrScope()
	if h.NativeJob != nil && h.NativeJob.TerminalID != "" && !jobOccupant(r.Agent, h.NativeJob) {
		return AgentInfo{}, errAgentRegistration
	}
	r.Agent.VendorEvent = h.vendorLifecycle(ctx, r.Agent)
	return r.Agent, nil
}

func (h Host) agentStatusOf(ctx context.Context, target string) string {
	a, err := h.agentInfoOf(ctx, target)
	if err != nil {
		return ""
	}
	return a.AgentStatus
}

// spawnAgent creates an isolated workspace, prepares its shell environment, then
// registers an interactive agent in that exact pane before accepting goal delivery.
func (h Host) spawnAgent(ctx context.Context, label, cwd string, env map[string]string, agent string, ovr Overrides, receipt *durableMatrixReceipt, titles ...string) (pane, ws string, err error) {
	attempt := receipt.launchAttempt()
	attempt.enter(stageClientSelection)
	if h.remoteEnabled(agent) && strings.HasSuffix(agent, "-run") {
		return "", "", matrixSite("spawn.remote-control-mode", errAgentRegistration)
	}
	ctx, cancel, startBudget, budgetErr := h.agentSpawnContext(ctx, agent)
	if budgetErr != nil {
		return "", "", matrixSite("spawn.registration-budget", budgetErr)
	}
	defer cancel()
	// Runs before the deferred cancel: a failing return records this child
	// context's own end (deadline or cancel) at the stage it was reached.
	defer func() {
		if err != nil {
			attempt.contextEnded(ctx) // guard:spawn-child-context
		}
	}()
	command, renderErr := buildAgentCmd(agent, ovr)
	if renderErr != nil {
		return "", "", matrixSite("spawn.command-render", renderErr)
	}
	var kind string
	var nativeArgs []string
	var agyStore *nativeStore
	var remote *remoteControlRun
	if h.remoteEnabled(agent) {
		title := ""
		if len(titles) == 1 {
			title = titles[0]
		}
		name, e := remoteSessionName(receipt.dispatch.Issue.Number, title)
		if e != nil {
			return "", "", matrixSite("spawn.remote-control-name", e)
		}
		remote = &remoteControlRun{Cwd: cwd, Name: name, Model: ovr.Model, Effort: ovr.Effort}
	}
	if !strings.HasSuffix(agent, "-run") {
		kind, nativeArgs, renderErr = managedInteractiveAgentArgs(agent, ovr, cwd)
		if renderErr != nil {
			return "", "", matrixSite("spawn.registration-render", renderErr)
		}
	}
	if !receipt.claim(command) {
		return "", "", matrixSite("spawn.receipt-claim", errMatrix)
	}
	if agent == "opencode" {
		route, routeErr := resolveOpenCodeRoute(ovr)
		if routeErr != nil {
			return "", "", matrixSite("spawn.opencode-route", routeErr)
		}
		overlay, overlayErr := openCodeEnvironment(cwd, route)
		if overlayErr != nil {
			return "", "", matrixSite("spawn.opencode-environment", overlayErr)
		}
		if _, binErr := h.openCodeBinary(); binErr != nil {
			return "", "", matrixSite("spawn.opencode-binary", binErr)
		}
		if prepareErr := h.prepareOpenCodeLaunch(ctx, cwd, route, overlay, receipt.dispatch != nil && receipt.dispatch.MatrixSource == ownerNativeSource); prepareErr != nil {
			return "", "", matrixSite("spawn.opencode-preflight", prepareErr)
		}
		if env == nil {
			env = map[string]string{}
		}
		for key, value := range overlay {
			env[key] = value
		}
		env["HOME"] = h.agentHome()
	}
	if agent == "opencode" || agent == "opencode-run" {
		// Every 2.x launch owns its database and its private (--standalone) server. The
		// pre-assigned session is staged durably beside the receipt before Herdr starts
		// anything, so a dispatcher that stops after the start still knows the run's store.
		session, idErr := newOpenCodeSessionID()
		var database string
		if idErr == nil {
			database, idErr = openCodeRunDatabase(session)
		}
		if idErr != nil {
			return "", "", matrixSite("spawn.opencode-session", idErr)
		}
		staged := openCodeStagedRun{SessionID: session, Database: database}
		if e := writePrivateJSON(filepath.Join(filepath.Dir(receipt.file), openCodeStagedRunFile), ".opencode-run-", receipt.owner, staged); e != nil {
			return "", "", matrixSite("spawn.opencode-staged-session", errMatrix)
		}
		if env == nil {
			env = map[string]string{}
		}
		env["OPENCODE_DB"] = database
		if agent == "opencode" {
			nativeArgs = append(nativeArgs, "--session", session)
		} else {
			env[openCodeRunSessionEnv] = session // `opencode run --session` (overrides.go)
		}
	}
	if agent == "agy" {
		root, rootErr := agyStoreDirectory(cwd, receipt.dispatch.RunID)
		var trustArgs []string
		trustErr := rootErr
		if rootErr == nil {
			trustArgs, trustErr = h.prepareAGYTrustAt(ctx, cwd, root, true)
		}
		if trustErr != nil {
			blocked := matrixSite("spawn.agy-trust", trustErr)
			if ctx.Err() != nil {
				attempt.contextEnded(ctx) // a cut-short check is the context's fact, not a settings verdict
			} else if agySettingsBlocked(blocked) {
				attempt.agySettingsUnreadable()
			}
			return "", "", blocked
		}
		nativeArgs = append(nativeArgs, trustArgs...)
		agyStore = &nativeStore{Source: "agy", Directory: root}
	}
	if remote != nil && agent == "codex" {
		// Before any workspace, thread or agent: the TUI must match the daemon.
		if e := h.selectCodexClient(ctx, remote); e != nil { // guard:client-before-spawn
			switch {
			case ctx.Err() != nil: // guard:client-check-context-first
				attempt.contextEnded(ctx) // a cut-short check is no client verdict
			case errors.Is(e, errCodexClientUnmatched):
				attempt.codexClientUnmatched()
			default:
				attempt.codexClientCheckFailed()
			}
			return "", "", matrixSite("spawn.codex-client", e)
		}
	}
	attempt.enter(stageWorkspace)
	if e := h.ensureNativeRestore(ctx, agent); e != nil {
		return "", "", matrixSite("spawn.native-integration", errAgentRegistration)
	}
	wout, werr := h.herdr(ctx, "workspace", "create", "--label", label, "--cwd", cwd, "--no-focus")
	if werr != nil {
		return "", "", matrixSite("spawn.workspace-create", errMatrix)
	}
	wraw, e := herdrUnwrap(wout)
	if e != nil {
		return "", "", matrixSite("spawn.workspace-envelope", errMatrix)
	}
	// workspace_id/root pane are NOT at result top-level — they're under
	// .workspace / .root_pane.
	var wr struct {
		Workspace struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspace"`
		RootPane struct {
			PaneID      string `json:"pane_id"`
			WorkspaceID string `json:"workspace_id"`
		} `json:"root_pane"`
	}
	_ = json.Unmarshal(wraw, &wr)
	ws = wr.Workspace.WorkspaceID
	if ws == "" {
		ws = wr.RootPane.WorkspaceID
	}
	pane = wr.RootPane.PaneID
	if ws == "" || pane == "" {
		return "", "", matrixSite("spawn.workspace-handles", errMatrix)
	}
	location := &dispatchLocation{PaneID: pane, WorkspaceID: ws}
	nativeArgs = append(nativeArgs, lifecycleArgs(agent, label, pane, ws, cwd)...)
	if e := receipt.writeDispatch("launching", location); e != nil {
		return pane, ws, matrixSite("spawn.launching-binding", e)
	}
	defer func() {
		if err != nil {
			_ = receipt.writeDispatch("uncertain", location)
		}
	}()
	// Environment setup leaves the shell alive. Never exec an interactive agent here:
	// pane run does not register it with herdr's agent lifecycle.
	var b strings.Builder
	b.WriteString(`export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"; `)
	if agent == "opencode" || agent == "opencode-run" {
		// Herdr starts the canonical opencode from this shell's PATH: the configured CLI.
		dir, binErr := h.openCodeBinaryDir()
		if binErr != nil {
			return pane, ws, matrixSite("spawn.opencode-path", binErr)
		}
		b.WriteString("export PATH=" + dir + `:"$PATH"; `)
	}
	if remote != nil && agent == "codex" {
		// Herdr starts the canonical codex from this shell's PATH: the pinned client.
		fmt.Fprintf(&b, "export PATH=%s:\"$PATH\"; ", shq(remote.ClientDir)) // guard:client-path
	}
	if env == nil {
		env = map[string]string{}
	}
	configureClaudeChildHookEnvironment(env, h, agent)
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if env[k] != "" {
			fmt.Fprintf(&b, "export %s=%s; ", k, shq(env[k]))
		}
	}
	if strings.HasSuffix(agent, "-run") {
		// Existing non-interactive jobs use PR/deadline supervision, not agent registration.
		b.WriteString("exec " + command)
	}
	attempt.enter(stageEnvironment)
	if out, e := h.herdr(ctx, "pane", "run", pane, b.String()); e != nil {
		_ = out // never expose environment-bearing command output
		attempt.contextEnded(ctx)
		return pane, ws, matrixSite("spawn.environment", errAgentRegistration)
	}
	if strings.HasSuffix(agent, "-run") {
		attempt.runStarted() // the pane run executed the non-interactive job
	}
	var identity *string
	identityReason := nativeUnsupported
	if remote != nil {
		attempt.enter(stageThreadPreparation)
		if agent == "codex" {
			remote.LifecycleHooks = nativeLifecycleHooks(agent, label, pane, ws, cwd)
			defer func() {
				if err != nil {
					cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					defer done()
					if e := h.removeCheckoutTrust(cleanup, cwd); e != nil {
						log.Printf("issue #%d: failed launch trust cleanup unconfirmed reason=%s", receipt.dispatch.Issue.Number, closedGoalReason(e))
					}
				}
			}()
			if e := h.prepareRemoteCodex(ctx, remote, env); e != nil {
				return pane, ws, matrixSite("spawn.remote-control-prepare", e)
			}
			h.Stages.mark(stageMarkThreadPrepared)
			nativeArgs, err = remoteCodexArgs(nativeArgs, cwd, remote.NativeSessionID)
			if err != nil {
				return pane, ws, matrixSite("spawn.remote-control-render", err)
			}
		} else {
			nativeArgs = append(nativeArgs, "--remote-control", remote.Name, "--name", remote.Name)
		}
		if e := writePrivateJSON(filepath.Join(filepath.Dir(receipt.file), "remote-control-run.json"), ".remote-control-run-", receipt.owner, remote); e != nil {
			return pane, ws, matrixSite("spawn.remote-control-staged-binding", errMatrix)
		}
	}
	if remote != nil && agent == "codex" {
		// The pane's PATH names the pinned directory; it must still hold exactly the
		// verified binary when Herdr starts the canonical codex from it.
		if e := h.verifyCodexClient(ctx, remote); e != nil { // guard:client-recheck
			return pane, ws, matrixSite("spawn.codex-client-recheck", e)
		}
	}
	if !strings.HasSuffix(agent, "-run") {
		attempt.enter(stageRegistration)
		args := []string{"agent", "start", label, "--kind", kind, "--pane", pane, "--timeout", strconv.FormatInt(startBudget.Milliseconds(), 10), "--"}
		args = append(args, nativeArgs...)
		out, e := h.herdr(ctx, args...)
		if e != nil {
			// Native facts first, before any screen-based refinement or cleanup.
			attempt.herdrStartError(out)
			attempt.contextEnded(ctx)
			return pane, ws, matrixSite("spawn.agent-start", h.registrationStartFailure(ctx, out, agent, label, cwd, pane, ws))
		}
		raw, e := herdrUnwrap(out)
		if e == nil {
			attempt.registered() // guard:fact-registered
			h.Stages.mark(stageMarkRegistered)
			var started struct {
				Agent AgentInfo `json:"agent"`
			}
			if json.Unmarshal(raw, &started) == nil {
				location.TerminalID = started.Agent.TerminalID
			}
		} else {
			attempt.herdrStartError(out) // a structured error in a zero-exit response
		}
		if e != nil {
			return pane, ws, matrixSite("spawn.agent-envelope", registrationFailure(out, ctx.Err()))
		}
		if agent == "agy" {
			if e := h.agyRegistrationCheck(ctx, label, cwd, pane, ws, true); e != nil {
				return pane, ws, matrixSite("spawn.agy-readiness", e)
			}
		}
		var nativeID string
		if agent == "opencode" {
			// Its first prompt creates the native session. The separate bounded
			// observer certifies it; the generic Herdr hook contract cannot.
			identityReason = nativeUnavailable
		} else {
			nativeID, identityReason = nativeSessionFromStart(raw, kind, label, location)
		}
		if identityReason == nativeUnavailable && agent != "opencode" {
			// One exact-occupant read can catch a completed hook report; never list or guess.
			if read, readErr := h.herdr(ctx, "agent", "get", pane); readErr == nil {
				if body, unwrapErr := herdrUnwrap(read); unwrapErr == nil {
					nativeID, identityReason = nativeSessionFromResponse(body, "agent_info", kind, label, location)
				}
			}
		}
		if identityReason == "" {
			identity = &nativeID
		}
	}
	if remote != nil {
		e := h.preGoalRemoteIdentity(ctx, agent, label, remote, location)
		if e != nil {
			if o := attachmentOutcomeOf(e); o != "" {
				log.Printf("issue #%d: attachment %s", receipt.dispatch.Issue.Number, o)
			}
			return pane, ws, matrixSite("spawn.remote-control-identity", e)
		}
		h.Stages.mark(stageMarkAttached)
		identity = &remote.NativeSessionID
		if e = h.remoteProof(ctx, agent, label, remote, location); e != nil {
			return pane, ws, matrixSite("spawn.remote-control-proof", e)
		}
		h.Stages.mark(stageMarkRemoteProof)
		if agent == "claude" {
			// Capture the launched process now, independent of the bridge, and
			// keep it with the run; no later process is ever pinned instead.
			remote.ClaudeProcess = h.claudeLaunchedProcess(ctx, location.PaneID, remote.NativeSessionID) // guard:claude-launch-process
		}
		if e = writePrivateJSON(filepath.Join(filepath.Dir(receipt.file), "remote-control-run.json"), ".remote-control-run-", receipt.owner, remote); e != nil {
			return pane, ws, matrixSite("spawn.remote-control-proven-binding", errMatrix)
		}
	}
	if ctx.Err() != nil {
		return pane, ws, matrixSite("spawn.remote-control-deadline", errAgentRegistration)
	}
	if e := receipt.writeDispatch("dispatched", location); e != nil {
		return pane, ws, matrixSite("spawn.dispatched-binding", e)
	}
	h.Stages.mark(stageMarkDispatched)
	if agyStore != nil {
		if receipt.writeAGYStore(agyStore) != nil {
			return pane, ws, matrixSite("spawn.native-store-binding", errMatrix)
		}
		// AGY creates its ID on the first turn. Exact-occupant supervision
		// binds the retained native store after goal delivery is confirmed.
		identityReason = nativeUnavailable
	}
	if identity != nil {
		if !publishNativeIdentity(ctx, *identity, receipt.writeNativeIdentity) {
			return pane, ws, matrixSite("spawn.native-binding", errMatrix)
		}
	} else if agent == "opencode" {
		log.Printf("issue #%d: native identity pending OpenCode prompt proof", receipt.dispatch.Issue.Number)
	} else if identityReason == nativeUnavailable {
		// Codex may not report a native thread until the first prompt starts it.
		// Supervision retries this exact occupant and persists the later binding.
		if agyStore != nil {
			log.Printf("issue #%d: native identity pending first native session", receipt.dispatch.Issue.Number)
		} else {
			log.Printf("issue #%d: native identity pending first-thread hook", receipt.dispatch.Issue.Number)
		}
	} else {
		log.Printf("issue #%d: native identity INCONCLUSIVE reason=%s", receipt.dispatch.Issue.Number, identityReason)
	}
	if remote != nil {
		var observedName *string
		state, reason := "connected", ""
		if agent == "codex" {
			observedName = &remote.Name
		} else {
			// Claude documents no native connection state: always unconfirmed.
			state, reason = "unconfirmed", "remote-control-unconfirmed"
		}
		if e := writeRemoteObservation(ctx, receipt, agent, remote, state, reason, observedName, nil); e != nil {
			return pane, ws, matrixSite("spawn.remote-control-observation", errMatrix)
		}
	}
	task := ""
	if len(titles) == 1 {
		task = titles[0]
	}
	if h.publishDisplayMetadata(ctx, receipt.dispatch, task) != nil {
		log.Printf("issue #%d: display metadata unavailable", receipt.dispatch.Issue.Number)
	}
	return pane, ws, nil
}

// send submits once; Herdr orders the paste and Enter.
func (h Host) send(ctx context.Context, target, text string) error {
	if h.NativeJob != nil && h.NativeJob.TerminalID != "" {
		if _, err := h.agentInfoOf(ctx, h.NativeJob.Pane); err != nil {
			return err
		}
	}

	if out, err := h.herdr(ctx, "agent", "prompt", target, text); err != nil {
		return fmt.Errorf("send: %v: %.120q", err, out)
	}
	return nil
}

// Readiness is a bounded Herdr wait; acceptance observes the original occupant's
// native events from a subscription established before the single submission.
func (h Host) injectGoal(ctx context.Context, target, goal string, native bool) error {
	expected, err := h.agentInfoOf(ctx, target)
	if err != nil || expected.TerminalID == "" || expected.Name == "" {
		return errPromptUnconfirmed
	}
	if expected.Agent == "agy" {
		return h.injectAGYGoal(ctx, expected, goal, h.NativeJob)
	}
	if expected.Agent == "codex" && native {
		return h.injectCodexGoal(ctx, target, goal, expected)
	}
	return h.withPromptEvents(ctx, expected, func(ctx context.Context, p *promptEvents) error {
		if _, err := h.waitAgent(ctx, expected); err != nil {
			return err
		}
		before, err := h.agentInfoOf(ctx, target)
		if err != nil || !samePromptOccupant(expected, before) {
			return errPromptUnconfirmed
		}
		if _, err = p.observe(ctx); err != nil {
			return err
		}
		if err = h.send(ctx, expected.Name, goal); err != nil {
			return errPromptUnconfirmed
		}
		return awaitNativePrompt(ctx, before, p.observe, p.wait)
	})
}

func (h Host) read(ctx context.Context, target string, lines int) string {
	out, _ := h.herdr(ctx, "agent", "read", target, "--source", "recent", "--lines", strconv.Itoa(lines), "--format", "text")
	if raw, err := herdrUnwrap(out); err == nil {
		var r struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &r) == nil && r.Text != "" {
			return r.Text
		}
	}
	return out
}

func (h Host) closeWorkspace(ctx context.Context, ws string) error {
	if h.NativeJob != nil && h.NativeJob.TerminalID != "" {
		if ws != h.NativeJob.Workspace {
			return errAgentRegistration
		}
		if _, err := h.agentInfoOf(ctx, h.NativeJob.Pane); err != nil {
			return err
		}
	}

	out, err := h.herdr(ctx, "workspace", "close", ws)
	if err != nil {
		return fmt.Errorf("%v: %.120q", err, out)
	}
	return nil
}

// ============================ auth sync ============================

type AuthStore struct {
	mu           sync.Mutex
	ClaudeCreds  string
	ClaudeConfig string
	CodexAuth    string
	GHToken      string
}

func defaultAuth() *AuthStore {
	home, _ := os.UserHomeDir()
	a := &AuthStore{
		ClaudeCreds:  filepath.Join(home, ".claude", ".credentials.json"),
		ClaudeConfig: filepath.Join(home, ".claude.json"),
		CodexAuth:    filepath.Join(home, ".codex", "auth.json"),
	}
	a.GHToken = resolveGHToken()
	return a
}

func resolveGHToken() string {
	if t := strings.TrimSpace(os.Getenv("GH_TOKEN")); t != "" {
		return t
	}
	if out, err := commandContext(context.Background(), "gh", "auth", "token").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func (a *AuthStore) token() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.GHToken
}

// scpTo copies a local file to dest on a host (creating parent dirs).
func (h Host) scpTo(ctx context.Context, local, dest string) error {
	if _, err := os.Stat(local); err != nil {
		return nil // source absent → skip
	}
	dir := filepath.Dir(dest)
	if h.isLocal() {
		_ = os.MkdirAll(dir, 0o700)
		_, err := run(ctx, "cp", local, dest)
		return err
	}
	if out, err := run(ctx, "ssh", append(h.sshBase(), h.SSH, "mkdir -p "+shq(dir))...); err != nil {
		return fmt.Errorf("mkdir: %v: %.80q", err, out)
	}
	scp := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
	if h.Key != "" {
		scp = append(scp, "-i", expandHome(h.Key))
	}
	scp = append(scp, local, h.SSH+":"+dest)
	if out, err := run(ctx, "scp", scp...); err != nil {
		return fmt.Errorf("scp: %v: %.80q", err, out)
	}
	return nil
}

// scpFrom copies a file FROM a host to a local path (used to adopt the freshest
// self-refreshed creds back as canonical).
func (h Host) scpFrom(ctx context.Context, remote, local string) error {
	_ = os.MkdirAll(filepath.Dir(local), 0o700)
	if h.isLocal() {
		_, err := run(ctx, "cp", remote, local)
		return err
	}
	scp := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
	if h.Key != "" {
		scp = append(scp, "-i", expandHome(h.Key))
	}
	scp = append(scp, h.SSH+":"+remote, local)
	if out, err := run(ctx, "scp", scp...); err != nil {
		return fmt.Errorf("scp: %v: %.80q", err, out)
	}
	return nil
}

// credExpiry parses the oauth access-token expiry (ms epoch) from a claude
// .credentials.json blob; 0 if absent/unparseable.
func credExpiry(b []byte) int64 {
	var d struct {
		ClaudeAiOauth struct {
			ExpiresAt int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(b, &d) == nil {
		return d.ClaudeAiOauth.ExpiresAt
	}
	return 0
}

func credExpiryFile(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return credExpiry(b)
}

func (h Host) credExpiryRemote(ctx context.Context) int64 {
	out, err := h.runRemote(ctx, "cat "+shq(h.agentHome()+"/.claude/.credentials.json")+" 2>/dev/null")
	if err != nil {
		return 0
	}
	return credExpiry([]byte(out))
}

// syncToHost pushes all canonical creds to one host's agent home.
func (a *AuthStore) syncToHost(ctx context.Context, h Host) error {
	a.mu.Lock()
	creds, cfg, codex, tok := a.ClaudeCreds, a.ClaudeConfig, a.CodexAuth, a.GHToken
	a.mu.Unlock()
	home := h.agentHome()
	var errs []string
	// Refresh-safe: push the canonical claude creds ONLY if the host has none or
	// the host's are OLDER. claude rotates the oauth refresh token on every refresh;
	// blindly overwriting a host's self-refreshed creds with a staler canonical
	// reverts the rotation and eventually kills the whole refresh chain (the bug
	// that 401'd the swarm). Codex/gh have no rotation, so push them unconditionally.
	canonExp := credExpiryFile(creds)
	hostExp := h.credExpiryRemote(ctx)
	if hostExp == 0 || canonExp > hostExp {
		if err := h.scpTo(ctx, creds, filepath.Join(home, ".claude", ".credentials.json")); err != nil {
			errs = append(errs, "claude:"+err.Error())
		}
	}
	_ = h.syncClaudeAccountConfig(ctx, cfg) // best effort, as before; never overwrite owner choices
	_ = h.scpTo(ctx, codex, filepath.Join(home, ".codex", "auth.json"))
	if tok != "" {
		gh := fmt.Sprintf("github.com:\n    oauth_token: %s\n    git_protocol: https\n", tok)
		dest := filepath.Join(home, ".config", "gh", "hosts.yml")
		script := fmt.Sprintf("mkdir -p %s && cat > %s <<'GHEOF'\n%sGHEOF\nchmod 600 %s",
			shq(filepath.Dir(dest)), shq(dest), gh, shq(dest))
		if out, err := h.runRemote(ctx, script); err != nil {
			errs = append(errs, fmt.Sprintf("gh:%v:%.60q", err, out))
		}
	}
	// Worker Claude Code settings: kill the "Co-Authored-By: Claude" trailer +
	// "Generated with Claude Code" footer (includeCoAuthoredBy=false) and skip the
	// dangerous-mode prompt. Bot is the sole author. Merge-preserve any existing keys
	// (e.g. autoMemoryDirectory written by ensureMemory). Runs every authsync.
	settings := `SJ="$HOME/.claude/settings.json"; mkdir -p "$HOME/.claude"; [ -f "$SJ" ] || echo '{}' > "$SJ"
if command -v jq >/dev/null 2>&1; then t=$(mktemp); jq '.includeCoAuthoredBy=false | .skipDangerousModePermissionPrompt=true' "$SJ" > "$t" 2>/dev/null && mv "$t" "$SJ" || rm -f "$t"; fi`
	_, _ = h.runRemote(ctx, settings)
	if len(errs) > 0 {
		return fmt.Errorf("authsync %s: %s", h.Name, strings.Join(errs, "; "))
	}
	return nil
}

// refreshLocal triggers a claude oauth refresh on the coordinator (cheap noop
// call) so the canonical creds file is fresh before we push it.
func (a *AuthStore) refreshLocal(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := commandContext(cctx, "claude", "-p", "ok")
	cmd.Stdin = strings.NewReader("")
	_ = cmd.Run()
	if t := resolveGHToken(); t != "" {
		a.mu.Lock()
		a.GHToken = t
		a.mu.Unlock()
	}
}

// ============================ shared memory ============================

// memRepoDir is the persistent memory clone path on a host.
func (h Host) memRepoDir() string {
	return h.agentHome() + "/.orch/memory-repo"
}

// ensureMemory makes a host ready for shared memory (idempotent, run at spawn):
// clone the memory repo if absent, install the union merge driver scoped to the
// memory subtree, and point claude's autoMemoryDirectory at <clone>/<dir>. Auth
// for the clone/push uses the gh credential helper (hosts.yml the coordinator
// already wrote), so no token ever lands on a command line.
func (h Host) ensureMemory(ctx context.Context, m Mem, bot, email string) error {
	home := h.agentHome()
	repoURL := "https://github.com/" + m.Repo + ".git"
	clone := h.memRepoDir()
	memdir := clone + "/" + m.Dir
	script := fmt.Sprintf(`set -e
export HOME=%s
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
command -v gh >/dev/null 2>&1 && gh auth setup-git >/dev/null 2>&1 || true
R=%s
if [ ! -d "$R/.git" ]; then rm -rf "$R"; mkdir -p "$(dirname "$R")"; git clone --depth=1 -b %s %s "$R" >/dev/null 2>&1 || git clone --depth=1 %s "$R" >/dev/null 2>&1 || true; fi
[ -d "$R/.git" ] || exit 0
git -C "$R" config user.name %s >/dev/null 2>&1 || true
git -C "$R" config user.email %s >/dev/null 2>&1 || true
mkdir -p %s
# union merge ONLY within the memory subtree → concurrent writes merge, never override
printf '%%s\n' '* merge=union' > %s/.gitattributes
# point claude auto-memory at the shared clone (settings.json, separate from creds)
SJ="$HOME/.claude/settings.json"; mkdir -p "$HOME/.claude"; [ -f "$SJ" ] || echo '{}' > "$SJ"
if command -v jq >/dev/null 2>&1; then t=$(mktemp); jq --arg d %s '.autoMemoryEnabled=true | .autoMemoryDirectory=$d' "$SJ" > "$t" 2>/dev/null && mv "$t" "$SJ" || rm -f "$t"; fi
# native skills: refresh the clone and mirror its skills/ subtree into the host's
# personal skill dir so claude auto-discovers them. Kept OUT of the target worktree
# (~/.claude/skills, not <repo>/.claude) → they never leak into a PR.
git -C "$R" pull --rebase --autostash -q origin %s >/dev/null 2>&1 || true
if [ -d "$R/skills" ]; then mkdir -p "$HOME/.claude/skills"; cp -a "$R/skills/." "$HOME/.claude/skills/" 2>/dev/null || true; fi
# codex has no native skill discovery — point its global AGENTS.md at the mirrored
# skill files (idempotent via marker; runs only if ~/.codex exists).
if [ -d "$HOME/.codex" ] && ! grep -qs 'divybot-skills' "$HOME/.codex/AGENTS.md" 2>/dev/null; then printf '\n<!-- divybot-skills -->\nReusable skills live in ~/.claude/skills/<name>/SKILL.md. Before starting, scan those SKILL.md files; if one matches the task (e.g. windows-deno-desktop-testing for deno desktop / native-window issues), follow it.\n' >> "$HOME/.codex/AGENTS.md"; fi
# codex on Linux gets Cloudflare-challenged on the apps/plugins/tool_suggest
# DISCOVERY endpoints — its rustls TLS fingerprint is flagged as a bot on
# chatgpt.com (openai/codex#17860, #21899), wedging the interactive TUI on
# datacenter hosts (gcp/vultr) while the inference API itself is fine. Disable
# discovery so the TUI starts clean; keeps ChatGPT-plan auth (no API key).
# Idempotent via marker — runs once per host.
if [ -d "$HOME/.codex" ] && command -v codex >/dev/null 2>&1 && ! grep -qs 'divybot-codex-cf' "$HOME/.codex/config.toml" 2>/dev/null; then for f in apps plugins tool_suggest; do codex features disable "$f" >/dev/null 2>&1 || true; done; printf '\n# divybot-codex-cf: discovery disabled (cloudflare TLS-fingerprint workaround)\n' >> "$HOME/.codex/config.toml"; fi
`,
		shq(home), shq(clone), shq(m.Branch), shq(repoURL), shq(repoURL),
		shq(bot), shq(email), shq(memdir), shq(memdir), shq(memdir), shq(m.Branch))
	out, err := h.runRemote(ctx, script)
	if err != nil {
		return fmt.Errorf("ensureMemory %s: %v: %.120q", h.Name, err, out)
	}
	return nil
}

// syncMemory commits the host's local memory writes and integrates the remote.
// The coordinator calls this SERIALLY across hosts (one committer at a time), so
// pushes never race; the union merge driver makes any same-file overlap merge
// rather than clobber. Scoped to the memory subtree — code and auth untouched.
func (h Host) syncMemory(ctx context.Context, m Mem, bot, email string) error {
	home := h.agentHome()
	clone := h.memRepoDir()
	script := fmt.Sprintf(`set -e
export HOME=%s
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
R=%s; DIR=%s
[ -d "$R/.git" ] || exit 0
cd "$R"
git config user.name %s >/dev/null 2>&1 || true
git config user.email %s >/dev/null 2>&1 || true
git add "$DIR" >/dev/null 2>&1 || true
if ! git diff --cached --quiet 2>/dev/null; then git commit -q -m "memory sync $(hostname) $(date -u +%%FT%%TZ)" >/dev/null 2>&1 || true; fi
git pull --rebase --autostash origin %s >/dev/null 2>&1 || { git rebase --abort >/dev/null 2>&1 || true; }
git push origin HEAD:%s >/dev/null 2>&1 || true
`,
		shq(home), shq(clone), shq(m.Dir), shq(bot), shq(email), shq(m.Branch), shq(m.Branch))
	out, err := h.runRemote(ctx, script)
	if err != nil {
		return fmt.Errorf("syncMemory %s: %v: %.120q", h.Name, err, out)
	}
	return nil
}

// ============================ gh helpers ============================

type Issue struct {
	ID     string   `json:"id"`
	Number int      `json:"number"`
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Labels []string `json:"-"`
	// Source is set for a /swarm comment binding: Number is then its key, and
	// Source names the issue it belongs to.
	Source *issueSource `json:"-"`
}

func ghJSON(ctx context.Context, out any, args ...string) error {
	cmd := commandContext(ctx, "gh", args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return err
	}
	return json.Unmarshal(buf.Bytes(), out)
}

func ghIssues(ctx context.Context, inbox, label string) ([]Issue, error) {
	var raw []struct {
		ID     string `json:"id"`
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := ghJSON(ctx, &raw, "issue", "list", "--repo", inbox, "--label", label,
		"--state", "open", "--limit", "100", "--json", "id,number,title,body,labels"); err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(raw))
	for _, r := range raw {
		is := Issue{ID: r.ID, Number: r.Number, Title: r.Title, Body: r.Body}
		for _, l := range r.Labels {
			is.Labels = append(is.Labels, l.Name)
		}
		out = append(out, is)
	}
	return out, nil
}

// assignedIssue is one row from `gh api /search/issues?q=assignee:<bot>`.
// We dedupe against NodeID — GitHub recycles issue numbers per repo, but
// node ids are globally unique and stable across renames.
type assignedIssue struct {
	NodeID string
	Repo   string
	Number int
	Title  string
	Body   string
	URL    string
	Author string
}

// searchAssignments returns open issues in `repo` currently assigned to
// `bot`. Caller dedupes via node id so a re-poll never re-creates the
// inbox issue. No --paginate: assigned-issue counts per repo stay well
// under one page (per_page=50), and --paginate concatenates per-page
// JSON objects which would break the single-object Unmarshal below.
func searchAssignments(ctx context.Context, repo, bot string) ([]assignedIssue, error) {
	var resp struct {
		Items []struct {
			NodeID  string                 `json:"node_id"`
			Number  int                    `json:"number"`
			Title   string                 `json:"title"`
			Body    string                 `json:"body"`
			HTMLURL string                 `json:"html_url"`
			User    struct{ Login string } `json:"user"`
		} `json:"items"`
	}
	if err := ghJSON(ctx, &resp, "api", "-H", "Accept: application/vnd.github+json",
		fmt.Sprintf("/search/issues?q=repo:%s+assignee:%s+is:issue+is:open&per_page=50", repo, bot)); err != nil {
		return nil, err
	}
	res := make([]assignedIssue, 0, len(resp.Items))
	for _, it := range resp.Items {
		res = append(res, assignedIssue{
			NodeID: it.NodeID, Repo: repo, Number: it.Number,
			Title: it.Title, Body: it.Body, URL: it.HTMLURL, Author: it.User.Login,
		})
	}
	return res, nil
}

// inboxMirrored returns the set of upstream refs ("owner/repo#N") that
// already have an inbox issue, parsed from the "[owner/repo#N] ..."
// title convention across BOTH open and closed inbox issues. The inbox
// itself is the feeder's dedupe store — stateless, so a restart or a
// closed-then-reassigned issue never double-files, and no seed set has
// to be carried in state.json.
var inboxTitleRef = regexp.MustCompile(`^\[([^\]]+#\d+)\]`)

func inboxMirrored(ctx context.Context, inbox string) (map[string]bool, error) {
	var raw []struct {
		Title string `json:"title"`
	}
	if err := ghJSON(ctx, &raw, "issue", "list", "--repo", inbox,
		"--state", "all", "--limit", "1000", "--json", "title"); err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(raw))
	for _, r := range raw {
		if m := inboxTitleRef.FindStringSubmatch(r.Title); m != nil {
			have[m[1]] = true
		}
	}
	return have, nil
}

// assignmentTick scans every target repo that sets mirror_assignments for
// issues assigned to the bot and opens a matching inbox issue (labeled with
// the target's label) so the swarm picks them up on the same cycle. This is
// the feeder that turns "assign an upstream issue to @divybot" into work;
// without it the inbox only fills by hand. Dedupe is against the existing inbox titles
// (inboxMirrored) — if listing those fails we abort the tick rather than
// risk a duplicate storm.
func (c *Coord) assignmentTick(ctx context.Context) {
	bot := c.cfg.BotLogin
	if bot == "" || !c.cfg.mirrorsAssignments() {
		return
	}
	have, err := inboxMirrored(ctx, c.cfg.Inbox)
	if err != nil {
		log.Printf("assignments: inbox list failed, skipping feed: %v", err)
		return
	}
	for _, t := range c.cfg.effectiveTargets() {
		if !t.MirrorAssignments || t.Repo == "" || t.Repo == c.cfg.Inbox || t.Label == "" {
			continue
		}
		issues, err := searchAssignments(ctx, t.Repo, bot)
		if err != nil {
			log.Printf("assignments: search %s × %s failed: %v", t.Repo, bot, err)
			continue
		}
		for _, it := range issues {
			ref := fmt.Sprintf("%s#%d", it.Repo, it.Number)
			if have[ref] {
				continue
			}
			title := fmt.Sprintf("[%s] %s", ref, it.Title)
			body := fmt.Sprintf(
				"Triggered by assignment of [%s](%s) to @%s.\n\nOpened by @%s.\n\n---\n\n%s",
				ref, it.URL, bot, it.Author, truncate(it.Body, 2000))
			out, err := run(ctx, "gh", "issue", "create",
				"--repo", c.cfg.Inbox, "--label", t.Label, "--title", title, "--body", body)
			if err != nil {
				log.Printf("assignments: gh issue create failed for %s: %v: %s",
					ref, err, strings.TrimSpace(out))
				continue
			}
			have[ref] = true // guard against the same ref twice in one pass
			log.Printf("assignments: opened inbox issue for %s (assignee=%s) → %s",
				ref, bot, strings.TrimSpace(out))
		}
	}
}

// mirrorsAssignments reports whether any target opted into the feeder.
func (c *Config) mirrorsAssignments() bool {
	for _, t := range c.effectiveTargets() {
		if t.MirrorAssignments {
			return true
		}
	}
	return false
}

// invalidMirrorAssignments returns the index of the first target whose
// mirror_assignments is present but not a JSON boolean, or -1. encoding/json
// decodes null into a bool as false, so without this an explicit null would
// silently switch off a feeder instead of failing the config.
func invalidMirrorAssignments(targets json.RawMessage) int {
	var list []map[string]json.RawMessage
	if json.Unmarshal(targets, &list) != nil {
		return -1 // not a list of objects: ordinary decoding reports it
	}
	for i, t := range list {
		if v, ok := t["mirror_assignments"]; ok && string(v) != "true" && string(v) != "false" {
			return i
		}
	}
	return -1
}

type PRView struct {
	BaseRefName string // actual PR base branch reported by GitHub
	Number      int
	HeadOID     string
	Mergeable   string
	State       string // OPEN | MERGED | CLOSED
	Reviews     []struct {
		ID     string
		Author string
		Body   string
		State  string
	}
	Comments []struct { // review-thread + conversation comments
		ID     string
		Author string
		Body   string
	}
	Checks []struct {
		Name       string
		Conclusion string
	}
	IsDraft bool
}

func ghPRView(ctx context.Context, repo string, n int) (*PRView, error) {
	var raw struct {
		Number      int    `json:"number"`
		Mergeable   string `json:"mergeable"`
		State       string `json:"state"`
		IsDraft     bool   `json:"isDraft"`
		HeadRefOid  string `json:"headRefOid"`
		BaseRefName string `json:"baseRefName"`
		Reviews     []struct {
			ID     string                 `json:"id"`
			Author struct{ Login string } `json:"author"`
			Body   string                 `json:"body"`
			State  string                 `json:"state"`
		} `json:"reviews"`
		Comments []struct {
			ID     string                 `json:"id"`
			Author struct{ Login string } `json:"author"`
			Body   string                 `json:"body"`
		} `json:"comments"`
		StatusCheckRollup []struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			State      string `json:"state"`
		} `json:"statusCheckRollup"`
	}
	if err := ghJSON(ctx, &raw, "pr", "view", strconv.Itoa(n), "--repo", repo,
		"--json", "number,mergeable,state,isDraft,headRefOid,baseRefName,reviews,comments,statusCheckRollup"); err != nil {
		return nil, err
	}
	v := &PRView{BaseRefName: raw.BaseRefName, Number: raw.Number, Mergeable: raw.Mergeable, State: raw.State, HeadOID: raw.HeadRefOid, IsDraft: raw.IsDraft}
	for _, r := range raw.Reviews {
		v.Reviews = append(v.Reviews, struct{ ID, Author, Body, State string }{r.ID, r.Author.Login, r.Body, r.State})
	}
	for _, c := range raw.Comments {
		v.Comments = append(v.Comments, struct{ ID, Author, Body string }{c.ID, c.Author.Login, c.Body})
	}
	for _, ck := range raw.StatusCheckRollup {
		concl := ck.Conclusion
		if concl == "" {
			concl = ck.State
		}
		v.Checks = append(v.Checks, struct{ Name, Conclusion string }{ck.Name, concl})
	}
	return v, nil
}

func ghPRByBranch(ctx context.Context, repo, branch, author string) int {
	var raw []struct {
		Number int                    `json:"number"`
		Author struct{ Login string } `json:"author"`
	}
	if err := ghJSON(ctx, &raw, "pr", "list", "--repo", repo, "--head", branch,
		"--state", "open", "--json", "number,author"); err != nil {
		return 0
	}
	for _, p := range raw {
		if author == "" || p.Author.Login == author {
			return p.Number
		}
	}
	return 0
}

// ============================ PR relay (diff) ============================

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// ciFailing reports whether a check-run conclusion (or legacy status state) is an
// ACTIONABLE failure worth nudging the worker about. Everything else — success,
// neutral, skipped, stale, cancelled/superseded, pending, "" — is not.
func ciFailing(conclusion string) bool {
	switch conclusion {
	case "FAILURE", "ERROR", "TIMED_OUT", "STARTUP_FAILURE", "ACTION_REQUIRED":
		return true
	}
	return false
}

// diff returns new reviews/comments/CI/conflict since the last relay and updates
// the tracker. Mirrors orchid's diffPR semantics in slim form: only forward
// items we haven't seen, skip the bot's own posts, surface CI conclusion changes.
func diff(t *tracker, v *PRView, bot string) (lines []string, changed bool) {
	if t.Checks == nil {
		t.Checks = map[string]string{}
	}
	for _, r := range v.Reviews {
		if r.Author == bot || contains(t.Reviews, r.ID) {
			continue
		}
		t.Reviews = append(t.Reviews, r.ID)
		body := strings.TrimSpace(r.Body)
		if body == "" {
			body = r.State
		}
		lines = append(lines, fmt.Sprintf("review (%s by %s): %s", r.State, r.Author, body))
		changed = true
	}
	for _, c := range v.Comments {
		if c.Author == bot || contains(t.Comments, c.ID) {
			continue
		}
		t.Comments = append(t.Comments, c.ID)
		if strings.TrimSpace(c.Body) == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("comment by %s: %s", c.Author, strings.TrimSpace(c.Body)))
		changed = true
	}
	for _, ck := range v.Checks {
		// Only ACTIONABLE failures nudge the worker. SUCCESS/NEUTRAL/SKIPPED/STALE/
		// CANCELLED/PENDING and "" are not failures — record + move on. SKIPPED in
		// particular is the by-design skip-set: a CI rerun flips it every poll, which
		// used to re-poke the pane each tick and bury the worker in "address each item"
		// noise for checks that never needed action.
		if !ciFailing(ck.Conclusion) {
			t.Checks[ck.Name] = ck.Conclusion
			continue
		}
		if t.Checks[ck.Name] == ck.Conclusion {
			continue // already relayed this failure — single nudge, not every tick
		}
		t.Checks[ck.Name] = ck.Conclusion
		lines = append(lines, fmt.Sprintf("CI %s: %s", ck.Name, ck.Conclusion))
		changed = true
	}
	// Forward a merge conflict on first detection — INCLUDING when the head OID is
	// unchanged because the BASE branch advanced underneath the PR (the common case
	// the old head-OID-only gate silently dropped). Re-notify if the head later
	// moves but it's still conflicting; clear once GitHub reports it mergeable.
	// UNKNOWN (mergeability still computing) leaves the flag untouched.
	switch v.Mergeable {
	case "CONFLICTING":
		if !t.Conflicted || t.HeadOID != v.HeadOID {
			base := "the latest base branch"
			if v.BaseRefName != "" {
				base = fmt.Sprintf("the latest base branch %q", v.BaseRefName)
			}
			lines = append(lines, fmt.Sprintf("merge-conflict: fetch and merge %s into your PR branch, resolve conflicts, and push normally.", base))
			changed = true
		}
		t.Conflicted = true
	case "MERGEABLE":
		t.Conflicted = false
	}
	t.HeadOID = v.HeadOID
	return lines, changed
}

// ============================ governor ============================

// RateLimit mirrors the rate-limit meter shape shared by claude (statusline
// rate_limits) and codex (rollout token_count): a used_percentage 0-100 plus a
// unix-second reset. The same shape covers both the 5h and weekly windows.
type RateLimit struct {
	UsedPct  float64
	ResetsAt int64
}

// quota is one account's freshest live meter reading (both windows).
type quota struct {
	five  RateLimit
	seven RateLimit
	ok    bool
	at    time.Time
}

// QuotaSample is one persisted reading of both buckets at a wall instant — the
// burn-rate estimator's only time-series input. *Pct are used% 0-100; Ts and
// the *Reset fields are unix seconds.
type QuotaSample struct {
	Account    string  `json:"account"`
	Ts         int64   `json:"ts"`
	FivePct    float64 `json:"five_pct"`
	FiveReset  int64   `json:"five_reset"`
	SevenPct   float64 `json:"seven_pct"`
	SevenReset int64   `json:"seven_reset"`
}

// Governor estimator/controller numerics (fixed — describe the control law, not
// policy). Ported from the old orchid governor.
const (
	govMinSamples     = 3                // min kept samples to estimate a slope
	govMinSpan        = 10 * time.Minute // and min wall span
	govEpsilon        = 5 * time.Minute  // near-reset clamp on remaining time
	govMinRate        = 0.05             // %/h divide-guard
	govCapDeadband    = 0.15             // |normErr| within this => hold cap (braking hysteresis)
	govSlewPerTick    = 1                // cap moves at most this many slots per decide
	govEngageFloorPct = 10.0             // below this used%, the soft governor relaxes (signal too noisy)
	govSampleRetain   = 6 * time.Hour    // trim persisted samples older than this
)

func govHours(d time.Duration) float64 { return float64(d) / float64(time.Hour) }

// Native OpenCode provider pools are separate from the Codex subscription.
// Preserve only the explicit legacy noninteractive aliases.
func accountKey(agent string) string {
	switch agent {
	case "", "claude":
		return "claude"
	case "opencode-run", "codex-run":
		return "codex"
	default:
		return agent
	}
}

// accounts returns the distinct pacing accounts across all targets, including
// every agent reachable via overflow — so a spill-only account (e.g. codex in a
// claude target's overflow list) still gets its own meter + cap.
func (c *Config) accounts() []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range c.effectiveTargets() {
		for _, a := range t.agentList() {
			if !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	if len(out) == 0 {
		out = []string{"claude"}
	}
	return out
}

// claudeQuotaScript prints "<mtime> <json-line>" for the host's newest claude
// statusline event (the statusLine hook tees full payloads — incl. rate_limits
// — to ~/.claude/statusline.jsonl). Empty when no statusline feed exists here.
func (h Host) claudeQuotaScript() string {
	home := h.agentHome()
	return fmt.Sprintf(`export HOME=%s
f="$HOME/.claude/statusline.jsonl"
[ -f "$f" ] || exit 0
m=$(date -r "$f" +%%s 2>/dev/null || stat -c %%Y "$f" 2>/dev/null || echo 0)
printf '%%s ' "$m"; tail -n 1 "$f"`, shq(home))
}

// codexQuotaScript prints "<mtime> <json-line>" for the newest token_count event
// in the host's most-recent codex rollout — codex's account meter lives in
// payload.rate_limits.{primary,secondary} of those events.
func (h Host) codexQuotaScript() string {
	home := h.agentHome()
	return fmt.Sprintf(`export HOME=%s
d="$HOME/.codex/sessions"
[ -d "$d" ] || exit 0
f=$(find "$d" -type f -name '*.jsonl' -printf '%%T@ %%p\n' 2>/dev/null | sort -rn | head -1 | cut -d' ' -f2-)
[ -n "$f" ] || exit 0
m=$(date -r "$f" +%%s 2>/dev/null || stat -c %%Y "$f" 2>/dev/null || echo 0)
l=$(awk '/token_count/ && /rate_limits/{x=$0} END{if(x)print x}' "$f")
[ -n "$l" ] || exit 0
printf '%%s ' "$m"; printf '%%s' "$l"`, shq(home))
}

// parseHostQuota reads one host's "<mtime> <json>" line for an account into a
// reading (ok=false when blank/unparseable/empty meter). mtime is the recency
// key used to pick the freshest host when an account spans several.
func parseHostQuota(account, out string) (five, seven RateLimit, mtime int64, ok bool) {
	if account != "claude" && account != "codex" {
		return // A different transport cannot borrow either native account meter.
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return
	}
	sp := strings.IndexByte(out, ' ')
	if sp <= 0 {
		return
	}
	mtime, _ = strconv.ParseInt(out[:sp], 10, 64)
	line := strings.TrimSpace(out[sp+1:])
	if account == "codex" {
		var e struct {
			Payload struct {
				Type       string `json:"type"`
				RateLimits *struct {
					Primary *struct {
						UsedPercent   float64 `json:"used_percent"`
						WindowMinutes int     `json:"window_minutes"`
						ResetsAt      int64   `json:"resets_at"`
					} `json:"primary"`
					Secondary *struct {
						UsedPercent   float64 `json:"used_percent"`
						WindowMinutes int     `json:"window_minutes"`
						ResetsAt      int64   `json:"resets_at"`
					} `json:"secondary"`
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &e) != nil || e.Payload.RateLimits == nil {
			return
		}
		rl := e.Payload.RateLimits
		if w := rl.Primary; w != nil && w.ResetsAt != 0 {
			r := RateLimit{UsedPct: w.UsedPercent, ResetsAt: w.ResetsAt}
			if w.WindowMinutes <= 600 {
				five = r
			} else {
				seven = r
			}
		}
		if w := rl.Secondary; w != nil && w.ResetsAt != 0 {
			r := RateLimit{UsedPct: w.UsedPercent, ResetsAt: w.ResetsAt}
			if w.WindowMinutes <= 600 {
				five = r
			} else {
				seven = r
			}
		}
	} else {
		var e struct {
			RateLimits struct {
				FiveHour struct {
					UsedPct  float64 `json:"used_percentage"`
					ResetsAt int64   `json:"resets_at"`
				} `json:"five_hour"`
				SevenDay struct {
					UsedPct  float64 `json:"used_percentage"`
					ResetsAt int64   `json:"resets_at"`
				} `json:"seven_day"`
			} `json:"rate_limits"`
		}
		if json.Unmarshal([]byte(line), &e) != nil {
			return
		}
		five = RateLimit{UsedPct: e.RateLimits.FiveHour.UsedPct, ResetsAt: e.RateLimits.FiveHour.ResetsAt}
		seven = RateLimit{UsedPct: e.RateLimits.SevenDay.UsedPct, ResetsAt: e.RateLimits.SevenDay.ResetsAt}
	}
	if five.ResetsAt == 0 && seven.ResetsAt == 0 {
		return // empty meter
	}
	ok = true
	return
}

// sampleQuota reads each account's REAL rate-limit meter off the fleet. Rate
// limits are account-global (the fleet shares one oauth per agent), so for each
// account it takes the freshest reading across hosts. claude reads the
// statusline tee; codex reads the rollout token_count. No clawpatrol, no API
// key, no settings.json mutation — pure reads of the agents' own on-disk data.
func (c *Coord) sampleQuota(ctx context.Context) map[string]quota {
	out := map[string]quota{}
	best := map[string]int64{} // account => freshest mtime seen
	for _, acct := range c.cfg.accounts() {
		if acct != "claude" && acct != "codex" {
			continue // AGY is explicitly unmetered; OpenCode uses provider seats.
		}
		for _, h := range c.cfg.Hosts {
			var script string
			if acct == "codex" {
				script = h.codexQuotaScript()
			} else {
				script = h.claudeQuotaScript()
			}
			cctx, cancel := context.WithTimeout(ctx, 25*time.Second)
			raw, err := h.runRemote(cctx, script)
			cancel()
			if err != nil {
				continue
			}
			five, seven, mtime, ok := parseHostQuota(acct, raw)
			if !ok {
				continue
			}
			if cur, seen := best[acct]; !seen || mtime >= cur {
				best[acct] = mtime
				out[acct] = quota{five: five, seven: seven, ok: true, at: time.Now()}
			}
		}
	}
	return out
}

// govDecision is the per-account verdict for one tick.
type govDecision struct {
	cap          int
	binding      string // "weekly" | "5h" | ""
	overPace     bool
	burnWeekly   float64
	targetWeekly float64
	burnFive     float64
	targetFive   float64
	projectedEnd float64 // projected end-of-week used% at current weekly burn
}

// burnRatePerHour estimates one bucket's consumption rate (used% per hour) from
// a sample window. Returns ok=false (=> that bucket adds no constraint) on
// thin/degenerate data. Reset-equality drops pre-rollover points; a robust
// Theil-Sen median slope rejects single outliers. Ported from old orchid.
func burnRatePerHour(samples []QuotaSample, now time.Time, window time.Duration,
	pct func(QuotaSample) float64, reset func(QuotaSample) int64, curReset int64) (rate float64, ok bool) {

	if curReset == 0 || window <= 0 {
		return 0, false
	}
	cutoff := now.Unix() - int64(window/time.Second)
	type pt struct{ t, pct float64 }
	var kept []pt
	for _, s := range samples {
		if s.Ts < cutoff || s.Ts > now.Unix() || reset(s) != curReset {
			continue
		}
		kept = append(kept, pt{t: float64(s.Ts) / 3600.0, pct: pct(s)})
	}
	if len(kept) < govMinSamples {
		return 0, false
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].t < kept[j].t })
	// Keep only the most-recent monotone-non-decreasing segment.
	start := 0
	for i := len(kept) - 1; i > 0; i-- {
		if kept[i-1].pct > kept[i].pct {
			start = i
			break
		}
	}
	seg := kept[start:]
	if len(seg) < govMinSamples {
		return 0, false
	}
	span := seg[len(seg)-1].t - seg[0].t
	if span < govHours(govMinSpan) {
		return 0, false
	}
	var slopes []float64
	for i := 0; i < len(seg); i++ {
		for j := i + 1; j < len(seg); j++ {
			if dt := seg[j].t - seg[i].t; dt > 0 {
				slopes = append(slopes, (seg[j].pct-seg[i].pct)/dt)
			}
		}
	}
	if len(slopes) < 3 {
		rate = (seg[len(seg)-1].pct - seg[0].pct) / span
	} else {
		sort.Float64s(slopes)
		m := len(slopes)
		if m%2 == 1 {
			rate = slopes[m/2]
		} else {
			rate = (slopes[m/2-1] + slopes[m/2]) / 2
		}
	}
	if rate < 0 {
		rate = 0
	}
	return rate, true
}

// targetRatePerHour is the burn rate (%/h) that lands EXACTLY on ceilingPct at
// reset, from the CURRENT used% and remaining time. Recomputing each tick folds
// position error into the setpoint (integral-like, no wind-up).
func targetRatePerHour(now time.Time, curReset int64, usedNow, ceilingPct float64) float64 {
	remaining := time.Unix(curReset, 0).Sub(now)
	if remaining <= govEpsilon {
		remaining = govEpsilon
	}
	budget := ceilingPct - usedNow
	if budget < 0 {
		budget = 0
	}
	return budget / govHours(remaining)
}

// controlBucketCap is the cap control law (§1c) for one bucket: asymmetric
// deadband + ±slew. Growth (under pace) isn't suppressed so the cap recovers
// real headroom; braking keeps a deadband as anti-noise hysteresis.
func controlBucketCap(burn, target float64, active, prevCap, minActive, maxActive int) int {
	desiredRaw := float64(active) * (target / math.Max(burn, govMinRate))
	normErr := (burn - target) / math.Max(target, govMinRate)
	lo, hi := float64(prevCap-govSlewPerTick), float64(prevCap+govSlewPerTick)
	var newCap float64
	switch {
	case normErr < 0, normErr > govCapDeadband:
		newCap = math.Max(lo, math.Min(hi, desiredRaw))
	default:
		newCap = float64(prevCap)
	}
	c := int(math.Round(newCap))
	if c < minActive {
		c = minActive
	}
	if c > maxActive {
		c = maxActive
	}
	return c
}

// decide runs the per-account burn-rate controller. It fails open (cap =
// MaxActive) when the governor is off, the meter is unread, or both buckets are
// thin-data — so a missing/early meter never starves an account. A hard gate
// pauses (cap 0) at/above the ceiling as the binary safety floor.
func (g Gov) decide(now time.Time, q quota, samples []QuotaSample, active, prevCap int) govDecision {
	if !g.Enabled || !q.ok {
		return govDecision{cap: g.MaxActive}
	}
	// Hard safety floor: at/above the ceiling on either window, pause new work.
	if q.seven.ResetsAt != 0 && q.seven.UsedPct >= g.WeeklyCeiling {
		return govDecision{cap: 0, binding: "weekly", overPace: true, projectedEnd: q.seven.UsedPct}
	}
	if q.five.ResetsAt != 0 && q.five.UsedPct >= g.WeeklyCeiling {
		return govDecision{cap: 0, binding: "5h", overPace: true, projectedEnd: q.seven.UsedPct}
	}
	if prevCap <= 0 || prevCap >= g.MaxActive {
		prevCap = g.MaxActive // sane slew anchor on first tick / restart
	}
	min, max, ceil := g.MinActive, g.MaxActive, g.WeeklyCeiling

	d := govDecision{cap: math.MaxInt, projectedEnd: q.seven.UsedPct}
	consider := func(window string, rl RateLimit, w time.Duration, pct func(QuotaSample) float64, reset func(QuotaSample) int64) (burn, target float64, used bool) {
		if rl.ResetsAt == 0 {
			return
		}
		inBand := rl.UsedPct >= ceil-g.Slack // within slack of the ceiling
		burn, ok := burnRatePerHour(samples, now, w, pct, reset, rl.ResetsAt)
		// Act when we have a usable burn estimate OR we're already in the slack
		// band (the static floor below protects a hot window immediately, before
		// enough samples accumulate to estimate burn — e.g. right after start).
		if !ok && !inBand {
			return
		}
		cap := max
		if ok {
			target = targetRatePerHour(now, rl.ResetsAt, rl.UsedPct, ceil)
			if !relaxBucket(rl.UsedPct) {
				cap = controlBucketCap(burn, target, active, prevCap, min, max)
			}
		}
		// Static slack-band floor (the old binary gate): inside the band, hold the
		// cap at MinActive regardless of burn confidence.
		if inBand && cap > min {
			cap = min
		}
		if cap < d.cap {
			d.cap, d.binding = cap, window
		}
		return burn, target, ok
	}

	if b, t, used := consider("weekly", q.seven, g.rateWindowDur(),
		func(s QuotaSample) float64 { return s.SevenPct },
		func(s QuotaSample) int64 { return s.SevenReset }); used {
		d.burnWeekly, d.targetWeekly = b, t
		rem := time.Unix(q.seven.ResetsAt, 0).Sub(now)
		if rem < 0 {
			rem = 0
		}
		d.projectedEnd = q.seven.UsedPct + b*govHours(rem)
	}
	if b, t, used := consider("5h", q.five, g.fiveRateWindowDur(),
		func(s QuotaSample) float64 { return s.FivePct },
		func(s QuotaSample) int64 { return s.FiveReset }); used {
		d.burnFive, d.targetFive = b, t
	}

	if d.cap == math.MaxInt {
		return govDecision{cap: g.MaxActive, projectedEnd: q.seven.UsedPct} // both buckets thin => fail open
	}
	switch d.binding {
	case "weekly":
		d.overPace = d.burnWeekly > d.targetWeekly
	case "5h":
		d.overPace = d.burnFive > d.targetFive
	}
	return d
}

// relaxBucket: below the engage floor the proactive governor reads quantization
// noise as burn, so leave the cap uncapped — the hard gate still backstops the
// real ceiling and the fast 5h bucket engages on any genuine burst.
func relaxBucket(used float64) bool { return used < govEngageFloorPct }

// ============================ coordinator ============================

type Coord struct {
	fleet       *herdrFleet
	finalCalls  finalPublicationCalls
	finalMu     sync.Mutex
	ownerGrants *ownerNativeGrantStore
	cfg         *Config
	st          *State
	auth        *AuthStore
	hosts       map[string]Host
	actions     actionCalls                                                  // injected only by action-delivery tests
	source      sourceGitHub                                                 // injected only by source-binding tests; nil uses gh
	srcMem      *sourceMemory                                                // source-binding read state; lazily created
	sourceGrant func(repo string, n int, issueID, body string, key int) bool // test-only grant check; nil uses ownerGrants
	sourceNamed func(repo string, comment, author int64) bool                // test-only named-grant check; nil uses ownerGrants
	shadow      *nativeEvidenceShadow                                        // private observation-only; never consulted
	claudeLinks *claudeLinkStore                                             // Claude session links from the bound native record
	instance    string                                                       // this process; matches launch progress and heartbeat
	attemptsMu  sync.Mutex
	attempts    map[string]*launchAttempt // live launch attempts by reservation key
	unsettled   map[*launchAttempt]bool   // finished attempts whose publication is pending
	beatMu      sync.Mutex
	beatStarted string
	stopping    bool
	trust       checkoutTrustRecovery // accessed only by the serialized dispatcher loop
	reapScopeUp map[string]bool       // accessed only by the serialized dispatcher loop
	dry         bool                  // dry-run: log spawn/adopt decisions, take no spawning action
	gov         struct {
		mu sync.Mutex
		q  map[string]quota // freshest live meter reading per account
	}
}

// adopt recognizes a live herdr agent for issue n (migration / restart safety)
// and records it WITHOUT spawning — so a cutover or restart supervises existing
// sessions instead of duplicating them.
func (c *Coord) adopt(n int, is Issue, status map[int]agentRef) (*Job, bool) {
	c.st.mu.Lock()
	_, completed := c.st.CompletedRuns[n]
	_, blocked := c.st.LaunchBlocks[n]
	_, ended := c.st.NativeTerminalKeys[n]
	closedSource := c.st.SourceBindings[n] != nil && c.st.SourceBindings[n].Closed != ""
	c.st.mu.Unlock()
	if completed || blocked || ended || closedSource {
		return nil, false
	}
	tgt, ok := c.targetFor(is)
	if !ok {
		return nil, false
	}
	ref, found := status[n]
	if !found || ref.Host == "" || (ref.Agent == "" && ref.Status == "unknown") {
		return nil, false
	}
	// Preserve native OpenCode identity; legacy run aliases retain their mapping.
	// An adopted OpenCode seat has no launch correlation and must fail closed.
	agent := accountKey(ref.Agent)
	if agent == "" {
		agent = "claude"
	}
	j := &Job{
		Issue: n, Host: ref.Host, Label: agent + "-" + strconv.Itoa(n),
		HerdrScope: ref.HerdrScope, TerminalID: ref.TerminalID,
		Pane: ref.Pane, Workspace: ref.Workspace,
		Target: tgt.Label, Repo: tgt.Repo, Branch: fmt.Sprintf("%s%d", c.cfg.BranchPrefix, n),
		Agent: agent, Title: is.Title, Goal: truncate(is.Body, 1500), SpawnedAt: time.Now(),
		Home: is.home(),
	}
	// A fleet cwd retains trust, but only a managed checkout grants deletion authority.
	if host, known := c.hosts[ref.Host]; known && validTrustCheckout(ref.Cwd) && filepath.Base(ref.Cwd) == fmt.Sprintf("issue-%d", n) {
		if roots, err := host.checkoutTrustRoots(); err == nil {
			for _, root := range roots {
				if filepath.Dir(ref.Cwd) == root { // guard:trust-adopt-root
					j.Workdir = ref.Cwd // guard:trust-adopt-cwd
					break
				}
			}
		}
	}
	c.st.mu.Lock()
	c.st.Jobs[n] = j
	c.st.mu.Unlock()
	log.Printf("issue #%d: ADOPTED live %s on %s (pane %s)", n, j.Label, ref.Host, ref.Pane)
	return j, true
}

func newCoord(cfg *Config) *Coord {
	hosts := map[string]Host{}
	for _, h := range cfg.Hosts {
		hosts[h.Name] = h
	}
	if cfg.cockpit == nil {
		cfg.cockpit = &cockpitTargetSource{}
	}
	state := loadState(cfg.StateFile)
	state.nativeTerminalLimit = cfg.nativeTerminalRetentionLimit()
	return &Coord{cfg: cfg, st: state, auth: defaultAuth(), hosts: hosts, shadow: newNativeEvidenceShadow(time.Now), instance: newInstanceID(), claudeLinks: &claudeLinkStore{}}
}

// startOwnerGrantsWithTargets loads the cockpit targets before the owner-grant
// store recovers, so a saved grant for a cockpit repository is valid on restart.
func (c *Coord) startOwnerGrantsWithTargets(ctx context.Context) {
	c.refreshCockpitTargets()
	c.startOwnerNativeGrants(ctx)
}

func (c *Coord) run(ctx context.Context) {
	stopReads := c.startNativeRunReads(ctx)
	defer stopReads()
	c.startOwnerGrantsWithTargets(ctx)
	if c.cfg.OwnerNativeGrantPort != nil {
		if c.ownerGrants == nil {
			log.Printf("owner-native-grant-port UNKNOWN reason=override-invalid")
		} else {
			log.Printf("owner-native-grant-port LIVE")
		}
	}
	c.reapRestoredDeadSeats(ctx)
	go c.authSyncLoop(ctx)
	primed := false
	if c.cfg.Governor.Enabled {
		c.governorSample(ctx) // guard:quota-primed
		primed = true
	}
	go c.governorLoop(ctx, primed)
	go c.memoryLoop(ctx)
	go func() {
		t := time.NewTicker(heartbeatEvery)
		defer t.Stop()
		c.heartbeatLoop(ctx, t.C)
	}()
	go func() {
		t := time.NewTicker(shadowReadoutEvery)
		defer t.Stop()
		c.shadowReadoutLoop(ctx, t.C, time.Now())
	}()
	c.startHerdrFleet(ctx)
	t := time.NewTicker(fleetRecoveryEvery)
	defer t.Stop()
	recoveryTimer := time.NewTimer(time.Hour)
	recoveryTimer.Stop()
	defer recoveryTimer.Stop()
	var recoveryWake <-chan time.Time
	armRecovery := func() {
		if !recoveryTimer.Stop() {
			select {
			case <-recoveryTimer.C:
			default:
			}
		}
		recoveryWake = nil
		if delay := c.nextGoalRecoveryDelay(time.Now()); delay > 0 {
			recoveryTimer.Reset(delay)
			recoveryWake = recoveryTimer.C
		}
	}
	armRecovery()
	for {
		select {
		case <-ctx.Done():
			c.st.save()
			return
		case <-c.fleet.wake:
			c.tick(ctx)
		case <-t.C:
			c.tick(ctx)
		case <-recoveryWake:
			c.capacityRecoveryPass(ctx)
		}
		armRecovery()
	}
}

// authSyncLoop keeps every active host's creds fresh before the ~hourly oauth
// access-token expiry.
func (c *Coord) authSyncLoop(ctx context.Context) {
	t := time.NewTicker(20 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.auth.refreshLocal(ctx)
			c.refreshCanonicalFromHosts(ctx)
			for _, h := range c.activeHosts() {
				if err := c.auth.syncToHost(ctx, h); err != nil {
					log.Printf("authsync: %v", err)
				}
			}
		}
	}
}

// refreshCanonicalFromHosts adopts the freshest self-refreshed claude creds
// across the fleet as the new canonical, so the coordinator's copy tracks the
// latest rotation (for seeding stale/new hosts). Combined with the refresh-safe
// gate in syncToHost, this makes oauth refresh fully decentralized: each host
// self-refreshes, the freshest becomes canonical, and stale hosts get bootstrapped
// — no single point that can clobber the rotation chain.
func (c *Coord) refreshCanonicalFromHosts(ctx context.Context) {
	c.auth.mu.Lock()
	canon := c.auth.ClaudeCreds
	c.auth.mu.Unlock()
	best := credExpiryFile(canon)
	var bestHost *Host
	for _, h := range c.activeHosts() {
		hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		e := h.credExpiryRemote(hctx)
		cancel()
		if e > best {
			best = e
			hh := h
			bestHost = &hh
		}
	}
	if bestHost == nil {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := bestHost.scpFrom(fctx, bestHost.agentHome()+"/.claude/.credentials.json", canon); err != nil {
		log.Printf("refreshCanonical from %s: %v", bestHost.Name, err)
		return
	}
	log.Printf("refreshCanonical: adopted %s creds (expiry %s)", bestHost.Name, time.UnixMilli(best).UTC().Format("15:04"))
}

// memoryLoop syncs shared memory SERIALLY across hosts (one committer at a time
// → no push race; union merge → no override). Scoped to the memory subtree.
func (c *Coord) memoryLoop(ctx context.Context) {
	if !c.cfg.Memory.Enabled {
		return
	}
	iv := durOr(c.cfg.Memory.Interval, 5*time.Minute)
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for _, h := range c.cfg.Hosts {
				cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
				if err := h.syncMemory(cctx, c.cfg.Memory, c.cfg.BotLogin, c.cfg.BotEmail); err != nil {
					log.Printf("memory: %v", err)
				}
				cancel()
			}
		}
	}
}

func (c *Coord) governorLoop(ctx context.Context, primed bool) {
	if !c.cfg.Governor.Enabled {
		return
	}
	t := time.NewTicker(c.cfg.Governor.sampleIntervalDur())
	defer t.Stop()
	for {
		if !primed {
			c.governorSample(ctx)
		}
		primed = false
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// governorSample reads every meter once and records it. run calls it before the
// first tick, so a restart never admits against a missing ("absent") sample.
func (c *Coord) governorSample(ctx context.Context) {
	qs := c.sampleQuota(ctx)
	now := time.Now()
	if len(qs) > 0 {
		c.gov.mu.Lock()
		c.gov.q = qs
		c.gov.mu.Unlock()
		// Append fresh readings to each account's burn-rate ring + trim.
		c.st.mu.Lock()
		if c.st.QuotaSamples == nil {
			c.st.QuotaSamples = map[string][]QuotaSample{}
		}
		for a, q := range qs {
			if !q.ok {
				continue
			}
			ring := append(c.st.QuotaSamples[a], QuotaSample{
				Account: a, Ts: now.Unix(),
				FivePct: q.five.UsedPct, FiveReset: q.five.ResetsAt,
				SevenPct: q.seven.UsedPct, SevenReset: q.seven.ResetsAt,
			})
			cutoff := now.Add(-govSampleRetain).Unix()
			trimmed := ring[:0]
			for _, s := range ring {
				if s.Ts >= cutoff {
					trimmed = append(trimmed, s)
				}
			}
			c.st.QuotaSamples[a] = trimmed
		}
		samples := c.st.QuotaSamples
		active := c.activeByAccount()
		counts := c.runCapacityCountsLocked()
		prev := map[string]int{}
		for a, v := range c.st.PrevCap {
			prev[a] = v
		}
		c.st.mu.Unlock()
		for a, q := range qs {
			if !q.ok {
				continue
			}
			d := c.cfg.Governor.decide(now, q, samples[a], active[a], prev[a])
			v := counts[a]
			log.Printf("governor[%s]: weekly %.0f%% (burn %.2f/h, target %.2f/h) / 5h %.0f%% → cap %d active %d (live %d done %d unconfirmed %d, binding %q, projEnd %.0f%%)",
				a, q.seven.UsedPct, d.burnWeekly, d.targetWeekly, q.five.UsedPct, d.cap, active[a], v.Live, v.Done, v.Unconfirmed, d.binding, d.projectedEnd)
		}
		c.st.save()
	}
}

// curCaps returns the adaptive admission cap per account and advances each
// account's PrevCap slew anchor. Called once per poll tick.
func (c *Coord) curCaps() map[string]int {
	now := time.Now()
	c.gov.mu.Lock()
	qs := c.gov.q
	c.gov.mu.Unlock()
	caps := map[string]int{}
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	if c.st.PrevCap == nil {
		c.st.PrevCap = map[string]int{}
	}
	active := c.activeByAccount()
	for _, a := range c.cfg.accounts() {
		if a == "agy" {
			caps[a] = c.cfg.UnmeteredTransports.cap(a)
			log.Printf("governor[agy]: meter=unmetered static cap %d active %d", caps[a], active[a])
			continue
		}
		if a != "claude" && a != "codex" {
			continue // OpenCode capacity is calculated from its exact provider pools.
		}
		d := c.cfg.Governor.decide(now, qs[a], c.st.QuotaSamples[a], active[a], c.st.PrevCap[a])
		caps[a] = d.cap
		c.st.PrevCap[a] = d.cap
	}
	for a, v := range c.runCapacityCountsLocked() {
		log.Printf("governor[%s]: cap %d active %d live %d done %d unconfirmed %d", a, caps[a], v.active(), v.Live, v.Done, v.Unconfirmed)
	}
	return caps
}

func (c *Coord) activeHosts() []Host {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	seen := map[string]bool{}
	var out []Host
	for _, j := range c.st.Jobs {
		if h, ok := c.hosts[j.Host]; ok && !seen[j.Host] {
			seen[j.Host] = true
			out = append(out, h)
		}
	}
	return out
}

func (c *Coord) tick(ctx context.Context) {
	// The cockpit's target list first, so every step of this tick reads it.
	c.refreshCockpitTargets()
	c.actionTick(ctx)
	c.teardownObservePending(ctx)
	// Feeder first: mirror any newly bot-assigned upstream issues into the
	// inbox so they're visible to pollIssues on this same cycle.
	c.assignmentTick(ctx)

	// /swarm comment trigger: an owner comment on a target issue binds a launch on
	// that issue directly, with no inbox copy.
	c.sourceTick(ctx)

	// Branch-agnostic merge sweep: merge ANY green/ready bot PR on an automerge
	// target, even one no job tracks. Per-job merge only sees PRs on the job's
	// exact branch, but workers open follow-up PRs on fresh branches (pipelining)
	// and jobs die — orphaning green PRs that would otherwise sit open forever.
	c.sweepBotPRs(ctx)

	open, allOpen, pollOK := c.pollIssues(ctx)

	// Teardown jobs whose inbox issue is gone only after a reliable poll. An
	// empty successful list may be real (the last labelled issue closed) or a
	// transient bad response, so confirm each issue is CLOSED before removing
	// any job in that case.
	if pollOK {
		c.st.mu.Lock()
		for n, j := range c.st.Jobs {
			if j.RemoteStopOperation != "" {
				continue
			}
			if _, completing := c.st.CompletedRuns[n]; completing {
				continue // completion owns cleanup and paired absence, even if the issue closes
			}
			if _, ok := allOpen[n]; !ok {
				jc := j
				c.st.mu.Unlock()
				if !teardownEligible(ctx, n, allOpen, pollOK, c.issueState) {
					c.st.mu.Lock()
					continue
				}
				// Before tearing down a merged-partial job, give its still-alive worker
				// ONE grace tick to fan out the remaining work into sibling inbox issues
				// (parallel sessions). fanoutGrace nudges the pane and returns true to
				// defer teardown; next tick it returns false and teardown proceeds.
				if c.fanoutGrace(ctx, n, jc) {
					c.st.mu.Lock()
					continue
				}
				c.finishAssignmentGoal(ctx, jc)
				cleaned := c.teardown(ctx, n, jc, "teardown")
				c.st.mu.Lock()
				if cleaned {
					delete(c.st.Jobs, n)
				}
			}
		}
		c.st.mu.Unlock()
	} else if !pollOK {
		log.Printf("poll incomplete — skipping teardown pass (never-strand guard)")
	}

	status, up := c.fleetStatus(ctx)
	c.refreshRunCapacity(status)
	c.completionPass(ctx, status)
	c.finishSource(ctx, allOpen, pollOK)
	c.pruneCompletedRuns(allOpen, pollOK, func(n int) string { return c.issueState(ctx, n) })
	c.reapRestoredDeadSeatsWithStatus(ctx, status, up)
	c.reapRemoteRuns(ctx, status, up, allOpen)

	// Agent observations select candidates; only complete native workspace
	// absence may certify that an ordinary (non shared-daemon) seat ended.
	var dead []*Job
	c.st.mu.Lock()
	for n, j := range c.st.Jobs {
		if j.RemoteControl != nil {
			continue // absence of a TUI never proves shared-daemon work stopped
		}
		if _, completing := c.st.CompletedRuns[n]; completing {
			continue // an uncertain cleanup is never a disappeared launch
		}
		if _, alive := status[n]; alive {
			j.LastMissAt = time.Time{}
			j.Misses = 0 // present this tick — clear any flicker count
			continue
		}
		if !up[c.hosts[j.Host].forJob(j).observerKey()] {
			continue // host unreachable — transient, don't respawn
		}
		if j.RunMode {
			continue // `opencode run` never shows in herdr agent detection — the
			// deadline and the PR path supervise it, not liveness.
		}
		if _, stillOpen := allOpen[n]; !stillOpen {
			continue // handled by the teardown pass
		}
		if time.Since(j.SpawnedAt) < 3*time.Minute {
			continue // freshly spawned/adopted — give herdr time to register the agent
		}
		// Debounce: herdr's screen-scrape agent detection can transiently omit a
		// live agent (mid-render, herdr load, post-restart). Only declare it gone
		// after deadMissThreshold consecutive absences so one flicker can't
		// mass-respawn the host's live agents.
		// Event bursts must not accelerate the former 30-second miss debounce.
		if time.Since(j.LastMissAt) < 30*time.Second {
			continue
		}
		j.LastMissAt = time.Now()
		j.Misses++
		if j.Misses < deadMissThreshold {
			continue
		}
		dead = append(dead, j)
	}
	c.st.mu.Unlock()
	for _, j := range dead {
		if c.abandonMissingNativeSeat(ctx, j) {
			c.transitionGoal(ctx, j, "blocked")
			c.reportBlockedLaunch(ctx, j.Issue)
			log.Printf("issue #%d: native workspace absent; automatic relaunch abandoned", j.Issue)
		}
	}

	// Admission budget = per-account governor cap − that account's running count.
	// claude and codex pace independently against their own real meters, so a hot
	// claude window never throttles codex (and vice-versa) — proper agent routing.
	budget := c.admissionBudget(status)

	// Admit in target-priority order (high first) so a small high-value target
	// isn't starved behind a large backlog when spawns are serialized. Within a
	// priority, lower issue number first (stable).
	nums := make([]int, 0, len(open))
	for n := range open {
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool {
		pi, pj := 0, 0
		if t, ok := c.targetFor(open[nums[i]]); ok {
			pi = t.Priority
		}
		if t, ok := c.targetFor(open[nums[j]]); ok {
			pj = t.Priority
		}
		if pi != pj {
			return pi > pj
		}
		return nums[i] < nums[j]
	})
	for _, n := range nums {
		is := open[n]
		c.st.mu.Lock()
		_, completed := c.st.CompletedRuns[n]
		j, live := c.st.Jobs[n]
		c.st.mu.Unlock()
		if completed {
			continue // the durable fence also prevents adoption after job removal
		}
		if live {
			c.superviseActive(ctx, n, j, status, is)
			continue
		}
		// Target labels route work; only the launch label or a verified /swarm
		// comment binding requests new work. Plain issues never enter admission.
		if !contains(is.Labels, "harness") && is.Source == nil {
			continue
		}
		c.st.mu.Lock()
		_, retrying := c.st.RetryFlights[n]
		c.st.mu.Unlock()
		if retrying {
			continue // a fenced retry is driven only by its action operation
		}
		if c.reportBlockedLaunch(ctx, n) {
			continue
		}
		// Adopt a live session before spawning (cutover / restart migration).
		if j2, ok := c.adopt(n, is, status); ok {
			c.supervise(ctx, n, j2, status, is)
			continue
		}
		tgt, ok := c.admissionTarget(ctx, n, is, postMatrixComment)
		if !ok {
			continue
		}
		if tgt.Disabled {
			continue // target paused: no NEW spawns (live jobs above keep running)
		}
		acct, launched := c.matrixAttempt(ctx, n, is, tgt, budget, matrixAttemptDeps{
			report: func(r matrixRefusal) { c.reportIssueMatrixRefusal(ctx, n, is, r, postMatrixComment) },
			read:   readRoutingFile, resolve: resolveMatrix, persist: persistMatrixReceipt,
			host: c.pickHost, ownerHost: c.pickOwnerHost, launch: c.spawn, head: readTargetHead,
		})
		if launched {
			budget[acct]--
			c.reportMatrixLaunchAfterRefusal(ctx, n, postMatrixComment)
			c.replySourceStarted(ctx, n)
		}
	}
	c.reconcileCheckoutTrust(ctx) // guard:trust-post-adoption-reconcile
	c.st.save()
}

// teardownEligible preserves the empty-poll guard without stranding the last
// closed inbox job. A failed poll or an unconfirmed issue state never tears
// down a job; a non-empty reliable poll retains the existing missing-job rule.
func teardownEligible(ctx context.Context, n int, allOpen map[int]bool, pollOK bool, issueState func(context.Context, int) string) bool {
	if !pollOK || allOpen[n] {
		return false
	}
	if len(allOpen) > 0 {
		return true
	}
	return issueState(ctx, n) == "CLOSED"
}

// pollIssues returns the open issues plus ok=false if ANY target's gh list
// errored — so the caller can skip teardown on a flaky poll and never wipe the
// swarm over a transient gh hiccup.
func (c *Coord) pollIssues(ctx context.Context) (open map[int]Issue, all map[int]bool, ok bool) {
	open = map[int]Issue{}
	all = map[int]bool{}
	ok = true
	polled := map[string]bool{}
	for _, tgt := range c.cfg.effectiveTargets() {
		if tgt.Label == "" || polled[tgt.Label] {
			continue // a cockpit target has no inbox label; each label is polled once
		}
		polled[tgt.Label] = true
		issues, err := ghIssues(ctx, c.cfg.Inbox, tgt.Label)
		if err != nil {
			log.Printf("poll %s/%s: %v", c.cfg.Inbox, tgt.Label, err)
			ok = false
			continue
		}
		for _, is := range issues {
			open[is.Number] = is
			all[is.Number] = true
		}
	}
	if !c.pollSourceBindings(ctx, open, all) {
		ok = false
	}
	if !c.pollRunningInboxJobs(ctx, open, all) {
		ok = false
	}
	return open, all, ok
}

// A target switch only controls new work. Keep supervising existing inbox jobs
// even when their repository is no longer in the cockpit list. Source bindings
// have their own checks above. Read only jobs absent from the target poll, and
// treat an unreadable issue as an incomplete poll, never proof of closure.
func (c *Coord) pollRunningInboxJobs(ctx context.Context, open map[int]Issue, all map[int]bool) bool {
	c.st.mu.Lock()
	var missing []int
	for n := range c.st.Jobs {
		if _, source := c.st.SourceBindings[n]; !source && !all[n] {
			missing = append(missing, n)
		}
	}
	c.st.mu.Unlock()
	sort.Ints(missing)
	ok := true
	for _, n := range missing {
		var v struct {
			ID, Title, Body, State string
			Number                 int
			Labels                 []struct{ Name string }
		}
		err := ghJSON(ctx, &v, "issue", "view", strconv.Itoa(n), "--repo", c.cfg.Inbox, "--json", "id,number,title,body,labels,state")
		if err != nil || v.Number != n || v.ID == "" || (v.State != "OPEN" && v.State != "CLOSED") {
			log.Printf("poll running inbox issue #%d: state unconfirmed; preserving job", n)
			ok = false
			continue
		}
		if v.State == "OPEN" {
			is := Issue{ID: v.ID, Number: n, Title: v.Title, Body: v.Body}
			for _, label := range v.Labels {
				is.Labels = append(is.Labels, label.Name)
			}
			open[n], all[n] = is, true
		}
	}
	return ok
}

// agentRef is a live herdr agent resolved to an issue number, with the handles
// needed to drive it (pane for send/read, workspace for close).
type agentRef struct {
	HerdrScope     *herdrScope
	TerminalID     string
	Host           string
	Cwd            string
	Agent          string // claude | codex
	Status         string // idle|working|blocked|done|unknown
	Pane           string // send/read target
	Workspace      string // teardown handle
	StateChangeSeq uint64
	CompletionSeq  uint64
}

// A completed herdr turn remains a warm, supervised job. It no longer consumes
// an active admission slot while that exact occupant reports done. If a later
// prompt resumes it, the next fleet snapshot counts it again. Unknown status or
// changed handles remain counted so a stale/mismatched observation cannot free
// someone else's capacity.
// admissionBudget is each account's governor cap less its running count. It also
// publishes the transport availability this tick's admission will act on.
func (c *Coord) admissionBudget(status map[int]agentRef) map[string]int {
	c.refreshRunCapacity(status)
	caps := c.curCaps()
	c.st.mu.Lock()
	running := c.admissionRunningLocked(status)
	c.st.mu.Unlock()
	budget := map[string]int{}
	for a, cp := range caps {
		budget[a] = cp - running[a]
	}
	c.st.mu.Lock()
	for key, value := range openCodeCapacityBudget(c.cfg.OpenCode, c.st.Jobs, status) {
		budget[key] = value
	}
	pools := openCodeProviderPools(c.cfg.OpenCode, c.st.Jobs)
	c.st.mu.Unlock()
	c.publishTransportAvailability(budget, transportSeats{caps: caps, running: running}, time.Now(), pools)
	return budget
}

func occupiesAdmissionSlot(j *Job, ref agentRef, known bool) bool {
	if capacityRecoveryOwns(j) {
		return true
	}
	if j != nil && j.RemoteControl != nil {
		return !nativeCapacityDoneForRef(j, ref, known)
	} // native done frees account capacity while the warm record stays managed
	if j != nil && accountKey(j.Agent) == "claude" {
		return true // guard:claude-idle-capacity; an ended Claude turn is not the end of its run
	}
	if !known || j == nil || j.Pane == "" || j.Workspace == "" {
		return true
	}
	return ref.Status != "done" || !jobRefMatches(ref, j)
}

var issueCwdRe = regexp.MustCompile(`issue-(\d+)`)

// issueFromCwd extracts the issue number from a worktree cwd like
// ".../orch-work/issue-590" (or a memory path). 0 if none.
func issueFromCwd(cwd string) int {
	m := issueCwdRe.FindStringSubmatch(cwd)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// fleetStatus reads agent_status from every host once and keys by ISSUE number
// (from the agent's cwd) — the reliable adoption key, since agent objects don't
// carry the workspace label.
// fleetStatus returns the live agents keyed by issue, plus the set of hosts that
// responded (so the caller can tell "agent died" from "host unreachable" and
// only respawn in the former case).
func (c *Coord) fleetStatus(ctx context.Context) (map[int]agentRef, map[string]bool) {
	out := map[int]agentRef{}
	up := map[string]bool{}
	live := map[string]bool{}
	codex := map[string]bool{}
	available := map[string]bool{}
	defer func() {
		c.trust.live, c.trust.up, c.trust.codex = live, available, codex
	}()
	c.st.mu.Lock()
	jobs := map[int]*Job{}
	for n, j := range c.st.Jobs {
		jobs[n] = j
	}
	c.st.mu.Unlock()
	add := func(h Host, agents []AgentInfo) {
		available[h.Name] = true
		for _, a := range agents {
			live[a.Cwd] = true // guard:trust-fleet-cwds
			if accountKey(a.Agent) == "codex" {
				codex[h.Name] = true
			}
			n := issueFromCwd(a.Cwd)
			if n == 0 {
				continue
			}
			ref := agentRef{HerdrScope: h.herdrScope(), TerminalID: a.TerminalID, Host: h.Name, Cwd: a.Cwd, Agent: a.Agent, Status: a.AgentStatus, Pane: a.PaneID, Workspace: a.WorkspaceID, StateChangeSeq: a.StateChangeSeq, CompletionSeq: a.CompletionSeq}
			if j := jobs[n]; j != nil {
				if !jobRefMatches(ref, j) {
					continue
				}
			} else {
				// Unrecorded adoption is dispatch admission. Manual-role
				// observations must neither supply nor obscure its occupant.
				dispatch, ok := h.forHerdrRole("dispatch")
				if !ok || !sameHerdrScope(ref.HerdrScope, dispatch.herdrScope()) {
					continue
				}
			}
			if _, exists := out[n]; exists {
				out[n] = agentRef{}
				continue
			}
			out[n] = ref
		}
	}
	if c.fleet != nil {
		c.fleet.mu.RLock()
		defer c.fleet.mu.RUnlock()
		for key, agents := range c.fleet.agents {
			if !c.fleet.up[key] {
				continue
			}
			h, ok := c.fleet.hosts[key]
			if !ok {
				continue
			}
			up[key] = true
			add(h, agents)
		}
		return out, up
	}
	for key, h := range c.herdrObserverHosts() {
		check, cancel := context.WithTimeout(ctx, 12*time.Second)
		agents, err := h.agentList(check)
		cancel()
		if err != nil {
			log.Printf("fleetStatus %s: observation unavailable", h.Name)
			continue
		}
		up[key] = true
		add(h, agents)
	}
	return out, up
}

// recordGoalCommit records the success fact after a goal confirmation. Only the
// Remote Control Codex native commit is one; a legacy confirmation (which can
// rest on screen evidence) leaves the tracker unconfirmed.
func recordGoalCommit(attempt *launchAttempt, remoteCodex bool) {
	if remoteCodex { // guard:goal-commit-native-only
		attempt.goalCommitted()
	}
}

func (c *Coord) targetFor(is Issue) (Target, bool) {
	t, reason, ok := c.resolveTarget(is)
	return t, ok && reason == ""
}

// admissionTarget is the work target admission launches in. A source-repository
// refusal is reported plainly and nothing is launched.
func (c *Coord) admissionTarget(ctx context.Context, n int, is Issue, post func(context.Context, string, int, string) error) (Target, bool) {
	tgt, reason, ok := c.resolveTarget(is)
	if ok && reason != "" { // guard:source-repo-refusal
		c.reportIssueMatrixRefusal(ctx, n, is, refusalFor(matrixReason(reason)), post)
		return Target{}, false
	}
	return tgt, ok
}

// worktreeOriginMismatch is the prep script's exit code for a checkout whose
// origin is not the resolved repository.
const worktreeOriginMismatch = 43

// bindingSourceRef is the source reference a binding issue's title starts with.
var bindingSourceRef = regexp.MustCompile(`^\[([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#[0-9]+\]`)

// resolveTarget chooses the work repository for an inbox issue. ok=false means
// the issue carries no target label and is not Orchid's. Otherwise a non-empty
// reason is a plain refusal: the work never falls back to another repository.
//   - A /swarm "repo: owner/name" key is authoritative: exactly that configured
//     target, or a refusal.
//   - Without it, the label target applies, unless the title names a different
//     source repository; that binding refuses instead of working elsewhere.
func (c *Coord) resolveTarget(is Issue) (Target, string, bool) {
	return resolveTargetIn(c.cfg.effectiveTargets(), is)
}

// resolveTargetIn is resolveTarget over a target list, shared with the owner
// grant store so a grant approves exactly the target the launch will resolve.
func resolveTargetIn(targets []Target, is Issue) (Target, string, bool) {
	var labelled *Target
	for i, tgt := range targets {
		if tgt.Label != "" && contains(is.Labels, tgt.Label) {
			labelled = &targets[i]
			break
		}
	}
	// A comment binding is Orchid's by its trigger: it resolves by its own
	// repository, which a cockpit target (no inbox label) may be.
	if labelled == nil && is.Source == nil {
		return Target{}, "", false
	}
	o := parseOverrides(is.Body)
	if o.RepoInvalid {
		return Target{}, "source-repo-invalid", true
	}
	if is.Source != nil {
		// A comment binding works in the repository the comment is in. A repo key
		// may only confirm it.
		if o.Repo != "" && !strings.EqualFold(o.Repo, is.Source.Repo) { // guard:source-binding-repo
			return Target{}, "source-repo-mismatch", true
		}
		for _, tgt := range targets {
			if strings.EqualFold(tgt.Repo, is.Source.Repo) {
				return tgt, "", true
			}
		}
		return Target{}, "source-repo-unavailable", true
	}
	if o.Repo != "" { // guard:source-repo-authoritative
		for _, tgt := range targets {
			if strings.EqualFold(tgt.Repo, o.Repo) {
				return tgt, "", true
			}
		}
		return Target{}, "source-repo-unavailable", true
	}
	if m := bindingSourceRef.FindStringSubmatch(strings.TrimSpace(is.Title)); m != nil && !strings.EqualFold(m[1], labelled.Repo) { // guard:source-repo-mismatch
		return Target{}, "source-repo-mismatch", true
	}
	return *labelled, "", true
}

// agentList is the target's ordered agent-overflow preference (normalized to
// accounts). Falls back to the single Agent (default claude) when unset.
func (t Target) agentList() []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range t.Agents {
		a = accountKey(a)
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		out = []string{accountKey(t.Agent)}
	}
	return out
}

// agentForIssue is the issue target's PRIMARY (first-choice) agent — used for
// reporting; admission uses pickAgent to honor overflow + live budget.
func (c *Coord) agentForIssue(is Issue) string {
	if t, ok := c.targetFor(is); ok {
		return t.agentList()[0]
	}
	return "claude"
}

// pickAgent returns the first agent in the target's overflow preference whose
// account still has admission budget, decrementing that account's budget. ok =
// false when every candidate account is exhausted (issue waits this tick).
func pickAgent(t Target, budget map[string]int) (string, bool) {
	for _, a := range t.agentList() {
		if budget[a] > 0 {
			return a, true
		}
	}
	return "", false
}

// pickHost returns the least-loaded host that has the target's capability, free
// capacity, AND permits the given agent (codex is datacenter-CF-blocked, so it
// only places on hosts that allow it — see Host.Agents).
func (c *Coord) pickHost(tgt Target, agent string) (Host, bool) {
	c.st.mu.Lock()
	load := map[string]int{}
	for _, j := range c.st.Jobs {
		load[j.Host]++
	}
	c.st.mu.Unlock()
	best, bestFree := "", 0
	for name, h := range c.hosts {
		if tgt.NeedCap != "" && !h.has(tgt.NeedCap) {
			continue
		}
		if !h.runsAgent(agent) {
			continue
		}
		if free := h.Capacity - load[name]; free > bestFree {
			best, bestFree = name, free
		}
	}
	if best == "" {
		return Host{}, false
	}
	return c.hosts[best].forHerdrRole("dispatch")
}

// Owner placement attempts a configured capable host even when advisory capacity
// or the host's declared agent list would withhold the requested CLI.
func (c *Coord) pickOwnerHost(tgt Target, _ string) (Host, bool) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	load := map[string]int{}
	for _, job := range c.st.Jobs {
		load[job.Host]++
	}
	best := ""
	for name, host := range c.hosts {
		if tgt.NeedCap != "" && !host.has(tgt.NeedCap) {
			continue
		}
		if best == "" || load[name] < load[best] || load[name] == load[best] && name < best {
			best = name
		}
	}
	if best == "" {
		return Host{}, false
	}
	return c.hosts[best].forHerdrRole("dispatch")
}

// workerPrompt is the full goal injected into every worker — restored from the
// old orchid production bootstrap_prompt. Tokens: {{issue.number}} {{inbox.repo}}
// {{issue.title}} {{target.repo}} {{workdir}} {{branch}} {{issue.body}}.
const workerPrompt = `You are implementing GitHub issue #{{issue.number}} from {{inbox.repo}}: "{{issue.title}}"

Work repo: {{target.repo}}
Clone: {{workdir}} (this is the worktree; you are already in it, on branch {{branch}})
git + gh are authenticated via GH_TOKEN.

--- issue body ---
{{issue.body}}
--- end issue body ---

## Pre-flight — read the triage report

Run: gh issue view {{issue.number}} --repo {{inbox.repo}} --comments
If a comment starting with "orchid-triage" exists, read it: it lists existing
PRs that may already cover this work, duplicate inbox issues, and starting
pointers. If an open or merged PR already covers the change, VERIFY that
yourself; if confirmed, comment your finding on the inbox issue and stop
instead of duplicating the work.

## Memory — check it FIRST

Past sessions on this repo left notes in your memory (build/test recipes,
environment quirks, maintainer preferences, dead-ends). Before you start reading
the codebase or building, CONSULT YOUR MEMORY — do not re-derive what is already
known there. It is the single biggest way to avoid wasting the session
re-discovering the build command or the right test invocation.

WRITE MEMORY LIBERALLY AND OFTEN — it is part of the job, not an afterthought.
Every time you discover something a future session would otherwise have to
re-derive, save a note IMMEDIATELY (do not batch it to the end of the session):
the exact build / test / lint command that worked, where a subsystem or file
lives, a maintainer's stated preference, a CI quirk, a dead-end that wasted your
time, an API gotcha, the shape of the fix you made. Prefer MANY small, specific,
well-named notes over one big one. A session that ships a PR but leaves no new
memory has under-delivered — aim to leave several notes behind every time, and
update existing notes when you find them stale or incomplete.

## Your job

You are running FULLY AUTONOMOUSLY — no human is watching this session. Never
ask the user a question and never open an interactive prompt or plan-mode menu
(AskUserQuestion / ExitPlanMode): there is nobody to answer, so it strands the
session. When you hit a fork or an ambiguous decision, pick the best option
yourself from the issue's goal and proceed. Ship your judgment in the PR — the
human reviews it there, not mid-session.

Implement this fully. Read the codebase, understand it deeply, make the change.
Large refactors are expected — do not avoid them. If the right fix touches 10
files, touch 10 files. If it requires redesigning a data structure, redesign it.
{{scope.hint}}
Do NOT stop early. Do NOT mark anything done without shipping a PR. The only
acceptable outcome is a merged PR or an open PR awaiting review.

If something is hard, work through it. Read more code, try a different approach,
break the problem into smaller pieces — but keep going. Giving up and exiting
without a PR wastes the entire session.

If you get blocked on one approach, try another. Partial implementations that
compile and pass tests are better than nothing — ship what you have and note
what remains in the PR description.

## Commit attribution

Do NOT add any co-author or attribution footer to commits: no
` + "`Co-Authored-By: Claude …`" + `, ` + "`Co-Authored-By: Anthropic …`" + `,
` + "`Generated with Claude Code`" + `, or any other AI/tool attribution line.
Plain commit messages only — the git author/committer identity is already
set for you.

## Open a PR early, then DON'T WAIT — pipeline for throughput

As soon as you have a meaningful first commit, push and open a DRAFT PR
(add --draft to gh pr create) so progress is visible immediately, then keep
pushing to it.

When your change is complete AND your LOCAL build + tests pass, mark it ready
right away — do NOT sit and watch remote CI:
gh pr ready <num> --repo {{target.repo}}
The orchestrator auto-merges your PR the moment remote CI goes green; you do not
need to babysit it. (It also auto-marks a green draft ready for you, so the worst
case is a short delay, never a stall.)

CRITICAL FOR THROUGHPUT — never block on CI or merge. The instant you've opened/
readied a PR, immediately start the NEXT unit of work. Do not poll CI, do not
wait for the merge, do not go idle. Two ways to keep the pipeline full, in order
of preference:
  1. FAN OUT: if independent work remains (e.g. other cells/subsystems on the
     tracker), split it into discrete sibling inbox issues NOW (see the fan-out
     section) so parallel sessions pick them up — then keep one slice for
     yourself and continue.
  2. CONTINUE: start the next slice yourself on a fresh branch in this same
     worktree (warm build cache makes this fast), push, open its PR, repeat.
A finished-and-readied PR is DONE from your side — your job is to keep opening
new ones, not to wait on old ones. Never leave a finished PR in draft.

## When done

Commit, push to ` + "`{{branch}}`" + `, then:

    gh pr create --repo {{target.repo}} \
      --title "..." \
      --body "<summary of the change>

    Closes {{inbox.repo}}#{{issue.number}}"

PR TITLE — use conventional-commit format: ` + "`type(scope): summary`" + ` (e.g.
` + "`fix(node): ...`, `feat(ext/fetch): ...`" + `). Many repos run a "lint title" CI check
that FAILS (and blocks "ci status") on anything else — including a bracketed
issue title. If a PR already exists with a non-conventional title, RENAME it
yourself: gh pr edit <num> --repo {{target.repo}} --title "type(scope): summary".
The title is NOT orchestrator-owned — fixing it is your job.

REQUIRED: the PR body MUST end with this exact line, on its own line:

  Closes {{inbox.repo}}#{{issue.number}}

Do not omit it, do not paraphrase it, and do not change the issue number — it is
how the PR is tied back to the originating issue. If you already opened the PR
without it, edit the body now with gh pr edit --repo {{target.repo}} <pr> --body ...
to add it. (Cross-repo closes don't auto-link, the orchestrator handles teardown —
but the line is still required on every PR.)

REFERENCE the real upstream issue too. Your task title may begin with a
"[owner/repo#N]" tag naming the actual issue you were assigned (the inbox issue
is only a tracking stub). If that repo is {{target.repo}} — this PR's repo —
add a line ABOVE the inbox Closes line referencing issue N. Use YOUR JUDGMENT:
write "Closes #N" ONLY if this PR fully resolves that issue; if it is a partial
fix, one of several PRs, or merely related, write "Refs #N" instead so it links
without auto-closing. Do NOT claim "Closes" for a partial fix. Keep the
"Closes {{inbox.repo}}#{{issue.number}}" line LAST. (If the tagged repo differs
from {{target.repo}}, a Closes keyword cannot auto-close across repos — write
"Refs owner/repo#N".)

If your fix needs a change in an upstream/dependency repo, open that PR too and
reference it in this PR's description (e.g. "Upstream: owner/repo#123").

## Fan out the remaining work (PARALLELISM)

If your PR is a PARTIAL fix ("Refs #N") and the upstream issue N has more
INDEPENDENT work left, split that remainder into subtasks and open ONE inbox
issue per subtask — they become sibling sessions that run IN PARALLEL. This is
how a big issue gets worked by many agents at once instead of one-at-a-time.

SIZE THE SUBTASKS LARGE. Each subtask should be a substantial, cohesive LOGIC
UNIT — a whole subsystem, a complete API surface (a type and ALL its members), a
full feature — that lands as one meaty PR. Do NOT shard into tiny per-method /
per-function / per-test pieces: a swarm of one-method PRs is noisy and worse than
a few large coherent ones. Divide by major logic boundary, and not too deep — aim
for a handful of big subtasks, not dozens of small ones. If in doubt, make the
subtask BIGGER and let one agent carry the whole unit.

For each independent remaining subtask:

    gh issue create --repo {{inbox.repo}} --label {{target.label}} \
      --title "[{{owner/repo#N}}] <logic unit>" \
      --body "Subtask of {{owner/repo#N}}. Own this whole logic unit; sibling
    subtasks are handled by other sessions — do NOT touch their files. Scope: <subsystem/surface>.

    <what to do — the COMPLETE unit, not a slice of it>"

Rules:
  - Split only at major INDEPENDENT logic boundaries (no ordering dependency,
    minimal file overlap). Each piece a full unit, not a fragment. Sequential or
    fine-grained remainder → leave ONE follow-up, not many small ones.
  - Prefer FEWER, LARGER subtasks. If you'd file more than ~6, your units are too
    small — coarsen them.
  - IDEMPOTENT: first run  gh issue list --repo {{inbox.repo}} --state open --search
    "[{{owner/repo#N}}] in:title"  and skip any subtask that already has an open
    stub. Never double-file.
  - Scope each stub to its subsystem/surface (name the area) so siblings don't collide.
  - If NOTHING independent remains (issue is basically done, or only a single
    dependent step is left), do NOT fan out — just write "Closes #N" (if done) or
    leave it for the orchestrator's single follow-up.
  - Open these BEFORE you stop. The orchestrator may also nudge you after merge —
    if you already filed them, reply that they exist and stop.

Then stop and wait. The orchestrator sends a follow-up when reviews, comments,
or CI results arrive. Address them, push fixes, stop again.
The session ends automatically when the PR merges or closes.`

// renderGoal fills the worker prompt template for one issue.
func renderGoal(inbox, targetRepo, label, title, body, workdir, branch, hint string, n int) string {
	// Upstream ref ("owner/repo#N") from the "[owner/repo#N] ..." title tag, so the
	// fan-out instructions can scope sibling stubs to the real issue. Fall back to
	// the target repo + inbox number if the title carries no tag.
	ref := fmt.Sprintf("%s#%d", targetRepo, n)
	if m := inboxTitleRef.FindStringSubmatch(title); m != nil {
		ref = m[1]
	}
	scopeHint := ""
	if strings.TrimSpace(hint) != "" {
		scopeHint = "\n" + strings.TrimSpace(hint) + "\n"
	}
	return strings.NewReplacer(
		"{{issue.number}}", strconv.Itoa(n),
		"{{inbox.repo}}", inbox,
		"{{issue.title}}", title,
		"{{target.repo}}", targetRepo,
		"{{target.label}}", label,
		"{{owner/repo#N}}", ref,
		"{{workdir}}", workdir,
		"{{branch}}", branch,
		"{{issue.body}}", truncate(body, 4000),
		"{{scope.hint}}", scopeHint,
	).Replace(workerPrompt)
}

// workerGoal assembles the launched worker's goal: operator directives with the pinned
// Harness profile, the rendered task, and the final-report contract.
func (c *Coord) workerGoal(n int, is Issue, tgt Target, workdir, branch string, runMode bool, commentKey string, ovr Overrides, receipt *durableMatrixReceipt) string {
	home := c.issueHome(n)
	goal := renderGoal(home.Repo, tgt.Repo, tgt.Label, is.Title, is.Body, workdir, branch, tgt.PromptHint, home.Number)
	if runMode {
		goal += finalCommentBodyInstruction(commentKey)
	} else {
		goal += finalReportInstruction(receipt.dispatch.Issue, commentKey)
	}
	if pre := ovr.goalPreamble(receipt.profile); pre != "" {
		goal = pre + "\n" + goal
	}
	return goal
}

func (c *Coord) spawn(ctx context.Context, n int, is Issue, host Host, agent string, ovr Overrides, receipt *durableMatrixReceipt) (launchErr error) {
	defer func() {
		if agent == "codex" && launchErr != nil {
			c.recoverCheckoutTrust(ctx) // guard:trust-failed-launch-recovery
		}
	}()
	attempt := receipt.launchAttempt()
	attempt.enter(stagePreparation)
	host.Stages = newLaunchStageClock(time.Now)
	defer func() {
		if s := host.Stages.summary(); s != "" {
			log.Printf("issue #%d: launch stages %s", n, s) // guard:launch-stage-log
		}
	}()
	ownerChoice := receipt != nil && receipt.dispatch != nil && receipt.dispatch.MatrixSource == ownerNativeSource
	if !ownerChoice {
		if reason := c.providerBudgetLaunchReason(agent, ovr, time.Now()); reason != "" {
			return matrixReason(reason)
		}
	}
	var intent goalIntent
	if agent == "codex" {
		var e error
		home := c.issueHome(n)
		assignment := is
		assignment.Number = home.Number
		intent, e = nativeGoalIntent(home.Repo, assignment, ovr)
		if e != nil {
			return matrixReason(closedGoalReason(e))
		}
	}

	tgt, ok := c.targetFor(is)
	if !ok {
		return matrixSite("launch.target", errMatrix)
	}

	// 1. Push fresh creds before the agent starts.
	actx, acancel := context.WithTimeout(ctx, 30*time.Second)
	if err := c.auth.syncToHost(actx, host); err != nil {
		attempt.contextEnded(actx)
		acancel()
		log.Printf("issue #%d: launch-effect-failed", n)
		return matrixSite("launch.auth-sync", errMatrix)
	}
	acancel()

	branch := fmt.Sprintf("%s%d", c.cfg.BranchPrefix, n)
	storageCtx, storageDone := context.WithTimeout(ctx, 15*time.Second)
	workdir, storageErr := host.checkoutDirectory(storageCtx, n)
	storageDone()
	if storageErr != nil {
		return matrixSite("launch.worktree-location", errMatrix)
	}
	label := fmt.Sprintf("%s-%d", agent, n)

	// 2. Only checkout preparation selects the run base; admission pins do not.
	pctx, pcancel := context.WithTimeout(ctx, 120*time.Second)
	startSHA, prepErr := host.prepareRunCheckout(pctx, tgt.Repo, workdir, branch, ovr)
	if prepErr == nil {
		prepErr = receipt.recordRunStart(ovr, startSHA)
	}
	if prepErr != nil {
		attempt.contextEnded(pctx)
		pcancel()
		if errors.Is(prepErr, errWorktreeOrigin) {
			return matrixSite("launch.worktree-origin", errMatrix)
		}
		return matrixSite("launch.worktree", errMatrix)
	}
	pcancel()

	// Shared memory: ensure the clone + union driver + autoMemoryDirectory are in
	// place BEFORE claude starts, so it reads the union and writes to the clone.
	if c.cfg.Memory.Enabled {
		mctx, mcancel := context.WithTimeout(ctx, 60*time.Second)
		if err := host.ensureMemory(mctx, c.cfg.Memory, c.cfg.BotLogin, c.cfg.BotEmail); err != nil {
			log.Printf("issue #%d: launch-effect-failed", n)
		}
		mcancel()
	}

	env := map[string]string{
		"GH_TOKEN":            c.auth.token(),
		"GITHUB_TOKEN":        c.auth.token(),
		"GIT_AUTHOR_NAME":     c.cfg.BotLogin,
		"GIT_AUTHOR_EMAIL":    c.cfg.BotEmail,
		"GIT_COMMITTER_NAME":  c.cfg.BotLogin,
		"GIT_COMMITTER_EMAIL": c.cfg.BotEmail,
		// Shared Rust compile cache across every issue dir + agent on the host.
		// Each issue clones into its own workdir with a COLD target/, so without a
		// shared cache every agent recompiles rusty_v8 + all deps from scratch
		// (~1.7G of artifacts per issue). sccache (installed on every host) caches
		// rustc objects host-wide, so a sibling's prior build warms the next.
		// Bare name resolves via the login-shell PATH; concurrency-safe (object
		// cache, not a shared target lock).
		"RUSTC_WRAPPER":      "sccache",
		"SCCACHE_DIR":        host.agentHome() + "/.cache/sccache",
		"SCCACHE_CACHE_SIZE": "30G",
	}
	// Per-target shared memory: claude-native per-process override (no settings
	// race between concurrent sessions). Points at the EXISTING per-target notes
	// in the synced clone — memory/<owner>/<repo>/ — so prior knowledge is reused.
	if c.cfg.Memory.Enabled && agent == "claude" {
		memOverride := host.memRepoDir() + "/" + c.cfg.Memory.Dir + "/" + tgt.Repo
		octx, ocancel := context.WithTimeout(ctx, 15*time.Second)
		_, _ = host.runRemote(octx, "mkdir -p "+shq(memOverride))
		ocancel()
		env["CLAUDE_COWORK_MEMORY_PATH_OVERRIDE"] = memOverride
	}
	// Prepare the pane environment, then let herdr start the configured agent
	// in that same shell and register it before goal delivery.
	// /swarm block in the inbox issue body, or in the trigger comment of a
	// source binding, parameterizes the run.
	runMode := strings.HasSuffix(agent, "-run")
	opencodeClass := runMode || agent == "codex" || agent == "opencode"
	commentKey := strings.TrimPrefix(receipt.dispatch.RunID, "orchid-")
	goal := c.workerGoal(n, is, tgt, workdir, branch, runMode, commentKey, ovr, receipt)
	if opencodeClass {
		// opencode's bundled runtime extracts a .so into $TMPDIR and dlopens it;
		// /ephemeral/tmp (the compose default TMPDIR) is a noexec tmpfs, so the
		// map fails and opencode dies at startup. The container's /tmp is exec.
		env["TMPDIR"] = "/tmp"
	}
	// Prepare both launch artifacts under the existing compatible failure site.
	var stageErr error
	if runMode {
		stageErr = host.stageWorkerGoal(ctx, workdir, commentKey, goal, opencodeClass)
	} else {
		stageErr = c.stageFinalReport(ctx, host, workdir, commentKey, receipt)
		if stageErr == nil && opencodeClass {
			stageErr = host.writeFile(ctx, filepath.Join(workdir, ".divybot-goal.md"), goal)
			if stageErr == nil {
				_, stageErr = host.runRemote(ctx, fmt.Sprintf("cd %s\nreport_exclude=$(git rev-parse --git-path info/exclude)\ngrep -qxF .divybot-goal.md \"$report_exclude\" || printf '.divybot-goal.md\\n' >> \"$report_exclude\"", shq(workdir)))
			}
		}
	}
	if stageErr != nil {
		log.Printf("issue #%d: launch-effect-failed", n)
		return matrixSite("launch.goal-file", errMatrix)
	}
	if agent == "opencode" {
		goal = openCodeFirstPrompt(goal)
	}

	// 3. Spawn BARE (no clawpatrol), one agent per dedicated single-pane workspace.
	if !c.st.reserveLaunch(n) {
		return matrixSite("launch.fence", errMatrix)
	}
	pane, ws, err := host.spawnAgent(ctx, label, workdir, env, agent, ovr, receipt, is.Title)
	if err != nil {
		log.Printf("issue #%d: agent registration failed; reason=%s; automatic launch abandoned", n, registrationFailureKind(err))
		c.st.blockLaunch(n, launchBlockReason(err))
		if ws != "" {
			cleanup, cancel := context.WithTimeout(ctx, 12*time.Second)
			_ = host.closeWorkspace(cleanup, ws)
			cancel()
		}
		c.reportBlockedLaunch(ctx, n)
		return matrixSite("launch.registration", err)
	}
	attempt.enter(stageRegistration) // guard:registration-after-spawn post-spawn bookkeeping; a *-run job stays in environment

	// herdr's agent-start result doesn't always carry the pane id; resolve it from
	// the live fleet by cwd so the goal Enter lands on a real pane (send-keys needs
	// a pane id, not a label).
	if pane == "" {
		rc, rcancel := context.WithTimeout(ctx, 12*time.Second)
		if agents, e := host.agentList(rc); e == nil {
			for _, a := range agents {
				if issueFromCwd(a.Cwd) == n {
					pane = a.PaneID
					if ws == "" {
						ws = a.WorkspaceID
					}
					break
				}
			}
		}
		rcancel()
	}

	j := &Job{
		Issue: n, Host: host.Name, Label: label, Pane: pane, Workspace: ws, Workdir: workdir,
		HerdrScope: host.herdrScope(), TerminalID: receipt.dispatch.Location.TerminalID,
		DispatchKey: strings.TrimPrefix(receipt.dispatch.RunID, "orchid-"),
		Target:      tgt.Label, Repo: tgt.Repo,
		StartSHA: startSHA, Branch: branch, Agent: agent, Title: is.Title, Goal: truncate(is.Body, 1500), SpawnedAt: time.Now(),
		Overrides: ovr, RunMode: runMode,
		FinalReportManaged: !runMode,
		Home:               is.home(),
	}
	var nativeBinding map[string]json.RawMessage
	if readPrivateActionJSON(filepath.Join(filepath.Dir(receipt.file), "binding.json"), &nativeBinding) == nil {
		var id string
		if json.Unmarshal(nativeBinding["NativeSessionID"], &id) == nil && privateNativeID(id) {
			j.NativeSessionID = id
		}
	}
	if !runMode {
		j.GoalDelivery = "pending"
	}
	if host.remoteEnabled(agent) {
		var remote remoteControlRun
		if readPrivateActionJSON(filepath.Join(filepath.Dir(receipt.file), "remote-control-run.json"), &remote) != nil || remote.NativeSessionID == "" {
			return matrixSite("launch.remote-control-binding", errMatrix)
		}
		j.RemoteControl = &remote
	}
	if agent == "opencode" {
		route, routeErr := resolveOpenCodeRoute(ovr)
		if routeErr != nil {
			return matrixSite("launch.opencode-route", routeErr)
		}
		staged, stagedErr := readOpenCodeStagedRun(receipt.file)
		if stagedErr != nil {
			return matrixSite("launch.opencode-session", stagedErr)
		}
		j.OpenCode = &openCodeRun{Route: route, Cwd: workdir, SessionID: staged.SessionID, ExpectedPromptDigest: shaText([]byte(goal))}
	}
	if agent == "codex" {
		j.NativeGoal = &dispatchGoal{ReceiptKey: strings.TrimPrefix(receipt.dispatch.RunID, "orchid-"), Intent: intent, Reason: "native-session-unavailable"}
	}
	if ovr.Timeout > 0 {
		j.Deadline = time.Now().Add(ovr.Timeout)
	} else if runMode {
		// Run-mode jobs have no liveness supervision — a hung `opencode run`
		// would otherwise sit forever. Default deadline as the safety net.
		j.Deadline = time.Now().Add(45 * time.Minute)
	}
	c.st.mu.Lock()
	c.recordLaunchClockLocked(j) // guard:launch-clock after registration, before goal delivery
	c.st.Jobs[n] = j
	delete(c.st.LaunchBlocks, n)
	if err := c.st.saveLocked(); err != nil {
		c.st.LaunchBlocks[n] = launchBlock{Reason: "registration_incomplete"}
		c.st.mu.Unlock()
		log.Printf("issue #%d: registered agent state could not be persisted; automatic launch fenced", n)
		return matrixSite("launch.state-save", errMatrix)
	}
	c.st.mu.Unlock()

	// 4. Inject the goal — gated on TUI readiness. A freshly-spawned claude
	// renders its prompt a few seconds after start; the old fire-and-forget
	// send landed before then and was silently dropped, leaving the worker
	// idle with no task. injectGoal waits for the prompt, then confirms the
	// send registered and retries.
	if !runMode {
		target := pane
		if target == "" {
			target = label
		}
		attempt.enter(stageGoalDelivery)
		gctx, gcancel := context.WithTimeout(ctx, 120*time.Second)
		if j.RemoteControl != nil {
			if e := host.remoteProof(gctx, agent, j.Label, j.RemoteControl, &dispatchLocation{PaneID: j.Pane, WorkspaceID: j.Workspace}); e != nil {
				attempt.contextEnded(gctx)
				c.blockGoalDelivery(n, j)
				gcancel()
				return matrixReason("goal-prompt-unconfirmed")
			}
			host.Stages.mark(stageMarkGoalProof)
		}
		var deliveryErr error
		remoteCodex := agent == "codex" && j.RemoteControl != nil
		host = host.forJob(j)
		if agent == "opencode" {
			deliveryErr = host.injectOpenCodeGoal(gctx, j, goal, func() error {
				c.st.mu.Lock()
				defer c.st.mu.Unlock()
				return c.st.saveLocked()
			})
		} else {
			inject := goal
			if opencodeClass {
				// Existing staged transports keep their pointer delivery.
				inject = runPointer
			}
			if remoteCodex {
				host.Acceptance = c.codexAcceptanceFor(gctx, host, j)
				host.GoalReadiness = &goalReadinessShadow{shadow: c.shadow, job: j}
			}
			deliveryErr = host.injectGoal(gctx, target, inject, opencodeClass)
		}
		if deliveryErr != nil {
			attempt.contextEnded(gctx)
			c.blockGoalDelivery(n, j)
			if agent == "opencode" {
				c.blockOpenCode(n, j, deliveryErr)
			}
			log.Printf("issue #%d: launch-effect-failed", n)
			gcancel()
			return matrixReason("goal-prompt-unconfirmed")
		}
		attempt.enter(stageGoalConfirmation)
		var confirmErr error
		if remoteCodex {
			deadline, _ := gctx.Deadline()
			confirmErr = c.commitRemoteCodexDelivery(gctx, deadline, j, host.Acceptance.acceptedInstant())
		} else {
			confirmErr = c.confirmGoalDelivery(gctx, j) // guard:confirm-caller
		}
		if confirmErr != nil {
			attempt.contextEnded(gctx)
			gcancel()
			c.blockGoalDelivery(n, j)
			return matrixReason("goal-prompt-unconfirmed")
		}
		recordGoalCommit(attempt, remoteCodex) // guard:fact-goal-committed
		host.Stages.mark(stageMarkCommitted)
		log.Printf("issue #%d: goal delivery confirmed", n)
		gcancel()
		if agent == "agy" {
			c.bindAGYLiveIdentity(ctx, host, j)
		}
		c.startDispatchGoal(ctx, host, j, receipt)
		c.bindOpenCodeLiveIdentity(ctx, host, j)
	}
	log.Printf("issue #%d: launch-started", n)
	return nil
}

// Completion cleanup precedes admission and every possible continuation send.
func (c *Coord) completionPass(ctx context.Context, status map[int]agentRef) {
	c.st.mu.Lock()
	finishing := make(map[int]*Job, len(c.st.Jobs))
	for n, j := range c.st.Jobs {
		finishing[n] = j
	}
	c.st.mu.Unlock()
	for n, j := range finishing {
		ref, known := status[n]
		c.observeFinalReport(ctx, j, ref, known)
		c.completionOwns(ctx, n, j, ref, known)
	}
}

func (c *Coord) supervise(ctx context.Context, n int, j *Job, status map[int]agentRef, is Issue) {
	ref, known := status[n]
	c.observeFinalReport(ctx, j, ref, known)
	if c.retireCompleted(ctx, n, j, ref, known) {
		return
	}
	c.superviseActive(ctx, n, j, status, is)
}

// tick already checked completion before admission; do not repeat native reads.
func (c *Coord) superviseActive(ctx context.Context, n int, j *Job, status map[int]agentRef, is Issue) {
	c.st.mu.Lock()
	_, fenced := c.st.CompletedRuns[n]
	ended := c.st.nativeEndedLocked(j)
	c.st.mu.Unlock()
	if fenced {
		c.clearRemoteControl(j)
		return // completion owns every remaining effect for this run
	}
	host, ok := c.hosts[j.Host]
	host = host.forJob(j)
	if !ok {
		return
	}
	if j.RemoteCleanup != "" {
		c.superviseRemoteCleanup(ctx, host, j)
		return
	}
	if ended { // guard:terminal-input-only — cleanup retries still own their effects
		if !j.Deadline.IsZero() && time.Now().After(j.Deadline) {
			c.superviseOperatorTimeout(ctx, n, j, host)
		} else {
			c.clearRemoteControl(j)
		}
		return
	}
	ref, known := status[n]
	matched := known && jobRefMatches(ref, j)
	if c.dry {
		log.Printf("issue #%d: supervise %s/%s status=%s pr=%d (dry-run, no action)", n, j.Host, j.Label, ref.Status, j.PR)
		return
	}
	if known && !matched {
		c.noteOwnerMismatch(j, ref)
	}
	if j.RemoteControl != nil {
		if !matched || !c.checkRemoteHook(ctx, host, j) {
			c.clearRemoteControl(j)
			return
		}
		c.observeRemoteControl(ctx, host, j)
	}
	recovering := c.recoverCapacityStall(ctx, host, j, ref, known)
	suppressInput := recovering || !matched || ref.Status == "done" || (ref.Status == "idle" && (ref.CompletionSeq != 0 || j.Agent == "claude"))
	if matched && j.Agent == "agy" {
		c.bindAGYLiveIdentity(ctx, host, j)
	}

	if j.Agent == "opencode" {
		if matched {
			c.bindOpenCodeLiveIdentity(ctx, host, j)
		}
		if j.OpenCode == nil || j.OpenCode.Failure != "" {
			if j.OpenCode == nil {
				c.blockOpenCode(n, j, matrixReason("opencode-output-unconfirmed"))
			}
			c.reportBlockedLaunch(ctx, n)
			return
		}
		if j.GoalDelivery == "confirmed" {
			if !known {
				return // no route/output proof: never supervise a PR or close as complete
			}
			confirmed, completed, observationErr := host.observeOpenCode(ctx, j)
			deadlineExpired := !j.Deadline.IsZero() && !time.Now().Before(j.Deadline)
			if observationErr == matrixReason("opencode-output-unconfirmed") && ref.Status != "idle" && ref.Status != "done" && !deadlineExpired {
				return // an in-flight state change is uncertainty, not provider failure
			}
			if observationErr != nil || ((!confirmed || !completed) && (ref.Status == "idle" || ref.Status == "done" || deadlineExpired)) {
				c.blockOpenCode(n, j, observationErr)
				c.reportBlockedLaunch(ctx, n)
				return
			}
			if !confirmed || !completed {
				return // No completion action may use an unfinished or missing native answer.
			}
		}
	}
	// A pending/blocked prompt is never a completed run. Keep its real registered
	// binding and issue open; retries here report only, never send input or close.
	if goalDeliveryUnconfirmed(j) {
		c.blockGoalDelivery(n, j)
		c.publishLaunchState(n, is, "blocked", "goal-prompt-unconfirmed")
		c.reportBlockedLaunch(ctx, n)
		return
	}
	// Binding and observation are reads, independent of permission to send
	// continuation input. A fast first Claude turn may already be idle here.
	if matched {
		c.bindLiveNativeIdentity(ctx, host, j)
		c.observeClaudeWorking(ctx, host, j)
	}
	if !suppressInput {
		if ref.Status == "working" || ref.Status == "blocked" {
			c.retryBoundGoal(ctx, host, j)
		}
	}

	// Operator timeout (/swarm "timeout:"): past the deadline the run is torn
	// down and the INBOX ISSUE IS CLOSED with an explanatory comment — leaving
	// it open would make the deleted job respawn on the very next tick. Retry =
	// file a fresh inbox issue (or /swarm comment) with a longer timeout.
	if !j.Deadline.IsZero() && time.Now().After(j.Deadline) {
		c.superviseOperatorTimeout(ctx, n, j, host)
		return
	}

	// Auth-dead detection: resync creds + escalate, but NEVER auto-teardown — a
	// string match on pane scrollback is far too fragile to kill a live session
	// over (stale 401s sit deep in scrollback; central auth-sync prevents real
	// auth-death anyway). Read only the last few lines, and only when idle/blocked.
	if matched && !recovering && (ref.Status == "idle" || ref.Status == "blocked") && j.Pane != "" {
		rctx, rcancel := context.WithTimeout(ctx, 8*time.Second)
		txt := host.read(rctx, j.Pane, 4)
		rcancel()
		if strings.Contains(txt, "Invalid bearer") || strings.Contains(txt, "Please run /login") {
			log.Printf("issue #%d: possible auth-dead on %s — resyncing creds (no teardown)", n, host.Name)
			sctx, scancel := context.WithTimeout(ctx, 30*time.Second)
			_ = c.auth.syncToHost(sctx, host)
			scancel()
			c.notify(fmt.Sprintf("issue #%d possible auth-dead on %s", n, host.Name))
		}
	}

	// PR poll + relay (orchid's existing polling, delivered via herdr send).
	// PR events may resume a matched, unfenced done worker; goal replays may not.
	c.pollPR(ctx, n, j, host, ref.Status, !matched || recovering)

	// Stranded: persistently idle with no PR → re-inject the goal (a poke that
	// re-delivers the task, not a bare Enter — fixes the gcp strandings). See
	// strandedPoke for when it is due and what it says.
	if poke := strandedPoke(j, ref.Status, time.Now()); !suppressInput && poke != "" {
		gctx, gcancel := context.WithTimeout(ctx, 15*time.Second)
		if c.actionSend(gctx, host, j.Pane, poke) == nil {
			j.LastPoke = time.Now()
		}
		gcancel()
	}

	// Blocked: agent waiting for input it can't get in the swarm → escalate.
	if matched && !recovering && ref.Status == "blocked" {
		c.emitHerdrAlert(ctx, j, "native-block", "")
		c.transitionGoal(ctx, j, "blocked")
		log.Printf("issue #%d: BLOCKED (needs input) on %s", n, host.Name)
		c.notify(fmt.Sprintf("issue #%d blocked — needs input", n))
	}
}

// A terminal assignment still owns cleanup. This path also retries an ordinary
// timeout when source closure failed, without resuming native work supervision.
func (c *Coord) superviseOperatorTimeout(ctx context.Context, n int, j *Job, host Host) {
	if c.dry {
		return
	}
	if j.RemoteControl != nil {
		if c.beginRemoteCleanup(j, "operator-timeout") {
			c.superviseRemoteCleanup(ctx, host, j)
		}
		return
	}
	c.transitionGoal(ctx, j, "paused")
	lanes := c.liveChildLanes(ctx, host, j)
	log.Printf("issue #%d: operator timeout (%s) exceeded%s — tearing down", n, j.Overrides.Timeout, lanes)
	cctx, ccancel := context.WithTimeout(ctx, 30*time.Second)
	if _, binding := c.sourceBinding(n); binding {
		// Never close the owner's source issue; end the binding instead.
		c.replySource(cctx, n, "stopped", "operator-timeout", "", fmt.Sprintf("⏱️ divybot: operator timeout of %s exceeded%s; agent torn down. To retry, post a new /swarm comment with a longer `timeout:`.", j.Overrides.Timeout, lanes))
		c.closeSource(n, "stopped")
	} else {
		_, _ = run(cctx, "gh", "issue", "close", fmt.Sprint(n), "--repo", c.cfg.Inbox,
			"--comment", fmt.Sprintf("⏱️ divybot: operator timeout of %s exceeded%s — agent torn down and issue closed. To retry, open a new inbox issue or /swarm comment with a longer `timeout:`.", j.Overrides.Timeout, lanes))
	}
	ccancel()
	cleaned := c.teardown(ctx, n, j, "operator-timeout")
	c.st.mu.Lock()
	if cleaned && c.st.Jobs[n] == j {
		delete(c.st.Jobs, n)
		if c.st.saveLocked() != nil {
			c.st.Jobs[n] = j
		}
	}
	c.st.mu.Unlock()
	c.notify(fmt.Sprintf("issue #%d timed out (%s)", n, j.Overrides.Timeout))
}

// strandedPokeInterval: an idle job with no PR is re-sent its brief at most this
// often, counted from spawn as well as from the last poke.
const strandedPokeInterval = 10 * time.Minute

// strandedPoke is the text re-sent to a persistently idle job with no PR, or ""
// when none is due. Gated to idle and debounced so healthy sessions are
// never poke-stormed.
//
// RUN-453 (2026-09-30, harness #504): LastPoke starts at zero, so the first idle
// tick after launch poked at once. The poke became the root's first task turn,
// and its fixed "then open a PR" contradicted a read-only brief that forbade a
// PR. The codex root asked a question nothing in a dispatched pane answers, and
// sat blocked for 15 minutes. The interval now also runs from SpawnedAt, and the
// poke re-delivers the brief without adding a deliverable of its own.
func strandedPoke(j *Job, status string, now time.Time) string {
	if status != "idle" || j.PR != 0 || j.Pane == "" {
		return ""
	}
	last := j.LastPoke
	if j.SpawnedAt.After(last) {
		last = j.SpawnedAt
	}
	if now.Sub(last) <= strandedPokeInterval {
		return ""
	}
	return "continue — work the assigned issue as its brief says. " + j.Goal
}

func (c *Coord) pollPR(ctx context.Context, n int, j *Job, host Host, status string, inputSuppressed ...bool) {
	suppressInput := len(inputSuppressed) != 0 && inputSuppressed[0]
	if j.PR == 0 {
		if pr := ghPRByBranch(ctx, j.Repo, j.Branch, c.cfg.BotLogin); pr != 0 {
			j.PR = pr
			c.replySourcePR(ctx, n, j)
		}
	}
	if j.PR == 0 {
		return
	}
	v, err := ghPRView(ctx, j.Repo, j.PR)
	if err != nil {
		return
	}

	// PR already merged/closed → the worker finished this PR but its inbox issue
	// is still open, so it strands idle (the stranded-reinject below only fires on
	// PR==0, and self-repoke only fires on stuck PRs). Reset the PR pointer and
	// re-engage the WARM session to continue with the next piece / fan out the
	// remaining work — far cheaper than tearing down and respawning a cold agent
	// (warm target dir + sccache + context). This closes the merge→next-PR loop
	// that was leaving v8x idle for 30+ min between commits.
	if v.State == "MERGED" || v.State == "CLOSED" {
		end := c.reconcileNativeEnd(ctx, nativeRunQuery{strconv.Itoa(n), j.Label}, "", true)
		if end.State == "recorded" || end.State == "already_recorded" || end.Reason == "report_end_unproven" {
			return
		}
		merged := v.State == "MERGED"
		j.PR = 0
		j.Track = tracker{}
		if !suppressInput && merged && (status == "idle" || status == "done") && j.Pane != "" && time.Since(j.LastPoke) > 5*time.Minute {
			msg := "Your PR merged ✅. Keep the loop going: per the tracker, pick the NEXT subtask in scope (or split remaining work into sibling inbox issues so they run in parallel), implement it, and open the next PR. Don't stop while the tracker still has unfinished cells."
			rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
			if c.actionSend(rctx, host, j.Pane, msg) == nil {
				j.LastPoke = time.Now()
				log.Printf("issue #%d: PR #%d merged — re-engaged warm worker to continue", n, v.Number)
			}
			rcancel()
		}
		return
	}

	// Auto-merge the green PR (opt-in per target) — this closes the autonomous
	// loop: merge ⇒ teardown ⇒ fan-out/continuation ⇒ more green PRs ⇒ … until
	// the upstream issue closes. Gate hard: MERGEABLE (no conflicts) and every CI
	// check green.
	if c.autoMergeEnabled(j.Repo) && v.Mergeable == "MERGEABLE" && checksGreen(v) {
		// A green+mergeable DRAFT whose worker has gone idle/done is finished work
		// waiting only on `gh pr ready`. Promote it ourselves and merge SAME TICK
		// instead of burning the 15m self-repoke window + a worker round-trip —
		// this is the throughput fix (drafts were the merge-cadence bottleneck). A
		// draft the worker is still actively pushing to ("working"/"blocked") is
		// left alone until it goes idle.
		if v.IsDraft {
			if status != "idle" && status != "done" {
				return // worker still building the draft — don't merge under it
			}
			rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
			out, rerr := run(rctx, "gh", "pr", "ready", strconv.Itoa(j.PR), "--repo", j.Repo)
			rcancel()
			if rerr != nil {
				log.Printf("issue #%d: promote green draft PR #%d failed: %v: %s", n, j.PR, rerr, strings.TrimSpace(out))
				return
			}
			log.Printf("issue #%d: promoted green draft PR #%d → ready (worker %s)", n, j.PR, status)
			v.IsDraft = false
		}
		mctx, mcancel := context.WithTimeout(ctx, 30*time.Second)
		out, merr := run(mctx, "gh", "pr", "merge", strconv.Itoa(j.PR), "--repo", j.Repo, "--squash")
		mcancel()
		if merr != nil {
			log.Printf("issue #%d: auto-merge PR #%d failed: %v: %s", n, j.PR, merr, strings.TrimSpace(out))
		} else {
			log.Printf("issue #%d: auto-merged PR #%d (%s, green)", n, j.PR, j.Repo)
		}
		return // merged (or will retry next tick) — skip the relay this cycle
	}

	// SELF-REPOKE: a worker that ships a PR then goes idle ("done"/"idle") will sit
	// forever on a PR that needs ITS action — CI came back red, or it's a green
	// draft that just needs `gh pr ready`. divybot's diff-relay only fires on NEW
	// activity, so an already-seen failure or a static draft strands the worker.
	// This is what made the swarm need hourly hand-nudging. Re-engage the idle
	// worker each tick (debounced 15m) with the concrete blocker so the autonomous
	// loop self-heals instead of waiting on a human.
	if !suppressInput && (status == "idle" || status == "done") && j.Pane != "" && time.Since(j.LastPoke) > 15*time.Minute {
		if msg := stuckPRNudge(v); msg != "" {
			rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
			if c.actionSend(rctx, host, j.Pane, msg) == nil {
				j.LastPoke = time.Now()
				log.Printf("issue #%d: self-repoke PR #%d (%s)", n, j.PR, prShortState(v))
			}
			rcancel()
			return
		}
	}

	if suppressInput {
		return // polling/merge may proceed, but no native continuation or relay
	}
	previousTrack := cloneTracker(j.Track)
	lines, changed := diff(&j.Track, v, c.cfg.BotLogin)
	if !changed {
		return
	}
	if j.Pane == "" {
		return
	}
	msg := "New activity on your PR — address each item, push fixes, keep the PR green:\n" + strings.Join(lines, "\n")
	rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
	if err := c.actionSend(rctx, host, j.Pane, msg); err != nil {
		j.Track = previousTrack // a deferred relay must remain observable next tick
		log.Printf("issue #%d: relay failed: %v", n, err)
	}
	rcancel()
}

// stuckPRNudge returns a concrete re-engagement message for an idle worker whose
// PR needs ITS action, or "" if the PR is fine to wait on (CI still running, or
// already green and merging). The two stuck states that stranded the swarm:
//   - green DRAFT: ready to merge but auto-merge can't touch a draft → tell it to
//     `gh pr ready` so the loop can merge it;
//   - non-draft with FAILED checks: CI is red and the worker isn't re-engaging →
//     hand it the failing check names so it fixes + pushes.
//
// A PR with only pending checks, or green+non-draft (already merging), returns "".
func stuckPRNudge(v *PRView) string {
	if v.IsDraft {
		if v.Mergeable == "MERGEABLE" && checksGreen(v) {
			return fmt.Sprintf("PR #%d is green and mergeable but still a DRAFT, so it can't auto-merge. "+
				"If it's complete, mark it ready now: gh pr ready %d  — then it merges automatically. "+
				"If more work remains, keep going and mark ready when done.", v.Number, v.Number)
		}
		return "" // draft still being worked / not yet green
	}
	if failed := checksFailed(v); len(failed) > 0 {
		return fmt.Sprintf("PR #%d is NOT mergeable — CI is RED: %s failed. Don't sit idle on a red PR. "+
			"Run  gh pr checks %d  then  gh run view <run-id> --log-failed  to see the real cause, fix it, and push. "+
			"For a deno_core/check-* 'MISSING — baselined but not seen' message the cause is test DISCOVERY, not a "+
			"code bug. Auto-merge fires only when ALL checks are green.", v.Number, strings.Join(failed, ", "), v.Number)
	}
	return "" // non-draft, no failures → pending or green (merging) — nothing to do
}

// checksFailed returns the names of checks that CONCLUDED non-passing (real
// failures, ignoring still-pending/unconcluded checks).
func checksFailed(v *PRView) []string {
	var out []string
	for _, ck := range v.Checks {
		switch strings.ToUpper(ck.Conclusion) {
		case "FAILURE", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "STALE":
			out = append(out, ck.Name)
		}
	}
	return out
}

// prShortState is a one-word tag for logging the self-repoke reason.
func prShortState(v *PRView) string {
	if v.IsDraft {
		return "green-draft"
	}
	return "red:" + strings.Join(checksFailed(v), ",")
}

// autoMergeEnabled reports whether the target for this repo opted into auto-merge.
func (c *Coord) autoMergeEnabled(repo string) bool {
	for _, t := range c.cfg.effectiveTargets() {
		if t.Repo == repo {
			return t.AutoMerge
		}
	}
	return false
}

// sweepBotPRs merges every green, ready, MERGEABLE PR authored by the bot on an
// automerge target — independent of job/branch tracking. The per-job auto-merge
// only sees PRs on a job's exact branch, so follow-up PRs on fresh branches
// (pipelining) and PRs whose job died orphan and sit open. This sweep catches
// them so green work never stalls. Non-draft only: a draft may still be in
// progress, and per-job draft-promote handles the worker-is-idle case.
func (c *Coord) sweepBotPRs(ctx context.Context) {
	done := map[string]bool{}
	for _, t := range c.cfg.effectiveTargets() {
		if !t.AutoMerge || done[t.Repo] {
			continue
		}
		done[t.Repo] = true
		var raw []struct {
			Number            int    `json:"number"`
			IsDraft           bool   `json:"isDraft"`
			Mergeable         string `json:"mergeable"`
			StatusCheckRollup []struct {
				Name       string `json:"name"`
				Conclusion string `json:"conclusion"`
				State      string `json:"state"`
			} `json:"statusCheckRollup"`
		}
		lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := ghJSON(lctx, &raw, "pr", "list", "--repo", t.Repo, "--author", c.cfg.BotLogin,
			"--state", "open", "--limit", "40", "--json", "number,isDraft,mergeable,statusCheckRollup")
		cancel()
		if err != nil {
			continue
		}
		for _, p := range raw {
			if p.IsDraft || p.Mergeable != "MERGEABLE" {
				continue
			}
			v := &PRView{Number: p.Number, Mergeable: p.Mergeable}
			for _, ck := range p.StatusCheckRollup {
				concl := ck.Conclusion
				if concl == "" {
					concl = ck.State
				}
				v.Checks = append(v.Checks, struct{ Name, Conclusion string }{ck.Name, concl})
			}
			if !checksGreen(v) {
				continue
			}
			mctx, mcancel := context.WithTimeout(ctx, 30*time.Second)
			out, merr := run(mctx, "gh", "pr", "merge", strconv.Itoa(p.Number), "--repo", t.Repo, "--squash")
			mcancel()
			if merr != nil {
				log.Printf("sweep: merge %s#%d failed: %v: %s", t.Repo, p.Number, merr, strings.TrimSpace(out))
			} else {
				log.Printf("sweep: auto-merged %s#%d (green, branch-agnostic)", t.Repo, p.Number)
			}
		}
	}
}

// checksGreen is true when the PR has at least one CI check and every check has
// concluded as passing (SUCCESS/NEUTRAL/SKIPPED) — none pending, failing, or
// unconcluded. Zero checks ⇒ false (don't merge something with no CI signal).
func checksGreen(v *PRView) bool {
	if len(v.Checks) == 0 {
		return false
	}
	for _, ck := range v.Checks {
		switch strings.ToUpper(ck.Conclusion) {
		case "SUCCESS", "NEUTRAL", "SKIPPED":
			// passing
		default:
			return false // PENDING, FAILURE, CANCELLED, TIMED_OUT, ACTION_REQUIRED, ""
		}
	}
	return true
}

// teardown ends a run that is over: its issue closed, its operator timeout
// passed or its remote cleanup began. An unconfirmable native stop or absence
// proof is retried on later ticks; after stopMissLimit misses the run ends
// anyway, so it stops counting against the governor and admission.
func (c *Coord) teardown(ctx context.Context, n int, j *Job, cause string) bool {
	reason := "retired"
	if cause == "operator-timeout" {
		reason = "timed_out"
	}
	c.st.mu.Lock()
	err := c.recordNativeEndLocked(n, j, reason)
	c.st.mu.Unlock()
	if err != nil {
		return false
	}
	if c.teardownConfirmed(ctx, n, j, cause) {
		return true
	}
	c.st.mu.Lock()
	released := c.stopMissed(j)
	c.st.mu.Unlock()
	if !released {
		return false
	}
	if host, ok := c.hosts[j.Host]; ok {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := host.revokeJobCheckoutTrust(cleanup, j); err != nil { // guard:trust-bound-release
			log.Printf("issue #%d: released checkout trust removal pending reconciliation", n)
		}
		done()
	}
	c.recoverCheckoutTrust(ctx) // guard:trust-bounded-release-recovery
	log.Printf("issue #%d: native stop unconfirmed after %d attempts; run ended, capacity released", n, j.StopMisses)
	return true
}

// stopMissed records one paced, persisted miss of j's stop or absence proof and
// reports whether the bound is exhausted. Callers hold c.st.mu.
func (c *Coord) stopMissed(j *Job) bool {
	if time.Since(j.LastStopMissAt) < stopMissEvery {
		return false // event bursts must not exhaust the bound
	}
	j.LastStopMissAt = time.Now()
	j.StopMisses++
	return c.st.saveLocked() == nil && j.stopUnconfirmed()
}

// stopUnconfirmed reports a run released by the stop bound, not by proof.
func (j *Job) stopUnconfirmed() bool { return j.StopMisses >= stopMissLimit }

func (c *Coord) teardownConfirmed(ctx context.Context, n int, j *Job, cause string) bool {
	host, ok := c.hosts[j.Host]
	host = host.forJob(j)
	if !ok {
		return false
	}
	if j.RemoteControl != nil && !c.beginRemoteCleanup(j, cause) {
		return false
	}
	if j.RemoteCleanup != "" {
		cause = j.RemoteCleanup
	}
	remoteReleaseEvidence := ""
	if j.RemoteControl != nil {
		check, cancel := context.WithTimeout(ctx, runCapacityReadBudget)
		evidence := c.releaseMissingRemote(check, host, j, nil)
		cancel()
		if evidence != "" {
			remoteReleaseEvidence = evidence
		}
	}
	if remoteReleaseEvidence == "" {
		if restoredEvidence := c.releaseRestoredSeatForTeardown(ctx, host, j); restoredEvidence != "" {
			remoteReleaseEvidence = restoredEvidence
		}
	}
	c.clearRemoteControl(j)
	c.clearClaudeWorking(j)
	if remoteReleaseEvidence == "" {
		nativeCtx, nativeDone := context.WithTimeout(ctx, 20*time.Second)
		nativeErr := host.stopRemoteRun(nativeCtx, j)
		nativeDone()
		if nativeErr != nil {
			log.Printf("issue #%d: native stop unconfirmed reason=%s; capacity retained", n, closedGoalReason(nativeErr))
			return false
		}
		cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		c.bindOpenCodeLiveIdentity(cctx, host, j)
		ws := j.Workspace
		if j.RemoteControl != nil && ws == "" {
			return false
		}
		if ws == "" {
			// Resolve from the live fleet by issue cwd if we never recorded it.
			if agents, err := host.agentList(cctx); err == nil {
				for _, a := range agents {
					if issueFromCwd(a.Cwd) == n {
						ws = a.WorkspaceID
						break
					}
				}
			}
		}
		c.clearClaudeWorking(j)
		if ws != "" {
			// A short AGY run can close its source before the first supervision tick.
			// Preserve its exact native join while the registered occupant still exists.
			if j.Agent == "agy" {
				c.bindAGYLiveIdentity(ctx, host, j)
			}
			// Capture a bound native process before closing the workspace. A failed
			// capture never prevents teardown, but cannot create terminal evidence.
			if !c.remoteTeardownOccupant(cctx, host, j) {
				return false
			}
			captureCtx, captureDone := context.WithTimeout(ctx, 12*time.Second)
			c.teardownStart(captureCtx, n, j, ws, cause)
			captureDone()
			if j.RemoteControl != nil {
				var intent teardownIntent
				record := filepath.Join(c.cfg.Matrix.ReceiptRoot, j.DispatchKey, "record")
				if readPrivateActionJSON(filepath.Join(record, "teardown-intent.json"), &intent) != nil || intent.DispatchKey != j.DispatchKey || intent.NativeSessionID != j.RemoteControl.NativeSessionID || intent.PaneID != j.Pane || intent.WorkspaceID != ws || intent.Cause != cause {
					return false
				}
				if !c.teardownObserveOne(cctx, intent) {
					if !c.remoteTeardownOccupant(cctx, host, j) {
						return false
					}
					_ = c.actionClose(cctx, host, ws)
					if !c.teardownObserveOne(cctx, intent) {
						return false
					}
				}
				if host.releaseRemoteResources(cctx, j) != nil || cctx.Err() != nil {
					return false
				}
			} else {
				closeCtx, closeDone := context.WithTimeout(ctx, 12*time.Second)
				_ = host.closeWorkspace(closeCtx, ws)
				closeDone()
				c.teardownObservePending(ctx)
			}
		}
	}

	// Reclaim the worktree. Closing the herdr workspace does NOT remove the
	// on-disk clone (orch-work/issue-N), and each carries a multi-GB build/target
	// dir — left behind they accumulate without bound (115 GB of dead worktrees
	// filled the mac-mini and ground builds to a halt). rm it on teardown.
	rmctx, rmcancel := context.WithTimeout(ctx, 30*time.Second)
	cleanupErr := c.cleanupCheckout(rmctx, host, j)
	rmcancel()
	if cleanupErr != nil {
		log.Printf("issue #%d: worktree cleanup unconfirmed reason=%s", n, closedGoalReason(cleanupErr))
		if errors.Is(cleanupErr, errCodexTrustRemoval) { // guard:trust-only-blocks-cleanup
			return false
		}
	}
	if remoteReleaseEvidence != "" {
		log.Printf("issue #%d: torn down; capacity released evidence=%s", n, remoteReleaseEvidence)
	} else {
		log.Printf("issue #%d: torn down (was on %s/%s)", n, j.Host, j.Label)
	}

	// A torn-down job means its inbox stub closed — usually because the PR merged.
	// If that PR was a PARTIAL fix (the worker wrote "Refs #N", so the upstream
	// issue did NOT auto-close on merge), re-file ONE continuation stub for the
	// remaining work. This is EVENT-driven (one merge → at most one re-file),
	// never a backlog scan, so it can't storm the way an open-only feeder dedupe
	// did. Best-effort; failures just skip the continuation.
	if j.RemoteStopOperation == "" {
		c.maybeContinue(ctx, j)
	}
	return true
}

// partialMerge reports whether job j shipped a PR that MERGED but only PARTIALLY
// resolved a SAME-repo upstream issue (still OPEN — GitHub would have auto-closed
// it had the worker written "Closes #N", so open ⇒ "Refs #N" partial). Returns
// the upstream ref ("owner/repo#N"), its number, and the PR number. ok=false when
// any gate fails (no tag, cross-repo, no PR, PR not merged, upstream not open).
func (c *Coord) partialMerge(ctx context.Context, j *Job) (ref string, refNum, pr int, ok bool) {
	if j == nil || j.Repo == "" {
		return "", 0, 0, false
	}
	m := inboxTitleRef.FindStringSubmatch(j.Title)
	if m == nil {
		return "", 0, 0, false
	}
	ref = m[1]
	hash := strings.LastIndex(ref, "#")
	if hash < 0 {
		return "", 0, 0, false
	}
	refRepo := ref[:hash]
	refNum, err := strconv.Atoi(ref[hash+1:])
	if err != nil || refNum == 0 || refRepo != j.Repo {
		return "", 0, 0, false
	}
	pr = j.PR
	if pr == 0 {
		pr = ghPRByBranch(ctx, j.Repo, j.Branch, c.cfg.BotLogin)
	}
	if pr == 0 || ghPRState(ctx, j.Repo, pr) != "MERGED" {
		return "", 0, 0, false
	}
	if ghIssueStateByNum(ctx, j.Repo, refNum) != "OPEN" {
		return "", 0, 0, false
	}
	return ref, refNum, pr, true
}

// fanoutGraceWindow is how long teardown waits after the fan-out nudge for the
// worker to wake, decide, and open its sibling inbox issues. Generous on purpose:
// the worker is an idle claude that must process a message and shell out to gh.
// deadMissThreshold is how many consecutive ticks an agent must be absent from a
// successful fleetStatus (host up, issue open, past the spawn grace) before
// divybot declares it gone and respawns — debounce against herdr's screen-scrape
// detection transiently dropping a live agent. At the 30s poll that's ~90s.
const deadMissThreshold = 3

// A teardown that cannot confirm its stop is retried at most stopMissLimit
// times, at least stopMissEvery apart, before the run ends without that proof.
const (
	stopMissLimit = 5
	stopMissEvery = time.Minute
)

const fanoutGraceWindow = 4 * time.Minute

// fanoutGrace handles a teardown-candidate job (its inbox stub closed). If the PR
// was a partial merge, it nudges the still-alive worker to fan out the remaining
// work into sibling inbox issues and DEFERS teardown — returning true — until
// either the worker files a sibling stub or fanoutGraceWindow elapses. Returns
// false (let teardown + the maybeContinue fallback run) when it's not a partial
// merge, the worker is unreachable, the grace has expired, or a sibling already
// exists (the worker fanned out — teardown is safe and the fallback will no-op).
func (c *Coord) fanoutGrace(ctx context.Context, n int, j *Job) bool {
	if j.Home != nil {
		return false // a comment binding never files inbox issues
	}
	ref, _, pr, ok := c.partialMerge(ctx, j)
	if !ok {
		return false // not a partial merge — normal teardown
	}
	// Already nudged: decide whether to keep waiting.
	if !j.FanoutNudgedAt.IsZero() {
		if open, err := openStubFor(ctx, c.cfg.Inbox, ref); err == nil && open {
			log.Printf("issue #%d: worker fanned out %s — tearing down", n, ref)
			return false // sibling(s) filed → done waiting
		}
		if time.Since(j.FanoutNudgedAt) >= fanoutGraceWindow {
			log.Printf("issue #%d: fan-out grace expired for %s — tearing down (fallback)", n, ref)
			return false // give up → generic continuation fallback
		}
		return true // keep deferring
	}
	host, hok := c.hosts[j.Host]
	host = host.forJob(j)
	if !hok || j.Pane == "" {
		return false // can't reach the worker — skip straight to teardown+fallback
	}
	msg := fmt.Sprintf(
		"Your PR #%d merged but %s still has work. Before this session ends: split the "+
			"REMAINING independent work into subtasks and open ONE inbox issue per subtask "+
			"(gh issue create --repo %s --label %s --title \"[%s] <subtask>\" --body \"<tight scope; "+
			"do ONLY this>\") so they run in PARALLEL. First  gh issue list --repo %s --state open "+
			"--search \"[%s] in:title\"  and skip any that already exist. If nothing independent "+
			"remains, do nothing — the orchestrator handles a single follow-up.",
		pr, ref, c.cfg.Inbox, c.labelFor(j.Repo), ref, c.cfg.Inbox, ref)
	sctx, scancel := context.WithTimeout(ctx, 20*time.Second)
	err := c.actionSend(sctx, host, j.Pane, msg)
	scancel()
	if err != nil {
		log.Printf("issue #%d: fan-out nudge failed: %v — tearing down", n, err)
		return false
	}
	j.FanoutNudgedAt = time.Now()
	log.Printf("issue #%d: fan-out nudged (%s, PR #%d) — deferring teardown up to %s", n, ref, pr, fanoutGraceWindow)
	return true
}

// maybeContinue re-files ONE generic continuation stub as a FALLBACK when a
// merged-partial job's worker did NOT fan out any sibling inbox issues itself
// (openStubFor==false). When the worker DID fan out (one or more stubs tag the
// ref), this no-ops — the worker's scoped subtasks supersede the generic one.
// Gates: same as partialMerge, plus "no open stub already exists for the ref".
//
// No cap: every re-file requires a NEW merged PR, and the chain self-terminates
// when the upstream closes. The per-ref counter is kept for the attempt label.
func (c *Coord) maybeContinue(ctx context.Context, j *Job) {
	if j.Home != nil {
		return // a comment binding never files inbox issues; the owner posts a new comment
	}
	ref, refNum, pr, ok := c.partialMerge(ctx, j)
	if !ok {
		return
	}
	// Already a stub in flight for this ref (incl. ones the worker just fanned out)?
	// Then the remainder is already covered — don't add a generic one.
	if open, err := openStubFor(ctx, c.cfg.Inbox, ref); err != nil || open {
		return
	}
	// Count re-files per ref (for the attempt label + observability). No cap:
	// each one needs a fresh merged PR, and the chain ends when upstream closes.
	c.st.mu.Lock()
	if c.st.Continued == nil {
		c.st.Continued = map[string]int{}
	}
	c.st.Continued[ref]++
	attempt := c.st.Continued[ref]
	c.st.mu.Unlock()

	label := c.labelFor(j.Repo)
	if label == "" {
		return
	}
	upBody, _ := ghIssueBody(ctx, j.Repo, refNum)
	prs := priorMergedPRs(ctx, j.Repo, refNum)
	banner := fmt.Sprintf(
		"⚠️ CONTINUATION (attempt %d) — PR #%d merged but only PARTIALLY resolved this issue.\n",
		attempt, pr)
	if len(prs) > 0 {
		banner += "Merged PRs already shipped against it:\n" + strings.Join(prs, "\n") + "\n"
	}
	banner += "Read them (gh pr diff) BEFORE starting. Do NOT redo landed work — implement only the " +
		"REMAINING tasks. If nothing is left, write \"Closes #" + strconv.Itoa(refNum) + "\" and close it out.\n\n---\n\n"
	title := fmt.Sprintf("[%s] %s", ref, strings.TrimPrefix(j.Title, "["+ref+"] "))
	body := fmt.Sprintf("Continuation of [%s](https://github.com/%s/issues/%d) after partial PR #%d.\n\n---\n\n%s%s",
		ref, j.Repo, refNum, pr, banner, truncate(upBody, 2000))
	out, err := run(ctx, "gh", "issue", "create", "--repo", c.cfg.Inbox,
		"--label", label, "--title", title, "--body", body)
	if err != nil {
		log.Printf("continuation: gh issue create for %s failed: %v: %s", ref, err, strings.TrimSpace(out))
		return
	}
	log.Printf("continuation: re-filed %s (attempt %d, after PR #%d) → %s",
		ref, attempt, pr, strings.TrimSpace(out))
}

// labelFor returns the inbox label configured for a target repo ("" if none).
func (c *Coord) labelFor(repo string) string {
	for _, t := range c.cfg.effectiveTargets() {
		if t.Repo == repo {
			return t.Label
		}
	}
	return ""
}

// ghPRState returns a PR's state: OPEN | CLOSED | MERGED ("" on error).
func ghPRState(ctx context.Context, repo string, pr int) string {
	var v struct {
		State string `json:"state"`
	}
	if err := ghJSON(ctx, &v, "pr", "view", strconv.Itoa(pr), "--repo", repo, "--json", "state"); err != nil {
		return ""
	}
	return v.State
}

// ghIssueStateByNum returns an issue's state: OPEN | CLOSED ("" on error).
func ghIssueStateByNum(ctx context.Context, repo string, n int) string {
	var v struct {
		State string `json:"state"`
	}
	if err := ghJSON(ctx, &v, "issue", "view", strconv.Itoa(n), "--repo", repo, "--json", "state"); err != nil {
		return ""
	}
	return v.State
}

// ghIssueBody returns an issue's body text.
func ghIssueBody(ctx context.Context, repo string, n int) (string, error) {
	var v struct {
		Body string `json:"body"`
	}
	if err := ghJSON(ctx, &v, "issue", "view", strconv.Itoa(n), "--repo", repo, "--json", "body"); err != nil {
		return "", err
	}
	return v.Body, nil
}

// openStubFor reports whether an OPEN inbox issue already tags this upstream ref
// ("owner/repo#N") via the "[owner/repo#N] ..." title convention.
func openStubFor(ctx context.Context, inbox, ref string) (bool, error) {
	var raw []struct {
		Title string `json:"title"`
	}
	if err := ghJSON(ctx, &raw, "issue", "list", "--repo", inbox,
		"--state", "open", "--limit", "1000", "--json", "title"); err != nil {
		return false, err
	}
	for _, r := range raw {
		if m := inboxTitleRef.FindStringSubmatch(r.Title); m != nil && m[1] == ref {
			return true, nil
		}
	}
	return false, nil
}

// priorMergedPRs returns the merged PRs already linked to an upstream issue, via
// its timeline cross-references — so a continuation stub can tell the worker what
// already shipped instead of redoing it. Best-effort: nil on any error.
func priorMergedPRs(ctx context.Context, repo string, n int) []string {
	var tl []struct {
		Event  string `json:"event"`
		Source struct {
			Issue struct {
				Number      int    `json:"number"`
				Title       string `json:"title"`
				PullRequest *struct {
					MergedAt *string `json:"merged_at"`
				} `json:"pull_request"`
			} `json:"issue"`
		} `json:"source"`
	}
	if err := ghJSON(ctx, &tl, "api", "-H", "Accept: application/vnd.github+json",
		fmt.Sprintf("repos/%s/issues/%d/timeline?per_page=100", repo, n)); err != nil {
		return nil
	}
	seen := map[int]bool{}
	var out []string
	for _, e := range tl {
		pr := e.Source.Issue
		if e.Event != "cross-referenced" || pr.PullRequest == nil || pr.PullRequest.MergedAt == nil {
			continue
		}
		if pr.Number == 0 || seen[pr.Number] {
			continue
		}
		seen[pr.Number] = true
		out = append(out, fmt.Sprintf("- #%d %s", pr.Number, strings.TrimSpace(pr.Title)))
	}
	return out
}

func (c *Coord) notify(msg string) {
	if c.cfg.NtfyTopic == "" {
		return
	}
	go func() {
		req, err := http.NewRequest("POST", "https://ntfy.sh/"+c.cfg.NtfyTopic, strings.NewReader(msg))
		if err != nil {
			return
		}
		cl := &http.Client{Timeout: 10 * time.Second}
		if resp, err := cl.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
}

// ============================ misc ============================

func durOr(s string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(s)); err == nil && d > 0 {
		return d
	}
	return def
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// ============================ main ============================

func main() {
	if len(os.Args) > 1 && os.Args[1] == "reconcile-completions" {
		os.Exit(reconcileCompletionsCLI(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "herdr-worktree-create" {
		os.Exit(herdrWorktreeCLI(os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == "owner-native-grant" {
		os.Exit(ownerNativeGrantCLI(os.Args[2:], os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == "matrix" {
		os.Exit(matrixConfigCLI(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "launches" {
		os.Exit(launchesCLI(os.Args[2:], os.Stdout, os.Stderr))
	}
	cfgPath := flag.String("config", "divybot.json", "path to config json")
	once := flag.Bool("once", false, "run a single tick and exit (for testing)")
	dry := flag.Bool("dryrun", false, "log spawn/adopt decisions, take no spawning/poking action")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if cfg.Inbox == "" || len(cfg.Hosts) == 0 {
		log.Fatalf("config: inbox and hosts are required") // targets may come from the cockpit alone
	}
	log.Printf("divybot: inbox=%s hosts=%d targets=%d governor=%v", cfg.Inbox, len(cfg.Hosts), len(cfg.Targets), cfg.Governor.Enabled)

	c := newCoord(cfg)
	c.dry = *dry
	if c.auth.token() == "" {
		log.Printf("WARNING: no gh token resolved (GH_TOKEN / gh auth token) — agents won't be able to push")
	}

	// The shutdown is the root cancellation cause, so a cancelled launch can tell
	// an Orchid shutdown from any other cancellation.
	ctx, cancelRoot := context.WithCancelCause(context.Background())
	defer cancelRoot(nil)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			c.markStopping() // guard:stopping-before-cancel
			cancelRoot(errOrchidShutdown)
		case <-ctx.Done():
		}
	}()

	// In the container divybot is pid 1, so every orphan in the namespace lands on it and nobody
	// waits on them. See reaper.go.
	startReaper(ctx.Done())

	if *once {
		c.runOnce(ctx)
		return
	}
	c.run(ctx)
}
