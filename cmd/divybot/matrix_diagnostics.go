package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

// Only this fixed vocabulary crosses the public log/comment boundary. No native
// error strings, configuration values, source output or issue prose are copied.
var matrixReasons = map[string]struct{ field, hint string }{
	"budget-reached":               {"provider_budgets", "The exact provider/model policy is exhausted or its configured overage limit has been reached."},
	"budget-unavailable":           {"provider_budgets", "Paid admission needs an exact policy, fresh scoped allowance and a verified full-run bound with durable reservations; missing proof cannot permit a launch."},
	"opencode-route-invalid":       {"route.provider/model", "Use an exact qualified OpenCode model; router may agree with its provider prefix, never substitute it."},
	"opencode-variant-unavailable": {"route.effort", "The native catalog must list the exact requested variant; no default or lower effort is substituted."},
	"opencode-catalog-unavailable": {"route.discovery", "The dispatch host's bounded native OpenCode catalog is unavailable or invalid."},
	"opencode-model-unavailable":   {"route.model", "The dispatch host's native catalog does not list the exact configured model."},
	"opencode-state-unavailable":   {"launch.state", "Private per-launch OpenCode state could not be prepared; inspect the existing fence."},
	"opencode-provider-capacity":   {"opencode.providers", "The exact provider requires an explicit positive concurrency limit and a free slot."},
	"agy-settings-unavailable":     {"launch.trust", "AGY needs readable valid effective settings and private trust for the exact checkout; inspect this launch before retrying."},
	"goal-budget-invalid":          {"issue.max-tokens", "Use an exact nonnegative token count or decimal k/m suffix within the supported integer range; omit the key for unknown."},
	"goal-objective-invalid":       {"issue.title", "Provide a nonempty assignment title within the native goal length bound."},
	"goal-prompt-delivery-failed":  {"launch.prompt", "Agent registration was confirmed, but prompt acceptance was not; inspect the run before any new dispatch."},
	"goal-prompt-unconfirmed":      {"launch.prompt", "Agent registration was confirmed, but prompt acceptance was not; inspect the run before any new dispatch."},
	"codex-effort-invalid":         {"route.effort", "The Codex effort is outside the matrix contract; correct the route before launching."},
	"receipt-owner-invalid":        {"matrix.receipt_owner_uid/receipt_owner_gid", "Configure both nonnegative numeric owner IDs, or omit both."},
	"source-missing":               {"matrix.source", "Configure an absolute clean Harness checkout."},
	"source-invalid":               {"matrix.source", "Verify the checkout is clean and HEAD equals matrix.revision."},
	"revision-invalid":             {"matrix.revision", "Configure a full lowercase source commit."},
	"receipt-root-invalid":         {"matrix.receipt_root", "Use an existing private directory, mode 0700, outside Git and without symlink aliases."},
	"target-revision-invalid":      {"matrix.target_revisions", "The target repository's default-branch head could not be read, or its optional pin is not a full lowercase commit."},
	"source-repo-invalid":          {"issue.repo", "Name the source repository once in the /swarm block as repo: owner/name."},
	"source-repo-unavailable":      {"targets", "The source repository is not a configured Orchid target. Orchid never works in another repository instead."},
	"brief-encoding-invalid":       {"comment.body", "Post the /swarm comment with LF line ends; a stray carriage return is never read as part of a value."},
	"source-issue-closed":          {"issue.state", "Reopen the source issue, then post a new /swarm comment."},
	"source-grant-missing":         {"grant", "A comment launches only with a valid Cockpit grant for that exact comment. A final missing-grant refusal means its admission window has closed or no grant endpoint is available."},
	"source-repo-mismatch":         {"issue.repo", "The binding names a source repository that its label target does not match. Add repo: owner/name to the /swarm block."},
	"issue-invalid":                {"inbox", "Verify the inbox repository and issue number."},
	"issue-identity-missing":       {"issue.id", "Fetch the complete GitHub issue identity."},
	"brief-routing-invalid":        {"issue.body", "Correct duplicate or malformed routing fields."},
	"grant-conflict":               {"matrix.grants", "Remove duplicate matching grants or correct tier/role conflicts."},
	"pin-invalid":                  {"matrix.pins", "Configure the named pin and do not combine it with direct model/effort fields."},
	"profile-invalid":              {"issue.profile", "Use a valid profile name and a compatible routing row."},
	"profile-unavailable":          {"matrix.profile_revision", "Ensure the selected profile exists in the Harness repository at matrix.profile_revision (matrix.revision when unset) and is readable."},
	"override-worklog-unavailable": {"matrix.grants.ownerMatrixOverride.worklogPath", "Ensure the override worklog is readable at the pinned target revision."},
	"authorization-required":       {"matrix.grants.authorization", "Add a matching brief-bound privileged-tier authorization with a named authorizer and rationale."},
	"authorization-invalid":        {"matrix.grants.authorization", "Correct the authorizer or rationale in the matching grant."},
	"override-required":            {"matrix.grants.ownerMatrixOverride", "A route deviation requires the trusted owner override and its matching pin."},
	"override-invalid":             {"matrix.grants", "Verify the complete authorized route, authorizer and matching pin. Legacy matrix overrides also require the exact owner worklog entry."},
	"route-unavailable":            {"matrix", "No matrix route is available on the eligible transports."},
	"retry-pins-unavailable":       {"matrix", "The original dispatch pins no longer resolve exactly; start a new issue for a changed route."},
	"routing-invalid":              {"issue.tier/role", "Specify a workload tier and a role allowed by the selected profile."},
	"resolution-failed":            {"matrix", "Verify Deno, the pinned source contract and matrix CLI; resolution could not complete."},
	"quota-unavailable":            {"governor", "Native transports require fresh quota, headroom and capacity; OpenCode requires explicit free provider capacity and native discovery."},
	"harness-conflict":             {"issue.harness", "The requested harness conflicts with the selected matrix transport."},
	"router-unsupported":           {"issue.router", "Router substitution has no supported adapter."},
	"host-unavailable":             {"hosts", "No eligible host has capacity for the selected transport and target."},
	"receipt-persistence-failed":   {"matrix.receipt_root", "Inspect receipt permissions and any existing reservation; never erase a fence to retry blindly."},
	"dispatch-persistence-failed":  {"matrix.receipt_root", "Dispatch binding could not be persisted; inspect the existing reservation."},
	"launch-failed":                {"launch", "Inspect the registration abandonment notice and durable launch fence."},
	"launch-inconclusive":          {"launch", "Launch effects could have occurred; inspect the durable fence and the agent before any new dispatch."},
	"observer-unavailable":         {"route.observed", "Evaluator launch is inconclusive until independent model and session evidence exists."},
	// Repository routing (orchid#149): a launch naming task:, phase: or builder-run:, or bound
	// to a schema-2 owner grant, is resolved from the target repository's harness.config.json.
	"routing-config-invalid":     {"harness.config.json", "The target repository's harness.config.json fails the Harness validator; correct the file. No route is guessed."},
	"routing-config-unavailable": {"harness.config.json", "harness.config.json could not be read at the launch revision; an unreadable file is never treated as absent."},
	"routing-resolution-failed":  {"matrix.source", "Verify Deno and the pinned Harness routing source; repository routing could not complete."},
	"route-mismatch":             {"issue.harness/model/effort", "The dispatch must name exactly the route the repository routing resolves; Orchid never re-routes."},
	"task-unknown":               {"issue.task", "Name a task the repository routing defines, or omit task: to use labels and then default."},
	"phase-invalid":              {"issue.phase", "Use phase build, review, iterate or finalReview."},
	"phase-not-routed":           {"routing.tasks", "The selected task does not route this phase."},
	"no-available-model":         {"routing", "No model in the task's chain is served and available now."},
	"review-family-unavailable":  {"routing", "A first review needs a model of a different family from the builder; none is available."},
	"builder-family-unknown":     {"issue.builder-run", "The builder run's launched model matches no single routing model family."},
	"builder-run-invalid":        {"issue.builder-run", "A review names exactly one dispatched builder run of this target as builder-run: orchid-<id>; other phases name none."},
	"routing-digest-mismatch":    {"grant.routing", "The grant was approved for different routing at its commit; approve the current routing."},
	"override-scope-refused":     {"routing.override.scopes", "The repository does not accept this override scope."},
	"override-locked-path":       {"routing.override.locked", "The override changes a path the repository locks."},
	"override-unapproved":        {"grant.override", "A project or run override needs exactly one approval: the repository's autoApprove with auto_approved, or an owner decision."},
	"openrouter-price-unknown":   {"routing.openrouter", "The repository refuses heavy-priced OpenRouter models, and Orchid has no trustworthy price tier for this one; it is never treated as standard-priced."},
}

type matrixReason string

func (e matrixReason) Error() string { return string(e) }
func (e matrixReason) Unwrap() error { return errMatrix }

var validQuotaTransports = map[string]bool{
	"claude":   true,
	"codex":    true,
	"agy":      true,
	"opencode": true,
}

var validQuotaConditions = map[string]bool{
	"blocked by capacity": true,
	"absent":              true,
	"stale":               true,
	"expired":             true,
	"over ceiling":        true,
}

func validQuotaDetail(detail string) bool {
	if detail == "" {
		return false
	}
	items := strings.Split(detail, ", ")
	if len(items) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, item := range items {
		parts := strings.Split(item, ": ")
		if len(parts) != 2 {
			return false
		}
		transport, cond := parts[0], parts[1]
		if !validQuotaTransports[transport] || seen[transport] {
			return false
		}
		seen[transport] = true
		if !validQuotaConditions[cond] {
			return false
		}
	}
	return true
}

// sourceRepoRefusal reports the source-repository refusals. They are posted as
// plain notices only: the Harness reader's closed launch-state vocabulary does
// not include them yet, and an unknown code would make it reject the record.
// routingRefusals are the repository-routing refusals (orchid#149). Like the
// source-repository refusals they are plain notices only until the Harness
// reader's closed launch-state vocabulary includes them.
var routingRefusals = map[string]bool{
	"routing-config-invalid": true, "routing-config-unavailable": true, "routing-resolution-failed": true, "route-mismatch": true,
	"task-unknown": true, "phase-invalid": true, "phase-not-routed": true, "no-available-model": true, "review-family-unavailable": true,
	"builder-family-unknown": true, "builder-run-invalid": true, "routing-digest-mismatch": true, "override-scope-refused": true,
	"override-locked-path": true, "override-unapproved": true, "openrouter-price-unknown": true,
}

func sourceRepoRefusal(reason string) bool {
	return reason == "source-repo-invalid" || reason == "source-repo-unavailable" || reason == "source-repo-mismatch" ||
		reason == "source-grant-missing" || reason == "brief-encoding-invalid" || reason == "source-issue-closed"
}

func validMatrixRefusal(r matrixRefusal) bool {
	_, ok := matrixReasons[r.ReasonCode]
	if !ok || (r.Cause != "" && !matrixSites[r.Cause]) {
		return false
	}
	inconclusive := r.ReasonCode == "observer-unavailable" || r.ReasonCode == "launch-inconclusive" || r.ReasonCode == "goal-prompt-delivery-failed" || r.ReasonCode == "goal-prompt-unconfirmed"
	if (inconclusive && r.Status != "inconclusive") || (!inconclusive && r.Status != "refused") {
		return false
	}
	if r.Detail != "" && (r.ReasonCode != "quota-unavailable" || !validQuotaDetail(r.Detail)) {
		return false
	}
	return true
}
func refusalFor(err error) matrixRefusal {
	if errors.Is(err, errEvaluatorEvidence) {
		return evaluatorRefusal()
	}
	var reason matrixReason
	if errors.As(err, &reason) {
		status := "refused"
		if reason == "observer-unavailable" || reason == "launch-inconclusive" || reason == "goal-prompt-delivery-failed" || reason == "goal-prompt-unconfirmed" {
			status = "inconclusive"
		}
		r := matrixRefusal{status, string(reason), matrixCause(err), ""}
		if validMatrixRefusal(r) {
			return r
		}
	}
	return matrixRefusal{"refused", "resolution-failed", matrixCause(err), ""}
}

func postMatrixComment(ctx context.Context, repo string, n int, body string) error {
	f, err := os.CreateTemp("", "matrix-comment-*.md")
	if err != nil {
		return errMatrix
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(body)
	closed := f.Close()
	if err != nil || closed != nil {
		return errMatrix
	}
	_, err = run(ctx, "gh", "issue", "comment", fmt.Sprint(n), "--repo", repo, "--body-file", f.Name())
	return err
}

func (c *Coord) reportIssueMatrixRefusal(ctx context.Context, n int, is Issue, r matrixRefusal, post func(context.Context, string, int, string) error) {
	if !validMatrixRefusal(r) {
		r = refusalFor(errMatrix)
	}
	detail := matrixReasons[r.ReasonCode]
	if r.Detail != "" {
		log.Printf("issue #%d: matrix-launch-refused status=%s reason=%s field=%s cause=%s detail=%s; %s", n, r.Status, r.ReasonCode, detail.field, r.Cause, r.Detail, detail.hint)
	} else {
		log.Printf("issue #%d: matrix-launch-refused status=%s reason=%s field=%s cause=%s; %s", n, r.Status, r.ReasonCode, detail.field, r.Cause, detail.hint)
	}
	if c.dry {
		return
	}
	// Pre-launch refusals and post-launch delivery blocks are distinct observations.
	// An inconclusive registered launch must never be called a no-agent refusal.
	if r.ReasonCode == "goal-prompt-unconfirmed" {
		c.publishLaunchState(n, is, "blocked", r.ReasonCode)
	} else if r.Status == "refused" && r.ReasonCode != "launch-failed" && !sourceRepoRefusal(r.ReasonCode) && !routingRefusals[r.ReasonCode] { // guard:source-repo-reader-first
		c.publishLaunchState(n, is, "refused", r.ReasonCode)
	}
	key := shaText([]byte(is.ID + "\x00" + briefDigest(is) + "\x00" + r.ReasonCode + "\x00" + r.Cause + "\x00" + r.Detail))
	c.st.mu.Lock()
	notified := c.st.MatrixNotices[n] == key
	c.st.mu.Unlock()
	c.st.mu.Lock()
	alertJob := c.st.Jobs[n]
	c.st.mu.Unlock()
	c.emitHerdrAlert(ctx, alertJob, "policy", r.ReasonCode)
	if notified {
		return
	}
	body := fmt.Sprintf("divybot: matrix launch %s. Reason: `%s`. Field: `%s`. %s No agent was launched by this refused attempt. %s", r.Status, r.ReasonCode, detail.field, detail.hint, matrixRetryNote)
	if r.ReasonCode == "launch-failed" || r.ReasonCode == "launch-inconclusive" || r.ReasonCode == "dispatch-persistence-failed" || r.ReasonCode == "goal-prompt-delivery-failed" || r.ReasonCode == "goal-prompt-unconfirmed" {
		body = fmt.Sprintf("divybot: matrix launch %s. Reason: `%s`. Field: `%s`. %s Launch outcome requires inspection; this notice does not authorize another attempt.", r.Status, r.ReasonCode, detail.field, detail.hint)
	}
	if r.Cause != "" {
		body += " Cause: `" + r.Cause + "`."
	}
	if r.Detail != "" {
		body += " Detail: `" + r.Detail + "`."
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	state := "refused"
	if r.Status != "refused" {
		state = "blocked"
	}
	if c.postIssueNotice(ctx, n, state, r.ReasonCode, body, post) != nil {
		log.Printf("issue #%d: matrix refusal comment unavailable; will retry", n)
		return
	}
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	if c.st.MatrixNotices == nil {
		c.st.MatrixNotices = map[int]string{}
	}
	c.st.MatrixNotices[n] = key
	if block, ok := c.st.LaunchBlocks[n]; ok && block.Reason == "goal-prompt-unconfirmed" && r.ReasonCode == "goal-prompt-unconfirmed" {
		block.Notified = true
		c.st.LaunchBlocks[n] = block
	}
	if c.st.saveLocked() != nil {
		log.Printf("issue #%d: matrix refusal notification persistence failed", n)
	}
	// A crash between comment and state write may duplicate a comment, never a launch.
}

// Refused attempts are not terminal: tick re-runs matrixAttempt on every poll while the label stays.
const matrixRetryNote = "divybot re-checks this issue on every poll while the label stays, so a later poll may still launch it; a follow-up notice is posted if it does."

// reportMatrixLaunchAfterRefusal closes the loop on a refusal notice. Without it the thread reads
// "no agent was launched" followed by an agent's own output, with nothing explaining the retry.
func (c *Coord) reportMatrixLaunchAfterRefusal(ctx context.Context, n int, post func(context.Context, string, int, string) error) {
	if c.dry || c.st == nil {
		return
	}
	c.st.mu.Lock()
	_, refused := c.st.MatrixNotices[n]
	c.st.mu.Unlock()
	if !refused {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	body := "divybot: a later poll launched an agent for this issue. The earlier matrix refusal notice on this issue is superseded."
	if _, binding := c.sourceBinding(n); binding {
		body = "" // the binding's started reply supersedes its refusal
	}
	if body != "" && post(ctx, c.cfg.Inbox, n, body) != nil {
		log.Printf("issue #%d: superseded-refusal notice unavailable", n)
		return
	}
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	delete(c.st.MatrixNotices, n)
	if c.st.saveLocked() != nil {
		log.Printf("issue #%d: matrix refusal notification persistence failed", n)
	}
}

var matrixSites = map[string]bool{
	"routing-config.arguments":            true,
	"routing-config.entry":                true,
	"routing-config.listing":              true,
	"routing-config.listing-decode":       true,
	"routing-config.read":                 true,
	"routing-config.encoding":             true,
	"routing.builder-run-arguments":       true,
	"routing.builder-run-binding":         true,
	"routing.builder-run-dispatch":        true,
	"routing.builder-run-id":              true,
	"routing.builder-run-model":           true,
	"routing.decode":                      true,
	"routing.source-files":                true,
	"routing.temp-create":                 true,
	"routing.temp-write-close":            true,
	"routing.encode-request":              true,
	"routing.command":                     true,
	"routing.source-changed":              true,
	"spawn.remote-control-mode":           true,
	"spawn.remote-control-name":           true,
	"spawn.remote-control-prepare":        true,
	"spawn.codex-client":                  true,
	"spawn.codex-client-recheck":          true,
	"spawn.remote-control-render":         true,
	"spawn.remote-control-staged-binding": true,
	"spawn.remote-control-identity":       true,
	"spawn.remote-control-proof":          true,
	"spawn.remote-control-proven-binding": true,
	"spawn.remote-control-deadline":       true,
	"spawn.remote-control-observation":    true,
	"launch.remote-control-binding":       true,

	"spawn.opencode-route": true, "spawn.opencode-environment": true, "spawn.opencode-preflight": true, "launch.opencode-route": true,
	"spawn.opencode-binary": true, "spawn.opencode-path": true, "spawn.opencode-session": true, "spawn.opencode-staged-session": true, "launch.opencode-session": true,
	"spawn.native-store-binding": true, "spawn.agy-trust": true, "spawn.agy-readiness": true,
	"attempt.command-render": true, "spawn.command-render": true, "spawn.registration-budget": true,
	"spawn.registration-render": true, "spawn.native-integration": true,
	"spawn.native-binding": true, "dispatch.native-clear": true,
	"receipt.owner-stage": true, "receipt.owner-transfer": true, "receipt.owner-sync": true, "receipt.owner-publish": true, "dispatch.owner-transfer": true,
	"source.arguments": true, "source.head-command": true, "source.revision-mismatch": true, "source.status-command": true, "source.dirty": true,
	"decode.envelope":                      true,
	"output.limit":                         true,
	"command.exit":                         true,
	"command.timeout":                      true,
	"command.canceled":                     true,
	"command.signal":                       true,
	"command.start":                        true,
	"resolve.temp-create":                  true,
	"resolve.temp-write-close":             true,
	"resolve.encode-request":               true,
	"resolve.command-or-source":            true,
	"resolve.route-field":                  true,
	"resolve.route-digest":                 true,
	"json.duplicate-key":                   true,
	"json.delimiter":                       true,
	"json.value":                           true,
	"json.trailing":                        true,
	"json.decode":                          true,
	"routing-file.arguments":               true,
	"routing-file.response":                true,
	"routing-file.base64":                  true,
	"receipt.root-or-key":                  true,
	"receipt.temp-directory":               true,
	"receipt.encode":                       true,
	"receipt.binding-encode":               true,
	"receipt.file-create":                  true,
	"receipt.file-write-sync-close":        true,
	"receipt.directory-sync":               true,
	"receipt.reservation-exists-or-create": true,
	"receipt.publish-sync":                 true,
	"dispatch.nil-receipt":                 true,
	"dispatch.nil-binding":                 true,
	"dispatch.encode":                      true,
	"dispatch.temp-create":                 true,
	"dispatch.write-sync-close":            true,
	"dispatch.publish-sync":                true,
	"directory.open":                       true,
	"resolve.command":                      true,
	"resolve.source-changed":               true,
	"routing-file.command":                 true,
	"target-head.arguments":                true,
	"target-head.command":                  true,
	"attempt.nil-receipt":                  true,
	"attempt.profile-read":                 true,
	"spawn.receipt-claim":                  true,
	"spawn.launching-binding":              true,
	"spawn.dispatched-binding":             true,
	"spawn.environment":                    true,
	"spawn.agent-start":                    true,
	"spawn.agent-envelope":                 true,
	"spawn.workspace-create":               true,
	"spawn.workspace-envelope":             true,
	"spawn.workspace-handles":              true,
	"launch.target":                        true,
	"launch.auth-sync":                     true,
	"launch.worktree-location":             true,
	"launch.worktree":                      true,
	"launch.worktree-origin":               true,
	"launch.goal-file":                     true,
	"launch.fence":                         true,
	"launch.registration":                  true,
	"launch.state-save":                    true,
}

type matrixSiteError struct {
	site  string
	cause error
}

func (e *matrixSiteError) Error() string { return "matrix-refused: " + e.site }
func (e *matrixSiteError) Unwrap() error { return e.cause }
func matrixSite(site string, cause error) error {
	if cause == nil {
		cause = errMatrix
	}
	return &matrixSiteError{site, cause}
}
func matrixCause(err error) string {
	// Preserve the innermost named cause: wrappers cannot erase the originating site.
	site := ""
	for err != nil {
		if e, ok := err.(*matrixSiteError); ok && matrixSites[e.site] {
			site = e.site
		}
		err = errors.Unwrap(err)
	}
	return site
}
func refusalWithReason(err error, code string) matrixRefusal {
	r := refusalFor(matrixReason(code))
	r.Cause = matrixCause(err)
	return r
}
func refusalForQuota(detail string) matrixRefusal {
	r := refusalFor(matrixReason("quota-unavailable"))
	r.Detail = detail
	return r
}
