package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Repository routing (orchid#149). A launch whose brief names task:, phase: or
// builder-run:, or whose owner grant is schema version 2, is resolved from the
// target repository's harness.config.json `routing` section (harness#846) at the
// launch commit, by the pinned Harness routing domain, and admitted only when
// the resolved route equals the dispatch's.

// RoutingConfig is private operator configuration: divybot's own discovery of
// which models each policy subscription serves and through which transport.
// The repository file names only the subscription order; it never says which
// transport serves a subscription (harness#846 rule 2). No model is compiled in.
type RoutingConfig struct {
	Subscriptions map[string]RoutingSubscription `json:"subscriptions,omitempty"`
}

// RoutingSubscription binds one routing.subscriptions name to a divybot
// transport and its provider, and lists the wire model ids it serves. A served
// row is available when the governor admits its transport right now.
type RoutingSubscription struct {
	Harness  string   `json:"harness"`
	Provider string   `json:"provider"`
	Models   []string `json:"models"`
}

// routingTask is a routing.tasks name as the dispatch contract spells it.
var routingTask = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// routingPhases are harness#846's phases; build is the default.
var routingPhases = []string{"build", "review", "iterate", "finalReview"}

// routingDefaultEffort is the route effort when the policy routes none: model
// routing v1 has no effort, so the CLI keeps its own default (no flag).
const routingDefaultEffort = "provider_default"

// routingPolicySource names repository routing in dispatch and receipt records,
// where matrix launches name the Harness repository.
const routingPolicySource = "harness-config"

// routingConfigFile is harness#846's one repository file, at the repository root.
const routingConfigFile = "harness.config.json"

// routingConfigLimit is the largest routing file divybot reads, as Cockpit does.
const routingConfigLimit = 256 * 1024

// routingOpenRouter is both the OpenCode provider id of OpenRouter and Harness's
// OPENROUTER_SUBSCRIPTION, the subscription the policy's `openrouter` settings
// (lastResort, allowHeavyPriced) apply to. OpenRouter is served only under that
// name, so those settings cover every OpenRouter row.
const routingOpenRouter = "openrouter"

func (r RoutingConfig) validate() []matrixConfigProblem {
	var out []matrixConfigProblem
	names := make([]string, 0, len(r.Subscriptions))
	for name := range r.Subscriptions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := r.Subscriptions[name]
		field := "routing.subscriptions"
		if !openCodeProviderID.MatchString(name) || !containsString(matrixTransports, s.Harness) || !openCodeProviderID.MatchString(s.Provider) || len(s.Models) == 0 || len(s.Models) > 256 {
			out = append(out, matrixConfigProblem{field, "transport-provider-and-models-required"})
			continue
		}
		if (name == routingOpenRouter) != (s.Provider == routingOpenRouter) {
			// Under another name the repository's openrouter guards would not apply.
			out = append(out, matrixConfigProblem{field, "openrouter-served-only-as-openrouter-subscription"})
			continue
		}
		seen := map[string]bool{}
		for _, model := range s.Models {
			if seen[model] || !openCodeModelID.MatchString(model) || strings.Contains(model, "..") || (s.Harness == "opencode" && strings.Contains(model, "#")) {
				out = append(out, matrixConfigProblem{field, "unique-wire-model-ids-required"})
				break
			}
			seen[model] = true
		}
	}
	return out
}

// routingSource reports whether the pinned Harness checkout carries the routing
// domain this bridge imports. Checked with the matrix contract files.
func routingSourceFiles(source string) bool {
	for _, name := range []string{"domain/harness-config/config.ts", "application/harness-config.ts", "adapters/default-routing.ts",
		"domain/model-routing/select-task.ts", "domain/model-routing/resolve.ts", "domain/model-routing/override.ts",
		"domain/model-routing/latest.ts", "domain/model-routing/policy.ts", "domain/checker.ts"} {
		if st, err := os.Stat(filepath.Join(source, "packages", "routing", "src", name)); err != nil || !st.Mode().IsRegular() {
			return false
		}
	}
	st, err := os.Stat(filepath.Join(source, "packages", "routing", "defaults", "routing.json"))
	return err == nil && st.Mode().IsRegular()
}

// routingDocument is harness.config.json at one commit: its exact text, or absent.
type routingDocument struct {
	Present bool
	Text    string
}

// readRoutingDocument reads harness.config.json at a pinned commit. A root with
// no such entry is absent (the default document applies); anything that cannot
// be read is an error, never absent. A non-file or oversized entry is invalid.
func readRoutingDocument(ctx context.Context, repo, revision string) (routingDocument, error) {
	if !repositoryName.MatchString(repo) || !sourceRevision.MatchString(revision) {
		return routingDocument{}, matrixSite("routing-config.arguments", matrixReason("routing-config-unavailable"))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := matrixCommand(ctx, "", "gh", nil, "api", "repos/"+repo+"/contents?ref="+revision,
		"--jq", `map(select(.name == "`+routingConfigFile+`")) | map({type, size})`)
	if err != nil {
		return routingDocument{}, matrixSite("routing-config.listing", matrixReason("routing-config-unavailable"))
	}
	var entries []struct {
		Type string `json:"type"`
		Size int64  `json:"size"`
	}
	if strictJSON(out, &entries) != nil || len(entries) > 1 {
		return routingDocument{}, matrixSite("routing-config.listing-decode", matrixReason("routing-config-unavailable"))
	}
	if len(entries) == 0 {
		return routingDocument{}, nil
	}
	if entries[0].Type != "file" || entries[0].Size < 0 || entries[0].Size > routingConfigLimit {
		return routingDocument{}, matrixSite("routing-config.entry", matrixReason("routing-config-invalid"))
	}
	raw, err := readRoutingFileBytes(ctx, repo, revision, routingConfigFile)
	if err != nil {
		return routingDocument{}, matrixSite("routing-config.read", matrixReason("routing-config-unavailable"))
	}
	// Checked as bytes: encoding the request for the bridge would otherwise turn
	// invalid UTF-8 into U+FFFD, and the validator would accept another text.
	if !utf8.Valid(raw) {
		return routingDocument{}, matrixSite("routing-config.encoding", matrixReason("routing-config-invalid"))
	}
	return routingDocument{Present: true, Text: string(raw)}, nil
}

//go:embed routing-bridge.ts
var routingBridge string

type routingCatalogueRow struct {
	ID           string `json:"id"`
	Subscription string `json:"subscription"`
	Available    bool   `json:"available"`
}

type routingBridgeOverride struct {
	Scope       string          `json:"scope"`
	Patch       json.RawMessage `json:"patch"`
	EvidenceRef string          `json:"evidenceRef"`
	Approved    bool            `json:"approved"`
}

type routingBridgeRequest struct {
	ConfigText    *string                `json:"configText"`
	Task          string                 `json:"task,omitempty"`
	Labels        []string               `json:"labels"`
	Phase         string                 `json:"phase"`
	Resolve       bool                   `json:"resolve"`
	BuilderModel  string                 `json:"builderModel,omitempty"`
	Catalogue     []routingCatalogueRow  `json:"catalogue"`
	Unconstrained []routingCatalogueRow  `json:"unconstrained"`
	Pace          map[string]string      `json:"pace"`
	Override      *routingBridgeOverride `json:"override,omitempty"`
}

// routingPick is one resolution: the chain step that serves the dispatch, or the
// closed reason none does.
type routingPick struct {
	OK           bool   `json:"ok"`
	Role         string `json:"role"`
	Model        string `json:"model,omitempty"`
	ModelID      string `json:"modelId,omitempty"`
	Family       string `json:"family,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	Skipped      int    `json:"skipped,omitempty"`
	ReasonCode   string `json:"reasonCode,omitempty"`
}

type routingOverrideOutcome struct {
	Changed         []string `json:"changed"`
	EffectiveDigest string   `json:"effectiveDigest"`
}

type routingBridgeResult struct {
	Status        string                  `json:"status"`
	ReasonCode    string                  `json:"reasonCode,omitempty"`
	Problems      []string                `json:"problems,omitempty"`
	Source        string                  `json:"source,omitempty"`
	RoutingDigest string                  `json:"routingDigest,omitempty"`
	Task          string                  `json:"task,omitempty"`
	TaskSource    string                  `json:"taskSource,omitempty"`
	Phase         string                  `json:"phase,omitempty"`
	Override      *routingOverrideOutcome `json:"override"`
	AutoApprove   bool                    `json:"autoApprove,omitempty"`
	BuilderFamily string                  `json:"builderFamily,omitempty"`
	Governed      *routingPick            `json:"governed,omitempty"`
	Unconstrained *routingPick            `json:"unconstrained,omitempty"`
	// PriceUnknown is the OpenRouter pick only an unknown price withheld: present
	// when the policy refuses heavy-priced models and the resolver would otherwise
	// have served an OpenRouter row.
	PriceUnknown *routingPick `json:"priceUnknown,omitempty"`
}

// routingBridgeReasons is every refusal the bridge may return; anything else is
// a resolution failure.
var routingBridgeReasons = map[string]bool{
	"routing-config-invalid": true, "task-unknown": true, "phase-not-routed": true, "no-available-model": true,
	"review-family-unavailable": true, "builder-family-unknown": true, "override-scope-refused": true,
	"override-locked-path": true, "override-invalid": true, "override-unapproved": true,
}

var routingProblem = regexp.MustCompile(`^[a-z][a-z-]{0,63}(@[A-Za-z0-9_.$\[\]]{1,256})?$`)

func (r routingBridgeResult) valid() bool {
	for _, p := range r.Problems {
		if !routingProblem.MatchString(p) {
			return false
		}
	}
	if len(r.Problems) > 16 {
		return false
	}
	switch r.Status {
	case "refused":
		return (routingBridgeReasons[r.ReasonCode] || r.ReasonCode == "routing-resolution-failed") && r.Governed == nil && r.Unconstrained == nil &&
			r.PriceUnknown == nil && (r.RoutingDigest == "" || digestPattern.MatchString(r.RoutingDigest))
	case "validated", "resolved":
		if r.ReasonCode != "" || (r.Source != "file" && r.Source != "default") || !digestPattern.MatchString(r.RoutingDigest) ||
			!routingTask.MatchString(r.Task) || (r.TaskSource != "explicit" && r.TaskSource != "labels" && r.TaskSource != "default") {
			return false
		}
		if r.Status == "validated" {
			return r.Governed == nil && r.Unconstrained == nil && r.PriceUnknown == nil && r.Override == nil && r.Phase == "" && r.BuilderFamily == ""
		}
		if !containsString(routingPhases, r.Phase) || r.Governed == nil || r.Unconstrained == nil || !r.Governed.valid() || !r.Unconstrained.valid() ||
			(r.BuilderFamily != "" && !cleanText(r.BuilderFamily)) {
			return false
		}
		if p := r.PriceUnknown; p != nil && (!p.OK || !p.valid() || p.Subscription != routingOpenRouter) {
			return false
		}
		return r.Override == nil || (digestPattern.MatchString(r.Override.EffectiveDigest) && len(r.Override.Changed) > 0 && len(r.Override.Changed) <= 256)
	}
	return false
}

func (p routingPick) valid() bool {
	if p.Role != "" && !cleanText(p.Role) {
		return false
	}
	if !p.OK {
		return (routingBridgeReasons[p.ReasonCode] || p.ReasonCode == "routing-resolution-failed") && p.Model == "" && p.ModelID == "" && p.Family == "" && p.Subscription == ""
	}
	return p.ReasonCode == "" && cleanText(p.Role) && cleanText(p.Model) && openCodeModelID.MatchString(p.ModelID) && cleanText(p.Family) && openCodeProviderID.MatchString(p.Subscription) && p.Skipped >= 0
}

// resolveRouting runs the pinned Harness routing domain over one request, with
// the same source checks, process group and bounds as the matrix bridge.
func resolveRouting(ctx context.Context, cfg MatrixConfig, request routingBridgeRequest) (routingBridgeResult, error) {
	var result routingBridgeResult
	ctx, cancel := context.WithTimeout(ctx, matrixResolveTimeout)
	defer cancel()
	if e := sourceCheck(ctx, cfg); e != nil {
		return result, e
	}
	if !routingSourceFiles(cfg.Source) {
		return result, matrixSite("routing.source-files", matrixReason("source-invalid"))
	}
	script, e := os.CreateTemp("", "routing-*.ts")
	if e != nil {
		return result, matrixSite("routing.temp-create", errMatrix)
	}
	defer os.Remove(script.Name())
	_, e = script.WriteString(routingBridge)
	closeErr := script.Close()
	if e != nil || closeErr != nil {
		return result, matrixSite("routing.temp-write-close", errMatrix)
	}
	input, e := json.Marshal(request)
	if e != nil {
		return result, matrixSite("routing.encode-request", errMatrix)
	}
	// The Harness package uses NodeNext `.js` specifiers for its `.ts` sources.
	out, e := matrixCommand(ctx, cfg.Source, "deno", input, "run", "--no-config", "--no-lock", "--no-prompt", "--unstable-sloppy-imports", "--allow-read="+cfg.Source, script.Name())
	if e != nil {
		return result, matrixSite("routing.command", e)
	}
	if e := sourceCheck(ctx, cfg); e != nil {
		return result, matrixSite("routing.source-changed", e)
	}
	if strictJSON(out, &result) != nil || !result.valid() {
		return routingBridgeResult{}, matrixSite("routing.decode", errMatrix)
	}
	return result, nil
}

// routingPace is the governor's pace per transport: ahead, not-ahead or unknown.
// Unknown (an unread, stale or thin meter, or no meter at all) counts as not
// ahead in the resolver, so a missing reading never removes an on-pace step.
func (g Gov) routingPace(now time.Time, q quota, samples []QuotaSample, active, prevCap int, sampleInterval time.Duration) string {
	if !g.Enabled || !q.ok || q.at.After(now) || now.Sub(q.at) > 3*sampleInterval {
		return "unknown"
	}
	d := g.decide(now, q, samples, active, prevCap)
	if d.binding == "" { // both windows thin: the governor fails open and judges nothing
		return "unknown"
	}
	if d.overPace {
		return "ahead"
	}
	return "not-ahead"
}

// routingPaces is the pace of every configured subscription. Only native meters
// pace; every other subscription is unknown.
func (c *Coord) routingPaces(now time.Time) map[string]string {
	c.gov.mu.Lock()
	qs := map[string]quota{}
	for k, v := range c.gov.q {
		qs[k] = v
	}
	c.gov.mu.Unlock()
	transport := map[string]string{}
	if c.st != nil {
		c.st.mu.Lock()
		active := c.activeByAccount()
		for _, a := range meteredTransports {
			transport[a] = c.cfg.Governor.routingPace(now, qs[a], c.st.QuotaSamples[a], active[a], c.st.PrevCap[a], c.cfg.Governor.sampleIntervalDur())
		}
		c.st.mu.Unlock()
	}
	paces := map[string]string{}
	for name, s := range c.cfg.Routing.Subscriptions {
		paces[name] = "unknown"
		if p := transport[s.Harness]; p != "" {
			paces[name] = p
		}
	}
	return paces
}

// routingCatalogue is divybot's live catalogue: one row per configured served
// model, available when available(subscription) holds. Rows are sorted so equal
// configuration always yields equal input.
func (r RoutingConfig) catalogue(available func(RoutingSubscription) bool) []routingCatalogueRow {
	rows := []routingCatalogueRow{}
	names := make([]string, 0, len(r.Subscriptions))
	for name := range r.Subscriptions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := r.Subscriptions[name]
		up := available(s)
		for _, model := range s.Models {
			rows = append(rows, routingCatalogueRow{ID: model, Subscription: name, Available: up})
		}
	}
	return rows
}

// launchedRoute is the route a resolution names, as divybot launches it.
func (r RoutingConfig) launchedRoute(p routingPick) (matrixRoute, bool) {
	s, ok := r.Subscriptions[p.Subscription]
	if !p.OK || !ok {
		return matrixRoute{}, false
	}
	model := p.ModelID
	if s.Harness == "opencode" {
		model = s.Provider + "/" + p.ModelID
	}
	return matrixRoute{Provider: s.Provider, Model: model, LogicalModel: p.Model, Effort: routingDefaultEffort,
		RequestedEffort: routingDefaultEffort, Transport: s.Harness, Family: p.Family}, true
}

// dispatchNames reports whether the dispatch's harness, model and effort are
// exactly this route. The comparison never fills a field the dispatch omitted.
func dispatchNames(route matrixRoute, o Overrides, owner bool) bool {
	harness := o.Harness == route.Transport ||
		(owner && (o.Harness == "codex-run" && route.Transport == "codex" || o.Harness == "opencode-run" && route.Transport == "opencode"))
	model := o.Model == route.Model
	if route.Transport == "opencode" {
		native, err := resolveOpenCodeRoute(Overrides{Model: o.Model, Router: o.Router})
		model = err == nil && native.qualifiedModel() == route.Model
	}
	effort := o.Effort == route.Effort || (route.Effort == routingDefaultEffort && o.Effort == "")
	return harness && model && effort
}

func (r routingPick) String() string {
	if !r.OK {
		return "refused " + r.ReasonCode
	}
	return fmt.Sprintf("%s/%s on %s", r.Role, r.Model, r.Subscription)
}
