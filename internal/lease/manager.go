package lease

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/supernovae/swarmos/internal/progress"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/gitcredential"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workspace"
)

var (
	ErrUntrustedIssue    = errors.New("untrusted issue: missing required ready label")
	ErrAlreadyClaimed    = errors.New("issue is already claimed by another active lease")
	ErrClaimRaceLost     = errors.New("claim race lost to a concurrent claimant")
	ErrNoActiveLease     = errors.New("no active lease found for issue")
	ErrMaxRenewals       = errors.New("maximum lease renewals reached")
	ErrDependenciesUnmet = errors.New("prerequisite completion is unverified")
	ErrStoreUnconfigured = errors.New("coordination store is not configured")
	ErrClaimFence        = errors.New("claim token is absent, stale, or expired")
	ErrApprovalRequired  = errors.New("task approval is missing or stale")
)

type AlreadyClaimedError struct {
	IssueNumber int
	Owner       string
	ExpiresAt   time.Time
	CommentID   int64
}

func (e *AlreadyClaimedError) Error() string {
	return fmt.Sprintf("%s: issue #%d is claimed by %q until %s", ErrAlreadyClaimed, e.IssueNumber, e.Owner, e.ExpiresAt.Format(time.RFC3339))
}
func (e *AlreadyClaimedError) Unwrap() error { return ErrAlreadyClaimed }

// PRRevision tracks unpublished work on the linked pull request. The remote
// head is an immutable publication expectation until a successful submit.
type PRRevision struct {
	Intent        string `json:"intent,omitempty"`
	Number        int    `json:"number"`
	RemoteHeadSHA string `json:"remote_head_sha"`
	LocalHeadSHA  string `json:"local_head_sha"`
	Branch        string `json:"branch"`
}

// ApprovalTransition is coordinator-owned evidence connecting an authenticated
// review origin to the current approved baseline. Worker artifacts cannot set it.
type ApprovalTransition struct {
	OriginBase       string `json:"origin_base"`
	OriginPolicy     string `json:"origin_policy"`
	TargetBase       string `json:"target_base"`
	TargetPolicy     string `json:"target_policy"`
	TaskDigest       string `json:"task_digest"`
	PolicyTreeDigest string `json:"policy_tree_digest"`
	ReviewDigest     string `json:"review_digest"`
}

// UpstreamAdvisoryReview retains agent feedback without replacing the human
// decision or its reviewer attestation.
type UpstreamAdvisoryReview struct {
	Artifact    contract.Artifact        `json:"artifact"`
	Attestation contract.RoleAttestation `json:"attestation"`
}

// DecompositionChild retains the normalized graph and durable creation progress.
type DecompositionChild struct {
	WorkUnit              contract.WorkUnit `json:"work_unit"`
	Dependencies          []string          `json:"dependencies"`
	Covers                []int             `json:"covers"`
	Profile               string            `json:"profile,omitempty"`
	Number                int               `json:"number,omitempty"`
	Creating              bool              `json:"creating,omitempty"`
	Linked                bool              `json:"linked,omitempty"`
	DependenciesProjected bool              `json:"dependencies_projected,omitempty"`
}
type Decomposition struct {
	ID               string               `json:"id"`
	Actor            string               `json:"actor"`
	ClaimID          string               `json:"claim_id,omitempty"`
	TaskDigest       string               `json:"task_digest"`
	PolicyDigest     string               `json:"policy_digest"`
	DesignDigest     string               `json:"design_digest"`
	Children         []DecompositionChild `json:"children"`
	Uncovered        []int                `json:"uncovered,omitempty"`
	AcceptUncovered  bool                 `json:"accept_uncovered"`
	Complete         bool                 `json:"complete"`
	Projected        bool                 `json:"projected"`
	CompletionIntent bool                 `json:"completion_intent"`
	Closed           bool                 `json:"closed"`
	Evidence         map[int]*PROutcome   `json:"evidence,omitempty"`
}

// DecompositionAdmission enriches refusal with tracker state without making
// retirement depend on tracker availability.
func (m *Manager) DecompositionAdmission(ctx context.Context, st *IssueState) error {
	return decompositionAdmission(ctx, m.tracker, st)
}

func decompositionAdmission(ctx context.Context, tr tracker.Tracker, st *IssueState) error {
	if st == nil || st.Decomposition == nil {
		return nil
	}
	var recorded, open []int
	unavailable := tr == nil
	for _, c := range st.Decomposition.Children {
		if c.Number <= 0 {
			continue
		}
		recorded = append(recorded, c.Number)
		if tr != nil {
			issue, err := tr.GetIssue(ctx, c.Number)
			if err != nil || issue == nil {
				unavailable = true
				continue
			}
			if issue.State == "open" {
				open = append(open, c.Number)
			}
		}
	}
	if unavailable {
		return fmt.Errorf("issue #%d is pending decomposition or decomposed; tracker state unavailable; recorded child issues %v", st.Lease.IssueNumber, recorded)
	}
	return fmt.Errorf("issue #%d is pending decomposition or decomposed; open child issues %v", st.Lease.IssueNumber, open)
}

func decompositionDesignDigest(st *IssueState) string {
	for i := len(st.Artifacts) - 1; i >= 0; i-- {
		if st.Artifacts[i].Type == contract.ArtifactDesign {
			return hash(st.Artifacts[i].Body)
		}
	}
	return hash("")
}

// BeginDecomposition reserves one operator transition. It never manufactures a worker claim.
func (m *Manager) BeginDecomposition(ctx context.Context, n int, expected *IssueState, d Decomposition) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("decomposition requires a repository operator")
	}
	if err := m.tracker.Authorize(ctx, "approve-task"); err != nil {
		return nil, err
	}
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	st, rev, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	if st.Decomposition != nil {
		return nil, fmt.Errorf("decomposition already reserved; reload before retry")
	}
	if st.TaskDigest != expected.TaskDigest || st.PolicyDigest != expected.PolicyDigest || decompositionDesignDigest(st) != decompositionDesignDigest(expected) {
		return nil, fmt.Errorf("%w: decomposition source changed", ErrClaimFence)
	}
	if st.Lease.ClaimID != "" && st.Lease.Status == "active" {
		if st.Lease.Owner != actor && st.Lease.ExpiresAt.After(m.nowFn()) {
			return nil, ErrAlreadyClaimed
		}
		if err = m.checkStateClaim(ctx, n, actor, st); err != nil {
			return nil, fmt.Errorf("decompose: %w", err)
		}
		d.ClaimID = st.Lease.ClaimID
	} else if m.token(n) != "" {
		return nil, ErrClaimFence
	}
	if err = m.checkApprovedState(ctx, n, st); err != nil {
		return nil, err
	}
	if st.PRNumber != 0 || st.PRRevision != nil {
		return nil, fmt.Errorf("cannot decompose a submitted issue")
	}
	var entropy [16]byte
	if _, err = rand.Read(entropy[:]); err != nil {
		return nil, err
	}
	d.ID = hex.EncodeToString(entropy[:])
	d.Actor = actor
	d.TaskDigest = st.TaskDigest
	d.PolicyDigest = st.PolicyDigest
	d.DesignDigest = decompositionDesignDigest(st)
	st.Decomposition = &d
	return m.saveDecomposition(ctx, n, rev, st)
}

func (m *Manager) saveDecomposition(ctx context.Context, n int, rev string, st *IssueState) (*IssueState, error) {
	raw, err := marshalCoordinatorState(st)
	if err != nil {
		return nil, err
	}
	if _, err = m.store.CompareAndSwap(ctx, n, rev, raw); err != nil {
		return nil, err
	}
	return st, nil
}

// AdvanceDecomposition checks operation identity, source content and the live
// worker fence on every mutation. A CAS conflict never retries a tracker write.
func (m *Manager) AdvanceDecomposition(ctx context.Context, n int, id string, fn func(*IssueState, *Decomposition) error) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("decomposition requires a repository operator")
	}
	if err := m.tracker.Authorize(ctx, "approve-task"); err != nil {
		return nil, err
	}
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	st, rev, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	d := st.Decomposition
	if d == nil || d.ID != id || d.Actor != actor || d.TaskDigest != st.TaskDigest || d.PolicyDigest != st.PolicyDigest || d.DesignDigest != decompositionDesignDigest(st) {
		return nil, fmt.Errorf("%w: decomposition identity or source changed", ErrClaimFence)
	}
	if !d.Complete {
		if d.ClaimID != "" {
			if d.ClaimID != st.Lease.ClaimID {
				return nil, ErrClaimFence
			}
			if err = m.checkStateClaim(ctx, n, actor, st); err != nil {
				return nil, fmt.Errorf("decompose: %w", err)
			}
		} else if st.Lease.Status == "active" || m.token(n) != "" {
			return nil, ErrClaimFence
		}
		if err = m.checkApprovedState(ctx, n, st); err != nil {
			return nil, err
		}
	}
	if err = fn(st, d); err != nil {
		return nil, err
	}
	return m.saveDecomposition(ctx, n, rev, st)
}

// AttemptDiagnostic is coordinator-owned context for a discarded direct-issue run.
type AttemptDiagnostic struct {
	TaskDigest string        `json:"task_digest"`
	ClaimID    string        `json:"claim_id"`
	Kind       string        `json:"kind"`
	Paths      []string      `json:"paths,omitempty"`
	Elapsed    time.Duration `json:"elapsed,omitempty"`
}

func (m *Manager) RecordAttemptDiagnostic(ctx context.Context, n int, owner, role string, d AttemptDiagnostic) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("attempt diagnostics require a direct issue")
	}
	switch role {
	case "planner", "developer", "tester", "reviewer":
	default:
		return nil, fmt.Errorf("invalid diagnostic role")
	}
	if d.Kind != "import" && d.Kind != "timeout" {
		return nil, fmt.Errorf("invalid diagnostic kind")
	}
	d.Paths = append([]string(nil), d.Paths...)
	return m.mutate(ctx, n, owner, func(st *IssueState) error {
		if !directIssue(st) || st.TaskDigest != d.TaskDigest || st.Lease.ClaimID != d.ClaimID {
			return fmt.Errorf("attempt binding: %w", ErrClaimFence)
		}
		if st.AttemptDiagnostics == nil {
			st.AttemptDiagnostics = map[string]AttemptDiagnostic{}
		}
		st.AttemptDiagnostics[role] = d
		return nil
	})
}

// transferAttemptDiagnostics retains advisory context only for the same direct task.
// The caller persists the rebinding atomically with the successor lease.
func transferAttemptDiagnostics(st *IssueState, predecessorClaim, predecessorTask string, eligible bool) {
	kept := map[string]AttemptDiagnostic{}
	if eligible && directIssue(st) && predecessorClaim != "" && predecessorTask == st.TaskDigest {
		for role, d := range st.AttemptDiagnostics {
			switch role {
			case "planner", "developer", "tester", "reviewer":
			default:
				continue
			}
			if d.ClaimID != predecessorClaim || d.TaskDigest != st.TaskDigest || (d.Kind != "import" && d.Kind != "timeout") {
				continue
			}
			d.ClaimID = st.Lease.ClaimID
			kept[role] = d
		}
	}
	st.AttemptDiagnostics = kept
}

func clearAttemptDiagnostic(st *IssueState, kind contract.ArtifactType) {
	role := ""
	switch kind {
	case contract.ArtifactDesign, contract.ArtifactTestPlan:
		role = "planner"
	case contract.ArtifactReview:
		role = "reviewer"
	case contract.ArtifactImplementation:
		role = "developer"
	case contract.ArtifactValidation:
		role = "tester"
	}
	delete(st.AttemptDiagnostics, role)
}

type IssueState struct {
	Roadmap            *RoadmapBinding            `json:"roadmap,omitempty"`
	RoadmapPending     string                     `json:"roadmap_pending,omitempty"`
	RoadmapApproved    string                     `json:"roadmap_approved,omitempty"`
	RoadmapPublication *RoadmapPublication        `json:"roadmap_publication,omitempty"`
	RoadmapCreations   map[string]RoadmapCreation `json:"roadmap_creations,omitempty"`

	AttemptDiagnostics map[string]AttemptDiagnostic `json:"attempt_diagnostics,omitempty"`
	gapAcknowledgment  *GapAcknowledgment

	Decomposition *Decomposition `json:"decomposition,omitempty"`

	UpstreamAdvisoryReview *UpstreamAdvisoryReview `json:"upstream_advisory_review,omitempty"`
	resumeMarker           *resumeMarker

	BaseBranch                 string                          `json:"base_branch,omitempty"`
	CheckpointHeads            []string                        `json:"checkpoint_heads,omitempty"`
	ResumeCheckpointBranch     string                          `json:"resume_checkpoint_branch,omitempty"`
	ClaimBudget                *ClaimBudget                    `json:"claim_budget,omitempty"`
	RevisionPlan               *workspace.RevisionPlanContext  `json:"revision_plan,omitempty"`
	PlanReviewHistory          []workspace.PlanReviewEvidence  `json:"plan_review_history,omitempty"`
	PlanReviewSequence         int                             `json:"plan_review_sequence,omitempty"`
	PlanReplanCount            int                             `json:"plan_replan_count"`
	HumanPlanReview            *PlanRejection                  `json:"human_plan_review,omitempty"`
	HumanDraftCount            int                             `json:"human_draft_count,omitempty"`
	PlanGeneration             int                             `json:"plan_generation,omitempty"`
	PlanReservation            *PlanDraftReservation           `json:"plan_reservation,omitempty"`
	CompletePlan               *PlanPair                       `json:"complete_plan,omitempty"`
	ValidationRepairCount      int                             `json:"validation_repair_count,omitempty"`
	PlanRetryReceipt           *PlanRetryReceipt               `json:"plan_retry_receipt,omitempty"`
	PlanRetryReservation       *RetryReservation               `json:"plan_retry_reservation,omitempty"`
	RepairRetryReservation     *RetryReservation               `json:"repair_retry_reservation,omitempty"`
	ValidationRepairKey        string                          `json:"validation_repair_key,omitempty"`
	PendingPlanReview          *PlanRejection                  `json:"pending_plan_review,omitempty"`
	NextPhaseReason            string                          `json:"next_phase_reason,omitempty"`
	ClaimPreviousBase          string                          `json:"-"`
	RebaseApprovalAudit        string                          `json:"rebase_approval_audit,omitempty"`
	DroppedCheckpoint          *workspace.DroppedCheckpoint    `json:"dropped_checkpoint,omitempty"`
	CheckpointDropped          bool                            `json:"-"`
	DiscardedCheckpoints       []DiscardedCheckpoint           `json:"discarded_checkpoints,omitempty"`
	FreshStart                 *workspace.FreshStart           `json:"fresh_start,omitempty"`
	SubmittedBaseSHA           string                          `json:"submitted_base_sha,omitempty"`
	PreviousBaseSHA            string                          `json:"previous_base_sha,omitempty"`
	LastRebase                 *RebaseEvidence                 `json:"last_rebase,omitempty"`
	RebaseTransitions          []coordination.CheckpointRebase `json:"rebase_transitions,omitempty"`
	PolicyRefreshIssueRevision string                          `json:"policy_refresh_issue_revision,omitempty"`
	PolicyRefreshToken         string                          `json:"policy_refresh_token,omitempty"`
	PolicyTreeDigest           string                          `json:"policy_tree_digest,omitempty"`
	ApprovalTransition         *ApprovalTransition             `json:"approval_transition,omitempty"`
	CarryReason                string                          `json:"carry_reason,omitempty"`
	ChangedPolicyPaths         []string                        `json:"changed_policy_paths,omitempty"`
	CleanupHistory             []CleanupReservation            `json:"cleanup_history,omitempty"`
	Cleanup                    *CleanupReservation             `json:"cleanup,omitempty"`
	PROutcome                  *PROutcome                      `json:"pr_outcome,omitempty"`
	SubmittedHeadSHA           string                          `json:"submitted_head_sha,omitempty"`
	Lease                      contract.Lease                  `json:"lease"`
	Artifacts                  []contract.Artifact             `json:"artifacts,omitempty"`
	Attestations               []contract.RoleAttestation      `json:"attestations,omitempty"`
	RoleRuns                   []contract.RoleRunTelemetry     `json:"role_runs,omitempty"` // bounded history of artifact-producing runs and classified failed runs; failed rows do not advance attempt counters
	ProjectionCommentID        int64                           `json:"projection_comment_id,omitempty"`
	TaskDigest                 string                          `json:"task_digest"`
	PolicyDigest               string                          `json:"policy_digest"`
	BaseSHA                    string                          `json:"base_sha"`
	HeadSHA                    string                          `json:"head_sha,omitempty"`
	Branch                     string                          `json:"branch,omitempty"`
	ApprovedBy                 string                          `json:"approved_by,omitempty"`
	ApprovedAt                 time.Time                       `json:"approved_at,omitempty"`
	PRNumber                   int                             `json:"pr_number,omitempty"`
	PRRevision                 *PRRevision                     `json:"pr_revision,omitempty"`
	EffectiveGate              contract.GateMode               `json:"effective_gate,omitempty"`
	PRURL                      string                          `json:"pr_url,omitempty"`
	ForkRepo                   string                          `json:"fork_repo,omitempty"`
	LastForkRequestID          int64                           `json:"last_fork_request_id,omitempty"`
	ClaimRevocations           []ClaimRevocation               `json:"claim_revocations,omitempty"`
}

// ProvisionContext returns the authoritative recovery identity for issue
// worktree provisioning. Only a same-repository task without a recorded
// checkpoint or PR that was re-approved may advance; the workspace decides
// eligibility from the branch tip's ancestry, because several re-approvals,
// or one at the same base, leave PreviousBaseSHA naming a later commit.
func (st *IssueState) ProvisionContext(forkMode bool) workspace.ProvisionContext {
	pc := workspace.ProvisionContext{Dropped: st.DroppedCheckpoint}
	if !forkMode && st.ForkRepo == "" {
		pc.FreshStart = st.FreshStart
	}
	if !forkMode && st.ForkRepo == "" && st.PRNumber == 0 && st.PRRevision == nil && st.HeadSHA == "" &&
		st.DroppedCheckpoint == nil && st.PreviousBaseSHA != "" {
		pc.PreviousBase = st.PreviousBaseSHA
	}
	return pc
}

type Manager struct {
	heartbeatTimerFn     func(time.Duration) HeartbeatTimer
	tracker              tracker.Tracker
	security             contract.SecurityConfig
	store                coordination.Store
	repoRoot             string
	upstreamRemote       string
	nodeProfile          *contract.NodeProfile
	nowFn                func() time.Time
	gateway              WorkerGateway
	mu                   sync.Mutex
	resumeApprovalHook   func(string) error
	resumeAdmissionHook  func(string)
	localStoreConfigured bool // Sticky: initial nonlocal assembly has no local authority to revoke.
	configErr            error
	tokens               map[int]string
}

func NewManager(tr tracker.Tracker, security contract.SecurityConfig) *Manager {
	return &Manager{tracker: tr, security: security, nowFn: time.Now, tokens: make(map[int]string)}
}

func (m *Manager) SetNodeProfile(profile *contract.NodeProfile) { m.nodeProfile = profile }

// SetUpstreamRemote names the project remote holding authoritative state and
// approved bases. Call it before ConfigureStore; empty means origin.
func (m *Manager) SetUpstreamRemote(name string) {
	if m.repoRoot != "" && workspace.UpstreamRemoteOrDefault(name) != m.UpstreamRemote() {
		if err := m.denyResume(0); err != nil {
			m.configErr = err
			return
		}
	}
	m.upstreamRemote = strings.TrimSpace(name)
}

// UpstreamRemote names the project remote, origin unless configured.
func (m *Manager) UpstreamRemote() string {
	return workspace.UpstreamRemoteOrDefault(m.upstreamRemote)
}

// LedgerLayout is the ledger namespace of the configured Git store; stores
// without ledger refs report the branch layout.
func (m *Manager) LedgerLayout() coordination.RefLayout {
	if s, ok := m.store.(interface{ Layout() coordination.RefLayout }); ok {
		return s.Layout()
	}
	return coordination.BranchLayout
}

func (m *Manager) ConfigureStore(root string) error {
	if strings.TrimSpace(root) == "" {
		return fmt.Errorf("empty repository root")
	}
	// Store and resource identities must use the same canonical repository root.
	canonical, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve repository root: %w", err)
	}
	canonical, err = filepath.EvalSymlinks(canonical)
	if err != nil {
		return fmt.Errorf("resolve repository root: %w", err)
	}
	root = filepath.Clean(canonical)
	sameStore := false
	if _, ok := m.store.(*coordination.FileStore); ok {
		_, sameStore = m.tracker.(*tracker.LocalTracker)
	}
	if gs, ok := m.store.(*coordination.GitStore); ok {
		sameStore = strings.HasPrefix(m.tracker.BackendName(), "github") && gs.Remote() == m.UpstreamRemote()
	}
	if m.repoRoot != "" && (m.repoRoot != root || !sameStore) {
		if err := m.denyResume(0); err != nil {
			m.configErr = err
			return err
		}
	}
	if m.configErr != nil {
		return m.configErr
	}
	m.repoRoot = root
	if strings.HasPrefix(m.tracker.BackendName(), "github") {
		// Only the upstream default branch selects the ledger namespace.
		ns, err := workspace.TrustedLedgerNamespace(root, m.upstreamRemote)
		if err != nil {
			return err
		}
		layout, err := coordination.LayoutFor(ns)
		if err != nil {
			return err
		}
		m.store = coordination.NewGitStoreWithLayout(root, m.upstreamRemote, layout)
	} else {
		m.store = coordination.NewFileStore(root)
		m.localStoreConfigured = true
	}
	return nil
}
func (m *Manager) Store() coordination.Store      { return m.store }
func (m *Manager) SetNowFunc(fn func() time.Time) { m.nowFn = fn }
func (m *Manager) SetStore(root string, s coordination.Store) {
	if m.store != nil && (m.store != s || root != "" && m.repoRoot != root) {
		if err := m.denyResume(0); err != nil {
			m.configErr = err
			return
		}
	}
	if strings.TrimSpace(root) != "" {
		m.repoRoot = root
	}
	m.store = s
	if _, ok := s.(*coordination.FileStore); ok {
		m.localStoreConfigured = true
	}
}
func (m *Manager) SetWorkerGateway(g WorkerGateway) {
	if g != nil && m.repoRoot != "" && m.localStoreConfigured {
		if err := m.denyResume(0); err != nil {
			m.configErr = err
			return
		}
	}
	if g == nil {
		m.gateway = nil
	} else {
		m.gateway = resumeDenyingGateway{manager: m, next: g}
	}
}
func (m *Manager) HasWorkerGateway() bool { return m.gateway != nil }
func (m *Manager) BindClaim(issue int, claimID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if claimID == "" {
		delete(m.tokens, issue)
	} else {
		m.tokens[issue] = claimID
	}
}
func (m *Manager) token(issue int) string { m.mu.Lock(); defer m.mu.Unlock(); return m.tokens[issue] }
func verifyTrust(sec contract.SecurityConfig, issue *tracker.Issue) error {
	if issue == nil {
		return ErrUntrustedIssue
	}
	if !sec.RequireReadyLabel {
		return fmt.Errorf("security policy must require explicit readiness")
	}
	for _, l := range issue.Labels {
		if l == sec.ReadyLabel {
			return nil
		}
	}
	return fmt.Errorf("%w: issue #%d requires label %q", ErrUntrustedIssue, issue.Number, sec.ReadyLabel)
}

// VerifyTrustPolicy is retained for queue prefiltering; acquisition reloads
// the immutable approved policy before it can create a lease.
func (m *Manager) VerifyTrustPolicy(issue *tracker.Issue) error {
	return verifyTrust(m.security, issue)
}

func matchesCollaboratorAllowlist(actor string, allowlist []string) bool {
	if len(allowlist) == 0 {
		return true
	}
	actor = strings.TrimSpace(actor)
	for _, allowed := range allowlist {
		if strings.EqualFold(strings.TrimSpace(allowed), actor) {
			return true
		}
	}
	return false
}

// checkAgentReviewer enforces the reviewer identity declared by the approved
// base policy. Identity comes from the reviewer's recorded attestation.
func checkAgentReviewer(sec contract.SecurityConfig, st *IssueState, meta map[string]string) error {
	agent := strings.TrimSpace(meta["agent"])
	if agent == "" {
		agent = strings.TrimSpace(meta["harness"])
	}
	if len(sec.ReviewerAgents) > 0 && !slices.Contains(sec.ReviewerAgents, agent) {
		return fmt.Errorf("%w: reviewer agent %q is not in security.reviewer_agents %v", ErrPlanApprovalRequired, agent, sec.ReviewerAgents)
	}
	if !sec.IndependentReview {
		return nil
	}
	harnessName, model := strings.TrimSpace(meta["harness"]), strings.TrimSpace(meta["model"])
	if harnessName == "" {
		harnessName = agent
	}
	if model == "" {
		model = "default"
	}
	for _, att := range st.Attestations {
		if att.Role == "planner" && strings.EqualFold(att.Harness, harnessName) && strings.EqualFold(att.Model, model) {
			return fmt.Errorf("%w: security.independent_review requires a reviewer other than the planner (%s/%s)", ErrPlanApprovalRequired, harnessName, model)
		}
	}
	return nil
}

// checkHumanReviewer keeps the claim owner from approving their own plan
// when the approved policy asks for independent review.
func checkHumanReviewer(sec contract.SecurityConfig, st *IssueState, actor string) error {
	if sec.IndependentReview && strings.EqualFold(strings.TrimSpace(st.Lease.Owner), strings.TrimSpace(actor)) {
		return fmt.Errorf("%w: security.independent_review forbids %q from reviewing a plan they claimed", ErrPlanApprovalRequired, actor)
	}
	return nil
}

func (m *Manager) VerifyDependencies(ctx context.Context, wu *contract.WorkUnit) error {
	for _, n := range wu.DependsOn {
		reason := m.dependencyBlockReason(ctx, wu.IssueNumber, n)
		if err := ctx.Err(); err != nil {
			return err
		}
		if reason != "" {
			return fmt.Errorf("%w: issue #%d %s. To remove an obsolete edge, run swarm issue edit %d --depends-on= (or supply the full replacement list), then swarm issue approve %d", ErrDependenciesUnmet, n, reason, wu.IssueNumber, wu.IssueNumber)
		}
	}
	return ctx.Err()
}

func (m *Manager) dependencyBlockReason(ctx context.Context, dependent, n int) string {
	if ctx.Err() != nil {
		return ""
	}
	if n == dependent {
		return "references itself as a prerequisite"
	}
	issue, err := m.tracker.GetIssue(ctx, n)
	if err != nil || issue == nil || issue.Number != n || issue.IsPullRequest {
		return "has unavailable or invalid issue evidence. Verify the issue number and tracker access, then retry"
	}
	if ctx.Err() != nil {
		return ""
	}
	st, _, err := m.readIssueState(ctx, n, true)
	if err != nil && !errors.Is(err, coordination.ErrNotFound) {
		var archived *coordination.ArchivedError
		if errors.As(err, &archived) {
			return fmt.Sprintf("has archived ledger evidence. Ask a maintainer to run swarm repo archive restore %d --apply, then retry", n)
		}
		return "has unavailable ledger evidence. Verify ledger access and state, then retry"
	}
	if ctx.Err() != nil {
		return ""
	}
	if st != nil && (st.PRNumber != 0 || st.PRURL != "" || st.SubmittedHeadSHA != "" ||
		st.PROutcome != nil || st.PRRevision != nil || st.Lease.Phase == "submitted") {
		return m.submissionDependencyBlockReason(ctx, st)
	}
	if strings.EqualFold(issue.State, "open") {
		return "is open. Complete the prerequisite first"
	}
	if strings.EqualFold(issue.State, "closed") {
		switch strings.ToLower(issue.StateReason) {
		case "completed":
			return ""
		case "not_planned", "duplicate":
			return "was closed without completion. Confirm whether another issue delivered the work"
		}
	}
	return "has unknown completion history. Verify delivery and use GitHub's Completed closure for finished non-PR work"
}

func (m *Manager) submissionDependencyBlockReason(ctx context.Context, st *IssueState) string {
	if st.PRNumber <= 0 || st.PRURL == "" || st.Branch == "" {
		return "has incomplete submission identity. Ask a maintainer to verify the recorded submission"
	}
	outcome, err := m.observeSubmission(ctx, st)
	if err != nil {
		return "has unavailable or inconsistent PR evidence. Verify the recorded PR and tracker access, then retry"
	}
	if outcome.Status != "merged" {
		return fmt.Sprintf("has a recorded PR #%d (%s). Deliver the recorded submission", outcome.Number, outcome.Status)
	}
	if outcome.MergeCommitSHA == "" || outcome.MergedAt == nil || outcome.MergedAt.IsZero() ||
		outcome.SubmittedHeadSHA == "" || outcome.FinalHeadSHA != outcome.SubmittedHeadSHA ||
		outcome.TargetBranch == "" || (st.BaseBranch != "" && st.BaseBranch != outcome.TargetBranch) ||
		(st.PROutcome != nil && st.PROutcome.TargetBranch != "" && st.PROutcome.TargetBranch != outcome.TargetBranch) {
		return "has incomplete or inconsistent merge evidence. Verify the merge receipt, submitted head, and target branch"
	}
	return ""
}

func (m *Manager) load(ctx context.Context, n int) (*IssueState, string, error) {
	st, rev, err := m.loadReadOnly(ctx, n)
	if err == nil && st.Cleanup != nil {
		return nil, "", fmt.Errorf("%w: issue cleanup reservation is active", ErrClaimFence)
	}
	return st, rev, err
}

func (m *Manager) loadReadOnly(ctx context.Context, n int) (*IssueState, string, error) {
	return m.readIssueState(ctx, n, false)
}

func (m *Manager) readIssueState(ctx context.Context, n int, prerequisite bool) (*IssueState, string, error) {
	defer progress.Begin(ctx, progress.OpStateRead, time.Now())()
	if m.configErr != nil {
		return nil, "", m.configErr
	}
	if m.store == nil {
		return nil, "", ErrStoreUnconfigured
	}
	load := m.store.Load
	if local, ok := m.store.(*coordination.FileStore); ok && prerequisite {
		// Inspect the atomically replaced ledger without creating a lock.
		load = local.LoadCheckpointPreview
	}
	b, rev, err := load(ctx, n)
	if err != nil {
		return nil, "", err
	}
	st, err := decodeIssueState(b, n)
	if err != nil {
		return nil, "", err
	}
	return st, rev, nil
}

func decodeIssueState(b []byte, n int) (*IssueState, error) {
	var st IssueState
	if err := unmarshalCoordinatorState(b, &st); err != nil {
		return nil, fmt.Errorf("invalid authoritative state: %w", err)
	}
	if st.Lease.IssueNumber != 0 && st.Lease.IssueNumber != n {
		return nil, fmt.Errorf("state issue identity mismatch")
	}
	// Upgrade legacy rejected reviews without trusting contributor artifacts.
	if st.PendingPlanReview == nil || !validRejection(st.PendingPlanReview) {
		for _, a := range st.Artifacts {
			if a.Metadata["upstream_review_source"] != "" || a.Type != contract.ArtifactReview || a.Verdict != "CHANGES_REQUESTED" || (a.Metadata["review_source"] != "authenticated-agent" && !(directIssue(&st) && st.HumanPlanReview == nil && a.Metadata["review_source"] == "authenticated-human")) || a.Metadata["content_sha256"] != hash(a.Body) || !reviewBodyMatchesVerdict(a.Body, a.Verdict) {
				continue
			}
			applicable := true
			for k, v := range ReviewBindings(&st) {
				if k != "review_claim_id" && a.Metadata[k] != v {
					applicable = false
				}
			}
			if applicable {
				recordPlanReviewTransition(&st, a, false)
			}
		}
	}
	return &st, nil
}
func (m *Manager) save(ctx context.Context, n int, rev string, st *IssueState) (*IssueState, error) {
	return m.saveWithIssue(ctx, n, rev, st, nil)
}
func (m *Manager) saveWithIssue(ctx context.Context, n int, rev string, st *IssueState, issue *tracker.Issue) (*IssueState, error) {
	_, localStore := m.store.(*coordination.FileStore)
	_, localTracker := m.tracker.(*tracker.LocalTracker)
	if !localStore || !localTracker {
		if err := m.denyResume(n); err != nil {
			return nil, err
		}
	}
	m.stampForSave(ctx, n, st)
	b, err := marshalCoordinatorState(st)
	if err != nil {
		return nil, err
	}
	endWrite := progress.Begin(ctx, progress.OpStateWrite, time.Now())
	_, err = m.store.CompareAndSwap(ctx, n, rev, b)
	endWrite()
	if err != nil {
		return nil, err
	}
	m.projectWithIssue(ctx, n, st, issue)
	return st, nil
}

// stampForSave fills bookkeeping fields every persisted state carries.
func (m *Manager) stampForSave(ctx context.Context, n int, st *IssueState) {
	if st.ProjectionCommentID == 0 {
		if existingID := m.findProjectionCommentID(ctx, n); existingID > 0 {
			st.ProjectionCommentID = existingID
		}
	}
	m.stampForkRequest(st)
}

// stampForkRequest records accepted requests even when their callback is a no-op.
func (m *Manager) stampForkRequest(st *IssueState) {
	if stamper, ok := m.store.(interface{ RequestID() int64 }); ok {
		if reqID := stamper.RequestID(); reqID > 0 {
			st.LastForkRequestID = reqID
		}
	}
}

func (m *Manager) findProjectionCommentID(ctx context.Context, n int) int64 {
	if m.tracker == nil {
		return 0
	}
	comments, err := m.tracker.ListComments(ctx, n)
	if err != nil {
		return 0
	}
	for _, c := range comments {
		if strings.HasPrefix(strings.TrimSpace(c.Body), "<!-- swarm:audit:v1 -->") {
			return c.ID
		}
	}
	return 0
}

func (m *Manager) project(ctx context.Context, n int, st *IssueState) {
	m.projectWithIssue(ctx, n, st, nil)
}
func (m *Manager) projectWithIssue(ctx context.Context, n int, st *IssueState, issue *tracker.Issue) {
	defer progress.Begin(ctx, progress.OpTrackerUpdate, time.Now())()
	if m.tracker == nil || st == nil {
		return
	}
	var wu *contract.WorkUnit
	if issue == nil {
		issue, _ = m.tracker.GetIssue(ctx, n)
	}
	if issue != nil {
		wu, _ = m.ResolveWorkUnit(ctx, st, issue)
	}
	body := RenderStateProjection(wu, st, m.LedgerLayout())
	commentID := st.ProjectionCommentID
	comments, listErr := m.tracker.ListComments(ctx, n)
	if listErr == nil {
		for _, c := range comments {
			if commentID == 0 && strings.HasPrefix(strings.TrimSpace(c.Body), "<!-- swarm:audit:v1 -->") {
				commentID = c.ID
			}
			if c.ID == commentID && c.Body == body {
				st.ProjectionCommentID = commentID
				return
			}
		}
	}
	if commentID > 0 {
		if _, err := m.tracker.UpdateComment(ctx, commentID, body); err == nil {
			st.ProjectionCommentID = commentID
			return
		}
	}
	if created, err := m.tracker.CreateComment(ctx, n, body); err == nil && created != nil {
		st.ProjectionCommentID = created.ID
	}
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

const maxProjectedArtifactChars = 12000

// TruncateArtifactBody bounds a projected artifact, pointing at stateRef for the full body.
// recordableNodeID keeps a node ID the operator chose and drops one derived
// from this machine's hostname: state is stored with the repository, so it
// must not carry a local hostname (Security Invariant 9).
func recordableNodeID(id string) string {
	host, err := nodeHostname()
	if err != nil || host == "" {
		return id
	}
	short := strings.ToLower(strings.Split(host, ".")[0])
	lower := strings.ToLower(id)
	if short != "" && (lower == short || strings.HasPrefix(lower, short+"-") || strings.HasPrefix(lower, strings.ToLower(host))) {
		return ""
	}
	return id
}

var nodeHostname = os.Hostname

// projectedArtifactBody is what an artifact contributes to the issue comment.
// Raw check output stays in the state ref: it is whatever a check printed and
// may name local paths, so the comment carries the result table only.
func projectedArtifactBody(a contract.Artifact, stateRef string) string {
	body := a.Body
	if a.Type == contract.ArtifactValidation {
		if summary, _, found := strings.Cut(body, "\n### Output:"); found {
			body = strings.TrimSpace(summary) + fmt.Sprintf("\n\nCheck output is stored in `%s`.", stateRef)
		}
	}
	return TruncateArtifactBody(body, stateRef)
}

func TruncateArtifactBody(body, stateRef string) string {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) <= maxProjectedArtifactChars {
		return trimmed
	}
	return fmt.Sprintf("%s\n\n...(truncated at %d chars; full artifact stored in `%s`)", trimmed[:maxProjectedArtifactChars], maxProjectedArtifactChars, stateRef)
}

func roleOrder(role string) int {
	switch role {
	case "planner":
		return 0
	case "reviewer":
		return 1
	case "developer":
		return 2
	case "tester":
		return 3
	default:
		return 4
	}
}

func RecordRoleAttestation(st *IssueState, att contract.RoleAttestation) {
	if st == nil || strings.TrimSpace(att.Role) == "" {
		return
	}
	if att.Model == "" {
		att.Model = "default"
	}
	if att.HarnessVersion == "" {
		att.HarnessVersion = "unknown"
	}
	if att.Sandbox == "" {
		att.Sandbox = "host"
	}
	if att.Harness == "" {
		att.Harness = att.Agent
	}
	if att.Agent == "" {
		att.Agent = att.Harness
	}
	for i := range st.Attestations {
		if st.Attestations[i].Role == att.Role {
			if att.ArtifactType == "" {
				att.ArtifactType = st.Attestations[i].ArtifactType
			}
			if att.ArtifactDigest == "" {
				att.ArtifactDigest = st.Attestations[i].ArtifactDigest
			}
			st.Attestations[i] = att
			return
		}
	}
	st.Attestations = append(st.Attestations, att)
	// Keep canonical role ordering: planner, reviewer, developer, tester.
	for i := 0; i < len(st.Attestations); i++ {
		for j := i + 1; j < len(st.Attestations); j++ {
			if roleOrder(st.Attestations[j].Role) < roleOrder(st.Attestations[i].Role) {
				st.Attestations[i], st.Attestations[j] = st.Attestations[j], st.Attestations[i]
			}
		}
	}
}

func BuildProvenanceAttestation(wu *contract.WorkUnit, st *IssueState) *contract.ProvenanceAttestation {
	att := &contract.ProvenanceAttestation{
		SchemaVersion: 1,
	}
	if st == nil {
		if wu != nil {
			att.IssueNumber = wu.IssueNumber
			att.Workflow = wu.Workflow
		}
		return att
	}
	att.IssueNumber = st.Lease.IssueNumber
	if wu != nil {
		if att.IssueNumber == 0 {
			att.IssueNumber = wu.IssueNumber
		}
		att.Workflow = wu.Workflow
	}
	att.EffectiveGate = st.EffectiveGate
	att.TaskDigest = st.TaskDigest
	att.PolicyDigest = st.PolicyDigest
	att.BaseSHA = st.BaseSHA
	att.HeadSHA = st.HeadSHA

	for _, a := range st.Artifacts {
		digest := a.Metadata["content_sha256"]
		if digest == "" {
			digest = hash(a.Body)
		}
		switch a.Type {
		case contract.ArtifactDesign:
			att.PlanDigest = digest
		case contract.ArtifactTestPlan:
			att.TestPlanDigest = digest
		case contract.ArtifactReview:
			att.ReviewDigest = digest
			att.ReviewVerdict = a.Verdict
		case contract.ArtifactValidation:
			att.ValidationPass = strings.EqualFold(a.Verdict, "PASS")
		}
	}
	att.Roles = append([]contract.RoleAttestation(nil), st.Attestations...)
	return att
}

// RenderStateProjection renders st; layout names the ref holding full artifacts.
func RenderStateProjection(wu *contract.WorkUnit, st *IssueState, layout coordination.RefLayout) string {
	if st == nil {
		return "<!-- swarm:audit:v1 -->\n### 🐝 SwarmOS Orchestration & Provenance State\n"
	}
	issueNum := st.Lease.IssueNumber
	if issueNum == 0 && wu != nil {
		issueNum = wu.IssueNumber
	}
	phase := st.Lease.Phase
	if phase == "" {
		phase = "approved"
	}
	status := st.Lease.Status
	if status == "" {
		status = "draft"
	}
	gate := string(st.EffectiveGate)
	if gate == "" {
		gate = "none"
	}
	head := short(st.HeadSHA)
	if head == "" {
		head = "-"
	} else {
		head = "`" + head + "`"
	}
	prDisplay := "-"
	if st.PRNumber > 0 {
		if st.PRURL != "" {
			prDisplay = fmt.Sprintf("[#%d](%s)", st.PRNumber, st.PRURL)
		} else {
			prDisplay = fmt.Sprintf("#%d", st.PRNumber)
		}
	}

	var sb strings.Builder
	sb.WriteString("<!-- swarm:audit:v1 -->\n")
	sb.WriteString("### 🐝 SwarmOS Orchestration & Provenance State\n\n")
	sb.WriteString("| Field | Value |\n| :--- | :--- |\n")
	sb.WriteString(fmt.Sprintf("| **Phase** | `%s` |\n", phase))
	sb.WriteString(fmt.Sprintf("| **Status** | `%s` |\n", status))
	if o := st.PROutcome; o != nil {
		sb.WriteString(fmt.Sprintf("| **PR outcome** | `%s` |\n", o.Status))
		if o.MergeCommitSHA != "" {
			sb.WriteString(fmt.Sprintf("| **Merge commit** | `%s` |\n", o.MergeCommitSHA))
		}
		if o.MergedAt != nil {
			sb.WriteString(fmt.Sprintf("| **Merged at** | %s |\n", o.MergedAt.UTC().Format(time.RFC3339)))
		}
	}
	sb.WriteString(fmt.Sprintf("| **Effective Gate** | `%s` |\n", gate))
	sb.WriteString(fmt.Sprintf("| **Base SHA** | `%s` |\n", short(st.BaseSHA)))
	sb.WriteString(fmt.Sprintf("| **Checkpoint SHA** | %s |\n", head))
	sb.WriteString(fmt.Sprintf("| **Task Digest** | `%s` |\n", short(st.TaskDigest)))
	sb.WriteString(fmt.Sprintf("| **Policy Digest** | `%s` |\n", short(st.PolicyDigest)))
	sb.WriteString(fmt.Sprintf("| **Draft PR** | %s |\n", prDisplay))
	if n := len(st.ClaimRevocations); n > 0 {
		r := st.ClaimRevocations[n-1]
		sb.WriteString(fmt.Sprintf("| **Last claim revoked** | `%s` by %s at %s: %s |\n", short(r.ClaimID), escapeMarkdown(r.RevokedBy), r.RevokedAt.UTC().Format(time.RFC3339), escapeMarkdown(strings.Join(strings.Fields(r.Reason), " "))))
	}
	for _, d := range st.DiscardedCheckpoints {
		sb.WriteString(fmt.Sprintf("| **Discarded checkpoint** | `%s` retained at `%s` |\n", short(d.HeadSHA), d.RetentionRef))
	}

	prov := BuildProvenanceAttestation(wu, st)
	if len(prov.Roles) > 0 {
		sb.WriteString("\n#### 🔒 Harness & Model Provenance Attestation\n\n")
		sb.WriteString("| Role | Configured Agent | Harness | Version | Model | Boundary | Artifact SHA-256 |\n")
		sb.WriteString("| :--- | :--- | :--- | :--- | :--- | :--- | :--- |\n")
		for _, r := range prov.Roles {
			digest := "-"
			if r.ArtifactDigest != "" {
				digest = "`" + short(r.ArtifactDigest) + "`"
			}
			sb.WriteString(fmt.Sprintf("| `%s` | `%s` | `%s` | `%s` | `%s` | `%s` | %s |\n",
				r.Role, r.Agent, r.Harness, r.HarnessVersion, r.Model, r.Sandbox, digest))
		}
	}

	if len(st.Artifacts) > 0 {
		sb.WriteString("\n#### 📦 Workflow Artifacts\n\n")
		for _, a := range st.Artifacts {
			digest := a.Metadata["content_sha256"]
			if digest == "" {
				digest = hash(a.Body)
			}
			var title string
			switch a.Type {
			case contract.ArtifactDesign:
				title = fmt.Sprintf("📋 Implementation Plan (PLAN.md — sha256:%s)", short(digest))
			case contract.ArtifactTestPlan:
				title = fmt.Sprintf("🧪 Test Plan (TEST_PLAN.md — sha256:%s)", short(digest))
			case contract.ArtifactReview:
				title = fmt.Sprintf("🔍 Plan Review (REVIEW.md — Verdict: %s — sha256:%s)", a.Verdict, short(digest))
			case contract.ArtifactImplementation:
				title = fmt.Sprintf("🛠️ Implementation Summary (sha256:%s)", short(digest))
			case contract.ArtifactValidation:
				title = fmt.Sprintf("✅ Validation Checks (%s — sha256:%s)", a.Verdict, short(digest))
			default:
				title = fmt.Sprintf("📄 Artifact (%s — sha256:%s)", a.Type, short(digest))
			}
			sb.WriteString(fmt.Sprintf("<details>\n<summary>%s</summary>\n\n%s\n\n</details>\n\n", title, projectedArtifactBody(a, layout.StateRef(issueNum))))
		}
	}
	return sb.String()
}
func (m *Manager) ApproveTask(ctx context.Context, n int, owner string) (*IssueState, error) {
	if err := m.authorizeTaskApproval(ctx, owner); err != nil {
		return nil, err
	}
	if err := m.checkArchiveAdmission(ctx, n); err != nil {
		return nil, err
	}
	issue, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return nil, err
	}
	if issue.IsParent() {
		return nil, fmt.Errorf("issue #%d is a parent issue (Epic or swarm:parent) and cannot be approved as an executable WorkUnit", n)
	}
	old, rev, stateErr := m.load(ctx, n)
	if stateErr != nil && !errors.Is(stateErr, coordination.ErrNotFound) {
		return nil, stateErr
	}
	wu, err := m.ResolveWorkUnit(ctx, old, issue)
	if err != nil {
		return nil, err
	}
	if err := m.checkRoadmapPublicationAdmission(ctx, old, issue, wu); err != nil {
		return nil, err
	}
	target, err := m.approvalTarget(ctx, wu, newApprovalLookup(false))
	if err != nil {
		return nil, err
	}
	if old != nil {
		if err := m.DecompositionAdmission(ctx, old); err != nil {
			return nil, err
		}
		if old.Lease.Status == "active" && old.Lease.ExpiresAt.After(m.nowFn()) {
			return nil, &AlreadyClaimedError{IssueNumber: n, Owner: old.Lease.Owner, ExpiresAt: old.Lease.ExpiresAt, CommentID: old.ProjectionCommentID}
		}
		if old.BaseSHA != target.Base || old.TaskDigest != target.Task || old.PolicyDigest != target.Policy {
			if err := m.denyResume(n); err != nil {
				return nil, err
			}
		}
		m.updateTaskApproval(ctx, old, wu, target, owner, false)
		if old.Roadmap != nil {
			old.RoadmapApproved = policyDigest(old.Roadmap)
			old.PolicyRefreshIssueRevision = refreshContentDigest(issue)
		}
		if _, err = m.saveWithIssue(ctx, n, rev, old, issue); err != nil {
			return nil, err
		}
		if err := m.projectTaskReady(ctx, n, issue, target.config.Security.ReadyLabel); err != nil {
			return nil, err
		}
		return old, nil
	}
	st := &IssueState{Lease: contract.Lease{Version: 1, IssueNumber: n, Status: "draft"}, TaskDigest: target.Task, PolicyDigest: target.Policy, PolicyTreeDigest: target.Tree, BaseSHA: target.Base, BaseBranch: target.Branch, EffectiveGate: target.Gate, ApprovedBy: owner, ApprovedAt: m.nowFn()}
	if err = m.saveInitialApproval(ctx, n, issue, st); err != nil {
		return nil, err
	}
	if err := m.projectTaskReady(ctx, n, issue, target.config.Security.ReadyLabel); err != nil {
		return nil, err
	}
	return st, nil
}

func (m *Manager) authorizeTaskApproval(ctx context.Context, owner string) error {
	if m.gateway != nil {
		return fmt.Errorf("task approval is not permitted in fork mode")
	}
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return err
	}
	if owner == "" || owner != actor {
		return fmt.Errorf("approval owner must be authenticated actor")
	}
	return m.tracker.Authorize(ctx, "approve-task")
}

func (m *Manager) projectTaskReady(ctx context.Context, n int, issue *tracker.Issue, readyLabel string) error {
	for _, staleLabel := range []string{"swarm:draft", "swarm:needs-scope", "swarm:blocked"} {
		_ = m.removeLabel(ctx, n, issue, staleLabel)
	}
	return m.addLabels(ctx, n, issue, []string{readyLabel})
}

func (m *Manager) updateTaskApproval(ctx context.Context, old *IssueState, wu *contract.WorkUnit, target PolicyBaseline, owner string, refresh bool) {
	base, branch, digest, tree, gate := target.Base, target.Branch, target.Policy, target.Tree, target.Gate
	if old.BaseSHA != base || old.TaskDigest != target.Task || old.PolicyDigest != digest || (refresh && !target.matches(old)) {
		dropPlanReviewHistory(old)
		if old.TaskDigest != target.Task {
			old.AttemptDiagnostics = nil
			old.HumanPlanReview, old.CompletePlan = nil, nil
			old.HumanDraftCount, old.PlanGeneration = 0, 0
			old.PlanReservation = nil
		}
		old.ValidationRepairKey, old.ValidationRepairCount = "", 0
		old.PlanReplanCount = 0
		old.PendingPlanReview = nil
		old.NextPhaseReason = ""
		old.Lease.NextPhase = ""
		old.PreviousBaseSHA = old.BaseSHA
		if old.BaseBranch != branch || (refresh && old.EffectiveGate != gate) {
			invalidatePRRevisionEvidence(old)
			old.CarryReason = "base branch changed"
			if old.BaseBranch == branch {
				old.CarryReason = "effective gate changed"
			}
		} else {
			m.carryApproval(ctx, old, wu, base, digest, tree)
		}
	}
	if !refresh && old.BaseSHA != base && old.ForkRepo == "" && old.PRNumber == 0 && old.PRRevision == nil {
		if pending := old.DroppedCheckpoint; pending != nil {
			contained, ancestryErr := workspace.BaseIsAncestor(ctx, m.repoRoot, pending.HeadSHA, base)
			if ancestryErr != nil || !contained {
				old.Branch, old.HeadSHA = pending.Branch, pending.HeadSHA
				old.DroppedCheckpoint = nil
			}
		} else if old.HeadSHA != "" && old.Branch != "" {
			contained, ancestryErr := workspace.BaseIsAncestor(ctx, m.repoRoot, old.HeadSHA, base)
			if ancestryErr == nil && contained {
				old.DroppedCheckpoint = &workspace.DroppedCheckpoint{Branch: old.Branch, HeadSHA: old.HeadSHA}
				old.Branch, old.HeadSHA = "", ""
				old.CheckpointDropped = true
			}
		}
	}
	old.PolicyTreeDigest = tree
	old.TaskDigest = target.Task
	old.PolicyDigest = digest
	old.BaseSHA = base
	old.BaseBranch = branch
	old.EffectiveGate = gate
	if _, superseded := SupersededReview(old); superseded && gate != contract.GateHuman {
		invalidatePRRevisionEvidence(old)
	}
	old.PolicyRefreshToken = ""
	old.PolicyRefreshIssueRevision = ""
	old.ApprovedBy = owner
	old.ApprovedAt = m.nowFn()
}

func (m *Manager) trustedBase() (string, error) {
	if m.repoRoot == "" {
		return "", ErrStoreUnconfigured
	}
	return workspace.ResolveBaseFrom(m.repoRoot, m.UpstreamRemote())
}

// AcquirePR reuses the approved WorkUnit lease for a linked PR revision.
// Through a contributor gateway, the upstream coordinator verifies that the
// actor owns the fork the PR's head lives in before granting the claim.
func (m *Manager) AcquirePR(ctx context.Context, n, number int, owner, agent, phase string, duration time.Duration, max int) (*IssueState, error) {
	if m.gateway != nil {
		st, err := m.gateway.Apply(ctx, ForkRequest{Version: 1, Operation: "acquire-pr", IssueNumber: n, PRNumber: number, Agent: agent, Phase: phase, Duration: duration.String()})
		if err != nil {
			return nil, err
		}
		if st != nil && st.Lease.ClaimID != "" {
			m.BindClaim(n, st.Lease.ClaimID)
		}
		return st, nil
	}
	return m.acquire(ctx, n, number, owner, agent, phase, duration, max, nil)
}
func (m *Manager) Acquire(ctx context.Context, n int, owner, agent, phase string, duration time.Duration, max int) (*IssueState, error) {
	return m.acquire(ctx, n, 0, owner, agent, phase, duration, max, nil)
}

// AcquireDirectChecked checks the final approved candidate before saving a
// direct claim. The original state revision remains the CAS expectation.
func (m *Manager) AcquireDirectChecked(ctx context.Context, n int, owner, agent, phase string, duration time.Duration, max int, check func(*IssueState) error) (*IssueState, error) {
	if m.gateway != nil {
		return nil, errors.New("checked acquisition requires direct coordination")
	}
	return m.acquire(ctx, n, 0, owner, agent, phase, duration, max, check)
}

func (m *Manager) acquire(ctx context.Context, n, prNumber int, owner, agent, phase string, duration time.Duration, max int, check func(*IssueState) error) (*IssueState, error) {
	if m.gateway != nil {
		st, err := m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "acquire",
			IssueNumber: n,
			Agent:       agent,
			Phase:       phase,
			Duration:    duration.String(),
		})
		if err != nil {
			return nil, err
		}
		if st != nil && st.Lease.ClaimID != "" {
			m.BindClaim(n, st.Lease.ClaimID)
		}
		return st, nil
	}
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	if owner == "" || owner != actor {
		return nil, fmt.Errorf("claim owner must be authenticated actor")
	}
	if err := contract.ValidatePhase(phase); err != nil {
		return nil, err
	}
	if duration <= 0 {
		return nil, fmt.Errorf("lease duration must be positive")
	}
	if err := m.checkArchiveAdmission(ctx, n); err != nil {
		return nil, err
	}
	issue, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return nil, err
	}
	if issue.IsParent() {
		return nil, fmt.Errorf("issue #%d is a parent issue (Epic or swarm:parent) and cannot be claimed for execution", n)
	}
	st, rev, stateErr := m.load(ctx, n)
	if stateErr != nil && !errors.Is(stateErr, coordination.ErrNotFound) {
		return nil, stateErr
	}
	wu, err := m.ResolveWorkUnit(ctx, st, issue)
	if err != nil {
		return nil, err
	}

	if stateErr == nil {
		if err := m.DecompositionAdmission(ctx, st); err != nil {
			return nil, err
		}
	}
	if err := m.checkRoadmapPublicationAdmission(ctx, st, issue, wu); err != nil {
		return nil, err
	}
	if err = m.VerifyDependencies(ctx, wu); err != nil {
		return nil, err
	}
	if err = stateErr; err != nil {
		if !errors.Is(err, coordination.ErrNotFound) {
			return nil, err
		}
		return nil, &TaskApprovalError{IssueNumber: n, Err: fmt.Errorf("%w: approve task first", ErrApprovalRequired)}
	}
	if err := m.DecompositionAdmission(ctx, st); err != nil {
		return nil, err
	}
	if check != nil && !directIssue(st) {
		return nil, errors.New("checked acquisition requires a direct issue")
	}
	if st.PRRevision != nil && prNumber != st.PRRevision.Number {
		return nil, fmt.Errorf("issue #%d has a pending PR revision; use swarm pr work %d", n, st.PRRevision.Number)
	}
	if prNumber != 0 && st.PRNumber != prNumber {
		return nil, fmt.Errorf("PR #%d is not linked to issue #%d", prNumber, n)
	}
	cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
	if err != nil {
		return nil, fmt.Errorf("load approved policy: %w", err)
	}
	if !matchesCollaboratorAllowlist(owner, cfg.Security.ApprovedCollaborators) {
		return nil, fmt.Errorf("actor %q is not in security.approved_collaborators", owner)
	}
	if err = verifyTrust(cfg.Security, issue); err != nil {
		return nil, err
	}
	now := m.nowFn()
	fresh := freshClaimBase(st, prNumber) && !(st.Lease.Status == "active" && st.Lease.ExpiresAt.After(now))
	if !refreshContentMatches(st, issue) || !TaskApprovalCurrent(st, wu, cfg) {
		if fresh {
			reason := "old-base approved policy digest changed"
			if st.TaskDigest != contract.DigestWorkUnit(wu) {
				reason = "WorkUnit digest changed"
			}
			return nil, &ClaimBaseApprovalError{IssueNumber: n, Reason: reason}
		}
		return nil, &TaskApprovalError{IssueNumber: n}
	}
	if st.Lease.Status == "active" && st.Lease.ExpiresAt.After(now) {
		return nil, &AlreadyClaimedError{IssueNumber: n, Owner: st.Lease.Owner, ExpiresAt: st.Lease.ExpiresAt}
	}
	if prNumber != 0 || st.ForkRepo != "" {
		if err := m.denyResume(n); err != nil {
			return nil, err
		}
	}
	predecessorClaim, predecessorTask := st.Lease.ClaimID, st.TaskDigest
	diagnosticEligible := prNumber == 0 && directIssue(st)
	previousBase := st.BaseSHA
	if fresh {
		st, err = m.prepareClaimBase(ctx, n, st, wu, cfg)
		if err != nil {
			return nil, err
		}
	}
	if check != nil {
		// The callback inspects an independent snapshot. Only this manager
		// may update the authoritative state before CAS.
		raw, err := json.Marshal(st)
		if err != nil {
			return nil, err
		}
		var candidate IssueState
		if err := json.Unmarshal(raw, &candidate); err != nil {
			return nil, err
		}
		if err := check(&candidate); err != nil {
			return nil, err
		}
		now = m.nowFn()
	}
	if st.BaseSHA != previousBase {
		if err := m.denyResume(n); err != nil {
			return nil, err
		}
	}
	id := claimID()
	contributors := append([]string(nil), st.Lease.Contributors...)
	known := false
	for _, contributor := range contributors {
		known = known || contributor == owner
	}
	if !known {
		contributors = append(contributors, owner)
	}
	// Same-repository claims share fork mode's approved per-lease ceiling.
	duration, err = approvedLeaseDuration(cfg.Lease.Duration, duration)
	if err != nil {
		return nil, err
	}
	// A fresh issue claim replaces a fork contributor's checkpoint. PR work keeps
	// the PR link and its head repository so the revision can be published there.
	if st.ForkRepo != "" && prNumber == 0 {
		clearCheckpointAndHeadArtifacts(st)
		st.ForkRepo = ""
	}
	// The first issue claim binds the task branch, so later title edits do not
	// strand its worktree. A retained recovery identity keeps its own branch.
	if prNumber == 0 && st.Branch == "" {
		if st.DroppedCheckpoint != nil {
			st.Branch = st.DroppedCheckpoint.Branch
		} else {
			st.Branch = workspace.BranchName(n, issue.Title)
		}
	}
	st.Lease = contract.Lease{Version: 1, IssueNumber: n, ClaimID: id, Owner: owner, Agent: agent, Phase: phase, Status: "active", ClaimedAt: now, ExpiresAt: now.Add(duration), MaxRenewals: max}
	_, total, budgetErr := policyBudget(cfg.Lease)
	if budgetErr != nil {
		return nil, budgetErr
	}
	st.Lease.MaxRenewals = min(st.Lease.MaxRenewals, cfg.Lease.MaxRenewals)
	if !cfg.Lease.Renewable {
		st.Lease.MaxRenewals = 0
	}
	if st.Lease.MaxRenewals < 0 {
		return nil, fmt.Errorf("negative max renewals")
	}
	if deadline := now.Add(total); st.Lease.ExpiresAt.After(deadline) {
		st.Lease.ExpiresAt = deadline
	}
	st.ClaimBudget, err = projectBudget(st.Lease, cfg.Lease, now)
	if err != nil {
		return nil, err
	}
	transferAttemptDiagnostics(st, predecessorClaim, predecessorTask, diagnosticEligible)
	st.Lease.Contributors = contributors
	if st.PendingPlanReview != nil {
		st.Lease.NextPhase = "plan"
	}
	if m.nodeProfile != nil {
		st.Lease.NodeID = recordableNodeID(m.nodeProfile.NodeID)
		st.Lease.Capabilities = append([]string(nil), m.nodeProfile.Capabilities...)
	}
	if _, err = m.saveWithIssue(ctx, n, rev, st, issue); err != nil {
		if errors.Is(err, coordination.ErrConflict) {
			return nil, fmt.Errorf("%w: %w", ErrClaimRaceLost, err)
		}
		return nil, err
	}
	m.BindClaim(n, id)
	_ = m.addLabels(ctx, n, issue, []string{"swarm:claimed", "swarm:in-progress"})
	return st, nil
}

func clearCheckpointAndHeadArtifacts(st *IssueState) {
	if st == nil {
		return
	}
	st.Branch = ""
	st.ResumeCheckpointBranch = ""
	st.HeadSHA = ""
	st.PRNumber = 0
	st.PRURL = ""
	st.PRRevision = nil
	var keptArtifacts []contract.Artifact
	for _, a := range st.Artifacts {
		if a.Type == contract.ArtifactDesign || a.Type == contract.ArtifactTestPlan || a.Type == contract.ArtifactReview {
			keptArtifacts = append(keptArtifacts, a)
		}
	}
	st.Artifacts = keptArtifacts
	var keptAttestations []contract.RoleAttestation
	for _, att := range st.Attestations {
		if att.ArtifactType == string(contract.ArtifactDesign) ||
			att.ArtifactType == string(contract.ArtifactTestPlan) ||
			att.ArtifactType == string(contract.ArtifactReview) {
			keptAttestations = append(keptAttestations, att)
		}
	}
	st.Attestations = keptAttestations
}

func (m *Manager) AcquireFork(ctx context.Context, issue int, owner, agent, phase, forkRepo string, duration time.Duration, maxRenewals int) (*IssueState, error) {
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	if owner == "" || owner != actor {
		return nil, fmt.Errorf("claim owner must be authenticated actor")
	}
	if err := contract.ValidatePhase(phase); err != nil {
		return nil, err
	}
	forkRepo = strings.TrimSpace(forkRepo)
	if forkRepo == "" || !strings.Contains(forkRepo, "/") {
		return nil, fmt.Errorf("fork repository owner/repo is required")
	}
	if err := m.checkArchiveAdmission(ctx, issue); err != nil {
		return nil, err
	}
	iss, err := m.tracker.GetIssue(ctx, issue)
	if err != nil {
		return nil, err
	}
	if iss.IsParent() {
		return nil, fmt.Errorf("issue #%d is a parent issue (Epic or swarm:parent) and cannot be claimed for execution", issue)
	}
	for attempt := range 4 {
		st, rev, err := m.load(ctx, issue)
		if err != nil {
			if !errors.Is(err, coordination.ErrNotFound) {
				return nil, err
			}
			return nil, &TaskApprovalError{IssueNumber: issue, Err: fmt.Errorf("%w: approve task first", ErrApprovalRequired)}
		}
		wu, err := m.ResolveWorkUnit(ctx, st, iss)
		if err != nil {
			return nil, err
		}
		if err := m.checkRoadmapPublicationAdmission(ctx, st, iss, wu); err != nil {
			return nil, err
		}
		if err := m.VerifyDependencies(ctx, wu); err != nil {
			return nil, err
		}
		st.AttemptDiagnostics = nil
		if err := m.DecompositionAdmission(ctx, st); err != nil {
			return nil, err
		}
		if st.PRRevision != nil {
			return nil, fmt.Errorf("issue #%d has a pending PR revision; use swarm pr work %d", issue, st.PRRevision.Number)
		}
		cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
		if err != nil {
			return nil, fmt.Errorf("load approved policy: %w", err)
		}
		if !matchesCollaboratorAllowlist(owner, cfg.Security.ApprovedCollaborators) {
			return nil, fmt.Errorf("actor %q is not in security.approved_collaborators", owner)
		}
		if err = verifyTrust(cfg.Security, iss); err != nil {
			return nil, err
		}
		if !refreshContentMatches(st, iss) || !TaskApprovalCurrent(st, wu, cfg) {
			return nil, &TaskApprovalError{IssueNumber: issue}
		}
		effectiveDur, err := approvedLeaseDuration(cfg.Lease.Duration, duration)
		if err != nil {
			return nil, err
		}
		effectiveMax := cfg.Lease.MaxRenewals
		if !cfg.Lease.Renewable {
			effectiveMax = 0
		} else if maxRenewals >= 0 && maxRenewals < effectiveMax {
			effectiveMax = maxRenewals
		}
		now := m.nowFn()
		if st.Lease.Status == "active" && st.Lease.ExpiresAt.After(now) {
			if attempt > 0 {
				return nil, ErrClaimRaceLost
			}
			return nil, &AlreadyClaimedError{IssueNumber: issue, Owner: st.Lease.Owner, ExpiresAt: st.Lease.ExpiresAt}
		}
		if err := m.denyResume(issue); err != nil {
			return nil, err
		}
		id := claimID()
		contributors := append([]string(nil), st.Lease.Contributors...)
		known := false
		for _, contributor := range contributors {
			known = known || contributor == owner
		}
		if !known {
			contributors = append(contributors, owner)
		}
		resumeBudget := st.Lease.Status == "handoff" && st.NextPhaseReason == "claim budget" && st.ForkRepo == forkRepo && st.Lease.Owner == owner && st.Branch != "" && st.HeadSHA != ""
		if resumeBudget {
			st.ResumeCheckpointBranch = st.Branch
			st.Branch = fmt.Sprintf("swarm/issue-%d-%s", issue, id)
		} else {
			clearCheckpointAndHeadArtifacts(st)
			st.ResumeCheckpointBranch = ""
		}
		st.ForkRepo = forkRepo
		st.Lease = contract.Lease{
			Version:      1,
			IssueNumber:  issue,
			ClaimID:      id,
			Owner:        owner,
			Agent:        agent,
			Phase:        phase,
			Status:       "active",
			ClaimedAt:    now,
			ExpiresAt:    now.Add(effectiveDur),
			MaxRenewals:  effectiveMax,
			Contributors: contributors,
		}
		st.ClaimBudget, err = projectBudget(st.Lease, cfg.Lease, now)
		if err != nil {
			return nil, err
		}
		if st.PendingPlanReview != nil {
			st.Lease.NextPhase = "plan"
		}
		if m.nodeProfile != nil {
			st.Lease.NodeID = recordableNodeID(m.nodeProfile.NodeID)
			st.Lease.Capabilities = append([]string(nil), m.nodeProfile.Capabilities...)
		}
		if _, err = m.saveWithIssue(ctx, issue, rev, st, iss); err != nil {
			if errors.Is(err, coordination.ErrConflict) {
				continue
			}
			return nil, err
		}
		m.BindClaim(issue, id)
		_ = m.addLabels(ctx, issue, iss, []string{"swarm:claimed", "swarm:in-progress"})
		return st, nil
	}
	return nil, ErrClaimRaceLost
}

// approvedLeaseDuration caps a requested lease or renewal at the approved
// policy duration. A nonpositive request selects the policy duration.
func approvedLeaseDuration(policy string, requested time.Duration) (time.Duration, error) {
	policyDur, err := time.ParseDuration(policy)
	if err != nil || policyDur <= 0 {
		return 0, fmt.Errorf("invalid approved lease duration")
	}
	if requested <= 0 || requested > policyDur {
		return policyDur, nil
	}
	return requested, nil
}

func claimID() string { b := make([]byte, 16); _, _ = rand.Read(b); return hex.EncodeToString(b) }
func (m *Manager) Resume(ctx context.Context, n int, owner, id string) (*IssueState, error) {
	m.BindClaim(n, id)
	return m.CheckClaimState(ctx, n, owner)
}
func (m *Manager) CheckClaim(ctx context.Context, n int, owner string) error {
	_, err := m.CheckClaimState(ctx, n, owner)
	return err
}

// CheckClaimState returns the snapshot validated against the bound claim and
// current task approval. Writers must still load and fence their own state.
func (m *Manager) CheckClaimState(ctx context.Context, n int, owner string) (*IssueState, error) {
	st, _, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	if err := m.checkStateClaim(ctx, n, owner, st); err != nil {
		return nil, err
	}
	return st, nil
}

func (m *Manager) checkApprovedState(ctx context.Context, n int, st *IssueState) error {
	_, err := m.approvedIssue(ctx, n, st)
	return err
}
func (m *Manager) approvedIssue(ctx context.Context, n int, st *IssueState) (*tracker.Issue, error) {
	issue, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return nil, err
	}
	if issue.IsParent() {
		return nil, fmt.Errorf("issue #%d is a parent issue (Epic or swarm:parent) and cannot be executed as a WorkUnit", n)
	}
	cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
	if err != nil {
		return nil, fmt.Errorf("load approved policy: %w", err)
	}
	if err = verifyTrust(cfg.Security, issue); err != nil {
		return nil, err
	}
	wu, err := m.ResolveWorkUnit(ctx, st, issue)
	if err != nil {
		return nil, err
	}
	if !refreshContentMatches(st, issue) || !TaskApprovalCurrent(st, wu, cfg) {
		return nil, &TaskApprovalError{IssueNumber: n}
	}
	return issue, nil
}

func (m *Manager) checkClaimFence(n int, owner string, st *IssueState) error {
	if st.Lease.Status != "active" || !st.Lease.ExpiresAt.After(m.nowFn()) || owner == "" || st.Lease.Owner != owner || st.Lease.ClaimID != m.token(n) {
		return ErrClaimFence
	}
	return nil
}

func (m *Manager) checkStateClaim(ctx context.Context, n int, owner string, st *IssueState) error {
	if err := m.checkClaimFence(n, owner, st); err != nil {
		return err
	}
	return m.checkApprovedState(ctx, n, st)
}
func (m *Manager) mutate(ctx context.Context, n int, owner string, fn func(*IssueState) error) (*IssueState, error) {
	st, _, err := m.mutateWithIssue(ctx, n, owner, fn)
	return st, err
}

// mutateWithIssue returns only the successful attempt's approved issue snapshot.
// CAS conflicts reload both state and approval; a successor must pass the fence.
func (m *Manager) mutateWithIssue(ctx context.Context, n int, owner string, fn func(*IssueState) error) (*IssueState, *tracker.Issue, error) {
	for range 4 {
		st, rev, err := m.load(ctx, n)
		if err != nil {
			return nil, nil, err
		}
		if err = m.checkClaimFence(n, owner, st); err != nil {
			return nil, nil, err
		}
		issue, err := m.approvedIssue(ctx, n, st)
		if err != nil {
			return nil, nil, err
		}
		// Capture bytes before the callback can edit nested or private fields.
		before, err := marshalCoordinatorState(st)
		if err != nil {
			return nil, nil, err
		}
		if err = fn(st); err != nil {
			return nil, nil, err
		}
		// A new fork request changes replay/confirmation state even when fn does not.
		m.stampForkRequest(st)
		after, err := marshalCoordinatorState(st)
		if err != nil {
			return nil, nil, err
		}
		if bytes.Equal(before, after) {
			return st, issue, nil
		}
		out, err := m.saveWithIssue(ctx, n, rev, st, issue)
		if errors.Is(err, coordination.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		return out, issue, nil
	}
	return nil, nil, coordination.ErrConflict
}
func (m *Manager) Renew(ctx context.Context, n int, owner string, d time.Duration) (*IssueState, error) {
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "renew",
			IssueNumber: n,
			ClaimID:     m.token(n),
			Duration:    d.String(),
		})
	}
	if d <= 0 {
		return nil, fmt.Errorf("renew duration must be positive")
	}
	return m.mutate(ctx, n, owner, func(st *IssueState) error {
		cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
		if err != nil {
			return err
		}
		if !cfg.Lease.Renewable {
			return fmt.Errorf("approved policy disallows lease renewal")
		}
		_, total, err := policyBudget(cfg.Lease)
		if err != nil {
			return err
		}
		if !st.Lease.ClaimedAt.Add(total).After(m.nowFn()) {
			return fmt.Errorf("%w: approved claim budget expired", ErrClaimFence)
		}
		if st.Lease.Renewals >= min(st.Lease.MaxRenewals, cfg.Lease.MaxRenewals) {
			return ErrMaxRenewals
		}
		effectiveDur, err := approvedLeaseDuration(cfg.Lease.Duration, d)
		if err != nil {
			return err
		}
		st.Lease.Renewals++
		st.Lease.ExpiresAt = m.nowFn().Add(effectiveDur)
		if deadline := st.Lease.ClaimedAt.Add(total); st.Lease.ExpiresAt.After(deadline) {
			st.Lease.ExpiresAt = deadline
		}
		st.ClaimBudget, err = projectBudget(st.Lease, cfg.Lease, m.nowFn())
		return err
	})
}
func (m *Manager) Release(ctx context.Context, n int, owner, reason string) (*IssueState, error) {
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "release",
			IssueNumber: n,
			ClaimID:     m.token(n),
			Reason:      reason,
		})
	}
	// Direct release needs only the claim fence so an edited task cannot trap its owner.
	// Fork releases retain the approval requirement on every freshly loaded snapshot.
	for range 4 {
		st, rev, err := m.load(ctx, n)
		if err != nil {
			return nil, err
		}
		var issue *tracker.Issue
		err = m.checkClaimFence(n, owner, st)
		if err == nil {
			if st.ForkRepo != "" {
				issue, err = m.approvedIssue(ctx, n, st)
			} else {
				issue, _ = m.tracker.GetIssue(ctx, n)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("release claim: %w", err)
		}
		st.Lease.Status = "released"
		st.Lease.ExpiresAt = m.nowFn()
		out, err := m.saveWithIssue(ctx, n, rev, st, issue)
		if errors.Is(err, coordination.ErrConflict) {
			continue
		}
		if err == nil {
			_ = m.removeLabel(ctx, n, issue, "swarm:claimed")
			_ = m.removeLabel(ctx, n, issue, "swarm:in-progress")
		}
		return out, err
	}
	return nil, coordination.ErrConflict
}
func (m *Manager) Handoff(ctx context.Context, n int, owner, done, next string, reason ...string) (*IssueState, error) {
	handoffReason := ""
	if len(reason) > 0 {
		handoffReason = reason[0]
	}
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "handoff",
			Reason:      handoffReason,
			IssueNumber: n,
			ClaimID:     m.token(n),
			Phase:       done,
			NextPhase:   next,
		})
	}
	var validUntil time.Time
	st, issue, err := m.mutateWithIssue(ctx, n, owner, func(st *IssueState) error {
		validUntil = st.Lease.ExpiresAt
		if err := contract.ValidatePhase(next); err != nil {
			return err
		}
		st.Lease.Phase = done
		st.NextPhaseReason = handoffReason
		st.Lease.NextPhase = next
		st.Lease.Status = "handoff"
		st.Lease.ExpiresAt = m.nowFn()
		return nil
	})
	if err == nil && !validUntil.After(m.nowFn()) {
		return nil, fmt.Errorf("%w: claim expired during handoff", ErrClaimFence)
	}
	if err == nil && m.tracker != nil && st.EffectiveGate != contract.GateNone && (done == "plan" || next == "review") {
		_ = m.addLabels(ctx, n, issue, []string{"swarm:plan-review"})
	}
	return st, err
}

// RequireGate persists only stronger execution requirements for this approval.
func (m *Manager) RequireGate(ctx context.Context, issue int, owner string, requested contract.GateMode) (*IssueState, error) {
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "require-gate",
			IssueNumber: issue,
			ClaimID:     m.token(issue),
			Gate:        requested,
		})
	}
	return m.mutate(ctx, issue, owner, func(state *IssueState) error {
		gate, err := contract.ResolveGate(requested, state.EffectiveGate, "")
		if err != nil {
			return err
		}
		state.EffectiveGate = gate
		return nil
	})
}

// ValidateRequestedPhaseStatus limits the status a fork request may ask a
// phase update to record. A phase update only ever marks the claim active;
// every other lease status has its own fenced operation.
func ValidateRequestedPhaseStatus(status string) error {
	if status != "" && status != "active" {
		return fmt.Errorf("unsupported phase status")
	}
	return nil
}

func (m *Manager) UpdatePhase(ctx context.Context, n int, owner, phase, status string) (*IssueState, error) {
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "update-phase",
			IssueNumber: n,
			ClaimID:     m.token(n),
			Phase:       phase,
			Status:      status,
		})
	}
	st, issue, err := m.mutateWithIssue(ctx, n, owner, func(st *IssueState) error {
		if phase != "" {
			if err := contract.ValidatePhase(phase); err != nil {
				return err
			}
			if phase == "plan" {
				if err := m.reservePlanReplanContext(ctx, st); err != nil {
					return err
				}
			}
			st.Lease.Phase = phase
		}
		if status != "" {
			st.Lease.Status = status
		}
		if status == "active" && (phase == st.Lease.NextPhase || phase == "implement" && strings.HasPrefix(st.NextPhaseReason, "rejected agent changes to:")) {
			st.NextPhaseReason = ""
			st.Lease.NextPhase = ""
		}
		return nil
	})
	if err == nil && m.tracker != nil && st.EffectiveGate != contract.GateNone && phase == "review" {
		_ = m.addLabels(ctx, n, issue, []string{"swarm:plan-review"})
	}
	return st, err
}

// NotifyPlanReviewers assigns the approved policy's reviewer_collaborators and
// mentions them once per plan revision. The notice is a projection only: it
// grants nothing, and delivery failures never block the workflow.
func (m *Manager) NotifyPlanReviewers(ctx context.Context, n int) ([]string, error) {
	if m.gateway != nil || m.tracker == nil {
		return nil, nil
	}
	st, err := m.GetCurrentState(ctx, n)
	if err != nil {
		return nil, err
	}
	cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
	if err != nil {
		return nil, fmt.Errorf("load approved reviewer policy: %w", err)
	}
	var reviewers []string
	for _, login := range cfg.Security.ReviewerCollaborators {
		login = strings.TrimSpace(login)
		if login == "" || (cfg.Security.IndependentReview && strings.EqualFold(login, st.Lease.Owner)) {
			continue
		}
		reviewers = append(reviewers, login)
	}
	if len(reviewers) == 0 {
		return nil, nil
	}
	var planDigest string
	for _, a := range st.Artifacts {
		if a.Type == contract.ArtifactDesign {
			planDigest = hash(a.Body)
		}
	}
	marker := fmt.Sprintf("<!-- swarm:plan-review-request:v1 plan=%s -->", planDigest)
	self, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	comments, err := m.tracker.ListComments(ctx, n)
	if err != nil {
		return nil, err
	}
	for _, c := range comments {
		if strings.EqualFold(c.Author, self) && strings.Contains(c.Body, marker) {
			return reviewers, nil
		}
	}
	mentions := make([]string, len(reviewers))
	for i, login := range reviewers {
		mentions[i] = "@" + login
	}
	body := fmt.Sprintf("%s\n**Plan ready for review:** %s\n\nPlease review `PLAN.md` and `TEST_PLAN.md` for this WorkUnit, then record your decision:\n\n```bash\nswarm issue review-plan %d --approve\nswarm issue review-plan %d --reject --notes \"what to change\"\n```\n", marker, strings.Join(mentions, " "), n, n)
	if err := m.tracker.AddAssignees(ctx, n, reviewers); err != nil {
		return reviewers, err
	}
	if _, err := m.tracker.CreateComment(ctx, n, body); err != nil {
		return reviewers, err
	}
	return reviewers, nil
}

// RecordHumanReview records an authenticated maintainer decision without
// borrowing or extending the worker's lease.
func (m *Manager) RecordHumanReview(ctx context.Context, n int, verdict, notes string) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("human review is not permitted in fork mode")
	}
	if verdict != "APPROVED" && verdict != "CHANGES_REQUESTED" {
		return nil, fmt.Errorf("invalid human review verdict %q", verdict)
	}
	if err := m.tracker.Authorize(ctx, "review-human"); err != nil {
		return nil, err
	}
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	st, rev, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	// A submitted issue keeps a completed lease while its linked PR is
	// revised; a policy move on rebase then needs a fresh human review here.
	if st.Lease.Status == "completed" && st.PRNumber == 0 {
		return nil, fmt.Errorf("issue #%d is completed with no linked PR; there is no plan left to review: %w", n, ErrPlanApprovalRequired)
	}
	if err := m.checkApprovedState(ctx, n, st); err != nil {
		return nil, err
	}
	if err := m.checkCheckpointPlanObservation(ctx, st); err != nil {
		return nil, err
	}
	cfg, cfgErr := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
	if cfgErr != nil {
		return nil, fmt.Errorf("load approved reviewer policy: %w", cfgErr)
	}
	if !matchesCollaboratorAllowlist(actor, cfg.Security.ReviewerCollaborators) {
		return nil, fmt.Errorf("actor %q is not in security.reviewer_collaborators", actor)
	}
	if err := checkHumanReviewer(cfg.Security, st, actor); err != nil {
		return nil, err
	}
	var plan, test *contract.Artifact
	for i := range st.Artifacts {
		switch st.Artifacts[i].Type {
		case contract.ArtifactDesign:
			plan = &st.Artifacts[i]
		case contract.ArtifactTestPlan:
			test = &st.Artifacts[i]
		}
	}
	if plan == nil || test == nil || verdict == "APPROVED" && IncompletePlanPair(st) {
		return nil, ErrPlanApprovalRequired
	}
	body := "VERDICT: " + verdict + "\n\n" + notes
	if !reviewBodyMatchesVerdict(body, verdict) {
		return nil, fmt.Errorf("review notes contain a conflicting verdict")
	}
	st.PlanReplanCount = 0
	st.PendingPlanReview = nil
	st.NextPhaseReason = ""
	st.Lease.NextPhase = ""
	st.ApprovalTransition = nil
	st.CarryReason = ""
	digest := hash(body)
	art := contract.Artifact{Version: 1, ID: fmt.Sprintf("art-%d-review", n), IssueNumber: n, Type: contract.ArtifactReview, Producer: "human:" + actor, Verdict: verdict, Summary: "human plan review", Body: body, CreatedAt: m.nowFn(), Metadata: map[string]string{"kind": "human", "actor": actor, "task_digest": st.TaskDigest, "policy_digest": st.PolicyDigest, "policy_tree_digest": st.PolicyTreeDigest, "plan_digest": hash(plan.Body), "test_plan_digest": hash(test.Body), "content_sha256": digest, "review_source": "authenticated-human", "base_sha": st.BaseSHA}}
	if _, _, present, bindingErr := CheckpointPlanHeads(st); present && bindingErr != nil {
		return nil, bindingErr
	}
	for k, v := range ReviewBindings(st) {
		art.Metadata[k] = v
	}
	if err := contract.ValidateArtifact(&art); err != nil {
		return nil, err
	}
	RecordRoleAttestation(st, contract.RoleAttestation{
		Role:           "reviewer",
		Agent:          "human",
		Harness:        "human",
		HarnessVersion: "maintainer",
		Model:          "human",
		Sandbox:        "tracker",
		ArtifactType:   string(contract.ArtifactReview),
		ArtifactDigest: digest,
	})
	for i := range st.Artifacts {
		if st.Artifacts[i].Type == contract.ArtifactReview {
			art.Version = st.Artifacts[i].Version + 1
			clearAttemptDiagnostic(st, art.Type)
			st.Artifacts[i] = art
			recordPlanReviewTransition(st, art, false)
			return m.save(ctx, n, rev, st)
		}
	}
	clearAttemptDiagnostic(st, art.Type)
	st.Artifacts = append(st.Artifacts, art)
	recordPlanReviewTransition(st, art, false)
	return m.save(ctx, n, rev, st)
}

// RecordSubmission is fenced by the owner token while an attempt is active
// and makes PR identity durable for retry reconciliation.
func (m *Manager) RecordSubmission(ctx context.Context, n int, owner string, number int, url string) (*IssueState, error) {
	if number <= 0 {
		return nil, fmt.Errorf("submission requires PR number and URL")
	}
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "record-submission",
			IssueNumber: n,
			ClaimID:     m.token(n),
			PRNumber:    number,
		})
	}
	if url == "" {
		return nil, fmt.Errorf("submission requires PR number and URL")
	}
	st, issue, err := m.mutateWithIssue(ctx, n, owner, func(st *IssueState) error {
		if err := m.denyResume(n); err != nil {
			return err
		}
		if st.PRRevision != nil {
			return fmt.Errorf("issue #%d has a pending PR revision; use swarm pr submit %d", n, st.PRRevision.Number)
		}
		issue, err := m.tracker.GetIssue(ctx, n)
		if err != nil {
			return err
		}
		wu, err := m.ResolveWorkUnit(ctx, st, issue)
		if err != nil {
			return err
		}
		if err := VerifyApproval(st, wu); err != nil {
			return err
		}

		st.PRNumber = number
		st.PRURL = url
		st.SubmittedHeadSHA = st.HeadSHA
		st.SubmittedBaseSHA = st.BaseSHA
		st.PROutcome = nil
		st.Lease.Status = "completed"
		st.Lease.Phase = "submitted"
		return nil
	})
	if err != nil {
		return nil, err
	}
	if m.tracker != nil {
		for _, label := range []string{"swarm:in-progress", "swarm:claimed"} {
			if err := m.removeLabel(ctx, n, issue, label); err != nil {
				return st, err
			}
		}
		if err := m.addLabels(ctx, n, issue, []string{"swarm:pr-open"}); err != nil {
			return st, err
		}
	}
	return st, nil
}

// UpdateAdvisoryReview records contributor feedback without granting approval authority.
// The authenticated tracker identity, never artifact metadata, identifies its author.
func (m *Manager) UpdateAdvisoryReview(ctx context.Context, n int, owner string, art contract.Artifact) (*IssueState, error) {
	if art.Type != contract.ArtifactReview || art.Metadata["kind"] == "human" {
		return nil, fmt.Errorf("advisory review requires an agent review artifact")
	}
	return m.updateArtifact(ctx, n, owner, art, true, false, false)
}

func (m *Manager) UpdateArtifact(ctx context.Context, n int, owner string, art contract.Artifact) (*IssueState, error) {
	return m.updateArtifact(ctx, n, owner, art, false, false, false)
}

// RecordTrustedValidation records coordinator-produced evidence under the claim fence.
func (m *Manager) RecordTrustedValidation(ctx context.Context, n int, owner string, art contract.Artifact) (*IssueState, error) {
	if art.Type != contract.ArtifactValidation {
		return nil, fmt.Errorf("expected validation artifact")
	}
	return m.updateArtifact(ctx, n, owner, art, false, m.gateway == nil, false)
}

func (m *Manager) updateArtifact(ctx context.Context, n int, owner string, art contract.Artifact, advisory, trusted, implementation bool, eligibility ...func(*IssueState) error) (*IssueState, error) {
	art.Metadata = normalizeArtifactMetadata(art)
	if m.gateway != nil {
		artCopy := art
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "update-artifact",
			IssueNumber: n,
			ClaimID:     m.token(n),
			Artifact:    &artCopy,
		})
	}
	st, issue, err := m.mutateWithIssue(ctx, n, owner, func(st *IssueState) error {
		for _, verify := range eligibility {
			if err := verify(st); err != nil {
				return err
			}
		}
		return m.prepareArtifact(ctx, st, n, art, advisory, trusted, implementation)
	})
	if err != nil {
		return nil, err
	}
	if m.tracker != nil {
		switch art.Type {
		case contract.ArtifactTestPlan:
			if st.EffectiveGate != contract.GateNone {
				_ = m.addLabels(ctx, n, issue, []string{"swarm:plan-review"})
			}
		case contract.ArtifactReview:
			if art.Verdict == "APPROVED" && !advisory {
				if err := m.removeLabel(ctx, n, issue, "swarm:plan-review"); err != nil {
					return st, err
				}
				if err := m.addLabels(ctx, n, issue, []string{"swarm:plan-approved"}); err != nil {
					return st, err
				}
			} else {
				_ = m.removeLabel(ctx, n, issue, "swarm:plan-approved")
				if err := m.addLabels(ctx, n, issue, []string{"swarm:plan-review"}); err != nil {
					return st, err
				}
			}
		}
	}
	return st, nil
}

func normalizeArtifactMetadata(art contract.Artifact) map[string]string {
	metadata := make(map[string]string, len(art.Metadata))
	for k, v := range art.Metadata {
		if !((art.Type == contract.ArtifactDesign || art.Type == contract.ArtifactTestPlan) && strings.HasPrefix(k, "checkpoint_plan_")) && k != "staged_by" && k != "harness_source" && k != "model_source" && !strings.HasPrefix(k, "validation_trusted_") && !strings.HasPrefix(k, "implementation_trusted_") {
			metadata[k] = v
		}
	}
	return metadata
}

// prepareArtifact inserts evidence into a pending coordinator state.
func (m *Manager) prepareArtifact(ctx context.Context, st *IssueState, n int, art contract.Artifact, advisory, trusted, implementation bool) error {
	if art.Metadata["production_mode"] == "interactive" {
		actor, err := m.tracker.CurrentUser(ctx)
		if err != nil {
			return fmt.Errorf("authenticate interactive stager: %w", err)
		}
		if strings.TrimSpace(actor) == "" {
			return fmt.Errorf("interactive stager identity is empty")
		}
		art.Metadata["staged_by"] = actor
		art.Metadata["harness_source"] = "self-reported"
		art.Metadata["model_source"] = "self-reported"
	}
	if implementation {
		if directIssue(st) && (st.HumanPlanReview != nil || IncompletePlanPair(st)) {
			return ErrPlanApprovalRequired
		}
		head, branch := implementationCheckpoint(st)
		if art.Type != contract.ArtifactImplementation || art.Verdict != "PASS" || head == "" || art.Metadata["head_sha"] != head {
			return fmt.Errorf("successful recorded implementation checkpoint required")
		}
		bindings := ReviewBindings(st)
		if bindings["plan_digest"] == "" || bindings["test_plan_digest"] == "" {
			return ErrPlanApprovalRequired
		}
		for k, v := range bindings {
			if v == "" || art.Metadata[k] != v {
				return fmt.Errorf("implementation binding mismatch: %s", k)
			}
		}
		if st.EffectiveGate != contract.GateNone {
			if err := verifyReviewBinding(st, st.EffectiveGate); err != nil {
				return err
			}
		}
		tree, err := m.implementationTree(ctx, head)
		if err != nil {
			return err
		}
		for k, v := range bindings {
			art.Metadata["implementation_trusted_"+k] = v
		}
		art.Metadata["implementation_trusted_origin"] = "coordinator"
		art.Metadata["implementation_trusted_issue"] = fmt.Sprint(n)
		art.Metadata["implementation_trusted_owner"] = st.Lease.Owner
		art.Metadata["implementation_trusted_claim"] = st.Lease.ClaimID
		art.Metadata["implementation_trusted_head"] = head
		art.Metadata["implementation_trusted_tree"] = tree
		art.Metadata["implementation_trusted_branch"] = branch
		art.Metadata["implementation_trusted_revision"] = implementationRevision(st)
	}
	if art.IssueNumber == 0 {
		art.IssueNumber = n
	}
	if art.IssueNumber != n {
		return fmt.Errorf("artifact issue identity mismatch")
	}
	if art.Version == 0 {
		art.Version = 1
	}
	if art.ID == "" {
		art.ID = fmt.Sprintf("art-%d-%s", n, art.Type)
	}
	if art.CreatedAt.IsZero() {
		art.CreatedAt = m.nowFn()
	}
	for key := range art.Metadata {
		if strings.HasPrefix(key, "upstream_review_") {
			delete(art.Metadata, key)
		}
	}
	if art.Type == contract.ArtifactReview {
		if IncompletePlanPair(st) && (art.Metadata["kind"] != "human" || art.Verdict == "APPROVED") {
			return ErrPlanApprovalRequired
		}
		if art.Metadata["kind"] == "human" && art.Verdict == "APPROVED" && directIssue(st) && st.HumanPlanReview != nil {
			return fmt.Errorf("human approval requires RecordHumanReview: %w", ErrPlanApprovalRequired)
		}
		if err := m.checkCheckpointPlanObservation(ctx, st); err != nil {
			return err
		}
		if art.Metadata == nil {
			return fmt.Errorf("review approval metadata is required")
		}
		kind := art.Metadata["kind"]
		if kind != "agent" && kind != "human" {
			return fmt.Errorf("review kind must be agent or human")
		}
		actor, err := m.tracker.CurrentUser(ctx)
		if err != nil || strings.TrimSpace(actor) == "" {
			return fmt.Errorf("cannot authenticate review actor: %w", err)
		}
		art.Metadata["actor"] = actor
		art.Metadata["review_source"] = "contributor"
		if !advisory {
			permission := "approve-task"
			if kind == "human" {
				permission = "review-human"
			}
			if err := m.tracker.Authorize(ctx, permission); err != nil {
				return err
			}
			cfg, cfgErr := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
			if cfgErr != nil {
				return fmt.Errorf("load approved reviewer policy: %w", cfgErr)
			}
			if !matchesCollaboratorAllowlist(actor, cfg.Security.ReviewerCollaborators) {
				return fmt.Errorf("actor %q is not in security.reviewer_collaborators", actor)
			}
			if kind == "agent" {
				if err := checkAgentReviewer(cfg.Security, st, art.Metadata); err != nil {
					return err
				}
			} else if err := checkHumanReviewer(cfg.Security, st, actor); err != nil {
				return err
			}
			art.Metadata["review_source"] = "authenticated-" + kind
		}
		if !reviewBodyMatchesVerdict(art.Body, art.Verdict) {
			return fmt.Errorf("review body must contain one exact first-line verdict matching its verdict field")
		}
		var plan, test *contract.Artifact
		for i := range st.Artifacts {
			switch st.Artifacts[i].Type {
			case contract.ArtifactDesign:
				plan = &st.Artifacts[i]
			case contract.ArtifactTestPlan:
				test = &st.Artifacts[i]
			}
		}
		if plan == nil || test == nil {
			return fmt.Errorf("review requires current design and test-plan artifacts")
		}
		st.ApprovalTransition = nil
		st.CarryReason = ""
		bindings := ReviewBindings(st)
		if kind == "agent" && !advisory {
			for key, expected := range bindings {
				if expected == "" || art.Metadata[key] != expected {
					return fmt.Errorf("%w: reviewed inputs changed (%s)", ErrPlanApprovalRequired, key)
				}
			}
		}
		for key, value := range bindings {
			art.Metadata[key] = value
		}
	}
	if art.Metadata == nil {
		art.Metadata = make(map[string]string)
	}
	recordRoleRun(st, &art)
	digest := hash(art.Body)
	art.Metadata["content_sha256"] = digest
	if err := contract.ValidateArtifact(&art); err != nil {
		return err
	}
	if (art.Type == contract.ArtifactDesign || art.Type == contract.ArtifactTestPlan) &&
		st.PRRevision != nil && st.PRRevision.Intent == "rebase" {
		// Fresh planning supersedes rebase evidence before its provenance is recorded.
		invalidatePRRevisionEvidence(st)
		st.PRRevision.Intent = "work"
		st.CarryReason = "new development requires plan review"
	}
	if harnessName := strings.TrimSpace(art.Metadata["harness"]); harnessName != "" {
		role := strings.TrimSpace(art.Metadata["role"])
		if role == "" {
			switch art.Type {
			case contract.ArtifactDesign, contract.ArtifactTestPlan:
				role = "planner"
			case contract.ArtifactReview:
				role = "reviewer"
			case contract.ArtifactImplementation:
				role = "developer"
			case contract.ArtifactValidation:
				role = "tester"
			}
		}
		agentName := strings.TrimSpace(art.Metadata["agent"])
		if agentName == "" {
			agentName = harnessName
		}
		RecordRoleAttestation(st, contract.RoleAttestation{
			ProductionMode: art.Metadata["production_mode"],
			StagedBy:       art.Metadata["staged_by"],
			HarnessSource:  art.Metadata["harness_source"],
			ModelSource:    art.Metadata["model_source"],
			ExecutionMode:  art.Metadata["execution_mode"],
			Authentication: art.Metadata["authentication"],
			Role:           role,
			Agent:          agentName,
			Harness:        harnessName,
			HarnessVersion: art.Metadata["harness_version"],
			Model:          art.Metadata["model"],
			Effort:         art.Metadata["effort"],
			Sandbox:        art.Metadata["sandbox"],
			ArtifactType:   string(art.Type),
			ArtifactDigest: digest,
		})
	}
	if art.Type == contract.ArtifactDesign || art.Type == contract.ArtifactTestPlan {
		st.CompletePlan = nil
		var kept []contract.Artifact
		for _, a := range st.Artifacts {
			if a.Type != contract.ArtifactReview {
				kept = append(kept, a)
			}
		}
		st.Artifacts = kept
	}
	if art.Type == contract.ArtifactImplementation {
		st.RepairRetryReservation = nil
	}
	if art.Type == contract.ArtifactDesign || art.Type == contract.ArtifactTestPlan {
		st.PlanRetryReservation = nil
	}
	if art.Type == contract.ArtifactValidation {
		return m.insertValidationArtifact(st, n, art, trusted)
	}
	for i, a := range st.Artifacts {
		if a.Type == art.Type {
			art.Version = a.Version + 1
			clearAttemptDiagnostic(st, art.Type)
			st.Artifacts[i] = art
			recordPlanReviewTransition(st, art, advisory)
			return nil
		}
	}
	clearAttemptDiagnostic(st, art.Type)
	st.Artifacts = append(st.Artifacts, art)
	recordPlanReviewTransition(st, art, advisory)
	return nil
}

// insertValidationArtifact changes only the pending state; its caller owns the
// claim fence and atomic publication. Imported evidence never gains authority.
func (m *Manager) insertValidationArtifact(st *IssueState, n int, art contract.Artifact, trusted bool) error {
	metadata := make(map[string]string, len(art.Metadata))
	for k, v := range art.Metadata {
		if !strings.HasPrefix(k, "validation_trusted_") {
			metadata[k] = v
		}
	}
	art.Metadata = metadata
	if trusted {
		if directIssue(st) && (st.HumanPlanReview != nil || IncompletePlanPair(st)) {
			return ErrPlanApprovalRequired
		}
		art.Metadata["validation_trusted_origin"] = "coordinator"
		art.Metadata["validation_trusted_owner"] = st.Lease.Owner
		art.Metadata["validation_trusted_claim"] = st.Lease.ClaimID
	}
	if art.IssueNumber == 0 {
		art.IssueNumber = n
	}
	if art.IssueNumber != n {
		return fmt.Errorf("artifact issue identity mismatch")
	}
	if art.Version == 0 {
		art.Version = 1
	}
	if art.ID == "" {
		art.ID = fmt.Sprintf("art-%d-%s", n, art.Type)
	}
	if art.CreatedAt.IsZero() {
		art.CreatedAt = m.nowFn()
	}

	art.Metadata["content_sha256"] = hash(art.Body)
	if err := contract.ValidateArtifact(&art); err != nil {
		return err
	}
	for i, a := range st.Artifacts {
		if a.Type == art.Type {
			art.Version = a.Version + 1
			clearAttemptDiagnostic(st, art.Type)
			st.Artifacts[i] = art
			return nil
		}
	}
	clearAttemptDiagnostic(st, art.Type)
	st.Artifacts = append(st.Artifacts, art)
	return nil
}

func (m *Manager) RecordCheckpoint(ctx context.Context, n int, owner, branch, head string) (*IssueState, error) {
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{
			Version:     1,
			Operation:   "record-checkpoint",
			IssueNumber: n,
			ClaimID:     m.token(n),
			Branch:      branch,
			HeadSHA:     head,
		})
	}
	if branch == "" || head == "" || !strings.HasPrefix(branch, fmt.Sprintf("swarm/issue-%d-", n)) {
		return nil, fmt.Errorf("invalid checkpoint branch")
	}
	st, rev, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	if err = m.checkStateClaim(ctx, n, owner, st); err != nil {
		return nil, err
	}
	predecessor, pending := st.HeadSHA, st.DroppedCheckpoint
	if err := m.prepareRecordedCheckpoint(ctx, st, n, branch, head); err != nil {
		return nil, err
	}
	if _, ok := m.store.(coordination.PublishingStore); ok {
		if err := m.BeginPublicationAttempt(ctx, n, owner); err != nil {
			return nil, err
		}
		defer progress.Begin(ctx, progress.OpCheckpoint, time.Now())()
		raw, err := marshalCoordinatorState(st)
		if err != nil {
			return nil, err
		}
		if pending != nil {
			expected, ok := m.store.(coordination.ExpectedCheckpointPublishingStore)
			if !ok {
				return nil, fmt.Errorf("store does not support fenced checkpoint recovery")
			}
			_, err = expected.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, branch, head, pending.HeadSHA)
		} else if predecessor != "" {
			expected, ok := m.store.(coordination.ExpectedCheckpointPublishingStore)
			if !ok {
				return nil, fmt.Errorf("store does not support fenced checkpoint publication")
			}
			_, err = expected.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, branch, head, predecessor)
		} else {
			expected, ok := m.store.(coordination.ExpectedCheckpointPublishingStore)
			if !ok {
				return nil, fmt.Errorf("store does not support fenced checkpoint publication")
			}
			// A first publication may create a branch or acknowledge this exact
			// candidate, but cannot adopt and overwrite an unrelated live head.
			observed := workspace.InspectCheckpoint(ctx, m.repoRoot, m.UpstreamRemote(), n, branch, "")
			if observed.RemoteBranch.Error != "" {
				return nil, fmt.Errorf("inspect first checkpoint remote: %s", observed.RemoteBranch.Error)
			}
			captured := ""
			if !observed.RemoteBranch.Missing {
				captured = observed.RemoteBranch.SHA
				if captured != head {
					return nil, fmt.Errorf("%w: unrecorded remote branch is %s, candidate %s; preserve and inspect it before publication", ErrClaimFence, captured, head)
				}
			}
			_, err = expected.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, branch, head, captured)
		}
		if err != nil {
			if errors.Is(err, coordination.ErrConflict) {
				return nil, ErrClaimFence
			}
			return nil, err
		}
		m.project(ctx, n, st)
		return st, nil
	}
	return m.save(ctx, n, rev, st)
}

// prepareRecordedCheckpoint applies ordinary checkpoint publication policy to pending state.
func (m *Manager) prepareRecordedCheckpoint(ctx context.Context, st *IssueState, n int, branch, head string) error {
	if branch == "" || head == "" || !strings.HasPrefix(branch, fmt.Sprintf("swarm/issue-%d-", n)) {
		return fmt.Errorf("invalid checkpoint branch")
	}
	if _, candidate, present, bindingErr := CheckpointPlanHeads(st); present && (bindingErr != nil || st.HeadSHA != candidate) {
		return fmt.Errorf("%w: explicit checkpoint reconciliation required", ErrPlanApprovalRequired)
	}
	if st.PRRevision != nil {
		return fmt.Errorf("issue #%d has a pending PR revision; issue checkpoint publication is blocked", n)
	}
	if st.ForkRepo != "" && branch != fmt.Sprintf("swarm/issue-%d-%s", n, st.Lease.ClaimID) {
		return fmt.Errorf("fork checkpoint branch %q does not match active claim %q", branch, st.Lease.ClaimID)
	}
	if st.Branch != "" && st.Branch != branch {
		if err := m.denyResume(n); err != nil {
			return err
		}
		return fmt.Errorf("checkpoint branch differs from approved branch")
	}
	if st.ProjectionCommentID == 0 {
		if existingID := m.findProjectionCommentID(ctx, n); existingID > 0 {
			st.ProjectionCommentID = existingID
		}
	}
	// A lifecycle receipt cannot survive a first checkpoint outside its approved
	// base. Preserve legacy recording behavior when no private marker exists.
	if st.resumeMarker != nil {
		ancestor, ancestryErr := workspace.BaseIsAncestor(ctx, m.repoRoot, st.BaseSHA, head)
		if ancestryErr != nil || !ancestor {
			if err := m.denyResume(n); err != nil {
				return err
			}
			return fmt.Errorf("checkpoint does not descend from approved activation base")
		}
	}
	if err := m.checkGapPublication(ctx, st, head); err != nil {
		return err
	}
	predecessor := st.HeadSHA
	if predecessor != "" && predecessor != head {
		ancestor, e := workspace.BaseIsAncestor(ctx, m.repoRoot, predecessor, head)
		if e != nil || !ancestor {
			if err := m.denyResume(n); err != nil {
				return err
			}
			return fmt.Errorf("checkpoint rewrite requires explicit reconciliation: swarm issue reconcile %d --checkpoint --expected-head %s --candidate-head %s --dry-run", n, predecessor, head)
		}
	}
	pending := st.DroppedCheckpoint
	if pending != nil {
		if pending.Branch != branch || st.ForkRepo != "" || st.PRNumber != 0 {
			return fmt.Errorf("checkpoint differs from pending recovery identity")
		}
		for _, pair := range [][2]string{{pending.HeadSHA, st.BaseSHA}, {st.BaseSHA, head}} {
			contained, ancestryErr := workspace.BaseIsAncestor(ctx, m.repoRoot, pair[0], pair[1])
			if ancestryErr != nil || !contained {
				return fmt.Errorf("checkpoint recovery ancestry could not be verified")
			}
		}
	}
	preserveReview := preserveUpstreamReviewCheckpoint(st, false)
	st.Branch = branch
	st.ResumeCheckpointBranch = ""
	preserveCheckpointHeads(st, st.HeadSHA, st.SubmittedHeadSHA, head)
	st.HeadSHA = head
	st.DroppedCheckpoint = nil
	// The fresh attempt now has its own checkpoint; discard history stays.
	st.FreshStart = nil
	preserveReview(st)
	return nil
}

func (m *Manager) GetCurrentState(ctx context.Context, n int) (*IssueState, error) {
	st, _, err := m.loadReadOnly(ctx, n)

	return st, err
}

// BeginPRRevision fences a new local revision without changing the submitted
// issue checkpoint. Development invalidates approval; rebase retains only
// authenticated eligible plans and always renews head-dependent evidence.
func (m *Manager) BeginPRRevision(ctx context.Context, n int, owner string, number int, remoteHead, localHead, branch string, intent ...string) (*IssueState, error) {
	if number <= 0 || remoteHead == "" || localHead == "" || branch == "" {
		return nil, fmt.Errorf("incomplete PR revision identity")
	}
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{Version: 1, Operation: "begin-pr-revision", IssueNumber: n, ClaimID: m.token(n), PRNumber: number, ExpectedHeadSHA: remoteHead, HeadSHA: localHead, Branch: branch, RevisionIntent: revisionIntent(intent)})
	}
	return m.mutate(ctx, n, owner, func(st *IssueState) error {
		if err := m.denyResume(n); err != nil {
			return err
		}
		if st.PRNumber != number {
			return fmt.Errorf("PR #%d is not linked to issue #%d", number, n)
		}
		if st.PRRevision != nil {
			if st.PRRevision.Number != number || st.PRRevision.RemoteHeadSHA != remoteHead || st.PRRevision.Branch != branch {
				return fmt.Errorf("pending PR revision identity changed; submit or resolve the existing revision first")
			}
			if st.PRRevision.LocalHeadSHA != localHead {
				return fmt.Errorf("local PR head changed outside the recorded revision")
			}
			if revisionIntent(intent) == "rebase" {
				startRebaseEvidence(st, localHead)
				m.rebaseEvidence(ctx, st, n)
				st.PRRevision.Intent = "rebase"
			} else if st.PRRevision.Intent == "rebase" {
				if err := captureRevisionPlan(st); err != nil {
					return err
				}
				invalidatePRRevisionEvidence(st)
				st.CarryReason = "new development requires plan review"
				st.PRRevision.Intent = "work"
			}
			return nil
		}
		st.PRRevision = &PRRevision{Number: number, RemoteHeadSHA: remoteHead, LocalHeadSHA: localHead, Branch: branch, Intent: revisionIntent(intent)}
		if revisionIntent(intent) == "rebase" {
			startRebaseEvidence(st, localHead)
			verifiedHead := st.SubmittedHeadSHA
			if verifiedHead == "" {
				verifiedHead = st.HeadSHA
			}
			if verifiedHead != remoteHead {
				invalidatePRRevisionEvidence(st)
				st.CarryReason = "published head changed outside SwarmOS"
			} else {
				m.rebaseEvidence(ctx, st, n)
			}
		} else {
			if err := captureRevisionPlan(st); err != nil {
				return err
			}
			invalidatePRRevisionEvidence(st)
		}
		return nil
	})
}

func invalidatePRRevisionEvidence(st *IssueState) {
	st.CompletePlan = nil
	st.PlanReservation = nil
	st.ApprovalTransition = nil
	st.Artifacts = nil
	st.Attestations = nil
}

// RecordPRHead publishes a local checkpoint to the issue coordination store,
// not to the PR's remote head ref.
func (m *Manager) RecordPRHead(ctx context.Context, n int, owner string, number int, branch, head string) (*IssueState, error) {
	if branch == "" || head == "" {
		return nil, fmt.Errorf("incomplete PR checkpoint")
	}
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{Version: 1, Operation: "record-pr-head", IssueNumber: n, ClaimID: m.token(n), PRNumber: number, Branch: branch, HeadSHA: head})
	}
	return m.mutate(ctx, n, owner, func(st *IssueState) error {
		if st.PRRevision == nil || st.PRRevision.Number != number || st.PRRevision.Branch != branch {
			return fmt.Errorf("PR checkpoint does not match pending revision")
		}
		if err := m.denyResume(n); err != nil {
			return err
		}
		preserveReview := preserveUpstreamReviewCheckpoint(st, true)
		if st.PRRevision.LocalHeadSHA != head {
			kept := st.Artifacts[:0]
			for _, art := range st.Artifacts {
				if art.Type != contract.ArtifactImplementation && art.Type != contract.ArtifactValidation {
					kept = append(kept, art)
				}
			}
			st.Artifacts = kept
			attestations := st.Attestations[:0]
			for _, att := range st.Attestations {
				if att.ArtifactType != string(contract.ArtifactImplementation) && att.ArtifactType != string(contract.ArtifactValidation) {
					attestations = append(attestations, att)
				}
			}
			st.Attestations = attestations
		}
		st.PRRevision.LocalHeadSHA = head
		preserveReview(st)
		if st.PRRevision.Intent == "rebase" && st.LastRebase != nil && st.LastRebase.Status == "completed" {
			st.LastRebase.NewHead = head
			st.LastRebase.Verified = false
			st.LastRebase.PatchIdentity = "unavailable"
			st.LastRebase.resetDroppedPaths()
			if st.ForkRepo == "" {
				verifyRebaseEvidence(ctx, m.repoRoot, st, head)
			}
		}
		return nil
	})
}

// CompletePRRevision clears the pending revision only if both remote and
// locally validated heads are exactly the publication snapshot.
func (m *Manager) CompletePRRevision(ctx context.Context, n int, owner string, number int, expected, published string) (*IssueState, error) {
	return m.completePRRevision(ctx, n, owner, number, expected, published, true)
}

// CompletePRRevisionLocal records a publication already fenced by the local
// tracker or a separately authorized fork head remote. Origin publications
// must use CompletePRRevision's atomic coordination-and-head CAS instead.
func (m *Manager) CompletePRRevisionLocal(ctx context.Context, n int, owner string, number int, expected, published string) (*IssueState, error) {
	return m.completePRRevision(ctx, n, owner, number, expected, published, false)
}

func (m *Manager) completePRRevision(ctx context.Context, n int, owner string, number int, expected, published string, atomicOrigin bool) (*IssueState, error) {
	if m.gateway != nil {
		if atomicOrigin {
			return nil, fmt.Errorf("contributors publish PR revisions to their fork, not origin")
		}
		// The coordinator re-verifies the published head on GitHub before completing.
		return m.gateway.Apply(ctx, ForkRequest{Version: 1, Operation: "complete-pr-revision", IssueNumber: n, ClaimID: m.token(n), PRNumber: number, ExpectedHeadSHA: expected, HeadSHA: published})
	}
	st, rev, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	if err = m.checkStateClaim(ctx, n, owner, st); err != nil {
		return nil, err
	}
	if err := m.BeginPublicationAttempt(ctx, n, owner); err != nil {
		return nil, err
	}
	r := st.PRRevision
	if r == nil || st.PRNumber != number || r.Number != number || r.RemoteHeadSHA != expected || r.LocalHeadSHA != published {
		return nil, fmt.Errorf("PR publication snapshot changed")
	}
	verifyRebaseEvidence(ctx, m.repoRoot, st, published)
	if st.ForkRepo == "" {
		recordRebaseTransition(st, published)
	}
	st.PRRevision = nil
	preserveCheckpointHeads(st, st.HeadSHA, st.SubmittedHeadSHA, published)
	st.HeadSHA = published
	st.SubmittedHeadSHA = published
	st.SubmittedBaseSHA = st.BaseSHA
	st.PROutcome = nil
	st.Lease.Status = "completed"
	st.Lease.Phase = "submitted"
	if atomicOrigin {
		ps, ok := m.store.(coordination.ExpectedPRPublishingStore)
		if !ok {
			return nil, fmt.Errorf("origin PR publication requires a coordination store that publishes the PR head atomically")
		}
		m.stampForSave(ctx, n, st)
		raw, err := marshalCoordinatorState(st)
		if err != nil {
			return nil, err
		}
		if _, err = ps.CompareAndSwapAndPublishPR(ctx, n, rev, raw, st.Branch, expected, published); err != nil {
			if errors.Is(err, coordination.ErrPublicationUnknown) {
				return nil, fmt.Errorf("atomic PR publication outcome unknown; rerun swarm pr submit %d, which reloads issue state and the PR head before publishing: %w", number, err)
			}
			var known *gitcredential.KnownResultCleanupError
			if errors.As(err, &known) {
				return nil, fmt.Errorf("atomic PR publication: %w", err)
			}
			return nil, fmt.Errorf("atomic PR publication failed without changing either remote ref: %w", err)
		}
		m.project(ctx, n, st)
		return st, nil
	}
	return m.save(ctx, n, rev, st)
}

// InvalidatePRRevisionEvidence requires the same claim fence as execution.
func (m *Manager) InvalidatePRRevisionEvidence(ctx context.Context, n int, owner string, number int, intent ...string) (*IssueState, error) {
	if m.gateway != nil {
		return m.gateway.Apply(ctx, ForkRequest{Version: 1, Operation: "invalidate-pr-evidence", IssueNumber: n, ClaimID: m.token(n), PRNumber: number, RevisionIntent: revisionIntent(intent)})
	}
	return m.mutate(ctx, n, owner, func(st *IssueState) error {
		if st.PRRevision == nil || st.PRRevision.Number != number {
			return fmt.Errorf("no pending revision for PR #%d", number)
		}
		if revisionIntent(intent) == "rebase" {
			m.rebaseEvidence(ctx, st, n)
		} else {
			invalidatePRRevisionEvidence(st)
		}
		return nil
	})
}

// TesterMetadata adds the recorded tester attestation, if any, to a validation
// artifact's metadata so every validation path reports the same provenance.
func TesterMetadata(st *IssueState, base map[string]string) map[string]string {
	metadata := make(map[string]string, len(base))
	for k, v := range base {
		metadata[k] = v
	}
	if st != nil {
		for _, att := range st.Attestations {
			if att.Role == "tester" {
				metadata = att.Metadata(metadata)
				break
			}
		}
	}
	for _, k := range []string{"production_mode", "staged_by", "harness_source", "model_source", "execution_mode", "authentication"} {
		delete(metadata, k)
	}
	return metadata
}

// ReviewBindings identifies the exact coordinator snapshot a reviewer receives.
// The publisher must return these bindings unchanged; a newer plan or lease
// cannot inherit the verdict of a review that is still running.
func ReviewBindings(st *IssueState) map[string]string {
	bindings := map[string]string{}
	if st == nil {
		return bindings
	}
	bindings["task_digest"] = st.TaskDigest
	bindings["policy_digest"] = st.PolicyDigest
	if st.PolicyTreeDigest != "" {
		bindings["policy_tree_digest"] = st.PolicyTreeDigest
	}
	if expected, candidate, present, err := CheckpointPlanHeads(st); present {
		bindings["checkpoint_candidate"] = candidate
		bindings["checkpoint_predecessor"] = expected
		if err != nil {
			bindings["checkpoint_invalid"] = ""
		}
	}
	bindings["base_sha"] = st.BaseSHA
	bindings["review_claim_id"] = st.Lease.ClaimID
	for _, art := range st.Artifacts {
		switch art.Type {
		case contract.ArtifactDesign:
			bindings["plan_digest"] = hash(art.Body)
		case contract.ArtifactTestPlan:
			bindings["test_plan_digest"] = hash(art.Body)
		}
	}
	return bindings
}

// TaskApprovalCurrent reports whether state still approves exactly this
// WorkUnit revision under the policy approved at its base commit.
func TaskApprovalCurrent(st *IssueState, wu *contract.WorkUnit, cfg *contract.SwarmConfig) bool {
	return roadmapApprovalCurrent(st) && st.TaskDigest == contract.DigestWorkUnit(wu) && st.PolicyDigest == contract.DigestApprovedBranchPolicy(st.BaseSHA, cfg, st.BaseBranch)
}

func VerifyApproval(st *IssueState, wu *contract.WorkUnit) error {
	if !roadmapApprovalCurrent(st) || wu == nil {
		return ErrApprovalRequired
	}
	if st.TaskDigest != contract.DigestWorkUnit(wu) {
		return &TaskApprovalError{IssueNumber: wu.IssueNumber}
	}
	gate := st.EffectiveGate
	if gate == "" {
		var err error
		gate, err = contract.ResolveGate(wu.Gate, "", "")
		if err != nil {
			return err
		}
	}
	if _, _, present, err := CheckpointPlanHeads(st); present {
		if err != nil {
			return err
		}
		if gate == contract.GateNone {
			gate = contract.GateAgent
		}
	}
	if IncompletePlanPair(st) {
		return ErrPlanApprovalRequired
	}
	if directIssue(st) && st.HumanPlanReview != nil {
		gate = contract.GateHuman
	}
	if gate == contract.GateNone {
		return nil
	}
	if err := verifyReviewBinding(st, gate); err != nil {
		if gate == contract.GateHuman {
			return &HumanPlanApprovalError{IssueNumber: wu.IssueNumber, Err: err}
		}
		var plan, test *contract.Artifact
		for i := range st.Artifacts {
			a := &st.Artifacts[i]
			switch a.Type {
			case contract.ArtifactDesign:
				plan = a
			case contract.ArtifactTestPlan:
				test = a
			}
		}
		if plan != nil && test != nil {
			return &PlanApprovalError{IssueNumber: wu.IssueNumber, Err: err}
		}
		return err
	}
	return nil
}

func verifyReviewBinding(st *IssueState, gate contract.GateMode) error {
	var plan, test, review *contract.Artifact
	for i := range st.Artifacts {
		a := &st.Artifacts[i]
		switch a.Type {
		case contract.ArtifactDesign:
			plan = a
		case contract.ArtifactTestPlan:
			test = a
		case contract.ArtifactReview:
			review = a
		}
	}
	if plan == nil || test == nil || review == nil || review.Verdict != "APPROVED" || review.Metadata["superseded_by"] != "" {
		return ErrPlanApprovalRequired
	}
	if review.Metadata["actor"] == "" || review.Metadata["review_source"] != "authenticated-"+review.Metadata["kind"] ||
		!reviewBaseMatches(st, review) || review.Metadata["content_sha256"] != hash(review.Body) ||
		!reviewBodyMatchesVerdict(review.Body, review.Verdict) {
		return ErrPlanApprovalRequired
	}
	if review.Metadata["task_digest"] != st.TaskDigest || review.Metadata["plan_digest"] != hash(plan.Body) || review.Metadata["test_plan_digest"] != hash(test.Body) {
		return ErrPlanApprovalRequired
	}
	if tree := review.Metadata["policy_tree_digest"]; tree != "" && tree != st.PolicyTreeDigest {
		return ErrPlanApprovalRequired
	}
	if _, _, present, err := CheckpointPlanHeads(st); present {
		if err != nil {
			return err
		}
		for k, v := range ReviewBindings(st) {
			if v == "" || review.Metadata[k] != v {
				return ErrPlanApprovalRequired
			}
		}
	}
	if context := review.Metadata["upstream_review_context"]; context != "" && context != upstreamReviewContext(st) {
		return ErrPlanApprovalRequired
	}
	kind := review.Metadata["kind"]
	if gate == contract.GateAgent && kind != "agent" && !(kind == "human" && review.Metadata["actor"] != "") {
		return ErrPlanApprovalRequired
	}
	if gate == contract.GateHuman && (kind != "human" || review.Metadata["actor"] == "") {
		return ErrPlanApprovalRequired
	}
	return nil
}

func hash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// Review bodies are machine-readable decisions followed by optional narrative.
func reviewBodyMatchesVerdict(body, verdict string) bool {
	if verdict != "APPROVED" && verdict != "CHANGES_REQUESTED" {
		return false
	}
	seen := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !seen {
			if line != "VERDICT: "+verdict {
				return false
			}
			seen = true
		} else if strings.HasPrefix(line, "VERDICT:") {
			return false
		}
	}
	return seen
}

// RecordTrustedImplementation admits only coordinator-observed successful completion.
func (m *Manager) RecordTrustedImplementation(ctx context.Context, n int, owner string, art contract.Artifact) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("trusted implementation requires direct coordinator")
	}
	return m.recordTrustedImplementation(ctx, n, owner, art)
}

func (m *Manager) recordTrustedImplementation(ctx context.Context, n int, owner string, art contract.Artifact, eligibility ...func(*IssueState) error) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("trusted implementation requires direct coordinator")
	}
	return m.updateArtifact(ctx, n, owner, art, false, false, true, eligibility...)
}

func implementationCheckpoint(st *IssueState) (string, string) {
	if st.PRRevision != nil {
		return st.PRRevision.LocalHeadSHA, st.PRRevision.Branch
	}
	return st.HeadSHA, st.Branch
}
func implementationRevision(st *IssueState) string {
	if st.PRRevision == nil {
		return "issue"
	}
	return fmt.Sprintf("%d:%s:%s", st.PRRevision.Number, st.PRRevision.RemoteHeadSHA, st.PRRevision.Intent)
}
func (m *Manager) implementationTree(ctx context.Context, head string) (string, error) {
	cmd, _, err := gitcredential.Command(ctx, m.repoRoot, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// VerifyTrustedImplementation checks stable producing evidence independently of the retry claim.
func VerifyTrustedImplementation(st *IssueState, head, tree, branch string) error {
	if directIssue(st) && (st.HumanPlanReview != nil || IncompletePlanPair(st)) {
		return ErrPlanApprovalRequired
	}
	if st == nil {
		return fmt.Errorf("missing implementation")
	}
	expectedHead, expectedBranch := implementationCheckpoint(st)
	if head == "" || tree == "" || head != expectedHead || branch != expectedBranch {
		return fmt.Errorf("implementation checkpoint moved")
	}
	for _, art := range st.Artifacts {
		if art.Type != contract.ArtifactImplementation {
			continue
		}
		md := art.Metadata
		if art.IssueNumber != 0 && art.IssueNumber != st.Lease.IssueNumber {
			return fmt.Errorf("implementation issue mismatch")
		}
		if art.Verdict != "PASS" || md["implementation_trusted_origin"] != "coordinator" || md["implementation_trusted_issue"] != fmt.Sprint(st.Lease.IssueNumber) ||
			md["implementation_trusted_owner"] == "" || md["implementation_trusted_claim"] == "" ||
			md["implementation_trusted_claim"] != md["implementation_trusted_review_claim_id"] ||
			md["implementation_trusted_head"] != head || md["implementation_trusted_tree"] != tree ||
			md["implementation_trusted_branch"] != branch || md["implementation_trusted_revision"] != implementationRevision(st) ||
			md["content_sha256"] != hash(art.Body) {
			return fmt.Errorf("implementation lacks trusted completion")
		}
		bindings := ReviewBindings(st)
		if bindings["plan_digest"] == "" || bindings["test_plan_digest"] == "" {
			return ErrPlanApprovalRequired
		}
		for k, v := range bindings {
			if k != "review_claim_id" && (v == "" || md["implementation_trusted_"+k] != v) {
				return fmt.Errorf("implementation inputs changed: %s", k)
			}
		}
		if st.EffectiveGate != contract.GateNone {
			return verifyReviewBinding(st, st.EffectiveGate)
		}
		return nil
	}
	return fmt.Errorf("missing trusted implementation")
}

// CheckImplementationRetry fences the read against the current retry owner and token.
func (m *Manager) CheckImplementationRetry(ctx context.Context, n int, owner, head, tree, branch string) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("test retry requires direct coordinator")
	}
	st, _, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	if err := m.checkStateClaim(ctx, n, owner, st); err != nil {
		return nil, err
	}
	if err := VerifyTrustedImplementation(st, head, tree, branch); err != nil {
		return nil, err
	}
	return st, nil
}

// RecordRetryValidation rechecks implementation bindings inside every fenced CAS attempt.
func (m *Manager) RecordRetryValidation(ctx context.Context, n int, owner string, art contract.Artifact, head, tree, branch string) (*IssueState, error) {
	if m.gateway != nil || art.Type != contract.ArtifactValidation {
		return nil, fmt.Errorf("direct coordinator validation required")
	}
	return m.updateArtifact(ctx, n, owner, art, false, true, false, func(st *IssueState) error {
		if err := VerifyTrustedImplementation(st, head, tree, branch); err != nil {
			return err
		}
		bindings := map[string]string{"head_sha": head, "base_sha": st.BaseSHA}
		if art.Verdict == "PASS" {
			bindings["validation_tree"] = tree
			bindings["validation_claim"] = st.Lease.ClaimID
			bindings["validation_base"] = st.BaseSHA
		}
		for key, want := range bindings {
			if want == "" || art.Metadata[key] != want {
				return fmt.Errorf("retry validation binding mismatch: %s", key)
			}
		}
		return nil
	})
}

// resumeMarker is persisted only by coordinator serialization, never status or
// issue projections, gateway requests, or role artifact import.
type resumeMarker struct {
	Version   int    `json:"version"`
	Lifecycle string `json:"lifecycle"`
	Scope     string `json:"scope"`
}

func marshalCoordinatorState(st *IssueState) ([]byte, error) {
	return json.Marshal(struct {
		*IssueState
		Resume *resumeMarker      `json:"_local_resume,omitempty"`
		Gaps   *GapAcknowledgment `json:"_gap_acknowledgment,omitempty"`
	}{st, st.resumeMarker, st.gapAcknowledgment})
}
func unmarshalCoordinatorState(b []byte, st *IssueState) error {
	aux := struct {
		*IssueState
		Resume *resumeMarker      `json:"_local_resume,omitempty"`
		Gaps   *GapAcknowledgment `json:"_gap_acknowledgment,omitempty"`
	}{IssueState: st}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	st.resumeMarker = aux.Resume
	st.gapAcknowledgment = aux.Gaps
	return nil
}
func (m *Manager) denyResume(n int) error {
	if m.configErr != nil {
		return m.configErr
	}
	actual := ""
	if tr, ok := m.tracker.(*tracker.LocalTracker); ok {
		var err error
		actual, err = tr.CoordinatorRoot()
		if err != nil {
			return err
		}
		if err := tr.DenyResume(n); err != nil {
			return err
		}
	}
	if m.repoRoot == "" || m.repoRoot == actual {
		return nil
	}
	// Nonlocal tracker transitions must revoke old local receipts as well.
	if _, err := os.Lstat(filepath.Join(m.repoRoot, ".swarm", "local-tracker", "state.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return tracker.NewLocalTracker(m.repoRoot).DenyResume(n)
}

func (m *Manager) checkResumeRoots(fs *coordination.FileStore, tr *tracker.LocalTracker) error {
	actual, err := tr.CoordinatorRoot()
	if err != nil {
		return err
	}
	canonical := func(path string) (string, error) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(abs)
	}
	manager, err := canonical(m.repoRoot)
	if err != nil {
		return err
	}
	store, err := canonical(fs.Root())
	if err != nil {
		return err
	}
	if actual != manager || store != manager {
		return fmt.Errorf("local resume authority roots differ")
	}
	return nil
}

// BeginPublicationAttempt rechecks the current normal claim before revoking
// unpublished admission. Revocation survives failed or unknown publication.
func (m *Manager) BeginPublicationAttempt(ctx context.Context, n int, owner string) error {
	if m.gateway != nil {
		if err := m.CheckClaim(ctx, n, owner); err != nil {
			return err
		}
		return m.denyResume(n)
	}
	st, rev, err := m.load(ctx, n)
	if err != nil {
		return err
	}
	if err := m.checkStateClaim(ctx, n, owner, st); err != nil {
		return err
	}
	if err := m.checkGapPublication(ctx, st, ""); err != nil {
		return err
	}
	if fs, ok := m.store.(*coordination.FileStore); ok {
		return fs.WithLockedState(ctx, n, func(b []byte, current string, _ func([]byte) error) error {
			if current != rev {
				return fmt.Errorf("publication revision changed: %w", ErrClaimFence)
			}
			var locked IssueState
			if err := unmarshalCoordinatorState(b, &locked); err != nil {
				return err
			}
			if err := m.checkStateClaim(ctx, n, owner, &locked); err != nil {
				return err
			}
			if err := m.checkGapPublication(ctx, &locked, ""); err != nil {
				return err
			}
			return m.denyResume(n)
		})
	}
	return m.denyResume(n)
}

// resumeScope captures configured authority and immutable approval identity.
func (m *Manager) resumeScope(ctx context.Context, fs *coordination.FileStore, st *IssueState, branch string) (string, error) {
	fetch, err := checkpointGit(ctx, m.repoRoot, "remote", "get-url", "--all", m.UpstreamRemote())
	if err != nil {
		return "", err
	}
	push, err := checkpointGit(ctx, m.repoRoot, "remote", "get-url", "--push", "--all", m.UpstreamRemote())
	if err != nil {
		return "", err
	}
	if len(strings.Split(fetch, "\n")) != 1 || len(strings.Split(push, "\n")) != 1 || fetch == "" || push == "" || fetch != push {
		return "", fmt.Errorf("ambiguous checkpoint destination")
	}
	common, err := checkpointGit(ctx, m.repoRoot, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal([]string{fs.Root(), m.repoRoot, common, fmt.Sprint(st.Lease.IssueNumber), branch, st.BaseSHA, st.TaskDigest, st.PolicyDigest, st.PolicyTreeDigest, m.UpstreamRemote(), fetch, push})
	if err != nil {
		return "", err
	}
	return hash(string(raw)), nil
}
func (m *Manager) resumeRemote(ctx context.Context, branch string) (bool, error) {
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := checkpointGit(bounded, m.repoRoot, "ls-remote", "--refs", m.UpstreamRemote(), "refs/heads/"+branch)
	return result != "", err
}

func (m *Manager) saveInitialApproval(ctx context.Context, n int, snapshot *tracker.Issue, st *IssueState) error {
	fs, local := m.store.(*coordination.FileStore)
	tr, concrete := m.tracker.(*tracker.LocalTracker)
	if !local || !concrete || m.gateway != nil {
		_, err := m.saveWithIssue(ctx, n, "", st, snapshot)
		return err
	}
	if m.configErr != nil {
		return m.configErr
	}
	if err := m.checkResumeRoots(fs, tr); err != nil {
		return err
	}
	err := fs.WithLockedState(ctx, n, func(_ []byte, rev string, write func([]byte) error) error {
		if rev != "" {
			return coordination.ErrConflict
		}
		return tr.WithResumeReceipt(n, func(r *tracker.ResumeReceipt, issue *tracker.Issue, commit func() error) error {
			branch := workspace.BranchName(n, snapshot.Title)
			scope, scopeErr := m.resumeScope(ctx, fs, st, branch)
			eligible := r != nil && r.Status == "created" && issue != nil && scopeErr == nil
			if eligible {
				wu, err := m.ResolveWorkUnit(ctx, st, issue)
				if err != nil {
					return err
				}
				if contract.DigestWorkUnit(wu) != st.TaskDigest {
					return ErrApprovalRequired
				}
			}
			if eligible {
				if _, err := os.Lstat(workspace.WorktreePath(m.repoRoot, n)); !errors.Is(err, os.ErrNotExist) {
					eligible = false
				}
				refs, err := checkpointGit(ctx, m.repoRoot, "for-each-ref", "--format=%(refname)", "refs/heads/"+branch)
				if err != nil {
					return err
				}
				if refs != "" {
					eligible = false
				}
				exists, err := m.resumeRemote(ctx, branch)
				if err != nil {
					return err
				}
				if exists {
					eligible = false
				}
			}
			if eligible {
				r.Scope, r.Status = scope, "consumed"
				if err := commit(); err != nil {
					return err
				}
				if m.resumeApprovalHook != nil {
					if err := m.resumeApprovalHook("consumed"); err != nil {
						return err
					}
				}
				st.resumeMarker = &resumeMarker{Version: 1, Lifecycle: r.Lifecycle, Scope: scope}
			} else if r != nil && r.Status == "created" {
				r.Status = "denied"
				if err := commit(); err != nil {
					return err
				}
			}
			b, err := marshalCoordinatorState(st)
			if err != nil {
				return err
			}
			if err := write(b); err != nil {
				return err
			}
			if eligible {
				if m.resumeApprovalHook != nil {
					if err := m.resumeApprovalHook("marked"); err != nil {
						return err
					}
				}
				r.Status = "active"
				if err := commit(); err != nil {
					r.Status = "denied"
					if denyErr := commit(); denyErr != nil {
						return errors.Join(err, denyErr)
					}
					return err
				}
			}
			return nil
		})
	})
	if err == nil {
		m.projectWithIssue(ctx, n, st, snapshot)
	}
	return err
}

// ProvisionIssueWorkspace is the sole ordinary coordinator admission route.
// Existing strict workspace APIs never accept receipt permission.
func (m *Manager) ProvisionIssueWorkspace(ctx context.Context, captured *IssueState, owner, title, checkpointRemote, branch string, fork bool) (string, string, error) {
	n := captured.Lease.IssueNumber
	pc := captured.ProvisionContext(fork)
	pc.UpstreamRemote = m.UpstreamRemote()
	strict := func() (string, string, error) {
		return workspace.ProvisionWithContext(m.repoRoot, checkpointRemote, n, title, captured.BaseSHA, branch, captured.HeadSHA, pc)
	}
	fs, local := m.store.(*coordination.FileStore)
	tr, concrete := m.tracker.(*tracker.LocalTracker)
	if !local || !concrete || m.gateway != nil || fork || (checkpointRemote != "" && checkpointRemote != m.UpstreamRemote()) || captured.ForkRepo != "" || captured.PRNumber != 0 || captured.PRRevision != nil {
		return strict()
	}
	if err := m.checkResumeRoots(fs, tr); err != nil {
		return "", "", err
	}
	// Capture a revision independently of the supplied object; equal identity is
	// necessary and any change after this capture invalidates the operation.
	current, rev, err := m.load(ctx, n)
	if err != nil {
		return "", "", err
	}
	a, _ := marshalCoordinatorState(captured)
	b, _ := marshalCoordinatorState(current)
	if string(a) != string(b) {
		return "", "", fmt.Errorf("workspace capture changed: %w", ErrClaimFence)
	}
	if err := m.checkStateClaim(ctx, n, owner, current); err != nil {
		if !errors.Is(err, ErrClaimFence) {
			if denyErr := m.denyResume(n); denyErr != nil {
				return "", "", denyErr
			}
		}
		return "", "", err
	}
	if m.resumeAdmissionHook != nil {
		m.resumeAdmissionHook("captured")
	}
	admitted := ""
	err = fs.WithLockedState(ctx, n, func(raw []byte, lockedRev string, _ func([]byte) error) error {
		if lockedRev != rev {
			return fmt.Errorf("workspace revision changed: %w", ErrClaimFence)
		}
		var st IssueState
		if err := unmarshalCoordinatorState(raw, &st); err != nil {
			return err
		}
		if err := m.checkStateClaim(ctx, n, owner, &st); err != nil {
			return err
		}
		return tr.WithResumeReceipt(n, func(r *tracker.ResumeReceipt, issue *tracker.Issue, commit func() error) error {
			marker := st.resumeMarker
			if r == nil || marker == nil || r.Status != "active" || marker.Version != 1 || r.Lifecycle != marker.Lifecycle || r.Scope != marker.Scope {
				return nil
			}
			deny := func() error { r.Status = "denied"; return commit() }
			scope, err := m.resumeScope(ctx, fs, &st, branch)
			if err != nil {
				if denyErr := deny(); denyErr != nil {
					return denyErr
				}
				return err
			}
			if scope != r.Scope || st.Branch != branch || st.SubmittedHeadSHA != "" || st.FreshStart != nil || st.DroppedCheckpoint != nil {
				return deny()
			}
			exists, err := m.resumeRemote(ctx, branch)
			if err != nil {
				return err
			}
			if exists {
				return deny()
			}
			if st.HeadSHA == "" {
				return nil
			}
			if m.resumeAdmissionHook != nil {
				m.resumeAdmissionHook("inspecting")
			}
			path, err := workspace.ValidateUnpublishedCheckpoint(m.repoRoot, n, branch, st.BaseSHA, st.HeadSHA)
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if st.Lease.Status != "active" || !st.Lease.ExpiresAt.After(m.nowFn()) || st.Lease.Owner != owner || st.Lease.ClaimID != m.token(n) {
				return ErrClaimFence
			}
			// Tracker lock still protects the actual issue; do not recursively GetIssue.
			if issue == nil {
				return ErrApprovalRequired
			}
			wu, err := m.ResolveWorkUnit(ctx, &st, issue)
			if err != nil {
				return err
			}
			cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
			if err != nil {
				return err
			}
			if !TaskApprovalCurrent(&st, wu, cfg) {
				if err := deny(); err != nil {
					return err
				}
				return ErrApprovalRequired
			}
			if err := verifyTrust(cfg.Security, issue); err != nil {
				return err
			}
			if _, err := workspace.ValidateUnpublishedCheckpoint(m.repoRoot, n, branch, st.BaseSHA, st.HeadSHA); err != nil {
				return err
			}
			if !st.Lease.ExpiresAt.After(m.nowFn()) {
				return ErrClaimFence
			}
			admitted = path
			return nil
		})
	})
	if err != nil {
		return "", "", err
	}
	if admitted != "" {
		return admitted, branch, nil
	}
	return strict()
}

// Initial gateway configuration stays read-only. Its first mutating request
// revokes local admission before crossing into another coordination authority.
type resumeDenyingGateway struct {
	manager *Manager
	next    WorkerGateway
}

func (g resumeDenyingGateway) Apply(ctx context.Context, req ForkRequest) (*IssueState, error) {
	if err := g.manager.denyResume(req.IssueNumber); err != nil {
		return nil, err
	}
	return g.next.Apply(ctx, req)
}

// PlanReviewSource is an immutable source selection, never a worker checkout.
type PlanReviewSource struct {
	Kind        string `json:"kind"`
	Repository  string `json:"repository"`
	Commit      string `json:"commit"`
	Branch      string `json:"branch,omitempty"`
	Predecessor string `json:"predecessor,omitempty"`
	Publication string `json:"publication,omitempty"`
}

// UpstreamPlanReviewObservation is prepared and consumed only by the coordinator.
// Private fields prevent a caller from replacing the captured authority.
type UpstreamPlanReviewObservation struct {
	manager   *Manager
	issue     int
	actor     string
	revision  string
	stateJSON string
	state     *IssueState
	source    PlanReviewSource
	gate      contract.GateMode
}

func (o *UpstreamPlanReviewObservation) Source() PlanReviewSource { return o.source }
func (o *UpstreamPlanReviewObservation) State() *IssueState {
	var st IssueState
	_ = json.Unmarshal([]byte(o.stateJSON), &st)
	return &st
}

// planReviewTracker is intentionally absent from the fork gateway and local
// backend. Possessing a worker fence never grants this authority.
type planReviewTracker interface {
	UpstreamRepo() string
	VerifyPlanReviewFork(context.Context, string, string) (string, error)
}

func (m *Manager) PrepareUpstreamPlanReview(ctx context.Context, n int) (*UpstreamPlanReviewObservation, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("upstream agent review is unavailable through the fork gateway")
	}
	tr, ok := m.tracker.(planReviewTracker)
	if !ok || !strings.HasPrefix(m.tracker.BackendName(), "github (") {
		return nil, fmt.Errorf("upstream agent review requires the GitHub upstream backend")
	}
	if err := m.tracker.Authorize(ctx, "review-agent"); err != nil {
		return nil, err
	}
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(actor) == "" {
		return nil, fmt.Errorf("upstream agent review requires an authenticated identity")
	}
	st, rev, err := m.load(ctx, n)
	if err != nil {
		return nil, err
	}
	if st.Lease.Status != "active" || st.Lease.Owner == "" || st.Lease.ClaimID == "" || !st.Lease.ExpiresAt.After(m.nowFn()) {
		return nil, ErrClaimFence
	}
	if err := m.checkApprovedState(ctx, n, st); err != nil {
		return nil, err
	}
	cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
	if err != nil {
		return nil, err
	}
	if !matchesCollaboratorAllowlist(actor, cfg.Security.ReviewerCollaborators) {
		return nil, fmt.Errorf("actor %q is not in security.reviewer_collaborators", actor)
	}
	tree, err := workspace.PolicyTreeDigest(ctx, m.repoRoot, st.BaseSHA)
	if err != nil {
		return nil, err
	}
	if st.PolicyTreeDigest != "" && tree != st.PolicyTreeDigest {
		return nil, ErrApprovalRequired
	}
	parts := strings.Split(st.ForkRepo, "/")
	if len(parts) != 2 {
		return nil, fmt.Errorf("upstream review requires a public personal fork lease")
	}
	canonical, err := tr.VerifyPlanReviewFork(ctx, st.ForkRepo, parts[0])
	if err != nil {
		return nil, err
	}
	if canonical != st.ForkRepo {
		return nil, fmt.Errorf("fork repository identity is not canonical")
	}
	var plans, tests int
	for _, a := range st.Artifacts {
		switch a.Type {
		case contract.ArtifactDesign:
			plans++
		case contract.ArtifactTestPlan:
			tests++
		default:
			continue
		}
		if a.ID == "" || a.Body == "" || a.Metadata["content_sha256"] != hash(a.Body) {
			return nil, ErrPlanApprovalRequired
		}
	}
	if plans != 1 || tests != 1 {
		return nil, ErrPlanApprovalRequired
	}
	source, err := m.upstreamReviewSource(ctx, tr.UpstreamRepo(), st)
	if err != nil {
		return nil, err
	}
	gate := st.EffectiveGate
	if gate == "" {
		issue, err := m.tracker.GetIssue(ctx, n)
		if err != nil {
			return nil, err
		}
		wu, err := m.ResolveWorkUnit(ctx, st, issue)
		if err != nil {
			return nil, err
		}
		wf, err := harness.LoadWorkflowAtContext(ctx, m.repoRoot, wu.Workflow, st.BaseSHA)
		if err != nil {
			return nil, err
		}
		gate, err = contract.ResolveGate(wu.Gate, wf.DefaultGate, cfg.DefaultGate)
		if err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	return &UpstreamPlanReviewObservation{manager: m, issue: n, actor: actor, revision: rev, stateJSON: string(raw), state: st, source: source, gate: gate}, nil
}

func (m *Manager) upstreamReviewSource(ctx context.Context, upstream string, st *IssueState) (PlanReviewSource, error) {
	source := PlanReviewSource{Kind: "FreshInitialApprovedBase", Repository: upstream, Commit: st.BaseSHA}
	expected, candidate, checkpoint, err := CheckpointPlanHeads(st)
	if err != nil {
		return source, err
	}
	for _, a := range st.Artifacts {
		if a.Type != contract.ArtifactDesign && a.Type != contract.ArtifactTestPlan {
			continue
		}
		for key := range a.Metadata {
			if strings.HasPrefix(key, "checkpoint_plan_") && !checkpoint {
				return source, fmt.Errorf("incomplete checkpoint plan source metadata")
			}
		}
	}
	if st.PRNumber == 0 && st.PRRevision == nil && (st.PRURL != "" || st.SubmittedBaseSHA != "" || st.RevisionPlan != nil || st.PROutcome != nil) {
		return source, fmt.Errorf("incomplete PR source context")
	}
	// Recovery/candidate history cannot be interpreted as initial planning.
	if st.DroppedCheckpoint != nil || st.FreshStart != nil || st.ResumeCheckpointBranch != "" || len(st.DiscardedCheckpoints) != 0 || st.SubmittedHeadSHA != "" && st.PRRevision == nil {
		return source, fmt.Errorf("unsupported recovery/publication context for upstream review")
	}
	if st.PRNumber != 0 || st.PRRevision != nil {
		r := st.PRRevision
		if r == nil || r.Number != st.PRNumber || r.Number <= 0 || r.Intent != "work" || r.Branch == "" || !reviewCommitID(r.LocalHeadSHA) || !reviewCommitID(r.RemoteHeadSHA) {
			return source, fmt.Errorf("upstream review requires a complete published pending PR revision")
		}
		pr, err := m.tracker.GetPullRequest(ctx, r.Number)
		if err != nil {
			return source, err
		}
		if pr == nil || pr.Number != r.Number || pr.State != "open" || pr.Merged || pr.HeadRepo != st.ForkRepo || pr.Head != st.Branch || pr.HeadSHA != r.RemoteHeadSHA || pr.BaseRepo != upstream || pr.Base != st.BaseBranch || pr.BaseSHA == "" {
			return source, fmt.Errorf("PR publication identity changed: %w", ErrClaimFence)
		}
		// State is the authoritative PR/issue link. A conflicting backend link rejects.
		if pr.IssueNumber != 0 && pr.IssueNumber != st.Lease.IssueNumber {
			return source, ErrClaimFence
		}
		if checkpoint && candidate != r.LocalHeadSHA {
			return source, ErrClaimFence
		}
		publication, err := json.Marshal(pr)
		if err != nil {
			return source, err
		}
		source = PlanReviewSource{Kind: "PublishedPRRevision", Repository: st.ForkRepo, Commit: r.LocalHeadSHA, Branch: r.Branch, Predecessor: expected, Publication: hash(string(publication))}
	} else if checkpoint || st.HeadSHA != "" || st.Branch != "" || len(st.CheckpointHeads) != 0 {
		if !checkpoint || st.Branch == "" || !reviewCommitID(st.HeadSHA) || !slices.Contains([]string{expected, candidate}, st.HeadSHA) {
			return source, fmt.Errorf("upstream review requires complete published checkpoint bindings")
		}
		source = PlanReviewSource{Kind: "PublishedCheckpoint", Repository: st.ForkRepo, Commit: candidate, Branch: st.Branch, Predecessor: expected}
	}
	if source.Kind == "FreshInitialApprovedBase" {
		if st.LastRebase != nil || len(st.RebaseTransitions) != 0 {
			return source, fmt.Errorf("initial source contains rebase context")
		}
		for _, a := range st.Artifacts {
			if a.Type == contract.ArtifactImplementation || a.Type == contract.ArtifactValidation || a.Metadata["head_sha"] != "" || a.Metadata["candidate_head"] != "" {
				return source, fmt.Errorf("initial source contains local candidate evidence")
			}
		}
	}
	if !reviewCommitID(source.Commit) {
		return source, ErrPlanApprovalRequired
	}
	if source.Branch != "" {
		// Only the exact remotely published candidate is reviewable. No source
		// lookup failure falls back to the approved base or an old PR head.
		out, err := gitcredential.Output(ctx, m.repoRoot, "ls-remote", "--exit-code", "https://github.com/"+source.Repository+".git", "refs/heads/"+source.Branch)
		if err != nil {
			return source, fmt.Errorf("candidate publication unavailable: %w", err)
		}
		fields := strings.Fields(string(out))
		if len(fields) != 2 || fields[0] != source.Commit || fields[1] != "refs/heads/"+source.Branch {
			return source, fmt.Errorf("publish the exact candidate before upstream review: %w", ErrClaimFence)
		}
	}
	return source, nil
}

func reviewCommitID(s string) bool {
	if len(s) != 40 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// RecordUpstreamPlanReview repeats authentication and every captured state and
// source observation, then makes one CAS attempt. It never acquires a claim.
func (m *Manager) RecordUpstreamPlanReview(ctx context.Context, o *UpstreamPlanReviewObservation, body, verdict string, att contract.RoleAttestation) (*IssueState, error) {
	if o == nil || o.manager != m {
		return nil, ErrClaimFence
	}
	fresh, err := m.PrepareUpstreamPlanReview(ctx, o.issue)
	if err != nil {
		return nil, fmt.Errorf("refresh upstream review: %w: %w", ErrClaimFence, err)
	}
	if fresh.actor != o.actor || fresh.revision != o.revision || fresh.stateJSON != o.stateJSON || fresh.source != o.source {
		return nil, fmt.Errorf("upstream review observation changed: %w", ErrClaimFence)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !reviewBodyMatchesVerdict(body, verdict) {
		return nil, fmt.Errorf("review report has no consistent verdict")
	}
	if att.Role != "reviewer" || att.Agent == "" || att.HarnessVersion == "" || att.Model == "" ||
		(att.Sandbox != "codex-native" && att.Sandbox != "harness-tools-bwrap") {
		return nil, fmt.Errorf("upstream review requires qualified isolated reviewer provenance")
	}
	st := fresh.state
	cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
	if err != nil {
		return nil, err
	}
	if err := checkAgentReviewer(cfg.Security, st, att.Metadata(nil)); err != nil {
		return nil, err
	}
	meta := att.Metadata(map[string]string{"kind": "agent", "actor": o.actor, "review_source": "authenticated-agent", "content_sha256": hash(body), "upstream_review_source": o.source.Kind, "upstream_review_repository": o.source.Repository, "upstream_review_commit": o.source.Commit, "upstream_review_branch": o.source.Branch, "upstream_review_predecessor": o.source.Predecessor})
	for k, v := range ReviewBindings(st) {
		meta[k] = v
	}
	meta["upstream_review_context"] = upstreamReviewContext(st)
	meta["upstream_review_publication"] = o.source.Publication
	art := contract.Artifact{Version: 1, ID: fmt.Sprintf("art-%d-review", o.issue), IssueNumber: o.issue, Type: contract.ArtifactReview, Producer: att.Agent + ":reviewer", Verdict: verdict, Summary: "Upstream automated plan review", Body: body, CreatedAt: m.nowFn(), Metadata: meta}
	if err := contract.ValidateArtifact(&art); err != nil {
		return nil, err
	}
	att.ArtifactType, att.ArtifactDigest = string(contract.ArtifactReview), hash(body)
	// Human gates retain feedback separately from the actual human decision
	// and its attestation. This field never participates in VerifyApproval.
	if fresh.gate == contract.GateHuman {
		art.Metadata["advisory"] = "true"
		st.UpstreamAdvisoryReview = &UpstreamAdvisoryReview{Artifact: art, Attestation: att}
		if _, structuredErr := contract.ParsePlanFindings(body); structuredErr == nil {
			appendPlanReviewHistory(st, art, false)
		}
		updated, err := m.save(ctx, o.issue, fresh.revision, st)
		if err != nil {
			return nil, fmt.Errorf("upstream advisory recording conflict: %w: %w", ErrClaimFence, err)
		}
		return updated, nil
	}
	RecordRoleAttestation(st, att)
	replaced := false
	for i, a := range st.Artifacts {
		if a.Type == contract.ArtifactReview {
			art.Version = a.Version + 1
			clearAttemptDiagnostic(st, art.Type)
			st.Artifacts[i] = art
			replaced = true
			break
		}
	}
	if !replaced {
		clearAttemptDiagnostic(st, art.Type)
		st.Artifacts = append(st.Artifacts, art)
	}
	if _, structuredErr := contract.ParsePlanFindings(body); structuredErr == nil {
		appendPlanReviewHistory(st, art, false)
	}
	// Upstream review intentionally leaves lease, phase and claim budget intact.
	// No worker transition helper is used, including for rejected reports.
	updated, err := m.save(ctx, o.issue, fresh.revision, st)
	if err != nil {
		return nil, fmt.Errorf("upstream review recording conflict: %w: %w", ErrClaimFence, err)
	}
	return updated, nil
}

// preserveUpstreamReviewCheckpoint permits only ordinary implementation progress.
// Capture inside the fenced writer (and each CAS retry), before in-place artifact
// filtering. Stale reviews are never repaired; reviewed source and provenance
// remain immutable while the continuation fence advances atomically with progress.
func preserveUpstreamReviewCheckpoint(st *IssueState, revision bool) func(*IssueState) {
	noop := func(*IssueState) {}
	if st.ForkRepo == "" || st.DroppedCheckpoint != nil || st.FreshStart != nil ||
		verifyReviewBinding(st, st.EffectiveGate) != nil {
		return noop
	}
	if revision {
		if st.PRRevision == nil || st.PRRevision.Intent != "work" {
			return noop
		}
	} else if st.PRRevision != nil || st.PRNumber != 0 {
		return noop
	}
	var review *contract.Artifact
	for i := range st.Artifacts {
		if st.Artifacts[i].Type == contract.ArtifactReview {
			review = &st.Artifacts[i]
		}
	}
	if review == nil || review.Metadata["advisory"] != "" || review.Metadata["review_source"] != "authenticated-agent" ||
		review.Metadata["upstream_review_source"] == "" || review.Metadata["upstream_review_context"] != upstreamReviewContext(st) {
		return noop
	}
	source := review.Metadata["upstream_review_source"]
	if revision && source != "PublishedPRRevision" || !revision && source != "FreshInitialApprovedBase" && source != "PublishedCheckpoint" {
		return noop
	}
	// A serialized copy owns every nested revision, plan, slice and metadata map.
	raw, err := json.Marshal(st)
	if err != nil {
		return noop
	}
	var expected IssueState
	if json.Unmarshal(raw, &expected) != nil {
		return noop
	}
	return func(after *IssueState) {
		if revision {
			if after.PRRevision == nil {
				return
			}
			expected.PRRevision.LocalHeadSHA = after.PRRevision.LocalHeadSHA
		} else {
			expected.Branch, expected.HeadSHA = after.Branch, after.HeadSHA
			expected.CheckpointHeads = append([]string(nil), after.CheckpointHeads...)
		}
		context := upstreamReviewContext(after)
		if upstreamReviewContext(&expected) != context {
			return
		}
		for i := range after.Artifacts {
			a := &after.Artifacts[i]
			if a.Type == contract.ArtifactReview {
				a.Metadata["upstream_review_context"] = context
			}
		}
	}
}

// upstreamReviewContext binds candidate-bearing fields including their absence.
// Execution phase, expiry and budget are preparation/recording fences; ordinary
// worker continuation does not itself change the reviewed source.
func upstreamReviewContext(st *IssueState) string {
	type context struct {
		Task, Policy, Tree, Base, Owner, Claim, Fork, Head, Branch string
		PR                                                         int
		Revision                                                   *PRRevision
		Checkpoints                                                []string
		Plans                                                      []contract.Artifact
	}
	c := context{Task: st.TaskDigest, Policy: st.PolicyDigest, Tree: st.PolicyTreeDigest, Base: st.BaseSHA, Owner: st.Lease.Owner, Claim: st.Lease.ClaimID, Fork: st.ForkRepo, Head: st.HeadSHA, Branch: st.Branch, PR: st.PRNumber, Revision: st.PRRevision, Checkpoints: st.CheckpointHeads}
	for _, a := range st.Artifacts {
		if a.Type == contract.ArtifactDesign || a.Type == contract.ArtifactTestPlan {
			c.Plans = append(c.Plans, a)
		}
	}
	b, _ := json.Marshal(c)
	return hash(string(b))
}

func (o *UpstreamPlanReviewObservation) HumanGate() bool { return o.gate == contract.GateHuman }

// CheckUpstreamReviewer rejects a disallowed or non-independent runner before
// model execution as well as at recording. The observation is coordinator-owned.
func (m *Manager) CheckUpstreamReviewer(o *UpstreamPlanReviewObservation, att contract.RoleAttestation) error {
	return m.CheckUpstreamReviewerContext(context.Background(), o, att)
}

func (m *Manager) CheckUpstreamReviewerContext(ctx context.Context, o *UpstreamPlanReviewObservation, att contract.RoleAttestation) error {
	if o == nil || o.manager != m {
		return ErrClaimFence
	}
	cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, o.state.BaseSHA)
	if err != nil {
		return err
	}
	return checkAgentReviewer(cfg.Security, o.state, att.Metadata(nil))
}

var ErrValidationRepairLimit = errors.New("automatic validation repair limit reached")

func validationRepairKey(st *IssueState) string {
	return hash(st.TaskDigest + "\x00" + st.PolicyDigest + "\x00" + st.BaseSHA)
}

// ReserveValidationRepair spends one automatic attempt before a developer can
// run. Claims, checkpoints and report replacement never replenish this budget.
func (m *Manager) ReserveValidationRepair(ctx context.Context, n int, owner string) (*IssueState, error) {
	if m.gateway != nil {
		return nil, fmt.Errorf("validation repair reservation requires direct coordinator")
	}
	return m.mutate(ctx, n, owner, func(st *IssueState) error {
		if !directIssue(st) {
			return fmt.Errorf("validation repair reservation requires direct issue")
		}
		key := validationRepairKey(st)
		if st.ValidationRepairKey != "" && st.ValidationRepairKey != key {
			return ErrApprovalRequired
		}
		cfg, err := harness.LoadConfigAtContext(ctx, m.repoRoot, st.BaseSHA)
		if err != nil {
			return err
		}
		limit := cfg.Lease.ValidationRepairAttempts()
		if st.ValidationRepairCount >= limit {
			return fmt.Errorf("%w (%d/%d)", ErrValidationRepairLimit, st.ValidationRepairCount, limit)
		}
		st.ValidationRepairKey = key
		st.ValidationRepairCount++
		reservation, err := newRetryReservation(st)
		if err != nil {
			return err
		}
		st.RepairRetryReservation = reservation
		return nil
	})
}

// RecordFailedUpstreamPlanReview records failed-run telemetry under the same
// authenticated observation fence as an upstream verdict, without gate evidence.
func (m *Manager) RecordFailedUpstreamPlanReview(ctx context.Context, o *UpstreamPlanReviewObservation, telemetry *contract.RoleRunTelemetry) (*IssueState, error) {
	if o == nil || o.manager != m {
		return nil, ErrClaimFence
	}
	fresh, err := m.PrepareUpstreamPlanReview(ctx, o.issue)
	if err != nil {
		return nil, fmt.Errorf("refresh failed review: %w: %w", ErrClaimFence, err)
	}
	if fresh.actor != o.actor || fresh.revision != o.revision || fresh.stateJSON != o.stateJSON || fresh.source != o.source {
		return nil, ErrClaimFence
	}
	value, err := telemetry.Encode()
	if err != nil {
		return nil, err
	}
	copy, err := contract.ParseRoleRunTelemetry(value)
	if err != nil {
		return nil, err
	}
	if copy.Role != "reviewer" || copy.FailureClass == "" {
		return nil, fmt.Errorf("failed reviewer telemetry required")
	}
	st := fresh.state
	appendRoleRun(st, copy)
	updated, err := m.save(ctx, o.issue, fresh.revision, st)
	if err != nil {
		return nil, fmt.Errorf("failed review recording conflict: %w: %w", ErrClaimFence, err)
	}
	return updated, nil
}

// SelectionStateReader returns advisory state only; acquisition always uses the store.
func (m *Manager) SelectionStateReader(ctx context.Context) (func(context.Context, int) (*IssueState, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.configErr != nil {
		return nil, m.configErr
	}
	snapshot, ok := m.store.(interface {
		ReadInventorySnapshot(context.Context, bool, int, func(int64) error, ...coordination.InventoryDecoder) (map[int][]byte, error)
	})
	if !ok {
		return m.GetCurrentState, nil
	}
	var used int64
	budgetErr := errors.New("selection inventory budget exceeded")
	refused := false
	reserve := func(n int64) error {
		if n < 0 || n > (256<<20)-used {
			refused = true
			return budgetErr
		}
		used += n
		return nil
	}
	decoder := func(ctx context.Context, r io.Reader, reserve func(int64) error) ([]byte, error) {
		var data []byte
		var buf [8192]byte
		if err := reserve(int64(len(buf))); err != nil {
			return nil, err
		}
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			n, err := r.Read(buf[:])
			if n > 0 {
				if int64(len(data)+n) > coordination.InventoryInputLimit {
					return nil, fmt.Errorf("selection state input limit exceeded")
				}
				// Charge each allocation before copying, including abandoned growth buffers.
				if len(data)+n > cap(data) {
					size := max(len(data)+n, cap(data)*2)
					if e := reserve(int64(size)); e != nil {
						return nil, e
					}
					next := make([]byte, len(data), size)
					copy(next, data)
					data = next
				}
				data = append(data, buf[:n]...)
			}
			if err == io.EOF {
				return data, nil
			}
			if err != nil {
				return nil, err
			}
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		states, err := snapshot.ReadInventorySnapshot(ctx, true, 10000, reserve, decoder)
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		if err == nil {
			return func(ctx context.Context, n int) (*IssueState, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				b, ok := states[n]
				if !ok {
					// Inventory omits relocated archive state refs. Preserve Load's
					// archive admission errors (and genuinely missing states).
					return m.GetCurrentState(ctx, n)
				}
				return decodeIssueState(b, n)
			}, nil
		}
		if refused || !errors.Is(err, coordination.ErrInventorySnapshotChanged) || attempt == 2 {
			return nil, fmt.Errorf("selection inventory: %w", err)
		}
	}
	panic("unreachable selection inventory attempt")
}

// Label deltas are best-effort projections of an operation-local snapshot.
// Concurrent external label edits converge on a later operation.
func (m *Manager) addLabels(ctx context.Context, n int, issue *tracker.Issue, labels []string) error {
	missing := make([]string, 0, len(labels))
	for _, label := range labels {
		if issue == nil || !slices.Contains(issue.Labels, label) {
			missing = append(missing, label)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if err := m.tracker.AddLabels(ctx, n, missing); err != nil {
		return err
	}
	if issue != nil {
		issue.Labels = append(issue.Labels, missing...)
	}
	return nil
}
func (m *Manager) removeLabel(ctx context.Context, n int, issue *tracker.Issue, label string) error {
	if issue != nil && !slices.Contains(issue.Labels, label) {
		return nil
	}
	if err := m.tracker.RemoveLabel(ctx, n, label); err != nil {
		return err
	}
	if issue != nil {
		issue.Labels = slices.DeleteFunc(issue.Labels, func(v string) bool { return v == label })
	}
	return nil
}
