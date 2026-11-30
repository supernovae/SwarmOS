package lease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workspace"
)

// PolicyBaseline describes one side of the approval comparison.
type PolicyBaseline struct {
	Task          string            `json:"task_digest"`
	Base          string            `json:"base_sha"`
	Branch        string            `json:"base_branch"`
	DefaultBranch string            `json:"resolved_default_branch,omitempty"`
	Policy        string            `json:"policy_digest"`
	Tree          string            `json:"policy_tree"`
	Gate          contract.GateMode `json:"gate"`
	config        *contract.SwarmConfig
}

func (b PolicyBaseline) Config() *contract.SwarmConfig { return b.config }

func (b PolicyBaseline) matches(st *IssueState) bool {
	return b.Base == st.BaseSHA && b.Branch == st.BaseBranch && b.Task == st.TaskDigest &&
		b.Policy == st.PolicyDigest && b.Tree == st.PolicyTreeDigest && b.Gate == st.EffectiveGate
}

type committedApprovalPolicy struct {
	config    *contract.SwarmConfig
	tree      string
	workflows map[string]*contract.WorkflowSpec
}

// An inventory pins each branch on first use and shares immutable policy reads.
type approvalLookup struct {
	strict        bool
	defaultBranch string
	branches      map[string]string
	policies      map[string]*committedApprovalPolicy
	changedPaths  map[[2]string][]string
}

func newApprovalLookup(strict bool) *approvalLookup {
	return &approvalLookup{
		strict: strict, branches: make(map[string]string),
		policies: make(map[string]*committedApprovalPolicy), changedPaths: make(map[[2]string][]string),
	}
}

func (m *Manager) approvalBranch(ctx context.Context, lookup *approvalLookup, branch string) (string, error) {
	if base := lookup.branches[branch]; base != "" {
		return base, nil
	}
	var base string
	var err error
	switch {
	case lookup.strict:
		var resolved string
		resolved, base, err = workspace.ResolveTrustedTargetBranch(ctx, m.repoRoot, m.UpstreamRemote(), branch)
		if err == nil && branch == "" {
			lookup.defaultBranch = resolved
			lookup.branches[resolved] = base
		}
	case branch == "":
		base, err = m.trustedBase()
	default:
		base, err = workspace.ResolveBranchFrom(m.repoRoot, m.UpstreamRemote(), branch)
	}
	if err != nil {
		return "", err
	}
	lookup.branches[branch] = base
	return base, nil
}

func (m *Manager) approvalPolicy(ctx context.Context, lookup *approvalLookup, base string) (*committedApprovalPolicy, error) {
	if policy := lookup.policies[base]; policy != nil {
		return policy, nil
	}
	tree, err := workspace.PolicyTreeDigest(ctx, m.repoRoot, base)
	if err != nil {
		return nil, err
	}
	cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, base)
	if err != nil {
		return nil, fmt.Errorf("load committed configuration: %w", err)
	}
	policy := &committedApprovalPolicy{config: cfg, tree: tree, workflows: make(map[string]*contract.WorkflowSpec)}
	lookup.policies[base] = policy
	return policy, nil
}

func refreshContentDigest(issue *tracker.Issue) string {
	return policyDigest([]string{fmt.Sprint(issue.Number), issue.Title, issue.Body})
}

func refreshContentMatches(st *IssueState, issue *tracker.Issue) bool {
	return st.Roadmap != nil || st.PolicyRefreshIssueRevision == "" || st.PolicyRefreshIssueRevision == refreshContentDigest(issue)
}

func (m *Manager) approvalTarget(ctx context.Context, wu *contract.WorkUnit, lookup *approvalLookup) (PolicyBaseline, error) {
	var target PolicyBaseline
	defaultBase, err := m.approvalBranch(ctx, lookup, "")
	if err != nil {
		return target, err
	}
	defaultPolicy, err := m.approvalPolicy(ctx, lookup, defaultBase)
	if err != nil {
		return target, fmt.Errorf("load trusted default config: %w", err)
	}
	branch := defaultPolicy.config.BaseBranch
	if wu.BaseBranch != "" {
		branch = wu.BaseBranch
	}
	base, err := m.approvalBranch(ctx, lookup, branch)
	if err != nil {
		return target, err
	}
	policy, err := m.approvalPolicy(ctx, lookup, base)
	if err != nil {
		return target, err
	}
	wf := policy.workflows[wu.Workflow]
	if wf == nil {
		wf, err = harness.LoadWorkflowAtContext(ctx, m.repoRoot, wu.Workflow, base)
		if err != nil {
			return target, err
		}
		policy.workflows[wu.Workflow] = wf
	}
	gate, err := contract.ResolveGate(wu.Gate, wf.DefaultGate, policy.config.DefaultGate)
	if err != nil {
		return target, err
	}
	target = PolicyBaseline{
		Task: contract.DigestWorkUnit(wu), Base: base, Branch: branch,
		Policy: contract.DigestApprovedBranchPolicy(base, policy.config, branch),
		Tree:   policy.tree, Gate: gate, config: policy.config,
	}
	if branch == "" {
		target.DefaultBranch = lookup.defaultBranch
	}
	return target, nil
}

const (
	policyCurrent      = "current"
	policyStale        = "stale-approval"
	policyActive       = "active-claim"
	policyCheckpoint   = "stale-checkpoint"
	policyMerged       = "merged-submission"
	policyUnverifiable = "unverifiable"
)

type PolicyRefreshReport struct {
	RoadmapDraft       *RoadmapDraftStatus `json:"roadmap_draft,omitempty"`
	Issue              int                 `json:"issue"`
	Classification     string              `json:"classification"`
	Action             string              `json:"action"`
	Reason             string              `json:"reason,omitempty"`
	IssueRevision      string              `json:"issue_revision,omitempty"`
	LedgerRevision     string              `json:"ledger_revision,omitempty"`
	Approved           PolicyBaseline      `json:"approved"`
	Target             PolicyBaseline      `json:"target"`
	ContentEdited      bool                `json:"issue_content_changed_since_refresh,omitempty"`
	TaskEdited         bool                `json:"task_edited"`
	PlanReview         string              `json:"plan_review,omitempty"`
	ChangedPaths       []string            `json:"changed_policy_paths"`
	ClaimID            string              `json:"claim_id,omitempty"`
	LeaseStatus        string              `json:"lease_status,omitempty"`
	LeaseExpiry        *time.Time          `json:"lease_expiry,omitempty"`
	Checkpoint         string              `json:"checkpoint_disposition,omitempty"`
	CheckpointHead     string              `json:"checkpoint_head,omitempty"`
	CheckpointRetained bool                `json:"checkpoint_retained_upstream,omitempty"`
	CheckpointRef      string              `json:"checkpoint_branch,omitempty"`
	PRNumber           int                 `json:"pr_number,omitempty"`
	PRStatus           string              `json:"pr_status,omitempty"`
	Expect             string              `json:"expect,omitempty"`
	Result             string              `json:"result,omitempty"`
}

type refreshObservation struct {
	report PolicyRefreshReport
	issue  *tracker.Issue
	wu     *contract.WorkUnit
	state  *IssueState
	stable string
}

func policyDigest(value any) string {
	// All inputs here are structs, strings, and slices with JSON encodings.
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return hash(string(data))
}

func policyIssueRevision(issue *tracker.Issue) string {
	return policyDigest([]string{fmt.Sprint(issue.Number), issue.Title, issue.Body, issue.State, issue.Type})
}

func (m *Manager) refreshAuthority(ctx context.Context) (string, error) {
	if m.gateway != nil {
		return "", fmt.Errorf("policy refresh requires direct upstream coordination")
	}
	if m.configErr != nil {
		return "", m.configErr
	}
	if m.repoRoot == "" || m.store == nil {
		return "", ErrStoreUnconfigured
	}
	if err := workspace.ValidateRemoteName(m.UpstreamRemote()); err != nil {
		return "", err
	}
	fetch, err := checkpointGit(ctx, m.repoRoot, "remote", "get-url", "--all", m.UpstreamRemote())
	if err != nil {
		return "", fmt.Errorf("policy refresh requires a configured upstream remote: %w", err)
	}
	push, err := checkpointGit(ctx, m.repoRoot, "remote", "get-url", "--push", "--all", m.UpstreamRemote())
	if err != nil || fetch == "" || push == "" || strings.Contains(fetch, "\n") || strings.Contains(push, "\n") {
		return "", fmt.Errorf("policy refresh requires one upstream fetch and push destination")
	}
	switch backend := m.tracker.BackendName(); {
	case strings.HasPrefix(backend, "github"):
		tr, ok := m.tracker.(interface {
			VerifyUpstreamRepository(context.Context, string, string) error
		})
		store, gitBacked := m.store.(*coordination.GitStore)
		if !ok || !gitBacked || store.Remote() != m.UpstreamRemote() {
			return "", fmt.Errorf("policy refresh requires a Git ledger and tracker for the same upstream repository")
		}
		if err := tr.VerifyUpstreamRepository(ctx, fetch, push); err != nil {
			return "", err
		}
	case backend == "local":
		// Local ledgers are repository-scoped and use a committed local upstream.
		if fetch != push || (!filepath.IsAbs(fetch) && strings.Contains(fetch, ":") && !strings.HasPrefix(fetch, "file://")) {
			return "", fmt.Errorf("policy refresh with a local tracker requires a single local upstream destination")
		}
	default:
		return "", fmt.Errorf("unsupported policy refresh tracker %q", backend)
	}
	return policyDigest([]string{"swarmos:issue-refresh:v1", m.tracker.BackendName(), m.repoRoot, m.UpstreamRemote(), fetch, push, m.LedgerLayout().Name()}), nil
}

// PolicyInventory reads all WorkUnits and their ledger records without changing
// tracker projections, state, or task refs.
func (m *Manager) PolicyInventory(ctx context.Context) ([]PolicyRefreshReport, error) {
	scope, err := m.refreshAuthority(ctx)
	if err != nil {
		return nil, err
	}
	issues, err := m.tracker.ListIssues(ctx, tracker.IssueFilter{State: "all"})
	if err != nil {
		return nil, err
	}
	lookup := newApprovalLookup(true)
	reports := make([]PolicyRefreshReport, 0, len(issues))
	for _, issue := range issues {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if issue == nil || issue.IsPullRequest {
			continue
		}
		o := m.observePolicyRefresh(ctx, issue, lookup, scope, true)
		if o != nil {
			reports = append(reports, o.report)
		}
	}
	slices.SortFunc(reports, func(a, b PolicyRefreshReport) int { return a.Issue - b.Issue })
	return reports, ctx.Err()
}

// PreviewPolicyRefresh reads the exact issue and target the operator can approve.
func (m *Manager) PreviewPolicyRefresh(ctx context.Context, n int) (PolicyRefreshReport, error) {
	o, err := m.readPolicyRefresh(ctx, n)
	if err != nil {
		return PolicyRefreshReport{}, err
	}
	return o.report, nil
}

func (m *Manager) readPolicyRefresh(ctx context.Context, n int) (*refreshObservation, error) {
	scope, err := m.refreshAuthority(ctx)
	if err != nil {
		return nil, err
	}
	issue, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return nil, err
	}
	if issue == nil || issue.Number != n || issue.IsPullRequest {
		return nil, fmt.Errorf("tracker did not return issue #%d", n)
	}
	return m.observePolicyRefresh(ctx, issue, newApprovalLookup(true), scope, false), nil
}

func (m *Manager) loadRefreshState(ctx context.Context, n int) (*IssueState, string, error) {
	if store, ok := m.store.(*coordination.FileStore); ok {
		body, rev, err := store.LoadCheckpointPreview(ctx, n)
		if err != nil {
			return nil, "", err
		}
		state, err := decodeIssueState(body, n)
		return state, rev, err
	}
	return m.loadReadOnly(ctx, n)
}

func refreshIntent(scope string, r PolicyRefreshReport) string {
	return policyDigest(struct {
		Scope, IssueRevision string
		Target               PolicyBaseline
	}{scope, r.IssueRevision, r.Target})
}

func (m *Manager) observePolicyRefresh(ctx context.Context, issue *tracker.Issue, lookup *approvalLookup, scope string, inventory bool) *refreshObservation {
	n := issue.Number
	st, rev, stateErr := m.loadRefreshState(ctx, n)
	if stateErr == nil {
		draft, err := m.InspectRoadmapDraft(ctx, st, issue)
		if draft != nil || err != nil {
			r := PolicyRefreshReport{Issue: n, IssueRevision: policyIssueRevision(issue), LedgerRevision: rev,
				Classification: policyUnverifiable, Action: fmt.Sprintf("swarm issue status %d", n),
				LeaseStatus: st.Lease.Status, RoadmapDraft: draft}
			if err != nil {
				r.Reason = err.Error()
			} else {
				r.Reason = draft.Reason
				if draft.Kind == RoadmapNeedsApproval {
					r.Action = fmt.Sprintf("swarm issue approve %d", n)
				}
			}
			return &refreshObservation{issue: issue, state: st, report: r}
		}
	}
	var wu *contract.WorkUnit
	var parseErr error
	if st != nil && (st.Roadmap != nil || st.RoadmapPending != "") {
		wu, parseErr = m.ResolveWorkUnit(ctx, st, issue)
	} else {
		wu, parseErr = contract.ParseInlineWorkUnit(n, issue.Title, issue.Body)
	}
	if inventory && parseErr != nil && errors.Is(stateErr, coordination.ErrNotFound) {
		return nil
	}
	o := &refreshObservation{issue: issue, state: st, wu: wu}
	r := &o.report
	*r = PolicyRefreshReport{
		Issue: n, IssueRevision: policyIssueRevision(issue), LedgerRevision: rev,
		Classification: policyUnverifiable, Action: fmt.Sprintf("swarm issue status %d", n),
	}
	if stateErr != nil {
		r.Reason = stateErr.Error()
		return o
	}
	r.ClaimID, r.LeaseStatus = st.Lease.ClaimID, st.Lease.Status
	if !st.Lease.ExpiresAt.IsZero() {
		r.LeaseExpiry = &st.Lease.ExpiresAt
	}
	r.Approved = PolicyBaseline{Task: st.TaskDigest, Base: st.BaseSHA, Branch: st.BaseBranch,
		Policy: st.PolicyDigest, Tree: st.PolicyTreeDigest, Gate: st.EffectiveGate}
	r.Checkpoint, r.CheckpointHead, r.CheckpointRef = "none", st.HeadSHA, st.Branch
	if st.HeadSHA != "" {
		r.Checkpoint = "preserve recorded head"
	}
	if st.DroppedCheckpoint != nil {
		r.Checkpoint, r.CheckpointHead, r.CheckpointRef = "dropped checkpoint requires recovery", st.DroppedCheckpoint.HeadSHA, st.DroppedCheckpoint.Branch
	}
	r.PRNumber = st.PRNumber

	// Compare policy even for blocked rows when the committed evidence exists.
	var factsErr error
	switch {
	case parseErr != nil:
		factsErr = parseErr
	case !roadmapApprovalCurrent(st) || st.ApprovedBy == "" || st.TaskDigest == "" || st.PolicyDigest == "" || st.BaseSHA == "":
		factsErr = fmt.Errorf("no recorded WorkUnit approval")
	default:
		factsErr = m.compareRefreshPolicy(ctx, lookup, o)
	}

	switch {
	case st.Lease.Status == "active" && st.Lease.ExpiresAt.After(m.nowFn()):
		r.Classification, r.Reason = policyActive, "let the running claim finish"
	case st.Cleanup != nil || st.Decomposition != nil || issue.IsParent():
		r.Reason = "cleanup, decomposition, or parent issue requires operator review"
	case st.PRNumber > 0:
		outcome, err := m.observeSubmission(ctx, st)
		if err != nil {
			r.Reason = err.Error()
		} else {
			r.PRStatus = outcome.Status
			r.Reason = "linked submission requires operator review"
			if outcome.Status == "merged" && st.PRRevision == nil {
				r.Classification, r.Action = policyMerged, fmt.Sprintf("swarm issue reconcile %d", n)
			}
		}
	case issue.State != "open" || st.ForkRepo != "" || st.PRRevision != nil ||
		st.PRURL != "" || st.PROutcome != nil || st.SubmittedHeadSHA != "" || st.Lease.Status == "completed":
		r.Reason = "closed issue, fork work, or unresolved submission evidence"
	case factsErr != nil:
		r.Reason = factsErr.Error()
	default:
		m.classifyRefreshCheckpoint(ctx, st, r)
		if r.Classification == policyUnverifiable {
			return o
		}
		o.stable = refreshIntent(scope, *r)
		r.Expect = o.stable + "." + policyDigest(r)
	}
	return o
}

func (m *Manager) refreshConfiguredBackend(ctx context.Context, lookup *approvalLookup) error {
	base, err := m.approvalBranch(ctx, lookup, "")
	if err != nil {
		return err
	}
	policy, err := m.approvalPolicy(ctx, lookup, base)
	if err != nil {
		return err
	}
	if store, ok := m.store.(*coordination.GitStore); ok && strings.HasPrefix(m.tracker.BackendName(), "github") {
		layout, err := coordination.LayoutFor(policy.config.LedgerNamespace)
		if err != nil {
			return err
		}
		if policy.config.Tracker != "github" || layout != store.Layout() {
			return fmt.Errorf("committed upstream tracker or ledger namespace changed")
		}
	} else if policy.config.Tracker != "" && policy.config.Tracker != "local" {
		return fmt.Errorf("committed upstream tracker changed")
	}
	return nil
}

func (m *Manager) refreshTarget(ctx context.Context, wu *contract.WorkUnit, lookup *approvalLookup, recordedGate contract.GateMode) (PolicyBaseline, error) {
	if err := m.refreshConfiguredBackend(ctx, lookup); err != nil {
		return PolicyBaseline{}, err
	}
	target, err := m.approvalTarget(ctx, wu, lookup)
	if err != nil {
		return target, err
	}
	// A claim may already have strengthened the gate beyond the policy
	// minimum. Refresh must keep that requirement, including human review.
	target.Gate, err = contract.ResolveGate(recordedGate, target.Gate, "")
	return target, err
}

func (m *Manager) compareRefreshPolicy(ctx context.Context, lookup *approvalLookup, o *refreshObservation) error {
	r := &o.report
	var err error
	r.Target, err = m.refreshTarget(ctx, o.wu, lookup, o.state.EffectiveGate)
	if err != nil {
		return err
	}
	r.TaskEdited = r.Approved.Task != r.Target.Task
	r.ContentEdited = o.state.PolicyRefreshIssueRevision != "" && o.state.PolicyRefreshIssueRevision != refreshContentDigest(o.issue)
	approved, err := m.approvalPolicy(ctx, lookup, r.Approved.Base)
	if err != nil {
		return err
	}
	r.Approved.config = approved.config
	if r.Approved.Tree != "" && r.Approved.Tree != approved.tree ||
		r.Approved.Policy != contract.DigestApprovedBranchPolicy(r.Approved.Base, approved.config, r.Approved.Branch) {
		return fmt.Errorf("recorded approval differs from committed policy")
	}
	if !r.TaskEdited && o.state.EffectiveGate == "" {
		// Legacy state has no recorded gate or policy tree. It remains stale,
		// and the shared approval path invalidates unverifiable review evidence.
		r.Reason = "legacy approval lacks an effective gate"
	}
	if r.Target.Gate == contract.GateHuman &&
		(r.TaskEdited || r.Approved.Tree != r.Target.Tree || r.Approved.Gate != r.Target.Gate ||
			VerifyApproval(o.state, o.wu) != nil) {
		r.PlanReview = "human plan approval required"
	}
	if approved.tree != r.Target.Tree {
		key := [2]string{r.Approved.Base, r.Target.Base}
		if paths, ok := lookup.changedPaths[key]; ok {
			r.ChangedPaths = paths
		} else {
			r.ChangedPaths, err = workspace.ChangedPolicyPaths(ctx, m.repoRoot, key[0], key[1])
			if err == nil {
				lookup.changedPaths[key] = r.ChangedPaths
			}
		}
	}
	return err
}

func (m *Manager) classifyRefreshCheckpoint(ctx context.Context, st *IssueState, r *PolicyRefreshReport) {
	if st.DroppedCheckpoint != nil || st.FreshStart != nil {
		r.Reason = "checkpoint recovery or fresh-start evidence requires operator review"
		return
	}
	expected, candidate, recovery, recoveryErr := CheckpointPlanHeads(st)
	if recoveryErr != nil {
		r.Reason = "checkpoint recovery plan identity cannot be verified"
		return
	}
	stale := false
	if st.HeadSHA != "" {
		if st.Branch == "" || contract.ValidateBaseBranch(st.Branch) != nil || coordination.IsLedgerRef("refs/heads/"+st.Branch) {
			r.Reason = "checkpoint lacks a valid task branch"
			return
		}
		compatible, err := workspace.BaseIsAncestor(ctx, m.repoRoot, r.Target.Base, st.HeadSHA)
		if err != nil {
			r.Reason = err.Error()
			return
		}
		r.CheckpointRetained, err = m.verifyRefreshCheckpoint(ctx, st, r.Issue)
		if err != nil {
			r.Reason = err.Error()
			return
		}
		stale = !compatible
	}
	switch {
	case recovery && (!r.Target.matches(st) || r.ContentEdited):
		r.Reason = "checkpoint recovery must be resolved before refreshing"
	case stale || recovery:
		r.Classification = policyCheckpoint
		r.Checkpoint = "preserve recorded head for explicit recovery"
		switch {
		case !r.Target.matches(st) || r.ContentEdited:
			r.Action = fmt.Sprintf("swarm issue refresh %d", r.Issue)
		case recovery:
			valid, err := workspace.BaseIsAncestor(ctx, m.repoRoot, r.Target.Base, candidate)
			if err == nil && valid {
				r.Action = fmt.Sprintf("swarm issue reconcile %d --checkpoint --dry-run --expected-head %s --candidate-head %s", r.Issue, expected, candidate)
			}
		default:
			r.Reason = "select a compatible recovery candidate"
		}
	case !r.Target.matches(st) || r.ContentEdited:
		r.Classification, r.Action = policyStale, fmt.Sprintf("swarm issue refresh %d", r.Issue)
	default:
		r.Classification, r.Action = policyCurrent, "no action required"
	}
}

func (m *Manager) verifyRefreshCheckpoint(ctx context.Context, st *IssueState, n int) (bool, error) {
	store, ok := m.store.(*coordination.GitStore)
	if !ok || st.HeadSHA == "" {
		return false, nil
	}
	retained := store.Layout().CheckpointRef(n, st.HeadSHA)
	branch := "refs/heads/" + st.Branch
	out, err := checkpointGit(ctx, m.repoRoot, "ls-remote", "--refs", store.Remote(), retained, branch)
	if err != nil {
		return false, err
	}
	var hasRetention, hasBranch bool
	for line := range strings.Lines(out) {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && (ref == retained || ref == branch) && sha != st.HeadSHA {
			return false, fmt.Errorf("upstream checkpoint ref differs from its recorded head")
		}
		hasRetention = hasRetention || (ok && ref == retained)
		hasBranch = hasBranch || (ok && ref == branch)
	}
	if !hasRetention && !hasBranch {
		return false, fmt.Errorf("recorded checkpoint is missing from its upstream branch and retention ref")
	}
	return hasRetention, nil
}

// ApplyPolicyRefresh checks a preview against fresh tracker and ledger reads,
// then performs exactly one CAS. Tracker changes during CAS can invalidate the
// resulting approval, so issue projections wait for the post-write check.
func (m *Manager) ApplyPolicyRefresh(ctx context.Context, n int, owner, expect string) (PolicyRefreshReport, error) {
	if expect == "" {
		return PolicyRefreshReport{}, fmt.Errorf("refresh apply requires --expect from a preview")
	}
	if err := m.authorizeTaskApproval(ctx, owner); err != nil {
		return PolicyRefreshReport{}, err
	}
	o, err := m.readPolicyRefresh(ctx, n)
	if err != nil {
		return PolicyRefreshReport{}, err
	}
	r := o.report
	if r.Expect == "" {
		return r, fmt.Errorf("%w: issue #%d is %s (%s); %s", ErrClaimFence, n, r.Classification, r.Reason, r.Action)
	}
	st := o.state
	unchanged := r.Target.matches(st) && (st.Roadmap != nil || !r.ContentEdited)
	retry := unchanged && st.PolicyRefreshToken == expect && strings.HasPrefix(expect, o.stable+".")
	if expect != r.Expect && !retry {
		return r, fmt.Errorf("%w: issue, policy target, or ledger revision changed; run a new preview", ErrClaimFence)
	}

	var data []byte
	if !unchanged {
		m.updateTaskApproval(ctx, st, o.wu, r.Target, owner, true)
		st.PolicyRefreshToken = expect
		st.PolicyRefreshIssueRevision = refreshContentDigest(o.issue)
		// Remove the coordinator marker atomically with approval. A fenced
		// refusal leaves the old local resume admission intact.
		st.resumeMarker = nil
		data, err = marshalCoordinatorState(st)
		if err != nil {
			return r, err
		}
	}

	// Resolve again with a fresh lookup, then read the issue just before CAS.
	scope, err := m.refreshAuthority(ctx)
	if err != nil {
		return r, err
	}
	target, err := m.refreshTarget(ctx, o.wu, newApprovalLookup(true), r.Approved.Gate)
	if err != nil {
		return r, err
	}
	retained, err := m.verifyRefreshCheckpoint(ctx, st, n)
	if err != nil {
		return r, err
	}
	if st.Roadmap != nil {
		current, err := m.ResolveWorkUnit(ctx, st, o.issue)
		if err != nil {
			return r, err
		}
		if contract.DigestWorkUnit(current) != r.Target.Task {
			return r, ErrClaimFence
		}
	}
	final, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return r, err
	}
	finalReport := r
	finalReport.Target = target
	if final == nil || final.IsPullRequest || final.IsParent() ||
		policyIssueRevision(final) != r.IssueRevision || refreshIntent(scope, finalReport) != o.stable ||
		retained != r.CheckpointRetained {
		return r, fmt.Errorf("%w: issue, policy target, or checkpoint changed during refresh", ErrClaimFence)
	}
	if unchanged {
		// No CAS on a no-op, but a changed revision must still fail admission.
		_, rev, err := m.loadRefreshState(ctx, n)
		if err != nil {
			return r, err
		}
		if rev != r.LedgerRevision {
			return r, fmt.Errorf("%w: ledger changed during refresh", ErrClaimFence)
		}
		r.Result = "unchanged"
		return r, nil
	}

	next, err := m.store.CompareAndSwap(ctx, n, r.LedgerRevision, data)
	if err != nil {
		if errors.Is(err, coordination.ErrConflict) {
			err = fmt.Errorf("%w: %w", ErrClaimFence, err)
		}
		return r, err
	}
	latest, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return r, fmt.Errorf("previewed approval was recorded, but issue recheck failed before projection: %w", err)
	}
	if latest == nil || latest.IsPullRequest || latest.IsParent() || policyIssueRevision(latest) != r.IssueRevision {
		return r, fmt.Errorf("%w: previewed approval was recorded, but issue changed during the write; review the current issue before approving again", ErrClaimFence)
	}
	m.projectWithIssue(ctx, n, st, latest)
	if err := m.projectTaskReady(ctx, n, latest, target.config.Security.ReadyLabel); err != nil {
		return r, fmt.Errorf("approval was recorded but ready label projection failed: %w", err)
	}
	r.LedgerRevision, r.Result = next, "refreshed"
	r.Expect = ""
	r.Action = "no action required"
	if r.Classification == policyCheckpoint {
		r.Action = fmt.Sprintf("swarm issue status %d", n)
		r.Reason = "select a compatible recovery candidate"
	} else if r.PlanReview != "" && CompletePlanPair(st) && VerifyApproval(st, o.wu) != nil {
		r.Action = fmt.Sprintf("swarm issue review-plan %d --approve", n)
	} else if r.PlanReview != "" {
		r.Action = fmt.Sprintf("swarm issue status %d", n)
	}
	return r, nil
}
