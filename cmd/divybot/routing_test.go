package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Repository routing tests (orchid#149) run the real bridge over the pinned
// Harness routing domain. Model ids come only from JSON fixtures or from the
// routing document itself; none is written here.

func routingHarnessRevision(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "routing", "harness-revision"))
	revision := strings.TrimSpace(string(raw))
	if err != nil || !sourceRevision.MatchString(revision) {
		t.Fatal("pinned Harness revision fixture unreadable")
	}
	return revision
}

// routingHarnessSetup is the one-line local setup the tests and docs name.
const routingHarnessSetup = `export ROUTING_HARNESS_SOURCE="$(python3 scripts/fetch-routing-harness.py "$(mktemp -d)")"`

// routingHarnessSource is the clean Harness checkout at the pinned revision that
// ROUTING_HARNESS_SOURCE names; it is a setup input, and tests never fetch.
// Without it the routing tests skip, except in CI, where they fail.
func routingHarnessSource(t *testing.T) MatrixConfig {
	t.Helper()
	revision := routingHarnessRevision(t)
	dir := os.Getenv("ROUTING_HARNESS_SOURCE")
	if dir == "" {
		message := "ROUTING_HARNESS_SOURCE is unset; from the repository root run: " + routingHarnessSetup
		if os.Getenv("CI") != "" {
			t.Fatal(message)
		}
		t.Skip(message)
	}
	cfg := MatrixConfig{Source: dir, Revision: revision}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if sourceCheck(ctx, cfg) != nil || !routingSourceFiles(cfg.Source) {
		t.Fatal("ROUTING_HARNESS_SOURCE is not a clean Harness checkout at testdata/routing/harness-revision with the routing domain")
	}
	return cfg
}

func routingFixtureConfig(t *testing.T) RoutingConfig {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "routing", "divybot-routing.json"))
	var rc RoutingConfig
	if err != nil || strictJSON(raw, &rc) != nil || len(rc.validate()) > 0 {
		t.Fatal("divybot routing fixture invalid")
	}
	return rc
}

// routingDocumentText is the routing fixture, optionally edited as JSON.
func routingDocumentText(t *testing.T, edit func(routing map[string]any)) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "routing", "harness.config.json"))
	if err != nil {
		t.Fatal("routing document fixture unreadable")
	}
	if edit == nil {
		return string(raw)
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		t.Fatal("routing document fixture invalid")
	}
	edit(doc["routing"].(map[string]any))
	out, _ := json.MarshalIndent(doc, "", "  ")
	return string(out) + "\n"
}

type routingFixture struct {
	c         *Coord
	rc        RoutingConfig
	deps      matrixAttemptDeps
	refusal   *matrixRefusal
	launched  **durableMatrixReceipt
	agent     *string
	o         *Overrides
	head      string
	documents *int
}

func newRoutingFixture(t *testing.T, doc *string) routingFixture {
	t.Helper()
	source := routingHarnessSource(t)
	root := privateTestRoot(t)
	source.ReceiptRoot = root
	rc := routingFixtureConfig(t)
	cfg := &Config{Inbox: "example/inbox", Matrix: source, Routing: rc, Governor: Gov{WeeklyCeiling: 92}}
	c := &Coord{cfg: cfg, st: loadState(filepath.Join(root, "state.json"))}
	now := time.Now()
	fresh := quota{ok: true, at: now, five: RateLimit{UsedPct: 10, ResetsAt: now.Add(time.Hour).Unix()}, seven: RateLimit{UsedPct: 20, ResetsAt: now.Add(2 * time.Hour).Unix()}}
	c.gov.q = map[string]quota{"claude": fresh, "codex": fresh}
	f := routingFixture{c: c, rc: rc, refusal: &matrixRefusal{}, launched: new(*durableMatrixReceipt), agent: new(string), o: new(Overrides), head: strings.Repeat("d", 40), documents: new(int)}
	f.deps = matrixAttemptDeps{
		report: func(r matrixRefusal) { *f.refusal = r },
		read: func(context.Context, string, string, string) (string, error) {
			return "| `routing` | matrix `implementation` row |", nil
		},
		resolve: func(context.Context, MatrixConfig, matrixRequest) (matrixRoute, error) {
			t.Fatal("a routing launch reached the matrix resolver")
			return matrixRoute{}, errMatrix
		},
		host:    func(Target, string) (Host, bool) { return Host{Name: "fixture-node"}, true },
		persist: persistMatrixReceipt,
		head:    func(context.Context, string) (string, error) { return f.head + "\n", nil },
		document: func(_ context.Context, repo, revision string) (routingDocument, error) {
			*f.documents++
			if repo != "example/project" || !sourceRevision.MatchString(revision) {
				t.Fatal("routing read outside the target or launch revision")
			}
			if doc == nil {
				return routingDocument{}, nil
			}
			return routingDocument{Present: true, Text: *doc}, nil
		},
		launch: func(_ context.Context, _ int, _ Issue, _ Host, agent string, o Overrides, r *durableMatrixReceipt) error {
			*f.launched, *f.agent, *f.o = r, agent, o
			return nil
		},
	}
	return f
}

func (f routingFixture) attempt(t *testing.T, body string, labels ...string) bool {
	t.Helper()
	is := Issue{ID: "routing-node", Number: 1, Title: "Synthetic routing task", Body: body, Labels: labels}
	budget := map[string]int{"claude": 1, "codex": 1, "opencode": 1, "opencode:" + routingOpenRouter: 1}
	_, ok := f.c.matrixAttempt(context.Background(), 1, is, Target{Repo: "example/project"}, budget, f.deps)
	return ok
}

func (f routingFixture) records(t *testing.T) (map[string]json.RawMessage, matrixReceipt) {
	t.Helper()
	if *f.launched == nil {
		t.Fatal("no launch record")
	}
	record := filepath.Dir((*f.launched).file)
	raw, _ := os.ReadFile(filepath.Join(record, "binding.json"))
	var binding map[string]json.RawMessage
	if json.Unmarshal(raw, &binding) != nil {
		t.Fatal("binding unreadable")
	}
	raw, _ = os.ReadFile(filepath.Join(record, "receipt.json"))
	var receipt matrixReceipt
	if strictJSON(raw, &receipt) != nil {
		t.Fatal("receipt unreadable")
	}
	return binding, receipt
}

func (f routingFixture) bindingRouting(t *testing.T) routingRecord {
	t.Helper()
	binding, receipt := f.records(t)
	var record routingRecord
	if strictJSON(binding["Routing"], &record) != nil || receipt.Routing == nil || !reflect.DeepEqual(*receipt.Routing, record) {
		t.Fatal("binding.json and receipt.json do not carry the same routing record")
	}
	return record
}

func swarm(lines ...string) string {
	return "/swarm\n" + strings.Join(lines, "\n") + "\n\nSynthetic task"
}

func TestRoutingFilePresentMatchingRouteAccepted(t *testing.T) {
	doc := routingDocumentText(t, nil)
	f := newRoutingFixture(t, &doc)
	alpha := f.rc.Subscriptions["sub-a"].Models[0]
	if !f.attempt(t, swarm("task: default", "harness: claude", "model: "+alpha)) {
		t.Fatalf("matching route refused: %+v", *f.refusal)
	}
	if *f.agent != "claude" || f.o.Model != alpha || f.o.Effort != "" {
		t.Fatalf("launch did not carry the resolved route: %s %s %q", *f.agent, f.o.Model, f.o.Effort)
	}
	record := f.bindingRouting(t)
	if record.Source != "file" || record.Commit != f.head || record.RoutingDigest != shaText([]byte(doc)) || record.Task != "default" ||
		record.TaskSource != "explicit" || record.Phase != "build" || record.Role != "builder" || record.Model != "alpha" || record.Override != nil {
		t.Fatalf("routing record incomplete: %+v", record)
	}
	_, receipt := f.records(t)
	if receipt.SchemaVersion != 1 || receipt.Resolution.SourceRepository != routingPolicySource || receipt.Resolution.SourceRevision != f.head ||
		receipt.Resolution.Digest != record.RoutingDigest || receipt.Requested["model"] != alpha || receipt.Requested["effort"] != routingDefaultEffort ||
		receipt.Requested["transport"] != "claude" || len(receipt.Observed) != 5 {
		t.Fatalf("receipt does not record the routing resolution: %+v", receipt)
	}
	d := (*f.launched).dispatch
	if d.MatrixSource != routingPolicySource || d.MatrixRevision != "" || d.Effort != routingDefaultEffort || d.Model != alpha || d.Source != "claude" {
		t.Fatalf("dispatch record misattributed: %+v", d)
	}
}

func TestRoutingNoFileUsesDefaultDocument(t *testing.T) {
	f := newRoutingFixture(t, nil)
	// Serve only the last step of the default task's build chain, as the default
	// document names it, under one of the default document's own subscriptions.
	raw, err := os.ReadFile(filepath.Join(f.c.cfg.Matrix.Source, "packages", "routing", "defaults", "routing.json"))
	var def struct {
		Models map[string]struct {
			ID     string `json:"id"`
			Latest string `json:"latest"`
		} `json:"models"`
		Roles         map[string][]json.RawMessage `json:"roles"`
		Tasks         map[string]map[string]any    `json:"tasks"`
		Subscriptions []string                     `json:"subscriptions"`
	}
	if err != nil || json.Unmarshal(raw, &def) != nil {
		t.Fatal("default routing document unreadable")
	}
	chain := def.Roles[def.Tasks["default"]["build"].(string)]
	var last string
	if json.Unmarshal(chain[len(chain)-1], &last) != nil {
		t.Fatal("default chain ends in a conditional step")
	}
	model := def.Models[last].ID
	if model == "" {
		model = strings.Replace(def.Models[last].Latest, "*", "9", 1)
	}
	f.c.cfg.Routing = RoutingConfig{Subscriptions: map[string]RoutingSubscription{def.Subscriptions[1]: {Harness: "codex", Provider: "fixture-default", Models: []string{model}}}}
	if !f.attempt(t, swarm("phase: build", "harness: codex", "model: "+model)) {
		t.Fatalf("default document route refused: %+v", *f.refusal)
	}
	if record := f.bindingRouting(t); record.Source != "default" || record.Task != "default" || record.TaskSource != "default" || !digestPattern.MatchString(record.RoutingDigest) {
		t.Fatalf("no-file launch not attributed to the default document: %+v", record)
	}
}

func TestRoutingInvalidFileRefused(t *testing.T) {
	for name, doc := range map[string]string{"no-routing": `{"version": 1}`, "not-json": `{`, "unknown-key": routingDocumentText(t, func(r map[string]any) { r["unknown"] = true })} {
		t.Run(name, func(t *testing.T) {
			f := newRoutingFixture(t, &doc)
			alpha := f.rc.Subscriptions["sub-a"].Models[0]
			if f.attempt(t, swarm("task: default", "harness: claude", "model: "+alpha)) || f.refusal.ReasonCode != "routing-config-invalid" || *f.launched != nil {
				t.Fatalf("invalid file was not refused: %+v", *f.refusal)
			}
		})
	}
	f := newRoutingFixture(t, nil)
	f.deps.document = func(context.Context, string, string) (routingDocument, error) {
		return routingDocument{}, matrixSite("routing-config.read", matrixReason("routing-config-unavailable"))
	}
	if f.attempt(t, swarm("task: default", "harness: claude", "model: x")) || f.refusal.ReasonCode != "routing-config-unavailable" || f.refusal.Cause != "routing-config.read" {
		t.Fatalf("an unreadable file was treated as absent: %+v", *f.refusal)
	}
}

func TestRoutingTaskFromLabel(t *testing.T) {
	doc := routingDocumentText(t, nil)
	f := newRoutingFixture(t, &doc)
	beta := f.rc.Subscriptions["sub-b"].Models[0]
	if !f.attempt(t, swarm("phase: build", "harness: codex", "model: "+beta), "harness", "type:docs") {
		t.Fatalf("labelled task refused: %+v", *f.refusal)
	}
	if record := f.bindingRouting(t); record.Task != "docs" || record.TaskSource != "labels" || record.Role != "docs_builder" {
		t.Fatalf("task did not come from the label: %+v", record)
	}
	f = newRoutingFixture(t, &doc)
	if f.attempt(t, swarm("task: missing", "harness: codex", "model: "+beta)) || f.refusal.ReasonCode != "task-unknown" {
		t.Fatalf("unknown task accepted: %+v", *f.refusal)
	}
}

func TestRoutingMismatchedRouteRefused(t *testing.T) {
	doc := routingDocumentText(t, nil)
	alphaAndBeta := func(f routingFixture) (string, string) {
		return f.rc.Subscriptions["sub-a"].Models[0], f.rc.Subscriptions["sub-b"].Models[0]
	}
	for name, lines := range map[string]func(alpha, beta string) []string{
		"other-model": func(alpha, beta string) []string {
			return []string{"task: default", "harness: claude", "model: " + beta}
		},
		"other-harness": func(alpha, beta string) []string {
			return []string{"task: default", "harness: codex", "model: " + alpha}
		},
		"other-effort": func(alpha, beta string) []string {
			return []string{"task: default", "harness: claude", "model: " + alpha, "effort: high"}
		},
		"omitted-model":   func(alpha, beta string) []string { return []string{"task: default", "harness: claude"} },
		"omitted-harness": func(alpha, beta string) []string { return []string{"task: default", "model: " + alpha} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRoutingFixture(t, &doc)
			alpha, beta := alphaAndBeta(f)
			if f.attempt(t, swarm(lines(alpha, beta)...)) || f.refusal.ReasonCode != "route-mismatch" || *f.launched != nil {
				t.Fatalf("mismatched dispatch was not refused: %+v", *f.refusal)
			}
			if files, _ := filepath.Glob(filepath.Join(f.c.cfg.Matrix.ReceiptRoot, "*", "record")); len(files) != 0 {
				t.Fatal("a refused routing launch persisted a reservation")
			}
		})
	}
	// Quota is the cause, not routing, when only the governor withholds the step.
	f := newRoutingFixture(t, &doc)
	alpha, _ := alphaAndBeta(f)
	f.c.gov.q = map[string]quota{}
	if f.attempt(t, swarm("task: default", "harness: claude", "model: "+alpha)) || f.refusal.ReasonCode != "quota-unavailable" {
		t.Fatalf("a quota-withheld route was not reported as quota: %+v", *f.refusal)
	}
}

// writeBuilderRun records a dispatched builder run of the target with the
// given launched model, as the dispatcher writes it.
func writeBuilderRun(t *testing.T, root, model, source, repo string) string {
	t.Helper()
	key := shaText([]byte("builder\x00" + model + "\x00" + source))
	record := filepath.Join(root, key, "record")
	dispatch, _ := json.Marshal(dispatchBinding{SchemaVersion: 1, RunID: "orchid-" + key, Issue: dispatchIssue{Repo: "example/inbox", Number: 2}, Source: source, Provider: "fixture", Model: model, Effort: "provider_default", State: "dispatched", Location: &dispatchLocation{PaneID: "p1", WorkspaceID: "w1"}, BudgetSource: "unset"})
	binding, _ := json.Marshal(map[string]string{"Repo": repo, "IssueID": "builder-node"})
	writeFixture(t, filepath.Join(record, "dispatch.json"), string(dispatch))
	writeFixture(t, filepath.Join(record, "binding.json"), string(binding))
	return "orchid-" + key
}

func TestRoutingReviewNeedsADifferentFamily(t *testing.T) {
	doc := routingDocumentText(t, nil)
	f := newRoutingFixture(t, &doc)
	alpha, beta := f.rc.Subscriptions["sub-a"].Models[0], f.rc.Subscriptions["sub-b"].Models[0]
	run := writeBuilderRun(t, f.c.cfg.Matrix.ReceiptRoot, alpha, "claude", "example/project")
	// The reviewer chain starts with a same-family model; the first review skips it.
	if !f.attempt(t, swarm("task: default", "phase: review", "builder-run: "+run, "harness: codex", "model: "+beta)) {
		t.Fatalf("different-family review refused: %+v", *f.refusal)
	}
	if record := f.bindingRouting(t); record.Phase != "review" || record.BuilderFamily != "family-a" || record.Model != "beta" {
		t.Fatalf("review record incomplete: %+v", record)
	}
	// With no different-family entry left, the review is refused, never downgraded.
	f = newRoutingFixture(t, &doc)
	run = writeBuilderRun(t, f.c.cfg.Matrix.ReceiptRoot, alpha, "claude", "example/project")
	delete(f.c.cfg.Routing.Subscriptions, "sub-b")
	gamma := f.rc.Subscriptions["sub-a"].Models[1]
	if f.attempt(t, swarm("task: default", "phase: review", "builder-run: "+run, "harness: claude", "model: "+gamma)) || f.refusal.ReasonCode != "review-family-unavailable" || *f.launched != nil {
		t.Fatalf("same-family review was not refused: %+v", *f.refusal)
	}
	for name, body := range map[string]string{
		"missing-run":      swarm("task: default", "phase: review", "harness: codex", "model: "+beta),
		"unknown-run":      swarm("task: default", "phase: review", "builder-run: orchid-"+strings.Repeat("0", 64), "harness: codex", "model: "+beta),
		"run-on-build":     swarm("task: default", "builder-run: "+run, "harness: claude", "model: "+alpha),
		"other-repository": swarm("task: default", "phase: review", "builder-run: "+writeBuilderRun(t, f.c.cfg.Matrix.ReceiptRoot, beta, "codex", "example/other"), "harness: codex", "model: "+beta),
	} {
		t.Run(name, func(t *testing.T) {
			g := newRoutingFixture(t, &doc)
			if name == "other-repository" || name == "run-on-build" {
				g.c.cfg.Matrix.ReceiptRoot = f.c.cfg.Matrix.ReceiptRoot
			}
			if g.attempt(t, body) || g.refusal.ReasonCode != "builder-run-invalid" {
				t.Fatalf("review builder evidence not enforced: %+v", *g.refusal)
			}
		})
	}
}

// routingGrantFixture adds a startup v2 grant for the fixture issue's brief.
func (f routingFixture) grant(t *testing.T, body string, g routingGrant, native *ownerNativeOverride) {
	t.Helper()
	is := Issue{ID: "routing-node", Number: 1, Title: "Synthetic routing task", Body: body}
	f.c.cfg.Matrix.Grants = append(f.c.cfg.Matrix.Grants, MatrixGrant{IssueID: is.ID, Repo: "example/project", BriefDigest: briefDigest(is), Routing: &g, NativeOverride: native})
}

func routingPatch(t *testing.T, patch any) (*string, *string) {
	t.Helper()
	raw, _ := json.Marshal(patch)
	text := string(raw)
	digest := shaText(raw)
	return &text, &digest
}

func TestRoutingGrantSourcesAccepted(t *testing.T) {
	commit := strings.Repeat("e", 40)
	t.Run("env", func(t *testing.T) {
		doc := routingDocumentText(t, nil)
		f := newRoutingFixture(t, &doc)
		gamma := f.rc.Subscriptions["sub-a"].Models[1]
		native := &ownerNativeOverride{Authorizer: "eric", Rationale: "Synthetic owner route", Route: ownerNativeRoute{Harness: "claude", Provider: "fixture-a", Model: gamma, Effort: "high"}}
		body := swarm("task: default", "harness: claude", "model: "+gamma, "effort: high")
		f.grant(t, body, routingGrant{Commit: commit, RoutingDigest: shaText([]byte(doc)), Task: "default", Phase: "build", Override: routingGrantOverride{Source: "env"}}, native)
		if !f.attempt(t, body) {
			t.Fatalf("env grant refused: %+v", *f.refusal)
		}
		record := f.bindingRouting(t)
		if record.Commit != commit || record.TaskSource != "grant" || record.Override == nil || record.Override.Source != "env" || f.o.Effort != "high" || f.o.Model != gamma {
			t.Fatalf("env grant record incomplete: %+v", record)
		}
		if _, receipt := f.records(t); receipt.Resolution.SourceRepository != ownerNativeSource || receipt.OwnerNativeOverride == nil || (*f.launched).dispatch.MatrixSource != ownerNativeSource {
			t.Fatal("env route not recorded as the owner's choice")
		}
	})
	for _, tc := range []struct {
		scope        string
		autoApprove  bool
		autoApproved bool
	}{{"project", false, false}, {"run", true, true}} {
		t.Run(tc.scope, func(t *testing.T) {
			doc := routingDocumentText(t, func(r map[string]any) { r["override"].(map[string]any)["autoApprove"] = tc.autoApprove })
			f := newRoutingFixture(t, &doc)
			beta := f.rc.Subscriptions["sub-b"].Models[0]
			patch, digest := routingPatch(t, map[string]any{"roles": map[string]any{"builder": []string{"beta"}}})
			id := "override-" + tc.scope
			g := routingGrant{Commit: commit, RoutingDigest: shaText([]byte(doc)), Task: "default", Phase: "build",
				Override: routingGrantOverride{Source: tc.scope, ID: &id, Patch: patch, PatchDigest: digest, AutoApproved: tc.autoApproved}}
			if !tc.autoApproved {
				decision := strings.Repeat("f", 64)
				g.Override.DecisionDigest = &decision
			}
			body := swarm("task: default", "harness: codex", "model: "+beta)
			f.grant(t, body, g, nil)
			if !f.attempt(t, body) {
				t.Fatalf("%s grant refused: %+v", tc.scope, *f.refusal)
			}
			record := f.bindingRouting(t)
			if record.Model != "beta" || record.Override == nil || record.Override.Source != tc.scope || *record.Override.ID != id ||
				*record.Override.PatchDigest != *digest || !digestPattern.MatchString(record.Override.EffectiveDigest) || record.Commit != commit {
				t.Fatalf("%s override record incomplete: %+v", tc.scope, record)
			}
		})
	}
}

func TestRoutingOverrideRefusals(t *testing.T) {
	commit := strings.Repeat("e", 40)
	cases := []struct {
		name, want string
		edit       func(r map[string]any)
		scope      string
		patch      any
		auto       bool
		decision   bool
	}{
		{name: "locked-path", want: "override-locked-path", scope: "run", decision: true,
			patch: map[string]any{"tasks": map[string]any{"default": map[string]any{"build": "builder", "review": "iterative", "iterate": "iterative"}}}},
		{name: "unlisted-scope", want: "override-scope-refused", scope: "project", decision: true,
			edit:  func(r map[string]any) { r["override"].(map[string]any)["scopes"] = []string{"run"} },
			patch: map[string]any{"roles": map[string]any{"builder": []string{"beta"}}}},
		{name: "auto-approve-false-without-decision", want: "override-unapproved", scope: "run", auto: true,
			patch: map[string]any{"roles": map[string]any{"builder": []string{"beta"}}}},
		{name: "no-approval", want: "override-unapproved", scope: "run",
			patch: map[string]any{"roles": map[string]any{"builder": []string{"beta"}}}},
		{name: "both-approvals", want: "override-unapproved", scope: "run", auto: true, decision: true,
			patch: map[string]any{"roles": map[string]any{"builder": []string{"beta"}}}},
		{name: "not-overridable", want: "override-invalid", scope: "run", decision: true,
			patch: map[string]any{"review": map[string]any{"firstReview": "any"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := routingDocumentText(t, tc.edit)
			f := newRoutingFixture(t, &doc)
			beta := f.rc.Subscriptions["sub-b"].Models[0]
			patch, digest := routingPatch(t, tc.patch)
			id := "override-refused"
			g := routingGrant{Commit: commit, RoutingDigest: shaText([]byte(doc)), Task: "default", Phase: "build",
				Override: routingGrantOverride{Source: tc.scope, ID: &id, Patch: patch, PatchDigest: digest, AutoApproved: tc.auto}}
			if tc.decision {
				decision := strings.Repeat("f", 64)
				g.Override.DecisionDigest = &decision
			}
			body := swarm("task: default", "harness: codex", "model: "+beta)
			f.grant(t, body, g, nil)
			if f.attempt(t, body) || f.refusal.ReasonCode != tc.want || *f.launched != nil {
				t.Fatalf("override not refused with %s: %+v", tc.want, *f.refusal)
			}
		})
	}
	t.Run("digest-mismatch", func(t *testing.T) {
		doc := routingDocumentText(t, nil)
		f := newRoutingFixture(t, &doc)
		alpha := f.rc.Subscriptions["sub-a"].Models[0]
		native := &ownerNativeOverride{Authorizer: "eric", Rationale: "Synthetic owner route", Route: ownerNativeRoute{Harness: "claude", Provider: "fixture-a", Model: alpha, Effort: "high"}}
		body := swarm("task: default", "harness: claude", "model: "+alpha, "effort: high")
		f.grant(t, body, routingGrant{Commit: commit, RoutingDigest: strings.Repeat("0", 64), Task: "default", Phase: "build", Override: routingGrantOverride{Source: "env"}}, native)
		if f.attempt(t, body) || f.refusal.ReasonCode != "routing-digest-mismatch" {
			t.Fatalf("grant for other routing accepted: %+v", *f.refusal)
		}
	})
}

func TestTierLaunchStillUsesTheMatrix(t *testing.T) {
	c, deps, refusal, launched := unpinnedAttemptFixture(t, strings.Repeat("e", 40))
	c.cfg.Routing = routingFixtureConfig(t)
	deps.document = func(context.Context, string, string) (routingDocument, error) {
		t.Fatal("a tier launch read harness.config.json")
		return routingDocument{}, nil
	}
	deps.route = func(context.Context, MatrixConfig, routingBridgeRequest) (routingBridgeResult, error) {
		t.Fatal("a tier launch reached the routing bridge")
		return routingBridgeResult{}, nil
	}
	if _, ok := c.matrixAttempt(context.Background(), 1, attemptIssue, Target{Repo: "example/project"}, map[string]int{"claude": 1}, deps); !ok || *launched == "" {
		t.Fatalf("tier launch refused: %+v", *refusal)
	}
	files, _ := filepath.Glob(filepath.Join(c.cfg.Matrix.ReceiptRoot, "*", "record", "binding.json"))
	raw, _ := os.ReadFile(files[0])
	if strings.Contains(string(raw), `"Routing"`) {
		t.Fatal("a matrix launch recorded repository routing")
	}
	// A brief without tier or role keeps matrix mode (profile defaults) unless it
	// opts into routing; routing and matrix keys never mix.
	for body, want := range map[string]string{
		"/swarm\ntask: default\ntier: feature\n\nSynthetic task":  "brief-routing-invalid",
		"/swarm\nphase: build\nrole: implementation\n\nSynthetic": "brief-routing-invalid",
		"/swarm\nphase: shipping\n\nSynthetic":                    "phase-invalid",
	} {
		c, deps, refusal, _ = unpinnedAttemptFixture(t, strings.Repeat("e", 40))
		deps.document = func(context.Context, string, string) (routingDocument, error) { return routingDocument{}, nil }
		if _, ok := c.matrixAttempt(context.Background(), 1, Issue{ID: "synthetic-node", Number: 1, Title: "Synthetic", Body: body}, Target{Repo: "example/project"}, map[string]int{"claude": 1}, deps); ok || refusal.ReasonCode != want {
			t.Fatalf("mixed or malformed routing brief: got %+v want %s", *refusal, want)
		}
	}
}

// routingGrantStoreFixture is a private owner grant store whose matrix source is
// the pinned Harness checkout, so install runs the real routing preflight.
func routingGrantStoreFixture(t *testing.T, doc string, body string) (*ownerNativeGrantStore, Issue, RoutingConfig) {
	t.Helper()
	is := Issue{Labels: []string{"fixture-target"}, ID: "synthetic-node", Number: 7, Title: "Synthetic routing owner brief", Body: body}
	uid := os.Getuid()
	options := ownerNativePortConfig{Socket: filepath.Join(privateTestRoot(t), "operator.sock"), StoreRoot: privateTestRoot(t), ApprovalRoot: privateTestRoot(t), OperatorUID: &uid}
	rc := routingFixtureConfig(t)
	cfg := &Config{Inbox: "example/inbox", Targets: []Target{{Label: "fixture-target", Repo: "example/project"}}, Matrix: routingHarnessSource(t), Routing: rc}
	cfg.Matrix.ReceiptRoot = privateTestRoot(t)
	deps := configDeps()
	deps.command = func(context.Context, string, string, []byte, ...string) ([]byte, error) {
		return json.Marshal(map[string]any{"id": is.ID, "number": is.Number, "title": is.Title, "body": is.Body, "state": "OPEN", "labels": []any{map[string]any{"name": "fixture-target"}}})
	}
	deps.read = func(context.Context, string, string, string) (string, error) {
		return "| `routing` | matrix `implementation` row |", nil
	}
	deps.document = func(context.Context, string, string) (routingDocument, error) {
		return routingDocument{Present: true, Text: doc}, nil
	}
	store, err := newOwnerNativeGrantStore(context.Background(), cfg, options, deps)
	if err != nil {
		t.Fatal("private fixture bootstrap", err)
	}
	return store, is, rc
}

func TestRoutingGrantProtocolV2(t *testing.T) {
	commit := strings.Repeat("e", 40)
	t.Run("env", func(t *testing.T) {
		doc := routingDocumentText(t, nil)
		rc := routingFixtureConfig(t)
		gamma := rc.Subscriptions["sub-a"].Models[1]
		body := swarm("task: default", "harness: claude", "model: "+gamma, "effort: high", "profile: leaf")
		s, is, _ := routingGrantStoreFixture(t, doc, body)
		r := ownerNativeInstallRequest{SchemaVersion: 2, OperationID: "22222222-2222-4222-8222-222222222222", ApprovalRef: "fixture-routing", IssueNumber: 7, ExpectedIssueID: is.ID,
			Target: "example/project", ExpectedBriefDigest: briefDigest(is), Profile: "leaf",
			NativeOverride: &ownerNativeOverride{Authorizer: "eric", Rationale: "Synthetic owner route", Route: ownerNativeRoute{Harness: "claude", Provider: "fixture-a", Model: gamma, Effort: "high"}},
			Routing:        &ownerNativeRoutingRef{Commit: commit, RoutingDigest: shaText([]byte(doc))}, Task: "default", Phase: "build", Override: &routingGrantOverride{Source: "env"}}
		ack := s.install(context.Background(), r)
		if ack.State != "LIVE" || ack.SchemaVersion != 2 || ack.MatrixRevision != "" || ack.TargetRevision != commit || ack.Routing == nil || *ack.Routing != *r.Routing ||
			ack.Task != "default" || ack.Phase != "build" || ack.Route == nil || ack.Route.Model != gamma || !ownerNativeAckValid(ack) {
			t.Fatalf("v2 env grant not acknowledged LIVE: %+v", ack)
		}
		m, err := s.matrixForIssue(is, r.Target)
		if err != nil || len(m.Grants) != 1 || m.Grants[0].Routing == nil || m.Grants[0].Routing.Commit != commit || m.Grants[0].Tier != "" {
			t.Fatalf("v2 grant absent from admission: %v", err)
		}
		restored, err := newOwnerNativeGrantStore(context.Background(), s.cfg, s.options, s.deps)
		if err != nil || restored.readStatus(context.Background(), r.OperationID).State != "LIVE" {
			t.Fatal("v2 authority not recovered")
		}
		// A v2 request never carries tier or role, and a v1 request never routing.
		mixed := r
		mixed.Tier, mixed.Role = "feature", "implementation"
		legacy := r
		legacy.SchemaVersion = 1
		if ownerNativeRequestValid(mixed) || ownerNativeRequestValid(legacy) {
			t.Fatal("mixed protocol request accepted")
		}
	})
	t.Run("run", func(t *testing.T) {
		doc := routingDocumentText(t, func(r map[string]any) { r["override"].(map[string]any)["autoApprove"] = true })
		rc := routingFixtureConfig(t)
		beta := rc.Subscriptions["sub-b"].Models[0]
		body := swarm("task: default", "harness: codex", "model: "+beta, "profile: leaf")
		s, is, _ := routingGrantStoreFixture(t, doc, body)
		patch, digest := routingPatch(t, map[string]any{"roles": map[string]any{"builder": []string{"beta"}}})
		id := "override-run"
		r := ownerNativeInstallRequest{SchemaVersion: 2, OperationID: "33333333-3333-4333-8333-333333333333", ApprovalRef: "fixture-routing", IssueNumber: 7, ExpectedIssueID: is.ID,
			Target: "example/project", ExpectedBriefDigest: briefDigest(is), Profile: "leaf",
			Routing: &ownerNativeRoutingRef{Commit: commit, RoutingDigest: shaText([]byte(doc))}, Task: "default", Phase: "build",
			Override: &routingGrantOverride{Source: "run", ID: &id, Patch: patch, PatchDigest: digest, AutoApproved: true}}
		ack := s.install(context.Background(), r)
		if ack.State != "LIVE" || ack.SchemaVersion != 2 || ack.Route != nil || !ownerNativeAckValid(ack) {
			t.Fatalf("v2 run grant not acknowledged LIVE: %+v", ack)
		}
		// The install preflight runs the same overlay admission does.
		bad := r
		bad.OperationID = "44444444-4444-4444-8444-444444444444"
		tampered := "{\"roles\":{\"builder\":[\"gamma\"]}}"
		bad.Override = &routingGrantOverride{Source: "run", ID: &id, Patch: &tampered, PatchDigest: digest, AutoApproved: true}
		if ack := s.install(context.Background(), bad); ack.State == "LIVE" {
			t.Fatal("a patch that does not match its digest was installed")
		}
	})
}

func TestRoutingBridgeResultIsStrict(t *testing.T) {
	digest := strings.Repeat("a", 64)
	good := routingBridgeResult{Status: "resolved", Source: "file", RoutingDigest: digest, Task: "default", TaskSource: "explicit", Phase: "build",
		Governed:      &routingPick{OK: true, Role: "builder", Model: "alpha", ModelID: "fixture-model", Family: "family-a", Subscription: "sub-a"},
		Unconstrained: &routingPick{OK: false, Role: "builder", ReasonCode: "no-available-model"}}
	if !good.valid() {
		t.Fatal("control result rejected")
	}
	for name, mutate := range map[string]func(r *routingBridgeResult){
		"unknown-status":  func(r *routingBridgeResult) { r.Status = "launched" },
		"unknown-reason":  func(r *routingBridgeResult) { r.Unconstrained.ReasonCode = "free-text" },
		"missing-pick":    func(r *routingBridgeResult) { r.Governed = nil },
		"bad-digest":      func(r *routingBridgeResult) { r.RoutingDigest = "abc" },
		"bad-phase":       func(r *routingBridgeResult) { r.Phase = "deploy" },
		"refused-pick-id": func(r *routingBridgeResult) { r.Unconstrained.ModelID = "leaked" },
		"newline-model":   func(r *routingBridgeResult) { r.Governed.Model = "a\nb" },
		"price-refused": func(r *routingBridgeResult) {
			r.PriceUnknown = &routingPick{OK: false, ReasonCode: "no-available-model"}
		},
		"price-elsewhere": func(r *routingBridgeResult) { p := *r.Governed; r.PriceUnknown = &p },
	} {
		r := good
		g, u := *good.Governed, *good.Unconstrained
		r.Governed, r.Unconstrained = &g, &u
		mutate(&r)
		if r.valid() {
			t.Fatalf("%s accepted", name)
		}
	}
	priced := good
	priced.PriceUnknown = &routingPick{OK: true, Role: "builder", Model: "alpha", ModelID: "fixture-model", Family: "family-a", Subscription: routingOpenRouter}
	if !priced.valid() {
		t.Fatal("OpenRouter price-unknown pick rejected")
	}
	var decoded routingBridgeResult
	if strictJSON([]byte(`{"status":"refused","reasonCode":"routing-config-invalid","extra":1}`), &decoded) == nil {
		t.Fatal("unknown bridge field accepted")
	}
}

func TestRoutingConfigValidation(t *testing.T) {
	rc := routingFixtureConfig(t)
	model := rc.Subscriptions["sub-a"].Models[0]
	for name, bad := range map[string]RoutingSubscription{
		"unknown-harness": {Harness: "unknown", Provider: "fixture", Models: []string{model}},
		"no-models":       {Harness: "claude", Provider: "fixture"},
		"duplicate":       {Harness: "claude", Provider: "fixture", Models: []string{model, model}},
		"bad-provider":    {Harness: "claude", Provider: "Fixture Provider", Models: []string{model}},
		"variant-in-id":   {Harness: "opencode", Provider: "fixture", Models: []string{model + "#high"}},
	} {
		if len((RoutingConfig{Subscriptions: map[string]RoutingSubscription{"sub-x": bad}}).validate()) == 0 {
			t.Fatalf("%s accepted", name)
		}
	}
	path := filepath.Join(privateTestRoot(t), "config.json")
	writeFixture(t, path, `{"inbox":"example/inbox","routing":{"subscriptions":{},"unknown":true}}`)
	if _, err := loadConfig(path); err == nil {
		t.Fatal("unknown routing config field accepted")
	}
	writeFixture(t, path, `{"inbox":"example/inbox","routing":{"subscriptions":{"sub-x":{"harness":"claude","provider":"fixture","models":[]}}}}`)
	if _, err := loadConfig(path); err == nil {
		t.Fatal("invalid routing subscription accepted")
	}
}

func TestRoutingPace(t *testing.T) {
	now := time.Now()
	g := Gov{Enabled: true, MaxActive: 4, MinActive: 1, WeeklyCeiling: 92, Slack: 5}
	interval := time.Minute
	fresh := quota{ok: true, at: now, five: RateLimit{UsedPct: 10, ResetsAt: now.Add(time.Hour).Unix()}, seven: RateLimit{UsedPct: 95, ResetsAt: now.Add(48 * time.Hour).Unix()}}
	if p := g.routingPace(now, fresh, nil, 0, 0, interval); p != "ahead" {
		t.Fatalf("a window over its ceiling is not ahead: %s", p)
	}
	for name, q := range map[string]quota{"unread": {}, "stale": {ok: true, at: now.Add(-time.Hour), seven: fresh.seven}} {
		if p := g.routingPace(now, q, nil, 0, 0, interval); p != "unknown" {
			t.Fatalf("%s meter judged pace: %s", name, p)
		}
	}
	thin := quota{ok: true, at: now, five: RateLimit{UsedPct: 1, ResetsAt: now.Add(time.Hour).Unix()}, seven: RateLimit{UsedPct: 1, ResetsAt: now.Add(48 * time.Hour).Unix()}}
	if p := g.routingPace(now, thin, nil, 0, 0, interval); p != "unknown" {
		t.Fatalf("thin data judged pace: %s", p)
	}
	if p := (Gov{}).routingPace(now, fresh, nil, 0, 0, interval); p != "unknown" {
		t.Fatalf("disabled governor judged pace: %s", p)
	}
}

// openRouterFixture serves the builder chain's first model only through
// OpenRouter and its second through a native subscription. divybot has no price
// tier for any OpenRouter model, so every OpenRouter row's price is unknown.
func openRouterFixture(t *testing.T, allowHeavyPriced, fallback bool) (routingFixture, string, string) {
	t.Helper()
	doc := routingDocumentText(t, func(r map[string]any) {
		r["subscriptions"] = []any{routingOpenRouter, "sub-b"}
		r["openrouter"] = map[string]any{"lastResort": true, "allowHeavyPriced": allowHeavyPriced}
	})
	f := newRoutingFixture(t, &doc)
	alpha, beta := f.rc.Subscriptions["sub-a"].Models[0], f.rc.Subscriptions["sub-b"].Models[0]
	f.c.cfg.Routing = RoutingConfig{Subscriptions: map[string]RoutingSubscription{
		routingOpenRouter: {Harness: "opencode", Provider: routingOpenRouter, Models: []string{alpha}},
	}}
	if fallback {
		f.c.cfg.Routing.Subscriptions["sub-b"] = f.rc.Subscriptions["sub-b"]
	}
	f.c.cfg.OpenCode = OpenCodeConfig{Providers: map[string]OpenCodeProvider{routingOpenRouter: {MaxActive: 1}}}
	return f, routingOpenRouter + "/" + alpha, beta
}

func TestRoutingOpenRouterHeavyPriced(t *testing.T) {
	t.Run("allow", func(t *testing.T) {
		// The policy allows heavy-priced OpenRouter models: price does not matter.
		f, openRouterModel, beta := openRouterFixture(t, true, true)
		if !f.attempt(t, swarm("task: default", "harness: opencode", "model: "+openRouterModel)) {
			t.Fatalf("allowed OpenRouter route refused: %+v", *f.refusal)
		}
		if record := f.bindingRouting(t); record.Model != "alpha" || *f.agent != "opencode" {
			t.Fatalf("allowed OpenRouter route not launched as resolved: %+v %s", record, *f.agent)
		}
		f, _, _ = openRouterFixture(t, true, true)
		if f.attempt(t, swarm("task: default", "harness: codex", "model: "+beta)) || f.refusal.ReasonCode != "route-mismatch" {
			t.Fatalf("the later step was served although OpenRouter was allowed: %+v", *f.refusal)
		}
	})
	t.Run("deny", func(t *testing.T) {
		// The policy refuses heavy-priced models: the OpenRouter step is withheld,
		// as Harness withholds a heavy-priced row, and the chain moves on.
		f, _, beta := openRouterFixture(t, false, true)
		if !f.attempt(t, swarm("task: default", "harness: codex", "model: "+beta)) {
			t.Fatalf("the step after a withheld OpenRouter row was refused: %+v", *f.refusal)
		}
		if record := f.bindingRouting(t); record.Model != "beta" {
			t.Fatalf("the withheld OpenRouter step was served: %+v", record)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		// An unknown price is never standard-priced: a dispatch naming the OpenRouter
		// model is refused with the reason, with or without a later step.
		for _, fallback := range []bool{true, false} {
			f, openRouterModel, _ := openRouterFixture(t, false, fallback)
			if f.attempt(t, swarm("task: default", "harness: opencode", "model: "+openRouterModel)) ||
				f.refusal.ReasonCode != "openrouter-price-unknown" || *f.launched != nil {
				t.Fatalf("OpenRouter model of unknown price launched (fallback %v): %+v", fallback, *f.refusal)
			}
		}
	})
}

func TestRoutingOpenRouterIsTheHarnessSubscription(t *testing.T) {
	source := routingHarnessSource(t)
	raw, err := os.ReadFile(filepath.Join(source.Source, "packages", "routing", "src", "domain", "model-routing", "policy.ts"))
	if err != nil || !strings.Contains(string(raw), `export const OPENROUTER_SUBSCRIPTION = "`+routingOpenRouter+`";`) {
		t.Fatal("routingOpenRouter differs from the pinned Harness OPENROUTER_SUBSCRIPTION")
	}
	model := routingFixtureConfig(t).Subscriptions["sub-a"].Models[0]
	for name, rc := range map[string]RoutingConfig{
		"openrouter-under-another-name": {Subscriptions: map[string]RoutingSubscription{"relay": {Harness: "opencode", Provider: routingOpenRouter, Models: []string{model}}}},
		"other-provider-as-openrouter":  {Subscriptions: map[string]RoutingSubscription{routingOpenRouter: {Harness: "opencode", Provider: "fixture", Models: []string{model}}}},
	} {
		if len(rc.validate()) == 0 {
			t.Fatalf("%s accepted", name)
		}
	}
	ok := RoutingConfig{Subscriptions: map[string]RoutingSubscription{routingOpenRouter: {Harness: "opencode", Provider: routingOpenRouter, Models: []string{model}}}}
	if problems := ok.validate(); len(problems) != 0 {
		t.Fatalf("OpenRouter subscription refused: %+v", problems)
	}
}

func TestRoutingConfigBytesMustBeUTF8(t *testing.T) {
	revision := strings.Repeat("d", 40)
	bin := t.TempDir()
	writeFixture(t, filepath.Join(bin, "gh"), "#!/bin/sh\ncase \"$2\" in\n*/contents/"+routingConfigFile+"*) cat \"$ROUTING_FILE_JSON\" ;;\n*) printf '[{\"type\":\"file\",\"size\":16}]' ;;\nesac\n")
	_ = os.Chmod(filepath.Join(bin, "gh"), 0700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	serve := func(content []byte) {
		body, _ := json.Marshal(map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString(content)})
		path := filepath.Join(t.TempDir(), "file.json")
		writeFixture(t, path, string(body))
		t.Setenv("ROUTING_FILE_JSON", path)
	}
	serve([]byte(`{"version": 1}` + "\n"))
	if doc, err := readRoutingDocument(context.Background(), "example/project", revision); err != nil || !doc.Present || doc.Text != `{"version": 1}`+"\n" {
		t.Fatalf("valid UTF-8 file not read exactly: %+v %v", doc, err)
	}
	// Encoding the bridge request would turn these bytes into U+FFFD; they are refused first.
	serve([]byte("{\"version\": 1, \"note\": \"\xff\xfe\"}\n"))
	doc, err := readRoutingDocument(context.Background(), "example/project", revision)
	if r := refusalFor(err); err == nil || doc.Present || r.ReasonCode != "routing-config-invalid" || r.Cause != "routing-config.encoding" {
		t.Fatalf("non-UTF-8 file not refused as invalid: present=%v %+v", doc.Present, r)
	}
}
