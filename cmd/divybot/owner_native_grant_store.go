package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// This protocol is private operator authority, never a public snapshot.
type ownerNativePortConfig struct {
	Socket       string `json:"socket"`
	StoreRoot    string `json:"store_root"`
	ApprovalRoot string `json:"approval_root"`
	OperatorUID  *int   `json:"operator_uid"`
}

type ownerNativeInstallRequest struct {
	SchemaVersion       int                  `json:"schema_version"`
	OperationID         string               `json:"operation_id"`
	ApprovalRef         string               `json:"approval_ref"`
	ExpectedIssueID     string               `json:"expected_issue_id"`
	IssueNumber         int                  `json:"issue_number"`
	Target              string               `json:"target"`
	ExpectedBriefDigest string               `json:"expected_brief_digest"`
	Tier                string               `json:"tier,omitempty"`
	Role                string               `json:"role,omitempty"`
	Profile             string               `json:"profile"`
	NativeOverride      *ownerNativeOverride `json:"ownerNativeOverride,omitempty" ownerNative:"nullable"`
	// Schema version 2 (orchid#149) is a repository-routing grant. It replaces
	// tier and role (and the approval's matrix_revision) with the approved routing
	// commit and digest, the task, the phase and the override. ownerNativeOverride
	// is then present only for an env override: the owner's route.
	Routing  *ownerNativeRoutingRef `json:"routing,omitempty"`
	Task     string                 `json:"task,omitempty"`
	Phase    string                 `json:"phase,omitempty"`
	Override *routingGrantOverride  `json:"override,omitempty"`
	// Trigger "comment" binds the grant to a /swarm comment the owner will post on
	// the source issue Target#IssueNumber; ExpectedIssueID is that issue's node ID
	// and ExpectedBriefDigest the sha256 of the exact comment body. Absent = an
	// inbox issue, unchanged.
	Trigger string `json:"trigger,omitempty"`
	// CommentID and AuthorID bind a comment grant to one /swarm comment that
	// already exists, and to its author. Policy is the authority of a grant the
	// Cockpit installs under a saved launch policy instead of an owner approval;
	// its member is the comment author. Absent = the owner's comment to come.
	CommentID int64                       `json:"comment_id,omitempty"`
	AuthorID  int64                       `json:"author_id,omitempty"`
	Policy    *ownerNativePolicyAuthority `json:"policy,omitempty"`
}

// ownerNativePolicyAuthority names the saved launch policy revision that allows
// a member's comment, so every launch it grants is traceable to that revision.
type ownerNativePolicyAuthority struct {
	PolicyID string `json:"policy_id"`
	Revision string `json:"revision"`
	Member   int64  `json:"member"`
}

// ownerNativeRoutingRef names the routing a v2 grant approved: the commit of the
// target repository's harness.config.json and the sha256 of the exact document.
type ownerNativeRoutingRef struct {
	Commit        string `json:"commit"`
	RoutingDigest string `json:"routing_digest"`
}

// routingGrant is the v2 request's routing grant; nil for a v1 request.
func (r ownerNativeInstallRequest) routingGrant() *routingGrant {
	if r.SchemaVersion != 2 || r.Routing == nil || r.Override == nil {
		return nil
	}
	return &routingGrant{Commit: r.Routing.Commit, RoutingDigest: r.Routing.RoutingDigest, Task: r.Task, Phase: r.Phase, Override: *r.Override}
}

// ownerNativeMatrixRevision is the matrix revision a request's approval and
// record bind: the configured pin for v1, none for a v2 routing grant.
func ownerNativeMatrixRevision(r ownerNativeInstallRequest, cfg *Config) string {
	if r.SchemaVersion == 2 {
		return ""
	}
	return cfg.Matrix.Revision
}

type ownerNativeApproval struct {
	SchemaVersion  int                       `json:"schema_version"`
	Authorizer     string                    `json:"authorizer"`
	Inbox          string                    `json:"inbox"`
	MatrixRevision string                    `json:"matrix_revision,omitempty"`
	TargetRevision string                    `json:"target_revision"`
	Request        ownerNativeInstallRequest `json:"request"`
}

type ownerNativeAck struct {
	SchemaVersion int    `json:"schema_version"`
	OperationID   string `json:"operation_id,omitempty"`
	State         string `json:"state"`
	Reason        string `json:"reason,omitempty"`
	// Detail is the plain why of a REFUSED or UNKNOWN answer (which agent or route
	// was refused), so the owner sees the cause and not only the closed reason.
	Detail         string            `json:"detail,omitempty"`
	IssueID        string            `json:"issue_id,omitempty"`
	IssueNumber    int               `json:"issue_number,omitempty"`
	Inbox          string            `json:"inbox,omitempty"`
	Target         string            `json:"target,omitempty"`
	BriefDigest    string            `json:"brief_digest,omitempty"`
	Profile        string            `json:"profile,omitempty"`
	MatrixRevision string            `json:"matrix_revision,omitempty"`
	TargetRevision string            `json:"target_revision,omitempty"`
	Route          *ownerNativeRoute `json:"route,omitempty"`
	RecordChecksum string            `json:"record_checksum,omitempty"`
	// A v2 LIVE answer echoes the granted routing, task and phase.
	Routing *ownerNativeRoutingRef `json:"routing,omitempty"`
	Task    string                 `json:"task,omitempty"`
	Phase   string                 `json:"phase,omitempty"`
}

type ownerNativeIssue struct {
	Issue  Issue    `json:"issue"`
	State  string   `json:"state"`
	Labels []string `json:"labels"`
}

type ownerNativeGrantRecord struct {
	SchemaVersion  int                       `json:"schema_version"`
	Inbox          string                    `json:"inbox"`
	MatrixRevision string                    `json:"matrix_revision,omitempty"`
	TargetRevision string                    `json:"target_revision"`
	ApprovalDigest string                    `json:"approval_digest"`
	Request        ownerNativeInstallRequest `json:"request"`
	Issue          ownerNativeIssue          `json:"bound_issue"`
	Grant          MatrixGrant               `json:"grant"`
}

type ownerNativeIntent struct {
	SchemaVersion  int    `json:"schema_version"`
	OperationID    string `json:"operation_id"`
	RecordChecksum string `json:"record_checksum"`
}

var ownerNativeApprovalRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// An independent snapshot; c.cfg and its grant slice are never modified.
// Files remain the durable authority and are revalidated on scoped admission.
type ownerNativeGrantStore struct {
	mu      sync.Mutex
	cfg     *Config
	options ownerNativePortConfig
	deps    matrixConfigDeps
	active  map[string]ownerNativeGrantRecord
	known   map[string]bool
	// Syscall fault controls, not operator configuration.
	fileSync      func(*os.File) error
	dirSync       func(string) error
	link          func(string, string) error
	activate      func() error
	peerUID       func(*net.UnixConn) (int, error)
	prepareSocket func(string, os.FileInfo, int) error
}

func ownerNativePrivateDir(root string, uid int) bool {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || !privateReceiptRoot(root) {
		return false
	}
	info, err := os.Lstat(root)
	return err == nil && info.IsDir() && info.Mode().Perm() == 0700 && ownerNativeOwned(info, uid)
}

func ownerNativePrivateRead(path string, uid int) ([]byte, error) {
	return ownerNativePrivateReadWithOpen(path, uid, ownerNativeOpen)
}

func ownerNativePrivateReadWithOpen(path string, uid int, open func(string) (*os.File, error)) ([]byte, error) {
	raw, err := privateFileBytes(path, uid, open)
	if err != nil || !utf8.Valid(raw) {
		return nil, errMatrix
	}
	return raw, nil
}

// privateFileBytes reads a private file safely (absolute clean path, private
// owned directory, regular owned 0600 file, no symlink swap, 1 MiB bound) and
// returns its bytes without judging their content.
func privateFileBytes(path string, uid int, open func(string) (*os.File, error)) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !ownerNativePrivateDir(filepath.Dir(path), uid) {
		return nil, errMatrix
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm() != 0600 || !ownerNativeOwned(before, uid) || before.Size() > 1024*1024 {
		return nil, errMatrix
	}
	f, err := open(path)
	if err != nil {
		return nil, errMatrix
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		return nil, errMatrix
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1024*1024+1))
	if err != nil || len(raw) > 1024*1024 {
		return nil, errMatrix
	}
	return raw, nil
}

func ownerNativePortOptionsValid(options ownerNativePortConfig) bool {
	if options.OperatorUID == nil || *options.OperatorUID < 0 || uint64(*options.OperatorUID) >= 4294967295 ||
		!filepath.IsAbs(options.Socket) || filepath.Clean(options.Socket) != options.Socket ||
		!ownerNativePrivateDir(filepath.Dir(options.Socket), *options.OperatorUID) ||
		!ownerNativePrivateDir(options.StoreRoot, os.Getuid()) || !ownerNativePrivateDir(options.ApprovalRoot, *options.OperatorUID) {
		return false
	}
	return options.StoreRoot != options.ApprovalRoot && !strings.HasPrefix(options.ApprovalRoot, options.StoreRoot+string(os.PathSeparator)) && !strings.HasPrefix(options.StoreRoot, options.ApprovalRoot+string(os.PathSeparator))
}

func cloneOwnerNativeConfig(cfg *Config) (*Config, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, errMatrix
	}
	var copy Config
	if json.Unmarshal(raw, &copy) != nil {
		return nil, errMatrix
	}
	copy.cockpit = cfg.cockpit // the cockpit target list is shared, never copied
	return &copy, nil
}

func newOwnerNativeGrantStore(ctx context.Context, cfg *Config, options ownerNativePortConfig, deps matrixConfigDeps) (*ownerNativeGrantStore, error) {
	if cfg == nil || !ownerNativePortOptionsValid(options) || deps.command == nil || deps.read == nil || deps.resolve == nil {
		return nil, errMatrix
	}
	copy, err := cloneOwnerNativeConfig(cfg)
	if err != nil {
		return nil, errMatrix
	}
	if len(validateMatrixConfig(ctx, copy)) > 0 {
		return nil, errMatrix
	}
	uid := *options.OperatorUID
	options.OperatorUID = &uid
	s := &ownerNativeGrantStore{cfg: copy, options: options, deps: deps, active: map[string]ownerNativeGrantRecord{}, known: map[string]bool{}}
	for _, name := range []string{"records", "intents", "claims", "revocations"} {
		path := filepath.Join(options.StoreRoot, name)
		if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
			return nil, errMatrix
		}
		if !ownerNativePrivateDir(path, os.Getuid()) || syncDirectory(options.StoreRoot) != nil {
			return nil, errMatrix
		}
	}
	if err := s.recover(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func ownerNativeRequestValid(r ownerNativeInstallRequest) bool {
	common := actionIDPattern.MatchString(r.OperationID) && ownerNativeApprovalRef.MatchString(r.ApprovalRef) && r.IssueNumber > 0 && cleanText(r.ExpectedIssueID) && len(r.ExpectedIssueID) <= 256 &&
		repositoryName.MatchString(r.Target) && digestPattern.MatchString(r.ExpectedBriefDigest) && profileStem.MatchString(r.Profile) &&
		(r.Trigger == "" || r.Trigger == ownerNativeCommentTrigger) && ownerNativeCommentBindingValid(r)
	switch r.SchemaVersion {
	case 1:
		return common && budgetTierPattern.MatchString(r.Tier) && profileStem.MatchString(strings.ReplaceAll(r.Role, "_", "-")) && validOwnerNativeOverride(r.NativeOverride) &&
			r.Routing == nil && r.Task == "" && r.Phase == "" && r.Override == nil
	case 2:
		// A routing grant names no tier or role; its route is resolved from the
		// repository at admission, except an env override's owner route.
		return common && r.Tier == "" && r.Role == "" && validRoutingGrant(r.routingGrant(), r.NativeOverride)
	}
	return false
}

// ownerNativeCommentBindingValid: a comment ID and its author come together and
// only on a comment trigger; a policy grant always names both, and its member
// is that author.
func ownerNativeCommentBindingValid(r ownerNativeInstallRequest) bool {
	if (r.CommentID == 0) != (r.AuthorID == 0) || r.CommentID < 0 || r.AuthorID < 0 {
		return false
	}
	if r.CommentID != 0 && r.Trigger != ownerNativeCommentTrigger {
		return false
	}
	if p := r.Policy; p != nil { // guard:policy-grant-binds-comment
		return r.CommentID > 0 && p.Member == r.AuthorID && cleanText(p.PolicyID) && len(p.PolicyID) <= 128 && cleanText(p.Revision) && len(p.Revision) <= 128
	}
	return true
}

// ownerNativeAuthorizer is the approval's authority: the owner, or a saved
// launch policy. The two never share an approval digest.
func ownerNativeAuthorizer(r ownerNativeInstallRequest) string {
	if r.Policy != nil {
		return "policy"
	}
	return "eric"
}

func (s *ownerNativeGrantStore) issueKey(n int) string {
	return shaText([]byte(s.cfg.Inbox + "\x00" + strconv.Itoa(n)))
}
func ownerNativeOperationKey(operation string) string { return shaText([]byte(operation)) }
func (s *ownerNativeGrantStore) recordPath(operation string) string {
	return filepath.Join(s.options.StoreRoot, "records", ownerNativeOperationKey(operation)+".json")
}
func (s *ownerNativeGrantStore) intentDir(n int) string {
	return filepath.Join(s.options.StoreRoot, "intents", s.issueKey(n))
}

const ownerNativeCommentTrigger = "comment"

// A grant subject is the issue a grant is bound to: an inbox issue, or a source
// issue whose owner /swarm comment will trigger the launch. Comment subjects use
// their own key space, so a source issue in the inbox repository never shares
// intents with the same issue used as an inbox binding.
type ownerNativeSubject struct {
	comment bool
	repo    string
	number  int
}

func (s *ownerNativeGrantStore) requestSubject(r ownerNativeInstallRequest) ownerNativeSubject {
	if r.Trigger == ownerNativeCommentTrigger {
		return ownerNativeSubject{comment: true, repo: r.Target, number: r.IssueNumber}
	}
	return ownerNativeSubject{repo: s.cfg.Inbox, number: r.IssueNumber}
}

func (s *ownerNativeGrantStore) issueSubject(is Issue) ownerNativeSubject {
	if is.Source != nil {
		return ownerNativeSubject{comment: true, repo: is.Source.Repo, number: is.Source.Number}
	}
	return ownerNativeSubject{repo: s.cfg.Inbox, number: is.Number}
}

func (s *ownerNativeGrantStore) subjectKey(subject ownerNativeSubject) string {
	if subject.comment {
		return shaText([]byte("comment\x00" + strings.ToLower(subject.repo) + "\x00" + strconv.Itoa(subject.number)))
	}
	return s.issueKey(subject.number)
}

func (s *ownerNativeGrantStore) subjectDir(subject ownerNativeSubject) string {
	return filepath.Join(s.options.StoreRoot, "intents", s.subjectKey(subject))
}

func (s *ownerNativeGrantStore) fetchSubject(ctx context.Context, subject ownerNativeSubject) (ownerNativeIssue, error) {
	return s.fetchIssueIn(ctx, subject.repo, subject.number)
}

// subjectCurrent: an inbox issue must still carry the exact brief and target; a
// source issue only has to be the same open issue, because its brief is the
// comment, which is checked by digest at admission.
func (s *ownerNativeGrantStore) subjectCurrent(subject ownerNativeSubject, bound, current ownerNativeIssue, repo string, inert bool) bool {
	if subject.comment {
		return current.State == "OPEN" && bound.Issue.ID == current.Issue.ID && bound.Issue.Number == current.Issue.Number
	}
	return ownerNativeIssueMatches(bound, current, inert) && s.targetMatches(current.Issue, current.Labels, repo)
}

func (s *ownerNativeGrantStore) healthy() bool {
	return ownerNativePortOptionsValid(s.options) && ownerNativePrivateDir(filepath.Join(s.options.StoreRoot, "intents"), os.Getuid()) && ownerNativePrivateDir(filepath.Join(s.options.StoreRoot, "records"), os.Getuid()) && ownerNativePrivateDir(filepath.Join(s.options.StoreRoot, "revocations"), os.Getuid())
}

// A plain sentence for the operator log. The wire reason stays the closed
// override-invalid/grant-conflict pair that Cockpit decodes strictly.
type ownerNativeWhy string

func (w ownerNativeWhy) Error() string { return string(w) }

func ownerNativeExplain(err error, fallback string) string {
	if why, ok := err.(ownerNativeWhy); ok {
		return string(why)
	}
	return fallback
}

// Domain-separates an app approval from operator-file bytes, so removing a file
// still fences a record that the file approved.
const ownerNativeAppApproval = "owner-app-approval-v1\x00"

// approval binds the request to the current inbox, the matrix revision and the
// target revision the record carries: the optional pin, or the head read at install.
func (s *ownerNativeGrantStore) approval(r ownerNativeInstallRequest, revision string) (string, error) {
	if !s.healthy() || !ownerNativeRequestValid(r) {
		return "", ownerNativeWhy("the private grant store is unhealthy or the request is malformed")
	}
	path := filepath.Join(s.options.ApprovalRoot, r.ApprovalRef+".json")
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		// Owner rule (Eric, 2026-10-04): the verified owner's Approve in Cockpit is
		// the approval. Only the operator peer reaches this endpoint, and it is the
		// same UID that owns the approval root, so a file adds no authority. The
		// approval is bound to the current inbox and revisions, as a file would be.
		if !s.targetEnabled(r.Target) {
			return "", ownerNativeWhy("the target is not configured or is disabled")
		}
		if !sourceRevision.MatchString(s.cfg.Matrix.Revision) || !s.revisionAllowed(r.Target, revision) {
			return "", ownerNativeWhy("the matrix or target revision is not pinned")
		}
		raw, err := json.Marshal(ownerNativeApproval{SchemaVersion: r.SchemaVersion, Authorizer: ownerNativeAuthorizer(r), Inbox: s.cfg.Inbox, MatrixRevision: ownerNativeMatrixRevision(r, s.cfg), TargetRevision: revision, Request: r})
		if err != nil {
			return "", errMatrix
		}
		return shaText(append([]byte(ownerNativeAppApproval), raw...)), nil
	}
	raw, err := ownerNativePrivateRead(path, *s.options.OperatorUID)
	var a ownerNativeApproval
	if err != nil || ownerNativeStrictJSON(raw, &a) != nil || a.SchemaVersion != r.SchemaVersion || a.Authorizer != ownerNativeAuthorizer(r) || a.Inbox != s.cfg.Inbox ||
		!sourceRevision.MatchString(s.cfg.Matrix.Revision) || a.MatrixRevision != ownerNativeMatrixRevision(r, s.cfg) ||
		a.TargetRevision != revision || !s.revisionAllowed(r.Target, a.TargetRevision) || !reflect.DeepEqual(a.Request, r) {
		return "", ownerNativeWhy("an operator approval file exists for this launch and does not match it")
	}
	return shaText(raw), nil
}

// revisionAllowed: a full lowercase commit, equal to the target's pin when one is set.
func (s *ownerNativeGrantStore) revisionAllowed(target, revision string) bool {
	pin, pinned := s.cfg.Matrix.TargetRevisions[target]
	return sourceRevision.MatchString(revision) && (!pinned || pin == revision)
}

// installRevision pins authorization evidence, not the run checkout: the pin when one
// is set, else the default-branch head read now. A retried install keeps the
// revision its first attempt recorded; checkout preparation resolves its own fresh base.
// "" when the head cannot be read.
func (s *ownerNativeGrantStore) installRevision(ctx context.Context, r ownerNativeInstallRequest) string {
	if r.SchemaVersion == 2 && r.Routing != nil {
		return r.Routing.Commit // a routing grant's evidence is the approved routing commit
	}
	if pin, pinned := s.cfg.Matrix.TargetRevisions[r.Target]; pinned {
		return pin
	}
	if !s.targetEnabled(r.Target) {
		return "" // refused by the approval; no read for a target Orchid does not serve
	}
	if raw, err := ownerNativePrivateRead(s.recordPath(r.OperationID), os.Getuid()); err == nil {
		var prior ownerNativeGrantRecord
		if ownerNativeStrictJSON(raw, &prior) == nil && reflect.DeepEqual(prior.Request, r) && sourceRevision.MatchString(prior.TargetRevision) {
			return prior.TargetRevision
		}
	}
	head, ok := targetAdmissionRevision(ctx, s.cfg.Matrix, r.Target, s.deps.head)
	if !ok {
		return ""
	}
	return head
}

// targetEnabled: the repository is a configured, enabled target.
func (s *ownerNativeGrantStore) targetEnabled(repo string) bool {
	for _, t := range s.cfg.effectiveTargets() {
		if t.Repo == repo && !t.Disabled {
			return true
		}
	}
	return false
}

// The Go reader binds the whole title/body and also verifies inert issue state.
func (s *ownerNativeGrantStore) fetchIssue(ctx context.Context, n int) (ownerNativeIssue, error) {
	return s.fetchIssueIn(ctx, s.cfg.Inbox, n)
}

func (s *ownerNativeGrantStore) fetchIssueIn(ctx context.Context, repo string, n int) (ownerNativeIssue, error) {
	raw, err := s.deps.command(ctx, "", "gh", nil, "issue", "view", strconv.Itoa(n), "--repo", repo, "--json", "id,number,title,body,state,labels")
	var fields map[string]json.RawMessage
	if err != nil || len(raw) > 1024*1024 || !utf8.Valid(raw) || strictJSON(raw, &fields) != nil {
		return ownerNativeIssue{}, errMatrix
	}
	for _, key := range []string{"id", "number", "title", "body", "state", "labels"} {
		if value, ok := fields[key]; !ok || string(value) == "null" {
			return ownerNativeIssue{}, errMatrix
		}
	}
	var decoded struct {
		ID                 string
		Number             int
		Title, Body, State string
		Labels             []struct{ Name string }
	}
	if json.Unmarshal(raw, &decoded) != nil || !cleanText(decoded.ID) || decoded.Number != n || (decoded.State != "OPEN" && decoded.State != "CLOSED") || len(decoded.Labels) > 128 {
		return ownerNativeIssue{}, errMatrix
	}
	out := ownerNativeIssue{Issue: Issue{ID: decoded.ID, Number: n, Title: decoded.Title, Body: decoded.Body}, State: decoded.State, Labels: []string{}}
	for _, l := range decoded.Labels {
		if !cleanText(l.Name) || len(l.Name) > 128 {
			return ownerNativeIssue{}, errMatrix
		}
		out.Labels = append(out.Labels, l.Name)
	}
	return out, nil
}

// ownerNativeTrigger is the inbox trigger label. An inbox issue launches only
// once it carries it, and an install requires it absent, so the target a grant
// approves is resolved with it counted, exactly as the launch will resolve it.
const ownerNativeTrigger = "harness"

// targetResolution is the target the issue launches in, resolved like the
// launch itself (labels with the trigger, the repo key, the binding title), or
// the plain reason it resolves to none.
func (s *ownerNativeGrantStore) targetResolution(is Issue, labels []string) (Target, string) {
	is.Labels = append(append([]string{}, labels...), ownerNativeTrigger) // guard:grant-target-trigger-label
	tgt, reason, ok := resolveTargetIn(s.cfg.effectiveTargets(), is)
	if !ok {
		return Target{}, "no-target-label"
	}
	return tgt, reason
}

// targetMatches: the issue resolves, with no refusal, to exactly this enabled target.
func (s *ownerNativeGrantStore) targetMatches(is Issue, labels []string, repo string) bool {
	tgt, reason := s.targetResolution(is, labels)
	return reason == "" && !tgt.Disabled && tgt.Repo == repo // guard:grant-target-resolves
}

func ownerNativeIssueMatches(bound ownerNativeIssue, current ownerNativeIssue, inert bool) bool {
	return current.State == "OPEN" && bound.Issue.ID == current.Issue.ID && bound.Issue.Number == current.Issue.Number && briefDigest(bound.Issue) == briefDigest(current.Issue) && (!inert || !containsString(current.Labels, "harness"))
}

func (s *ownerNativeGrantStore) makeRecord(ctx context.Context, r ownerNativeInstallRequest) (ownerNativeGrantRecord, error) {
	revision := s.installRevision(ctx, r)
	digest, err := s.approval(r, revision)
	if err != nil {
		return ownerNativeGrantRecord{}, err
	}
	if r.Trigger == ownerNativeCommentTrigger {
		return s.makeCommentRecord(ctx, r, digest, revision)
	}
	is, err := s.fetchIssue(ctx, r.IssueNumber)
	switch {
	case err != nil:
		return ownerNativeGrantRecord{}, ownerNativeWhy("the inbox issue could not be read")
	case is.State != "OPEN":
		return ownerNativeGrantRecord{}, ownerNativeWhy("the inbox issue is closed")
	case containsString(is.Labels, "harness"):
		return ownerNativeGrantRecord{}, ownerNativeWhy("the inbox issue is already labelled harness")
	case is.Issue.ID != r.ExpectedIssueID:
		return ownerNativeGrantRecord{}, ownerNativeWhy("the inbox issue is not the approved issue")
	case briefDigest(is.Issue) != r.ExpectedBriefDigest:
		return ownerNativeGrantRecord{}, ownerNativeWhy("the brief changed after it was approved")
	case !s.targetMatches(is.Issue, is.Labels, r.Target):
		tgt, reason := s.targetResolution(is.Issue, is.Labels)
		if reason == "" {
			reason = "resolves to " + tgt.Repo
		}
		return ownerNativeGrantRecord{}, ownerNativeWhy("the issue does not launch in the approved target (" + reason + ")")
	}
	found := false
	for _, t := range s.cfg.effectiveTargets() {
		if t.Repo == r.Target && !t.Disabled {
			found = true
		}
	}
	o := parseOverrides(is.Issue.Body)
	profile := o.Profile
	if profile == "" {
		profile = "leaf"
	}
	if !found {
		return ownerNativeGrantRecord{}, ownerNativeWhy("the target is not configured or is disabled")
	}
	if profile != r.Profile {
		return ownerNativeGrantRecord{}, ownerNativeWhy("the brief's profile is not the approved profile")
	}
	input, _ := json.Marshal(MatrixGrant{Tier: r.Tier, Role: r.Role, NativeOverride: r.NativeOverride, Routing: r.routingGrant()})
	grant, problems := bindMatrixGrant(is.Issue, r.Target, input)
	if len(problems) > 0 {
		return ownerNativeGrantRecord{}, ownerNativeWhy("the grant could not be bound to the issue")
	}
	copy, err := cloneOwnerNativeConfig(s.cfg)
	if err != nil {
		return ownerNativeGrantRecord{}, err
	}
	for _, old := range copy.Matrix.Grants {
		if old.IssueID == grant.IssueID && old.Repo == grant.Repo && old.BriefDigest == grant.BriefDigest {
			return ownerNativeGrantRecord{}, ownerNativeWhy("a startup grant already covers this issue and brief")
		}
	}
	copy.Matrix.Grants = append(copy.Matrix.Grants, grant)
	if problems := validateMatrixConfig(ctx, copy); len(problems) > 0 {
		return ownerNativeGrantRecord{}, ownerNativeWhy("the matrix config refuses the grant (" + problems[0].Field + ": " + problems[0].Reason + ")")
	}
	if problems := validateMatrixIssue(ctx, copy, is.Issue, r.Target, s.deps); len(problems) > 0 {
		why := problems[0].Field + ": " + problems[0].Reason
		if problems[0].Reason == "harness-conflict" {
			why += ": " + ownerNativeHarnessConflictWhy(s.cfg.effectiveTargets(), r.Target, r.NativeOverride)
		}
		return ownerNativeGrantRecord{}, ownerNativeWhy("the issue cannot launch on this route (" + why + ")")
	}
	return ownerNativeGrantRecord{SchemaVersion: r.SchemaVersion, Inbox: s.cfg.Inbox, MatrixRevision: ownerNativeMatrixRevision(r, s.cfg), TargetRevision: revision, ApprovalDigest: digest, Request: r, Issue: is, Grant: grant}, nil
}

// makeCommentRecord binds a grant to a source issue before the owner posts the
// trigger. The comment does not exist yet, so its brief is bound by digest only;
// route and profile are checked against the comment when it is admitted.
func (s *ownerNativeGrantStore) makeCommentRecord(ctx context.Context, r ownerNativeInstallRequest, digest, revision string) (ownerNativeGrantRecord, error) {
	is, err := s.fetchIssueIn(ctx, r.Target, r.IssueNumber)
	switch {
	case err != nil:
		return ownerNativeGrantRecord{}, ownerNativeWhy("the source issue could not be read")
	case is.State != "OPEN":
		return ownerNativeGrantRecord{}, ownerNativeWhy("the source issue is closed")
	case is.Issue.ID != r.ExpectedIssueID:
		return ownerNativeGrantRecord{}, ownerNativeWhy("the source issue is not the approved issue")
	}
	grant, ok := s.commentGrant(r, is.Issue)
	if !ok {
		return ownerNativeGrantRecord{}, ownerNativeWhy("the target is not configured or is disabled")
	}
	copy, err := cloneOwnerNativeConfig(s.cfg)
	if err != nil {
		return ownerNativeGrantRecord{}, err
	}
	for _, old := range copy.Matrix.Grants {
		if old.IssueID == grant.IssueID && old.Repo == grant.Repo && old.BriefDigest == grant.BriefDigest {
			return ownerNativeGrantRecord{}, ownerNativeWhy("a startup grant already covers this issue and brief")
		}
	}
	copy.Matrix.Grants = append(copy.Matrix.Grants, grant)
	if problems := validateMatrixConfig(ctx, copy); len(problems) > 0 {
		return ownerNativeGrantRecord{}, ownerNativeWhy("the matrix config refuses the grant (" + problems[0].Field + ": " + problems[0].Reason + ")")
	}
	return ownerNativeGrantRecord{SchemaVersion: r.SchemaVersion, Inbox: s.cfg.Inbox, MatrixRevision: ownerNativeMatrixRevision(r, s.cfg), TargetRevision: revision, ApprovalDigest: digest, Request: r, Issue: is, Grant: grant}, nil
}

// commentGrant is the grant a comment request binds: the source issue, the
// configured target repository and the digest of the comment to come.
func (s *ownerNativeGrantStore) commentGrant(r ownerNativeInstallRequest, source Issue) (MatrixGrant, bool) {
	found := false
	for _, t := range s.cfg.effectiveTargets() {
		if t.Repo == r.Target && !t.Disabled {
			found = true
		}
	}
	input, _ := json.Marshal(MatrixGrant{Tier: r.Tier, Role: r.Role, NativeOverride: r.NativeOverride, Routing: r.routingGrant()})
	grant, problems := bindMatrixGrant(source, r.Target, input)
	grant.BriefDigest = r.ExpectedBriefDigest
	return grant, found && len(problems) == 0
}

func (s *ownerNativeGrantStore) recordValid(record ownerNativeGrantRecord) bool {
	if record.Request.Trigger == ownerNativeCommentTrigger {
		return s.commentRecordValid(record)
	}
	found := false
	for _, target := range s.cfg.effectiveTargets() {
		if target.Repo == record.Request.Target && !target.Disabled {
			found = true
		}
	}
	profile := parseOverrides(record.Issue.Issue.Body).Profile
	if profile == "" {
		profile = "leaf"
	}
	if !found || profile != record.Request.Profile || !s.targetMatches(record.Issue.Issue, record.Issue.Labels, record.Request.Target) {
		return false
	}
	if record.SchemaVersion != record.Request.SchemaVersion || record.Inbox != s.cfg.Inbox || record.MatrixRevision != ownerNativeMatrixRevision(record.Request, s.cfg) || !s.revisionAllowed(record.Request.Target, record.TargetRevision) || !ownerNativeRequestValid(record.Request) ||
		record.Issue.Issue.Number != record.Request.IssueNumber || record.Issue.Issue.ID != record.Request.ExpectedIssueID || record.Grant.BriefDigest != record.Request.ExpectedBriefDigest || !ownerNativeIssueMatches(record.Issue, record.Issue, true) {
		return false
	}
	approval, err := s.approval(record.Request, record.TargetRevision)
	if err != nil || approval != record.ApprovalDigest {
		return false
	}
	for _, old := range s.cfg.Matrix.Grants {
		if old.IssueID == record.Grant.IssueID && old.Repo == record.Grant.Repo && old.BriefDigest == record.Grant.BriefDigest {
			return false
		}
	}
	input, _ := json.Marshal(MatrixGrant{Tier: record.Request.Tier, Role: record.Request.Role, NativeOverride: record.Request.NativeOverride, Routing: record.Request.routingGrant()})
	bound, problems := bindMatrixGrant(record.Issue.Issue, record.Request.Target, input)
	return len(problems) == 0 && reflect.DeepEqual(bound, record.Grant)
}

func (s *ownerNativeGrantStore) commentRecordValid(record ownerNativeGrantRecord) bool {
	r := record.Request
	if record.SchemaVersion != r.SchemaVersion || record.Inbox != s.cfg.Inbox || record.MatrixRevision != ownerNativeMatrixRevision(r, s.cfg) || !s.revisionAllowed(r.Target, record.TargetRevision) || !ownerNativeRequestValid(r) ||
		record.Issue.Issue.Number != r.IssueNumber || record.Issue.Issue.ID != r.ExpectedIssueID || record.Issue.State != "OPEN" || record.Grant.BriefDigest != r.ExpectedBriefDigest {
		return false
	}
	approval, err := s.approval(r, record.TargetRevision)
	if err != nil || approval != record.ApprovalDigest {
		return false
	}
	for _, old := range s.cfg.Matrix.Grants {
		if old.IssueID == record.Grant.IssueID && old.Repo == record.Grant.Repo && old.BriefDigest == record.Grant.BriefDigest {
			return false
		}
	}
	bound, ok := s.commentGrant(r, record.Issue.Issue)
	return ok && reflect.DeepEqual(bound, record.Grant)
}

func (s *ownerNativeGrantStore) publish(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if !ownerNativePrivateDir(dir, os.Getuid()) {
		return errMatrix
	}
	f, err := os.CreateTemp(dir, ".owner-native-")
	if err != nil {
		return errMatrix
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	fileSync := s.fileSync
	if fileSync == nil {
		fileSync = func(f *os.File) error { return f.Sync() }
	}
	syncErr := fileSync(f)
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return errMatrix
	}
	link := s.link
	if link == nil {
		link = os.Link
	}
	if err = link(f.Name(), path); err != nil {
		if !os.IsExist(err) {
			return errMatrix
		}
		prior, e := ownerNativePrivateRead(path, os.Getuid())
		if e != nil || !bytes.Equal(prior, raw) {
			return matrixReason("grant-conflict")
		}
	}
	dirSync := s.dirSync
	if dirSync == nil {
		dirSync = syncDirectory
	}
	if dirSync(dir) != nil {
		return errMatrix
	}
	saved, e := ownerNativePrivateRead(path, os.Getuid())
	if e != nil || !bytes.Equal(saved, raw) {
		return errMatrix
	}
	return nil
}

func ownerNativeFailure(operation, state, reason string) ownerNativeAck {
	return ownerNativeAck{SchemaVersion: 1, OperationID: operation, State: state, Reason: reason}
}

// Every refused or unknown owner grant leaves one plain line in the daemon log.
func (s *ownerNativeGrantStore) refuse(issue int, operation, state, reason, why string) ownerNativeAck {
	subject := "owner grant"
	if issue > 0 {
		subject = fmt.Sprintf("issue #%d: owner grant", issue)
	}
	log.Printf("%s %s %s (%s): %s", subject, operation, state, reason, why)
	ack := ownerNativeFailure(operation, state, reason)
	ack.Detail = ownerNativeDetail(why)
	return ack
}

// ownerNativeDetailLimit bounds the why an answer carries; the log keeps all of it.
const ownerNativeDetailLimit = 256

// ownerNativeDetail is the why as one printable ASCII line within the limit.
func ownerNativeDetail(why string) string {
	line := []byte(strings.TrimSpace(why))
	for i, b := range line {
		if b < 0x20 || b > 0x7e {
			line[i] = ' '
		}
	}
	if len(line) > ownerNativeDetailLimit {
		line = line[:ownerNativeDetailLimit]
	}
	return strings.TrimSpace(string(line))
}

// ownerNativeHarnessConflictWhy explains a harness-conflict: the cockpit target
// does not allow the owner's agent, or else the brief conflicts with the route.
func ownerNativeHarnessConflictWhy(targets []Target, repo string, override *ownerNativeOverride) string {
	if agent := ownerNativeAgentWhy(targets, repo, override); agent != "" {
		return agent
	}
	return "the brief's harness conflicts with the approved route"
}

// ownerNativeAgentWhy names the agent a cockpit target refuses on its repository
// (the repository's Agents setting), or "" when the target allows it or is not a
// cockpit target: then the route's own transport differs from the harness.
func ownerNativeAgentWhy(targets []Target, repo string, override *ownerNativeOverride) string {
	if override == nil {
		return ""
	}
	agent := strings.TrimSuffix(override.Route.Harness, "-run")
	for _, t := range targets {
		if t.Repo == repo && t.cockpit && !t.allowsTransport(agent) {
			return fmt.Sprintf("%s is not allowed on %s (the cockpit allows: %s)", agent, repo, strings.Join(t.Agents, ", "))
		}
	}
	return ""
}

func (s *ownerNativeGrantStore) install(ctx context.Context, r ownerNativeInstallRequest) ownerNativeAck {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.refreshCockpitTargets(time.Now()) // guard:grant-fresh-targets
	if !ownerNativeRequestValid(r) {
		return s.refuse(r.IssueNumber, "", "REFUSED", "override-invalid", "the install request is malformed")
	}
	if revoked, err := s.revocationLocked(r.OperationID); err != nil || revoked != nil {
		return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "grant-conflict", "this operation is revoked or its revocation cannot be read")
	}
	// Detach typed callers too; no caller-owned route pointer enters admission.
	input, _ := json.Marshal(r)
	var detached ownerNativeInstallRequest
	if ownerNativeStrictJSON(input, &detached) != nil {
		return s.refuse(r.IssueNumber, "", "REFUSED", "override-invalid", "the install request could not be detached")
	}
	r = detached
	record, err := s.makeRecord(ctx, r)
	if err != nil {
		return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "override-invalid", ownerNativeExplain(err, "the approved launch could not be bound"))
	}
	// Do not publish a different payload through a previously used operation.
	if _, e := os.Lstat(s.recordPath(r.OperationID)); !os.IsNotExist(e) {
		old, readErr := ownerNativePrivateRead(s.recordPath(r.OperationID), os.Getuid())
		var prior ownerNativeGrantRecord
		if e != nil || readErr != nil || ownerNativeStrictJSON(old, &prior) != nil || !reflect.DeepEqual(prior, record) {
			return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "grant-conflict", "this operation already holds a different grant")
		}
	}
	subject := s.requestSubject(r)
	current, err := s.fetchSubject(ctx, subject)
	if err != nil || !s.subjectCurrent(subject, record.Issue, current, r.Target, true) {
		return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "override-invalid", "the issue changed while the grant was being prepared")
	}
	records, e := ownerNativePrivateEntries(filepath.Join(s.options.StoreRoot, "records"), 1024)
	if e != nil {
		return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "the grant records could not be listed")
	}
	if len(records) == 1024 {
		if _, e = os.Lstat(s.recordPath(r.OperationID)); e != nil {
			return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "grant-conflict", "the grant store holds its maximum number of records")
		}
	}
	dir := s.subjectDir(subject)
	s.known[s.subjectKey(subject)] = true
	if err = os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "the issue grant directory could not be created")
	}
	if !ownerNativePrivateDir(dir, os.Getuid()) || syncDirectory(filepath.Dir(dir)) != nil {
		return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "the issue grant directory is not private")
	}
	entries, err := ownerNativePrivateEntries(dir, 32)
	if err != nil || len(entries) > 32 {
		return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "grant-conflict", "the issue holds its maximum number of grant intents")
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".owner-native-") {
			continue
		}
		raw, e := ownerNativePrivateRead(filepath.Join(dir, entry.Name()), os.Getuid())
		var intent ownerNativeIntent
		if e != nil || ownerNativeStrictJSON(raw, &intent) != nil || intent.SchemaVersion != 1 || !digestPattern.MatchString(intent.RecordChecksum) || !actionIDPattern.MatchString(intent.OperationID) || entry.Name() != ownerNativeOperationKey(intent.OperationID)+".json" {
			return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "an earlier grant intent for this issue is unreadable")
		}
		if intent.OperationID == r.OperationID {
			continue
		}
		oldRaw, e := ownerNativePrivateRead(s.recordPath(intent.OperationID), os.Getuid())
		var old ownerNativeGrantRecord
		if e != nil || ownerNativeStrictJSON(oldRaw, &old) != nil || shaText(oldRaw) != intent.RecordChecksum || old.Request.OperationID != intent.OperationID || s.requestSubject(old.Request) != subject {
			return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "an earlier grant record for this issue is unreadable")
		}
		if old.Grant.BriefDigest == record.Grant.BriefDigest {
			return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "grant-conflict", "another operation already granted this exact brief")
		}
	}
	if len(entries) == 32 {
		if _, e := os.Lstat(filepath.Join(dir, ownerNativeOperationKey(r.OperationID)+".json")); e != nil {
			return s.refuse(r.IssueNumber, r.OperationID, "REFUSED", "grant-conflict", "the issue holds its maximum number of grant intents")
		}
	}
	raw, _ := json.Marshal(record)
	intentRaw, _ := json.Marshal(ownerNativeIntent{SchemaVersion: 1, OperationID: r.OperationID, RecordChecksum: shaText(raw)})
	if err = s.publish(filepath.Join(dir, ownerNativeOperationKey(r.OperationID)+".json"), intentRaw); err != nil {
		return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "the grant intent could not be saved")
	}
	if err = s.publish(s.recordPath(r.OperationID), raw); err != nil {
		return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "the grant record could not be saved")
	}
	if !s.recordValid(record) {
		return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "the saved grant did not read back valid")
	}
	if s.activate != nil && s.activate() != nil {
		return s.refuse(r.IssueNumber, r.OperationID, "UNKNOWN", "override-invalid", "the saved grant could not be activated")
	}
	s.active[r.OperationID] = record
	ack := s.ackLocked(ctx, r.OperationID, true)
	if ack.State == "LIVE" && ack.Route != nil {
		log.Printf("issue #%d: owner grant %s LIVE for %s %s (%s)", r.IssueNumber, r.OperationID, ack.Route.Harness, ack.Route.Model, ack.Route.Effort)
	} else if ack.State == "LIVE" {
		log.Printf("issue #%d: owner grant %s LIVE for routing task %s phase %s (%s override)", r.IssueNumber, r.OperationID, r.Task, r.Phase, r.Override.Source)
	}
	return ack
}

func (s *ownerNativeGrantStore) readRecordLocked(operation string) (ownerNativeGrantRecord, []byte, error) {
	if revoked, err := s.revocationLocked(operation); err != nil || revoked != nil {
		return ownerNativeGrantRecord{}, nil, errMatrix
	}
	record, raw, err := s.readBoundRecordLocked(operation)
	if err != nil || !s.recordValid(record) {
		return record, nil, errMatrix
	}
	return record, raw, nil
}

// Compensation verifies the immutable record and intent, even if the issue,
// approval or current configuration no longer allows admission.
func (s *ownerNativeGrantStore) readBoundRecordLocked(operation string) (ownerNativeGrantRecord, []byte, error) {
	raw, err := ownerNativePrivateRead(s.recordPath(operation), os.Getuid())
	var record ownerNativeGrantRecord
	if err != nil || ownerNativeStrictJSON(raw, &record) != nil || record.SchemaVersion != record.Request.SchemaVersion || record.Request.OperationID != operation || !ownerNativeRequestValid(record.Request) {
		return record, nil, errMatrix
	}
	intentRaw, e := ownerNativePrivateRead(filepath.Join(s.subjectDir(s.requestSubject(record.Request)), ownerNativeOperationKey(operation)+".json"), os.Getuid())
	var intent ownerNativeIntent
	if e != nil || ownerNativeStrictJSON(intentRaw, &intent) != nil || intent.SchemaVersion != 1 || intent.OperationID != operation || intent.RecordChecksum != shaText(raw) {
		return record, nil, errMatrix
	}
	return record, raw, nil
}

func (s *ownerNativeGrantStore) ackLocked(ctx context.Context, operation string, inert bool) ownerNativeAck {
	record, raw, err := s.readRecordLocked(operation)
	if err != nil || !reflect.DeepEqual(s.active[operation], record) {
		return s.refuse(0, operation, "UNKNOWN", "override-invalid", "the saved grant is missing, damaged or no longer valid")
	}
	subject := s.requestSubject(record.Request)
	current, err := s.fetchSubject(ctx, subject)
	if err != nil || !s.subjectCurrent(subject, record.Issue, current, record.Grant.Repo, inert) {
		return s.refuse(0, operation, "REFUSED", "override-invalid", "the issue changed after the grant was saved")
	}
	live := ownerNativeAck{SchemaVersion: record.Request.SchemaVersion, OperationID: operation, State: "LIVE", IssueID: record.Grant.IssueID, IssueNumber: record.Request.IssueNumber, Inbox: record.Inbox, Target: record.Grant.Repo, BriefDigest: record.Grant.BriefDigest, Profile: record.Request.Profile, MatrixRevision: record.MatrixRevision, TargetRevision: record.TargetRevision, RecordChecksum: shaText(raw)}
	if record.Request.NativeOverride != nil {
		route := record.Request.NativeOverride.Route
		live.Route = &route // a project or run routing grant has no fixed route: admission resolves it
	}
	if record.Request.SchemaVersion == 2 {
		ref := *record.Request.Routing
		live.Routing, live.Task, live.Phase = &ref, record.Request.Task, record.Request.Phase
	}
	if subject.comment {
		return live // the brief is the comment to come; admission checks it by digest
	}
	config, e := s.matrixForIssueLocked(ctx, Issue{ID: current.Issue.ID, Number: current.Issue.Number, Title: current.Issue.Title, Body: current.Issue.Body, Labels: current.Labels}, record.Grant.Repo)
	if e != nil {
		return s.refuse(0, operation, "UNKNOWN", "override-invalid", "the issue no longer admits exactly one owner grant")
	}
	request, e := prepareMatrixRequest(config, current.Issue, record.Grant.Repo, parseOverrides(current.Issue.Body))
	if e != nil || !reflect.DeepEqual(request.NativeOverride, record.Request.NativeOverride) || !reflect.DeepEqual(request.Routing, record.Grant.Routing) {
		return s.refuse(0, operation, "UNKNOWN", "override-invalid", "the issue brief no longer carries the granted route")
	}
	return live
}

func (s *ownerNativeGrantStore) readStatus(ctx context.Context, operation string) ownerNativeAck {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !actionIDPattern.MatchString(operation) {
		return s.refuse(0, "", "REFUSED", "override-invalid", "the status request is malformed")
	}
	if revoked, err := s.revocationLocked(operation); err != nil {
		return s.refuse(0, operation, "UNKNOWN", "override-invalid", "the revocation could not be read")
	} else if revoked != nil {
		if s.confirmRevocationLocked(*revoked) != nil {
			return s.refuse(0, operation, "UNKNOWN", "override-invalid", "the revocation could not be synced")
		}
		return revoked.ack()
	}
	return s.ackLocked(ctx, operation, false)
}

func (s *ownerNativeGrantStore) recover(ctx context.Context) error {
	records, err := ownerNativePrivateEntries(filepath.Join(s.options.StoreRoot, "records"), 1024)
	if err != nil || len(records) > 1024 {
		return errMatrix
	}
	for _, entry := range records {
		if strings.HasPrefix(entry.Name(), ".owner-native-") {
			continue
		}
		raw, e := ownerNativePrivateRead(filepath.Join(s.options.StoreRoot, "records", entry.Name()), os.Getuid())
		var record ownerNativeGrantRecord
		if e != nil || ownerNativeStrictJSON(raw, &record) != nil {
			return errMatrix
		}
		key := s.subjectKey(s.requestSubject(record.Request))
		s.known[key] = true
		if entry.Name() != ownerNativeOperationKey(record.Request.OperationID)+".json" {
			return errMatrix
		}
		valid, _, e := s.readRecordLocked(record.Request.OperationID)
		if e == nil {
			if syncDirectory(filepath.Dir(s.recordPath(record.Request.OperationID))) != nil || syncDirectory(s.subjectDir(s.requestSubject(record.Request))) != nil {
				return errMatrix
			}
			s.active[record.Request.OperationID] = valid
		}
	}
	return nil
}

func (s *ownerNativeGrantStore) matrixForIssue(is Issue, repo string) (MatrixConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.matrixForIssueLocked(context.Background(), is, repo)
}

func (s *ownerNativeGrantStore) matrixForIssueContext(ctx context.Context, is Issue, repo string) (MatrixConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.matrixForIssueLocked(ctx, is, repo)
}

func (s *ownerNativeGrantStore) matrixForIssueLocked(ctx context.Context, is Issue, repo string) (MatrixConfig, error) {
	if !s.healthy() {
		return MatrixConfig{}, matrixReason("override-invalid")
	}
	copy, err := cloneOwnerNativeConfig(s.cfg)
	if err != nil {
		return MatrixConfig{}, errMatrix
	}
	subject := s.issueSubject(is)
	key := s.subjectKey(subject)
	dir := s.subjectDir(subject)
	_, statErr := os.Lstat(dir)
	if os.IsNotExist(statErr) && !s.known[key] && subject.comment {
		return MatrixConfig{}, matrixReason("source-grant-missing")
	}
	if os.IsNotExist(statErr) && !s.known[key] {
		// Startup owner grants remain usable, and still fence edited briefs.
		ownerKnown := false
		matches := 0
		for _, grant := range copy.Matrix.Grants {
			if grant.IssueID == is.ID && grant.NativeOverride != nil {
				ownerKnown = true
				if grant.Repo == repo && grant.BriefDigest == briefDigest(is) {
					matches++
				}
			}
		}
		if !ownerKnown {
			return copy.Matrix, nil
		}
		if matches != 1 {
			return MatrixConfig{}, matrixReason("override-invalid")
		}
		current, e := s.fetchSubject(ctx, subject)
		if e != nil || !s.subjectCurrent(subject, ownerNativeIssue{Issue: s.subjectIssue(subject, is)}, current, repo, false) {
			return MatrixConfig{}, matrixReason("override-invalid")
		}
		req, e := prepareMatrixRequest(copy.Matrix, is, repo, parseOverrides(is.Body))
		if e != nil || req.NativeOverride == nil {
			return MatrixConfig{}, matrixReason("override-invalid")
		}
		return copy.Matrix, nil
	}
	entries, err := ownerNativePrivateEntries(dir, 32)
	if err != nil || !ownerNativePrivateDir(dir, os.Getuid()) || len(entries) > 32 {
		return MatrixConfig{}, matrixReason("override-invalid")
	}
	matches := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".owner-native-") {
			continue
		}
		raw, e := ownerNativePrivateRead(filepath.Join(dir, entry.Name()), os.Getuid())
		var intent ownerNativeIntent
		if e != nil || ownerNativeStrictJSON(raw, &intent) != nil || intent.SchemaVersion != 1 || !digestPattern.MatchString(intent.RecordChecksum) || !actionIDPattern.MatchString(intent.OperationID) || entry.Name() != ownerNativeOperationKey(intent.OperationID)+".json" {
			return MatrixConfig{}, matrixReason("override-invalid")
		}
		recordRaw, e := ownerNativePrivateRead(s.recordPath(intent.OperationID), os.Getuid())
		var history ownerNativeGrantRecord
		if e != nil || ownerNativeStrictJSON(recordRaw, &history) != nil || shaText(recordRaw) != intent.RecordChecksum || history.Request.OperationID != intent.OperationID || s.requestSubject(history.Request) != subject {
			return MatrixConfig{}, matrixReason("override-invalid")
		}
		if history.Grant.IssueID == is.ID && history.Grant.Repo == repo && history.Grant.BriefDigest == briefDigest(is) && s.targetMatches(is, is.Labels, repo) &&
			(!subject.comment || commentGrantNames(history.Request, int64(is.Number), sourceAuthor(is))) && (subject.comment || history.Request.CommentID == 0) { // guard:grant-admission-comment-id
			record, _, e := s.readRecordLocked(intent.OperationID)
			if e != nil || !reflect.DeepEqual(s.active[intent.OperationID], record) {
				return MatrixConfig{}, matrixReason("override-invalid")
			}
			if subject.comment && !s.claimLocked(intent.OperationID, is.Number) { // guard:grant-claim-once
				return MatrixConfig{}, matrixReason("grant-conflict")
			}
			copy.Matrix.Grants = append(copy.Matrix.Grants, record.Grant)
			matches++
		}
	}
	// A comment launches only on its own grant (owner rule); an inbox issue with
	// owner intents must match exactly one.
	if matches == 0 && subject.comment { // guard:source-grant-admission
		return MatrixConfig{}, matrixReason("source-grant-missing")
	}
	if matches != 1 {
		return MatrixConfig{}, matrixReason("grant-conflict")
	}
	if subject.comment {
		// The source feed admits a binding only after its own budgeted, conditional
		// check found the trigger and the same open issue; admission adds no read.
		return copy.Matrix, nil // guard:source-admission-no-read
	}
	current, err := s.fetchSubject(ctx, subject)
	if err != nil || !s.subjectCurrent(subject, ownerNativeIssue{Issue: s.subjectIssue(subject, is)}, current, repo, false) {
		return MatrixConfig{}, matrixReason("override-invalid")
	}
	return copy.Matrix, nil
}

// subjectIssue is the issue identity a subject is checked against: a comment
// binding's key is its comment ID, so the source issue number stands in for it.
func (s *ownerNativeGrantStore) subjectIssue(subject ownerNativeSubject, is Issue) Issue {
	if subject.comment {
		is.Number = subject.number
	}
	return is
}

// commentGrantReady is true when exactly one active comment grant matches the
// source issue and the comment body digest, unclaimed or claimed by this binding,
// and the comment's author: a grant naming a comment matches only that comment
// and its author; a grant naming none matches only the owner's comment.
func (s *ownerNativeGrantStore) commentGrantReady(repo string, number int, issueID, digest string, binding int, author int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.healthy() {
		return false
	}
	subject := ownerNativeSubject{comment: true, repo: repo, number: number}
	matches := 0
	for operation, record := range s.active {
		if s.requestSubject(record.Request) != subject || record.Grant.IssueID != issueID || record.Grant.Repo != repo || record.Grant.BriefDigest != digest {
			continue
		}
		if !commentGrantNames(record.Request, int64(binding), author) { // guard:source-grant-author
			continue
		}
		var claim ownerNativeClaim
		raw, err := ownerNativePrivateRead(filepath.Join(s.options.StoreRoot, "claims", ownerNativeOperationKey(operation)+".json"), os.Getuid())
		if err == nil && (ownerNativeStrictJSON(raw, &claim) != nil || claim.Binding != binding) {
			continue // claimed by another comment
		}
		matches++
	}
	return matches == 1
}

// commentGrantNames: a grant bound to a comment names exactly that comment and
// author; an unbound grant is the owner's and names only the owner's comments.
func commentGrantNames(r ownerNativeInstallRequest, comment, author int64) bool {
	if r.CommentID != 0 {
		return r.CommentID == comment && r.AuthorID == author
	}
	return author == ownerGitHubID
}

// commentGrantNamed is true when an active grant names this comment and author
// in this repository. It reads nothing; the full match is commentGrantReady.
func (s *ownerNativeGrantStore) commentGrantNamed(repo string, comment, author int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.healthy() {
		return false
	}
	for _, record := range s.active {
		r := record.Request
		if r.Trigger == ownerNativeCommentTrigger && r.CommentID != 0 && strings.EqualFold(r.Target, repo) && commentGrantNames(r, comment, author) {
			return true
		}
	}
	return false
}

// sourceAuthor is a comment binding's author; none means a binding made when
// only the owner's comments could be bound.
func sourceAuthor(is Issue) int64 {
	if is.Source == nil || is.Source.Author == 0 {
		return ownerGitHubID
	}
	return is.Source.Author
}

type ownerNativeClaim struct {
	SchemaVersion int    `json:"schema_version"`
	OperationID   string `json:"operation_id"`
	Binding       int    `json:"binding"`
}

// claimLocked lets one comment binding use a comment grant. A second comment
// with the same body is refused rather than launched on the same approval.
func (s *ownerNativeGrantStore) claimLocked(operation string, binding int) bool {
	raw, _ := json.Marshal(ownerNativeClaim{SchemaVersion: 1, OperationID: operation, Binding: binding})
	return s.publish(filepath.Join(s.options.StoreRoot, "claims", ownerNativeOperationKey(operation)+".json"), raw) == nil
}

// Directory reads are bounded before allocation, including crash leftovers.
func ownerNativePrivateEntries(path string, limit int) ([]os.DirEntry, error) {
	if !ownerNativePrivateDir(path, os.Getuid()) {
		return nil, errMatrix
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, errMatrix
	}
	f, err := ownerNativeOpen(path)
	if err != nil {
		return nil, errMatrix
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) || !after.IsDir() {
		return nil, errMatrix
	}
	entries, err := f.ReadDir(limit + 1)
	if (err != nil && err != io.EOF) || len(entries) > limit {
		return nil, errMatrix
	}
	return entries, nil
}
