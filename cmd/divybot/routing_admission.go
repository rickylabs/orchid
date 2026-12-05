package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// routingGrant is the routing part of an owner grant (owner-native protocol v2).
// It replaces matrix_revision, tier and role: the grant names the routing the
// owner approved (the file's commit and digest), the task and phase it routes,
// and the override that applies, if any.
type routingGrant struct {
	Commit        string               `json:"commit"`
	RoutingDigest string               `json:"routing_digest"`
	Task          string               `json:"task"`
	Phase         string               `json:"phase"`
	Override      routingGrantOverride `json:"override"`
}

// routingGrantOverride is one of three sources. env changes the route only, as
// an owner route does today (its route is the grant's ownerNativeOverride).
// project and run are Cockpit overrides of the repository routing: Patch is the
// exact patch text and PatchDigest its sha256, applied with the Harness overlay
// against the file at Commit. One of AutoApproved or DecisionDigest approves it.
type routingGrantOverride struct {
	Source         string  `json:"source"`
	ID             *string `json:"id" ownerNative:"nullable"`
	PatchDigest    *string `json:"patch_digest" ownerNative:"nullable"`
	DecisionDigest *string `json:"decision_digest" ownerNative:"nullable"`
	AutoApproved   bool    `json:"auto_approved"`
	Patch          *string `json:"patch,omitempty"`
}

// routingPatchLimit bounds one override patch, well inside the routing file limit.
const routingPatchLimit = 64 * 1024

var routingOverrideID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// validRoutingGrant checks shape only. Approval and the overlay itself are
// decided at admission, against the file at the grant's commit.
func validRoutingGrant(g *routingGrant, native *ownerNativeOverride) bool {
	if g == nil || !sourceRevision.MatchString(g.Commit) || !digestPattern.MatchString(g.RoutingDigest) ||
		!routingTask.MatchString(g.Task) || !containsString(routingPhases, g.Phase) {
		return false
	}
	o := g.Override
	switch o.Source {
	case "env":
		return o.ID == nil && o.PatchDigest == nil && o.DecisionDigest == nil && !o.AutoApproved && o.Patch == nil && validOwnerNativeOverride(native)
	case "project", "run":
		if native != nil || o.ID == nil || !routingOverrideID.MatchString(*o.ID) || o.Patch == nil || *o.Patch == "" ||
			len(*o.Patch) > routingPatchLimit || !json.Valid([]byte(*o.Patch)) || o.PatchDigest == nil || *o.PatchDigest != shaText([]byte(*o.Patch)) {
			return false
		}
		return o.DecisionDigest == nil || digestPattern.MatchString(*o.DecisionDigest)
	}
	return false
}

// routingRecord is what a routing launch records in binding.json and receipt.json:
// the routing it read and how, the resolution and the override that applied.
type routingRecord struct {
	Source        string                 `json:"source"` // file | default
	Commit        string                 `json:"commit"`
	RoutingDigest string                 `json:"routingDigest"`
	Task          string                 `json:"task"`
	TaskSource    string                 `json:"taskSource"` // explicit | labels | default | grant
	Phase         string                 `json:"phase"`
	Role          string                 `json:"role,omitempty"`
	Model         string                 `json:"model,omitempty"`
	BuilderFamily string                 `json:"builderFamily,omitempty"`
	Override      *routingRecordOverride `json:"override,omitempty"`
}

type routingRecordOverride struct {
	Source          string  `json:"source"`
	ID              *string `json:"id"`
	PatchDigest     *string `json:"patchDigest"`
	DecisionDigest  *string `json:"decisionDigest"`
	AutoApproved    bool    `json:"autoApproved"`
	EffectiveDigest string  `json:"effectiveDigest,omitempty"`
}

// routingPhase is the brief's phase, build when it names none.
func routingPhase(o Overrides) string {
	if o.Phase == "" {
		return "build"
	}
	return o.Phase
}

// routingBriefKeys reports whether the brief uses any routing-only key.
func routingBriefKeys(o Overrides) bool {
	return o.Task != "" || o.Phase != "" || o.BuilderRun != ""
}

var builderRunID = regexp.MustCompile(`^orchid-([a-f0-9]{64})$`)

// builderRunModel reads the launched wire model of the builder run a review
// names, from its own dispatch record. Only a dispatched run of the same target
// repository counts; anything else is unknown, never guessed.
func builderRunModel(root, run, repo string) (string, error) {
	m := builderRunID.FindStringSubmatch(run)
	if m == nil || !privateReceiptRoot(root) {
		return "", matrixSite("routing.builder-run-arguments", matrixReason("builder-run-invalid"))
	}
	record := filepath.Join(root, m[1], "record")
	var d dispatchBinding
	if readPrivateActionJSON(filepath.Join(record, "dispatch.json"), &d) != nil || d.SchemaVersion != 1 || d.RunID != run || d.State != "dispatched" {
		return "", matrixSite("routing.builder-run-dispatch", matrixReason("builder-run-invalid"))
	}
	var b map[string]json.RawMessage
	var bound string
	if readPrivateActionJSON(filepath.Join(record, "binding.json"), &b) != nil || json.Unmarshal(b["Repo"], &bound) != nil || bound != repo {
		return "", matrixSite("routing.builder-run-binding", matrixReason("builder-run-invalid"))
	}
	model := d.Model
	if d.Source == "opencode" {
		// The routing document names provider-free ids; the provider is divybot's.
		native, err := resolveOpenCodeRoute(Overrides{Model: d.Model, Router: d.Provider})
		if err != nil {
			return "", matrixSite("routing.builder-run-model", matrixReason("builder-run-invalid"))
		}
		model = native.Model
	}
	if !openCodeModelID.MatchString(model) {
		return "", matrixSite("routing.builder-run-id", matrixReason("builder-run-invalid"))
	}
	return model, nil
}

// routingCause carries a closed routing reason over the error that caused it,
// so the refusal keeps the innermost named site.
type routingCause struct {
	code string
	err  error
}

func (e *routingCause) Error() string { return e.code }
func (e *routingCause) Unwrap() error { return e.err }

// errRoutingQuota: the step that would serve the dispatch is blocked only by
// quota or provider capacity, so quota is the cause, not the routing.
var errRoutingQuota = errors.New("routing-quota")

func routingRefusalFor(err error) matrixRefusal {
	var cause *routingCause
	if errors.As(err, &cause) {
		return refusalWithReason(cause.err, cause.code)
	}
	return refusalFor(err)
}

// routingLaunch is one routing resolution. Admission and the matrix validate
// preflight differ only in what is available now and in pace.
type routingLaunch struct {
	cfg       MatrixConfig
	routing   RoutingConfig
	target    Target
	labels    []string
	o         Overrides
	req       *matrixRequest
	revision  func() (string, bool)
	available func(RoutingSubscription) bool // governed: may launch now
	served    func(RoutingSubscription) bool // ignores only quota and provider capacity
	pace      map[string]string
	document  func(context.Context, string, string) (routingDocument, error)
	route     func(context.Context, MatrixConfig, routingBridgeRequest) (routingBridgeResult, error)
}

// resolve reads harness.config.json at the launch revision, resolves the dispatch
// with the pinned Harness routing domain and returns the route only when the
// dispatch names it exactly. It never re-routes: any difference is route-mismatch.
func (l routingLaunch) resolve(ctx context.Context) (matrixRoute, *routingRecord, error) {
	o, req := l.o, l.req
	phase := routingPhase(o)
	if !containsString(routingPhases, phase) {
		return matrixRoute{}, nil, matrixReason("phase-invalid")
	}
	if (phase == "review") != (o.BuilderRun != "") {
		// Only a first review needs the builder's family; any other phase naming a
		// builder run is a malformed brief, not a reason to guess.
		return matrixRoute{}, nil, matrixReason("builder-run-invalid")
	}
	grant := req.Routing
	if grant != nil {
		if pin, pinned := l.cfg.TargetRevisions[l.target.Repo]; pinned && pin != grant.Commit {
			return matrixRoute{}, nil, matrixReason("target-revision-invalid")
		}
	}
	revision, ok := l.revision()
	if !ok || !sourceRevision.MatchString(revision) {
		return matrixRoute{}, nil, matrixReason("target-revision-invalid")
	}
	request := routingBridgeRequest{Task: o.Task, Labels: append([]string{}, l.labels...), Phase: phase, Resolve: true}
	if grant != nil {
		request.Task = grant.Task // the approved task; prepareMatrixRequest refused a brief that names another
	}
	if phase == "review" {
		model, err := builderRunModel(l.cfg.ReceiptRoot, o.BuilderRun, l.target.Repo)
		if err != nil {
			return matrixRoute{}, nil, err
		}
		request.BuilderModel = model
	}
	document := l.document
	if document == nil {
		document = readRoutingDocument
	}
	doc, err := document(ctx, l.target.Repo, revision)
	if err != nil {
		code := refusalFor(err).ReasonCode
		if code != "routing-config-invalid" {
			code = "routing-config-unavailable" // unreadable is never absent
		}
		return matrixRoute{}, nil, &routingCause{code, err}
	}
	if doc.Present {
		text := doc.Text
		request.ConfigText = &text
	}
	request.Catalogue = l.routing.catalogue(l.available)
	request.Unconstrained = l.routing.catalogue(l.served)
	request.Pace = l.pace
	env := grant != nil && grant.Override.Source == "env"
	var override *routingRecordOverride
	if grant != nil {
		g := grant.Override
		override = &routingRecordOverride{Source: g.Source, ID: g.ID, PatchDigest: g.PatchDigest, DecisionDigest: g.DecisionDigest, AutoApproved: g.AutoApproved}
		if !env {
			if g.AutoApproved == (g.DecisionDigest != nil) {
				// Exactly one approval: the repository's autoApprove, or the owner's decision.
				return matrixRoute{}, nil, matrixReason("override-unapproved")
			}
			request.Override = &routingBridgeOverride{Scope: g.Source, Patch: json.RawMessage(*g.Patch), EvidenceRef: *g.ID, Approved: g.DecisionDigest != nil}
		}
	}
	// An env route replaces resolution; the file must still validate at the
	// approved commit and digest, and select the approved task.
	request.Resolve = !env
	bridge := l.route
	if bridge == nil {
		bridge = resolveRouting
	}
	result, err := bridge(ctx, l.cfg, request)
	if err != nil {
		return matrixRoute{}, nil, &routingCause{"routing-resolution-failed", err}
	}
	if grant != nil && result.RoutingDigest != "" && result.RoutingDigest != grant.RoutingDigest {
		return matrixRoute{}, nil, matrixReason("routing-digest-mismatch")
	}
	if result.Status == "refused" {
		return matrixRoute{}, nil, matrixReason(result.ReasonCode)
	}
	if env != (result.Status == "validated") || !env && result.Status != "resolved" {
		return matrixRoute{}, nil, matrixReason("routing-resolution-failed")
	}
	if grant != nil && result.Task != grant.Task {
		return matrixRoute{}, nil, matrixReason("grant-conflict")
	}
	record := &routingRecord{Source: result.Source, Commit: revision, RoutingDigest: result.RoutingDigest, Task: result.Task,
		TaskSource: result.TaskSource, Phase: phase, BuilderFamily: result.BuilderFamily, Override: override}
	if grant != nil {
		record.TaskSource = "grant" // the approved task, sent to the resolver as explicit
	}
	var route matrixRoute
	if env {
		native := req.NativeOverride.Route
		route = matrixRoute{Provider: native.Provider, Model: native.Model, Effort: native.Effort, RequestedEffort: native.Effort, Transport: native.Harness}
	} else {
		if result.Override != nil && override != nil {
			override.EffectiveDigest = result.Override.EffectiveDigest
		}
		if !result.Governed.OK {
			if l.priceWithheld(result, o) {
				return matrixRoute{}, nil, matrixReason("openrouter-price-unknown")
			}
			if result.Unconstrained.OK {
				if s, known := l.routing.Subscriptions[result.Unconstrained.Subscription]; known && !l.available(s) {
					return matrixRoute{}, nil, errRoutingQuota
				}
			}
			return matrixRoute{}, nil, matrixReason(result.Governed.ReasonCode)
		}
		var known bool
		if route, known = l.routing.launchedRoute(*result.Governed); !known {
			return matrixRoute{}, nil, matrixReason("routing-resolution-failed")
		}
		record.Role, record.Model = result.Governed.Role, result.Governed.Model
	}
	route.Digest = result.RoutingDigest
	if !dispatchNames(route, o, req.owner) {
		if !env && l.priceWithheld(result, o) {
			return matrixRoute{}, nil, matrixReason("openrouter-price-unknown")
		}
		return matrixRoute{}, nil, matrixReason("route-mismatch") // never re-routed
	}
	return route, record, nil
}

// priceWithheld reports whether the dispatch names exactly the OpenRouter route
// that only an unknown price withheld. divybot has no trustworthy price tier, so
// that route is refused, with this reason rather than as a mismatch.
func (l routingLaunch) priceWithheld(result routingBridgeResult, o Overrides) bool {
	if result.PriceUnknown == nil {
		return false
	}
	route, known := l.routing.launchedRoute(*result.PriceUnknown)
	return known && dispatchNames(route, o, l.req.owner)
}

// routingAdmission is live admission of a routing launch: the governed catalogue
// is what the governor, provider capacity and the target allow now.
func (c *Coord) routingAdmission(ctx context.Context, cfg MatrixConfig, target Target, labels []string, o Overrides, req *matrixRequest,
	budget map[string]int, now time.Time, d matrixAttemptDeps, revisionOf func() (string, bool), report func(matrixRefusal)) (matrixRoute, *routingRecord, bool) {
	conditions := c.quotaAvailability(req, budget, now)
	for provider, limit := range c.cfg.OpenCode.Providers {
		if limit.MaxActive > 0 && budget["opencode:"+provider] > 0 {
			req.OpenCodeProviders = append(req.OpenCodeProviders, provider)
		}
	}
	launch := routingLaunch{cfg: cfg, routing: c.cfg.Routing, target: target, labels: labels, o: o, req: req, revision: revisionOf,
		served: c.routingServed(target), pace: c.routingPaces(now), document: d.document, route: d.route}
	launch.available = func(s RoutingSubscription) bool {
		return launch.served(s) && containsString(req.Available, s.Harness) && (s.Harness != "opencode" || containsString(req.OpenCodeProviders, s.Provider))
	}
	route, record, err := launch.resolve(ctx)
	if errors.Is(err, errRoutingQuota) {
		report(refusalForQuota(strings.Join(conditions, ", ")))
		return matrixRoute{}, nil, false
	}
	if err != nil {
		report(routingRefusalFor(err))
		return matrixRoute{}, nil, false
	}
	return route, record, true
}

// routingServed: the target allows the transport, and an OpenCode provider has a
// configured pool. Quota and free capacity are admission's, not this.
func (c *Coord) routingServed(target Target) func(RoutingSubscription) bool {
	return routingServedBy(c.cfg.OpenCode, target)
}

func routingServedBy(oc OpenCodeConfig, target Target) func(RoutingSubscription) bool {
	return func(s RoutingSubscription) bool {
		return target.allowsTransport(s.Harness) && (s.Harness != "opencode" || oc.Providers[s.Provider].MaxActive > 0)
	}
}

// validateRoutingIssue is the routing launch preflight: policy with hypothetical
// availability of every served subscription, never quota or placement.
func validateRoutingIssue(ctx context.Context, cfg *Config, target Target, is Issue, o Overrides, req matrixRequest, profile string, d matrixConfigDeps) []matrixConfigProblem {
	launch := routingLaunch{cfg: cfg.Matrix, routing: cfg.Routing, target: target, labels: is.Labels, o: o, req: &req,
		served: routingServedBy(cfg.OpenCode, target), pace: map[string]string{}, document: d.document, route: d.route}
	launch.available = launch.served
	launch.revision = func() (string, bool) {
		if req.Routing != nil {
			return req.Routing.Commit, true
		}
		return targetAdmissionRevision(ctx, cfg.Matrix, target.Repo, d.head)
	}
	route, _, err := launch.resolve(ctx)
	if err != nil {
		r := routingRefusalFor(err)
		return configProblem(matrixReasons[r.ReasonCode].field, r.ReasonCode)
	}
	if routerErr := routeRouterError(route, o); routerErr != nil {
		return configProblem("issue.router", string(routerErr.(matrixReason)))
	}
	if !target.allowsTransport(route.Transport) {
		return configProblem("issue.harness", "harness-conflict")
	}
	if _, _, err := resolveRouteBudget(cfg.Matrix, route.Tier, profile, o); err != nil {
		return configProblem("issue.max-tokens", closedGoalReason(err))
	}
	return nil
}

// receiptForRouting is the policy receipt of a routing launch. It keeps the
// fixed unknown-observation vocabulary and names repository routing, not a
// matrix revision, as the selection source.
func receiptForRouting(route matrixRoute, record *routingRecord, native *ownerNativeOverride) matrixReceipt {
	receipt := receiptFor(MatrixConfig{Revision: record.Commit}, route)
	receipt.Resolution.SourceRepository = routingPolicySource
	if native != nil {
		receipt.Resolution.SourceRepository = ownerNativeSource
		receipt.OwnerNativeOverride = native
	}
	receipt.Routing = record
	return receipt
}
