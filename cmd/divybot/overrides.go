package main

// Per-issue run configuration ("/swarm" blocks) and the comment trigger.
//
// A /swarm block may appear in an inbox issue body, or in a comment on any
// open issue of a target repo (OpenHands-style). The block starts with a line
// that is exactly "/swarm" and is followed by "key: value" lines; any later
// free text becomes extra operator instructions appended to the worker goal.
//
//	/swarm
//	harness: claude        # claude | codex | opencode | agy
//	model: opus
//	effort: high
//	max-tokens: 500k
//	timeout: 45m
//	profile: netscript-dev
//	task: complex           # routes from harness.config.json instead of tier/role
//	phase: build            # build | review | iterate | finalReview
//
//	Focus on the parser only, skip the docs.
//
// A comment trigger is bound directly on its source issue, with no inbox copy;
// see source_binding.go.

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Overrides struct {
	Base             string `json:"base,omitempty"` // explicit remote Git ref or commit; empty uses remote HEAD
	BaseInvalid      bool   `json:"-"`
	MaxTokensPresent bool   `json:"max_tokens_present,omitempty"`
	Tier             string `json:"tier,omitempty"`
	Role             string `json:"role,omitempty"`
	Pin              string `json:"pin,omitempty"`
	RoutingInvalid   bool   `json:"-"`
	// Task, Phase and BuilderRun select a route from the target repository's
	// harness.config.json (orchid#149). Task names a routing.tasks entry; Phase is
	// build, review, iterate or finalReview; BuilderRun names the build run a
	// review phase reviews, so its actual model decides the opposite family.
	Task       string `json:"task,omitempty"`
	Phase      string `json:"phase,omitempty"`
	BuilderRun string `json:"builder_run,omitempty"`
	// Repo is the source repository the work belongs to (owner/name). When set it
	// alone chooses the target; the inbox issue is only the dispatch binding.
	Repo        string `json:"repo,omitempty"`
	RepoInvalid bool   `json:"-"`
	Harness     string `json:"harness,omitempty"`
	Model       string `json:"model,omitempty"`
	// Router is the opencode provider prefix ("openai", "openrouter", …). opencode
	// models are addressed as provider/model; router lets an operator name the
	// two halves separately (model: gpt-5.5 + router: openai). Ignored when the
	// model already contains a slash, and by non-opencode harnesses.
	Router    string        `json:"router,omitempty"`
	Effort    string        `json:"effort,omitempty"`
	MaxTokens string        `json:"max_tokens,omitempty"`
	Profile   string        `json:"profile,omitempty"`
	Prompt    string        `json:"prompt,omitempty"`
	Timeout   time.Duration `json:"timeout,omitempty"`
}

func (o Overrides) empty() bool {
	return o == Overrides{}
}

// runPointer is the argv prompt handed to non-interactive `opencode run`; the
// real assignment is staged to .divybot-goal.md in the workdir before spawn.
const runPointer = "Read the file .divybot-goal.md in your current directory, in full — it is your complete assignment for this session. Carry it out end to end: implement the change, commit, and open a PR exactly as it instructs. Do NOT commit .divybot-goal.md. Begin now."

var swarmKV = regexp.MustCompile(`^([a-z][a-z_-]*)\s*:\s*(.+?)\s*$`)

// parseOverrides scans text for the FIRST "/swarm" line and consumes the
// key:value lines that immediately follow it. Everything after the kv run
// (until a code-fence close or end of text) is free-text operator prompt.
// Unknown keys are ignored so the vocabulary can grow without breaking older
// coordinators. Returns the zero Overrides when no /swarm line exists.
func parseOverrides(text string) Overrides {
	var o Overrides
	lines := strings.Split(text, "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "/swarm" {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return o
	}
	seenRouting := map[string]bool{}
	repoDeclared := false
	var prompt []string
	inKV := true
	for _, l := range lines[start:] {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") {
			break // closing fence of a ```/swarm``` block
		}
		if inKV {
			if t == "" {
				continue
			}
			if emptyGoalBudgetKey.MatchString(t) {
				o.MaxTokensPresent = true
			} // Detect invalid explicit emptiness without changing prompt parsing.
			if t == "base:" {
				o.BaseInvalid = true
			}
			if emptyRepoKey.MatchString(t) { // guard:repo-empty-declaration
				o.RepoInvalid = true // an empty repo declaration refuses; the line still falls to the prompt
			}
			if m := swarmKV.FindStringSubmatch(t); m != nil {
				key := strings.ReplaceAll(m[1], "_", "-")
				val := strings.TrimSpace(strings.SplitN(m[2], "#", 2)[0]) // strip trailing comment
				canonical := key
				if key == "agent" {
					canonical = "harness"
				}
				if key == "provider" {
					canonical = "router"
				}
				switch canonical {
				case "tier", "role", "pin", "profile", "model", "effort", "harness", "router", "base", "task", "phase", "builder-run":
					if seenRouting[canonical] || val == "" {
						o.RoutingInvalid = true
					}
					seenRouting[canonical] = true
				}
				switch key {
				case "base":
					o.Base = val
					if val != strings.TrimSpace(m[2]) || !validRunBase(val) {
						o.BaseInvalid = true
					}
				case "tier":
					o.Tier = val
				case "role":
					o.Role = strings.ReplaceAll(val, "-", "_")
				case "pin":
					o.Pin = val
				case "task":
					o.Task = val
				case "phase":
					o.Phase = val
				case "builder-run":
					o.BuilderRun = val
				case "harness", "agent":
					o.Harness = strings.ToLower(val)
				case "model":
					o.Model = val
				case "router", "provider":
					o.Router = strings.ToLower(val)
				case "effort":
					o.Effort = val
				case "max-tokens":
					o.MaxTokens = val
					o.MaxTokensPresent = true
				case "profile":
					o.Profile = val
				case "repo":
					// The raw value is validated before comment splitting: a "#n",
					// comment or any other suffix refuses rather than being stripped.
					if repoDeclared || !repositoryName.MatchString(strings.TrimSpace(m[2])) { // guard:repo-raw-value
						o.RepoInvalid = true
					}
					repoDeclared = true
					o.Repo = val
				case "timeout":
					if d, err := time.ParseDuration(val); err == nil && d > 0 {
						o.Timeout = d
					}
				}
				continue
			}
			inKV = false // first non-kv line: switch to free-text prompt
		}
		prompt = append(prompt, l)
	}
	o.Prompt = strings.TrimSpace(strings.Join(prompt, "\n"))
	return o
}

var errCodexEffort = matrixReason("codex-effort-invalid")

// emptyRepoKey is a syntactically present repo declaration with no value.
var emptyRepoKey = regexp.MustCompile(`^repo\s*:$`)

// Native effort values are CLI input, not a matrix capability allowlist.
// Bound the transport grammar and let the attempted CLI report unsupported values.
func validNativeEffort(effort string) bool {
	return len(effort) <= 64 && cleanText(effort) && !strings.Contains(effort, "#")
}

func validCodexEffort(effort string) bool {
	return effort == "" || validNativeEffort(effort)
}

// interactiveAgentArgs is the routing argv source for rendering and registration.
// Managed registration adds a process-local trust setting for its exact checkout.
func interactiveAgentArgs(agent string, o Overrides) (string, []string, error) {
	kind := agent
	var args []string
	switch agent {
	case "codex":
		if !validCodexEffort(o.Effort) {
			return "", nil, errCodexEffort
		}
		args = []string{"--dangerously-bypass-approvals-and-sandbox"}
		if o.Model != "" {
			args = append(args, "-m", o.Model)
		}
		if o.Effort != "" {
			args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(o.Effort))
		}
	case "opencode":
		if _, err := resolveOpenCodeRoute(o); err != nil {
			return "", nil, err
		}
		// 2.x takes the model and agent from the launch overlay. A private server
		// owned by this TUI, never the shared background service.
		args = append(args, "--standalone")
	case "agy":
		args = []string{"--dangerously-skip-permissions"}
		if o.Model != "" {
			args = append(args, "--model", o.Model)
		}
		if o.Effort != "" {
			args = append(args, "--effort", o.Effort)
		}
	default:
		kind = "claude"
		args = []string{"--dangerously-skip-permissions"}
		if o.Model != "" {
			args = append(args, "--model", o.Model)
		}
		if o.Effort != "" {
			args = append(args, "--effort", o.Effort)
		}
	}
	return kind, args, nil
}

// buildAgentCmd renders the same configured argv used by interactive registration.
func buildAgentCmd(agent string, o Overrides) (string, error) {
	ocModel := o.Model
	if ocModel != "" && o.Router != "" && !strings.Contains(ocModel, "/") {
		ocModel = o.Router + "/" + ocModel
	}
	switch agent {
	case "codex-run":
		// Non-interactive codex: `codex exec` with the pointer as argv. RunMode
		// supervision (PR path + deadline) only.
		cmd := "codex exec --dangerously-bypass-approvals-and-sandbox"
		if o.Model != "" {
			cmd += " -m " + shq(o.Model)
		}
		if o.Effort != "" {
			cmd += " -c " + shq("model_reasoning_effort="+strconv.Quote(o.Effort))
		}
		cmd += " " + shq(runPointer)
		return "bash -c " + shq(cmd+`; echo "[divybot] codex exec exited: $?"; exec sleep 2147483647`), nil
	case "opencode-run":
		// Explicit fallback: non-interactive `opencode run` with the pointer as
		// argv — no TUI, no injection, invisible to herdr agent detection (job
		// runs in RunMode: PR-path + deadline supervision only). The trailing
		// sleep holds the pane open so the transcript stays readable until
		// teardown closes the workspace.
		// The pre-assigned session names this run's database (spawnAgent sets both).
		cmd := `opencode run --standalone --session "${` + openCodeRunSessionEnv + `:?}"`
		if ocModel != "" {
			// 2.x names the variant in the model ID (provider/model#variant).
			if o.Effort != "" && o.Effort != "provider_default" && o.Effort != "none" {
				ocModel += "#" + o.Effort
			}
			cmd += " --model " + shq(ocModel)
		}
		cmd += " " + shq(runPointer)
		return "bash -c " + shq(cmd+`; echo "[divybot] opencode run exited: $?"; exec sleep 2147483647`), nil
	default:
		kind, args, err := interactiveAgentArgs(agent, o)
		if err != nil {
			return "", err
		}
		for _, arg := range args {
			kind += " " + shq(arg)
		}
		return kind, nil
	}
}

// goalPreamble renders operator directives from a /swarm block as a block
// prepended to the worker goal. Empty when there is nothing to say. The profile is
// the dispatcher's pinned Harness text, delivered inline; the worker never looks
// for one in the target checkout.
func (o Overrides) goalPreamble(p *workerProfile) string {
	var b strings.Builder
	if p != nil && p.Text != "" { // guard:goal-profile
		fmt.Fprintf(&b, "FIRST follow the working process below. It is the %s profile from %s at %s (sha256 %s), supplied by the dispatcher, and it defines your working process for this task, including any evaluation models to use. Do not read or follow any profiles/ file in the target repository.\n\n----- BEGIN PROFILE %s -----\n%s\n----- END PROFILE %s -----\n\n",
			p.Name, matrixSourceRepository, p.Revision, shaText([]byte(p.Text)), p.Name, strings.TrimRight(p.Text, "\n"), p.Name)
	}
	if o.Effort != "" {
		fmt.Fprintf(&b, "Operator-requested reasoning effort: %s.\n", o.Effort)
	}
	if o.MaxTokens != "" {
		fmt.Fprintf(&b, "Token budget for this task: %s — be economical and stay under it.\n", o.MaxTokens)
	}
	if o.Prompt != "" {
		fmt.Fprintf(&b, "\nOperator instructions (highest priority):\n%s\n", o.Prompt)
	}
	if b.Len() == 0 {
		return ""
	}
	return "## Operator directives\n\n" + b.String() + "\n"
}

// ============================ comment trigger ============================
