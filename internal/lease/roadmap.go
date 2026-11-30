package lease

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workspace"
)

type RoadmapBinding struct {
	Publication string
	Identity    string
	Commit      string
	Path        string
	Source      string
	Key         string
	Input       string
	Parent      int
	Issue       int
	Steps       map[int]int
	Digest      string
}

type RoadmapCreation struct {
	Title       string
	Body        string
	Dispatching bool
	Issue       int
}

// RoadmapPublication lives on the parent ledger and survives response loss.
type RoadmapPublication struct {
	External  map[int]string
	Commit    string
	Path      string
	Preview   string
	Complete  bool
	Cancelled bool
	Started   bool
	Snapshots map[int]string
	Revisions map[int]string
	Changes   map[int][]int
}

func ReadRoadmap(ctx context.Context, root, oid, path string) (*contract.Roadmap, error) {
	raw, err := workspace.ReadRoadmapBlob(ctx, root, oid, path)
	if err != nil {
		return nil, err
	}
	rawConfig, err := workspace.ReadRoadmapBlob(ctx, root, oid, ".swarm/config.yaml")
	if err != nil {
		return nil, err
	}
	cfg, err := harness.DecodeCommittedConfig(rawConfig)
	if err != nil {
		return nil, err
	}
	constraints, err := workspace.RoadmapConstraints(ctx, root, oid)
	if err != nil {
		return nil, err
	}
	plan, err := contract.DecodeRoadmap(string(raw), string(raw), path, constraints, cfg, "")
	if err != nil {
		return nil, err
	}
	if err := contract.ValidateRoadmapUnits(path, plan.Units); err != nil {
		return nil, err
	}
	return plan, nil
}

func (b *RoadmapBinding) resolve(plan *contract.Roadmap) (*contract.WorkUnit, error) {
	if b.Source != hash(b.Path) || b.Issue <= 0 || b.Parent <= 0 || b.Parent == b.Issue {
		return nil, fmt.Errorf("invalid roadmap binding identity")
	}
	for i, unit := range plan.Units {
		if hash(unit.ID) != b.Key {
			continue
		}
		if b.Input != contract.RoadmapInputDigest(unit) || b.Steps[i+1] != b.Issue || len(b.Steps) != len(plan.Units) {
			return nil, fmt.Errorf("roadmap task key, input or step mapping changed")
		}
		seen := map[int]bool{}
		for step := 1; step <= len(plan.Units); step++ {
			n := b.Steps[step]
			if n <= 0 || n == b.Parent || seen[n] {
				return nil, fmt.Errorf("invalid roadmap step %d mapping", step)
			}
			seen[n] = true
		}
		unit.IssueNumber, unit.ParentIssue = b.Issue, b.Parent
		deps := make([]int, 0, len(unit.DependsOn))
		for _, dep := range unit.DependsOn {
			if dep <= len(plan.Units) {
				dep = b.Steps[dep]
			}
			if dep == b.Issue || dep == b.Parent || slices.Contains(deps, dep) {
				return nil, fmt.Errorf("invalid resolved dependency #%d", dep)
			}
			deps = append(deps, dep)
		}
		if len(deps) > 0 {
			unit.DependsOn = deps
		}
		return &unit, nil
	}
	return nil, fmt.Errorf("bound task key %s is missing", b.Key)
}

func (b *RoadmapBinding) Bind(plan *contract.Roadmap) (*contract.WorkUnit, error) {
	unit, err := b.resolve(plan)
	if err == nil {
		b.Digest = contract.DigestWorkUnit(unit)
		b.Identity = b.identity()
	}
	return unit, err
}

func (b RoadmapBinding) identity() string {
	b.Identity = ""
	return policyDigest(b)
}

func roadmapApprovalCurrent(st *IssueState) bool {
	return st != nil && st.RoadmapPending == "" && (st.Roadmap == nil && st.RoadmapApproved == "" ||
		st.Roadmap != nil && st.ApprovedBy != "" && !st.ApprovedAt.IsZero() && st.RoadmapApproved == policyDigest(st.Roadmap))
}

// ResolveWorkUnit loads the executable definition using the caller's exact ledger snapshot.
func (m *Manager) ResolveWorkUnit(ctx context.Context, st *IssueState, issue *tracker.Issue) (*contract.WorkUnit, error) {
	return ResolveLedgerWorkUnit(ctx, m.repoRoot, st, issue)
}

// ResolveLedgerWorkUnit resolves a contract for callers that already hold the ledger.
func ResolveLedgerWorkUnit(ctx context.Context, root string, st *IssueState, issue *tracker.Issue) (*contract.WorkUnit, error) {
	if st != nil && st.RoadmapPending != "" {
		return nil, fmt.Errorf("%w: issue #%d has an unfinished roadmap publication; resume the reviewed repo plan", ErrClaimFence, issue.Number)
	}
	if st == nil || st.Roadmap == nil {
		if st != nil && st.RoadmapApproved != "" {
			return nil, fmt.Errorf("issue #%d is missing its approved roadmap binding", issue.Number)
		}
		if root == "" {
			root = "."
		}
		return contract.ParseWorkUnitFromIssueWithRoot(issue.Number, issue.Title, issue.Body, root)
	}
	b := st.Roadmap
	if b.Issue != issue.Number || b.Publication == "" || b.Identity == "" || b.Identity != b.identity() {
		return nil, fmt.Errorf("roadmap issue identity mismatch for #%d", issue.Number)
	}
	plan, err := ReadRoadmap(ctx, root, b.Commit, b.Path)
	if err != nil {
		return nil, fmt.Errorf("issue #%d bound roadmap %s at %s: %w", issue.Number, b.Path, b.Commit, err)
	}
	unit, err := b.resolve(plan)
	if err != nil {
		return nil, fmt.Errorf("issue #%d: %w", issue.Number, err)
	}
	if b.Digest != contract.DigestWorkUnit(unit) {
		return nil, fmt.Errorf("issue #%d bound roadmap WorkUnit digest mismatch", issue.Number)
	}
	return unit, nil
}

// checkRoadmapPublicationAdmission closes the gap between recording a created
// draft and finishing the parent's native relationship projections.
func (m *Manager) checkRoadmapPublicationAdmission(ctx context.Context, st *IssueState, issue *tracker.Issue, unit *contract.WorkUnit) error {
	parent := unit.ParentIssue
	if parent <= 0 || (st == nil || st.Roadmap == nil) && !strings.Contains(issue.Body, "<!-- swarm:project-plan:v1 ") {
		return nil
	}
	ps, _, err := m.RoadmapState(ctx, parent)
	if err != nil {
		return err
	}
	if ps == nil || ps.RoadmapPublication == nil || ps.RoadmapPublication.Complete {
		return nil
	}
	j := ps.RoadmapPublication
	if st != nil && st.Roadmap != nil && st.Roadmap.Publication == j.Preview {
		return fmt.Errorf("%w: finish roadmap publication for issue #%d under parent #%d", ErrClaimFence, issue.Number, parent)
	}
	if (st == nil || st.Roadmap == nil) && j.Started && j.Snapshots[issue.Number] == "" &&
		strings.Contains(issue.Body, "<!-- swarm:project-plan:v1 source="+hash(j.Path)+" ") {
		return fmt.Errorf("%w: finish roadmap publication for issue #%d under parent #%d", ErrClaimFence, issue.Number, parent)
	}
	return nil
}

// RoadmapNeedsApproval identifies a verified draft eligible for explicit approval.
const RoadmapNeedsApproval = "roadmap_needs_approval"

// RoadmapDraftStatus describes publication and initial approval without loading
// execution policy or treating the roadmap commit as an approval base.
type RoadmapDraftStatus struct {
	Kind    string          `json:"kind"`
	Reason  string          `json:"reason"`
	Binding *RoadmapBinding `json:"binding,omitempty"`
}

// InspectRoadmapDraft recognizes ledger records written solely by publication.
// Records with any approval, execution, or recovery evidence use normal status.
func (m *Manager) InspectRoadmapDraft(ctx context.Context, st *IssueState, issue *tracker.Issue) (*RoadmapDraftStatus, error) {
	if st == nil {
		return nil, nil
	}
	rest := *st
	rest.Roadmap, rest.RoadmapPublication, rest.RoadmapCreations, rest.RoadmapPending = nil, nil, nil, ""
	if !reflect.DeepEqual(&rest, emptyRoadmapState(issue.Number)) {
		return nil, nil
	}
	if st.Roadmap != nil || st.RoadmapPending != "" {
		if issue.IsParent() || issue.IsPullRequest || st.RoadmapPublication != nil || len(st.RoadmapCreations) != 0 {
			return nil, fmt.Errorf("issue #%d has conflicting roadmap publication state", issue.Number)
		}
		if st.RoadmapPending != "" {
			return &RoadmapDraftStatus{Kind: "roadmap_pending", Reason: "Resume the reviewed repo plan to finish publication."}, nil
		}
		unit, err := m.ResolveWorkUnit(ctx, st, issue)
		if err != nil {
			return nil, err
		}
		draft := &RoadmapDraftStatus{Kind: "roadmap_draft_blocked", Binding: st.Roadmap}
		if err := m.checkRoadmapPublicationAdmission(ctx, st, issue, unit); err != nil {
			draft.Reason = err.Error()
			return draft, nil
		}
		if err := RoadmapDraftAdmission(issue.Number, st, issue, ""); err != nil {
			draft.Reason = err.Error()
			return draft, nil
		}
		if err := m.checkArchiveAdmission(ctx, issue.Number); err != nil {
			draft.Reason = err.Error()
			return draft, nil
		}
		draft.Kind, draft.Reason = RoadmapNeedsApproval, "The reviewed Git WorkUnit requires explicit task approval."
		return draft, nil
	}
	if issue.IsParent() && (st.RoadmapPublication != nil || len(st.RoadmapCreations) != 0) {
		if st.RoadmapPublication != nil && !st.RoadmapPublication.Complete {
			return &RoadmapDraftStatus{Kind: "roadmap_parent_pending", Reason: "Resume the reviewed repo plan to finish publication."}, nil
		}
		return &RoadmapDraftStatus{Kind: "roadmap_parent", Reason: "This issue tracks roadmap publication for its children."}, nil
	}
	return nil, nil
}

// LoadWorkUnit is for callers that do not already hold a ledger snapshot.
func (m *Manager) LoadWorkUnit(ctx context.Context, issue *tracker.Issue) (*contract.WorkUnit, error) {
	st, _, err := m.loadReadOnly(ctx, issue.Number)
	if err != nil && !errors.Is(err, coordination.ErrNotFound) {
		return nil, err
	}
	return m.ResolveWorkUnit(ctx, st, issue)
}

func (m *Manager) RoadmapState(ctx context.Context, n int) (*IssueState, string, error) {
	st, rev, err := m.readIssueState(ctx, n, true)
	if errors.Is(err, coordination.ErrNotFound) {
		return nil, "", nil
	}
	return st, rev, err
}

// RoadmapIssueSnapshot fingerprints tracker content and admission fields.
func RoadmapIssueSnapshot(issue *tracker.Issue, parent int) string {
	labels, assignees := slices.Clone(issue.Labels), slices.Clone(issue.Assignees)
	slices.Sort(labels)
	slices.Sort(assignees)
	return policyDigest([]any{issue.Number, issue.HTMLURL, issue.Title, issue.Body, issue.State, issue.Type, issue.IsPullRequest, issue.Author, issue.AuthorAssociation, labels, assignees, parent})
}

func RoadmapDraftAdmission(n int, st *IssueState, issue *tracker.Issue, readyLabel string) error {
	if issue == nil || issue.Number != n || issue.State != "open" || issue.IsPullRequest || issue.IsParent() ||
		!slices.Contains(issue.Labels, "swarm:draft") || slices.Contains(issue.Labels, "swarm:ready") ||
		(readyLabel != "" && slices.Contains(issue.Labels, readyLabel)) || len(issue.Assignees) != 0 {
		return fmt.Errorf("%w: issue #%d is not an open unassigned draft; review its tracker state", ErrClaimFence, n)
	}
	if st != nil && (st.Cleanup != nil || st.Decomposition != nil || st.ApprovedBy != "" ||
		!st.ApprovedAt.IsZero() || st.TaskDigest != "" || st.BaseSHA != "" || st.PolicyDigest != "" ||
		st.ApprovalTransition != nil || st.PreviousBaseSHA != "" || st.RoadmapApproved != "" ||
		(st.Lease.Status != "" && st.Lease.Status != "draft") || st.Lease.ClaimID != "" || st.Lease.Owner != "" ||
		st.PRNumber != 0 || st.PRRevision != nil || st.PROutcome != nil || st.PRURL != "" ||
		st.HeadSHA != "" || st.ForkRepo != "" || len(st.Artifacts) != 0 || len(st.ClaimRevocations) != 0 ||
		len(st.PlanReviewHistory) != 0 || len(st.DiscardedCheckpoints) != 0 || st.DroppedCheckpoint != nil ||
		st.resumeMarker != nil) {
		return fmt.Errorf("%w: issue #%d has approval, claim or recovery history; review it before revising", ErrClaimFence, n)
	}
	return nil
}

func (m *Manager) roadmapAuthorization(ctx context.Context, n int) error {
	if m.gateway != nil || m.token(n) != "" {
		return ErrClaimFence
	}
	if err := m.tracker.Authorize(ctx, "create-parent"); err != nil {
		return err
	}
	if err := m.tracker.Authorize(ctx, "edit-task"); err != nil {
		return err
	}
	return m.checkArchiveAdmission(ctx, n)
}

func (m *Manager) roadmapCAS(ctx context.Context, n int, rev string, st *IssueState) error {
	// These writes preserve existing resume evidence. Draft admission already
	// excludes a ledger with a resume marker, and the pending revision prevents
	// new approval from consuming a tracker receipt.
	b, err := marshalCoordinatorState(st)
	if err != nil {
		return err
	}
	_, err = m.store.CompareAndSwap(ctx, n, rev, b)
	if errors.Is(err, coordination.ErrConflict) {
		return fmt.Errorf("%w: issue #%d ledger changed; preview again or resume the recorded publication: %w", ErrClaimFence, n, err)
	}
	return err
}

func emptyRoadmapState(n int) *IssueState {
	return &IssueState{Lease: contract.Lease{Version: 1, IssueNumber: n, Status: "draft"}}
}

// SaveRoadmapPublication changes only the parent publication journal.
func (m *Manager) SaveRoadmapPublication(ctx context.Context, n int, rev string, journal *RoadmapPublication, snapshot string) error {
	if err := m.roadmapAuthorization(ctx, n); err != nil {
		return err
	}
	st, current, err := m.RoadmapState(ctx, n)
	if err != nil {
		return err
	}
	if current != rev {
		return fmt.Errorf("%w: parent #%d publication changed; reload it", ErrClaimFence, n)
	}
	if st == nil {
		st = emptyRoadmapState(n)
	}
	if st.Cleanup != nil || st.Decomposition != nil || st.Lease.ClaimID != "" || st.ApprovedBy != "" {
		return fmt.Errorf("%w: parent #%d has active or historical work", ErrClaimFence, n)
	}
	if journal == nil || journal.Preview == "" || len(journal.Changes) > 1 || journal.Snapshots[n] != snapshot {
		return fmt.Errorf("%w: parent #%d publication is missing its reviewed snapshot", ErrClaimFence, n)
	}
	if previous := st.RoadmapPublication; previous != nil && !previous.Complete {
		valid := !previous.Started && (journal.Started && !journal.Complete && !journal.Cancelled || !journal.Started && journal.Complete && journal.Cancelled) ||
			previous.Started && journal.Started && journal.Complete && !journal.Cancelled
		if !valid || roadmapPublicationIntent(*previous) != roadmapPublicationIntent(*journal) {
			return fmt.Errorf("%w: resume the recorded publication for parent #%d", ErrClaimFence, n)
		}
	} else if journal.Started || journal.Complete || journal.Cancelled {
		return fmt.Errorf("%w: parent #%d has no matching incomplete publication", ErrClaimFence, n)
	}

	parent, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return err
	}
	if !parent.IsParent() || parent.State != "open" || RoadmapIssueSnapshot(parent, 0) != snapshot {
		return fmt.Errorf("%w: parent #%d changed; run a fresh preview", ErrClaimFence, n)
	}
	st.RoadmapPublication = journal
	return m.roadmapCAS(ctx, n, rev, st)
}

func roadmapPublicationIntent(j RoadmapPublication) string {
	j.Started, j.Complete, j.Cancelled = false, false, false
	return policyDigest(j)
}

// SaveRoadmapDraft reserves, completes, or releases a draft under a parent journal.
func (m *Manager) SaveRoadmapDraft(ctx context.Context, n int, rev string, parent int, snapshot, token string, binding *RoadmapBinding, release bool) error {
	if err := m.roadmapAuthorization(ctx, n); err != nil {
		return err
	}
	ps, _, err := m.RoadmapState(ctx, parent)
	if err != nil {
		return err
	}
	if ps == nil || ps.RoadmapPublication == nil || (ps.RoadmapPublication.Complete && !(release && ps.RoadmapPublication.Cancelled)) || ps.RoadmapPublication.Preview != token {
		return fmt.Errorf("%w: parent #%d has no matching pending publication", ErrClaimFence, parent)
	}
	st, current, err := m.RoadmapState(ctx, n)
	if err != nil {
		return err
	}
	if current != rev {
		return fmt.Errorf("%w: issue #%d ledger changed; run a fresh preview", ErrClaimFence, n)
	}
	if st == nil {
		st = emptyRoadmapState(n)
	}
	journal := ps.RoadmapPublication
	if release {
		if _, changed := journal.Changes[n]; !journal.Cancelled || st.RoadmapPending != token || !changed {
			return ErrClaimFence
		}
		st.RoadmapPending = ""
		return m.roadmapCAS(ctx, n, rev, st)
	}
	if binding == nil {
		_, existing := journal.Changes[n]
		if existing {
			if journal.Revisions[n] != rev || journal.Snapshots[n] != snapshot {
				return ErrClaimFence
			}
		} else {
			recorded := false
			for _, creation := range ps.RoadmapCreations {
				if creation.Issue == n {
					recorded = true
					break
				}
			}
			if !journal.Started || !recorded || snapshot == "" {
				return fmt.Errorf("%w: issue #%d has no matching sibling creation under parent #%d", ErrClaimFence, n, parent)
			}
		}
	}
	if binding != nil {
		if !journal.Started || snapshot == "" {
			return fmt.Errorf("%w: issue #%d binding requires a started publication and reviewed snapshot", ErrClaimFence, n)
		}
		if _, existing := journal.Changes[n]; existing {
			if st.Roadmap != nil && (st.Roadmap.Key != binding.Key || st.Roadmap.Parent != parent || st.Roadmap.Source != binding.Source) {
				return fmt.Errorf("%w: issue #%d binding conflicts with its stable roadmap identity", ErrClaimFence, n)
			}
		} else {
			creation := ps.RoadmapCreations[binding.Source+":"+binding.Key]
			if creation.Issue != n || creation.Dispatching || journal.Snapshots[n] != "" {
				return fmt.Errorf("%w: issue #%d binding has no matching sibling creation under parent #%d", ErrClaimFence, n, parent)
			}
		}
		if binding.Parent != parent || binding.Issue != n || binding.Publication != token || binding.Commit != ps.RoadmapPublication.Commit || binding.Path != ps.RoadmapPublication.Path || st.RoadmapPending != token {
			return fmt.Errorf("%w: issue #%d binding does not match the reserved revision", ErrClaimFence, n)
		}
		candidate := &IssueState{Roadmap: binding}
		if _, err := m.ResolveWorkUnit(ctx, candidate, &tracker.Issue{Number: n}); err != nil {
			return err
		}
	}
	if st.RoadmapPending != "" && st.RoadmapPending != token {
		return fmt.Errorf("%w: issue #%d has another pending revision", ErrClaimFence, n)
	}
	liveParent, err := m.tracker.GetIssue(ctx, parent)
	if err != nil {
		return err
	}
	if !liveParent.IsParent() || liveParent.State != "open" || RoadmapIssueSnapshot(liveParent, 0) != ps.RoadmapPublication.Snapshots[parent] {
		return fmt.Errorf("%w: parent #%d changed; review the reserved publication", ErrClaimFence, parent)
	}
	actualParent, err := m.tracker.ParentIssueNumber(ctx, n)
	if err != nil {
		return err
	}
	issue, err := m.tracker.GetIssue(ctx, n)
	if err != nil {
		return err
	}
	if err := RoadmapDraftAdmission(n, st, issue, m.security.ReadyLabel); err != nil {
		return err
	}
	if (binding != nil && actualParent != parent) || (actualParent != 0 && actualParent != parent) || (snapshot != "" && RoadmapIssueSnapshot(issue, actualParent) != snapshot) {
		return fmt.Errorf("%w: issue #%d or its parent link changed; run a fresh preview", ErrClaimFence, n)
	}
	st.RoadmapPending = token
	if binding != nil {
		st.RoadmapPending = ""
		st.Roadmap = binding
	}
	return m.roadmapCAS(ctx, n, rev, st)
}

// SaveRoadmapCreation reserves a create request or records its outcome. The
// expected parent revision serializes the dispatch transition across publishers.
func (m *Manager) SaveRoadmapCreation(ctx context.Context, parent int, rev, key, token string, next RoadmapCreation) error {
	if m.gateway != nil || m.token(parent) != "" {
		return ErrClaimFence
	}
	if err := m.tracker.Authorize(ctx, "create-parent"); err != nil {
		return err
	}
	if err := m.checkArchiveAdmission(ctx, parent); err != nil {
		return err
	}
	st, current, err := m.RoadmapState(ctx, parent)
	if err != nil {
		return err
	}
	if current != rev {
		return fmt.Errorf("%w: parent #%d creation reservation changed; retry", ErrClaimFence, parent)
	}
	if st == nil {
		st = emptyRoadmapState(parent)
	}
	if st.Cleanup != nil || st.Decomposition != nil || st.Lease.ClaimID != "" || st.ApprovedBy != "" {
		return ErrClaimFence
	}
	j := st.RoadmapPublication
	if token != "" && (j == nil || !j.Started || j.Complete || j.Preview != token) ||
		token == "" && j != nil && !j.Complete {
		return fmt.Errorf("%w: parent #%d has a different publication state; reload the roadmap preview", ErrClaimFence, parent)
	}
	liveParent, err := m.tracker.GetIssue(ctx, parent)
	if err != nil {
		return err
	}
	if liveParent.Number != parent || liveParent.State != "open" || !liveParent.IsParent() {
		return fmt.Errorf("%w: issue #%d is no longer the open roadmap parent", ErrClaimFence, parent)
	}
	if token != "" && RoadmapIssueSnapshot(liveParent, 0) != j.Snapshots[parent] {
		return fmt.Errorf("%w: parent #%d changed while publishing a sibling", ErrClaimFence, parent)
	}

	if st.RoadmapCreations == nil {
		st.RoadmapCreations = map[string]RoadmapCreation{}
	}
	prior, exists := st.RoadmapCreations[key]
	valid := (!exists || !prior.Dispatching && prior.Issue == 0 && next.Title == prior.Title && next.Body == prior.Body) && next.Dispatching && next.Issue == 0 ||
		exists && prior.Dispatching && prior.Issue == 0 && next.Title == prior.Title && next.Body == prior.Body && !next.Dispatching
	if !valid {
		return fmt.Errorf("%w: parent #%d child reservation is already recorded", ErrClaimFence, parent)
	}
	if next.Issue > 0 {
		issue, err := m.tracker.GetIssue(ctx, next.Issue)
		if err != nil {
			return err
		}
		if issue.Title != next.Title || issue.Body != next.Body {
			return fmt.Errorf("issue #%d differs from the recorded creation under parent #%d", next.Issue, parent)
		}
		child, _, err := m.RoadmapState(ctx, next.Issue)
		if err != nil {
			return err
		}
		if err := RoadmapDraftAdmission(next.Issue, child, issue, m.security.ReadyLabel); err != nil {
			return err
		}
		linked, err := m.tracker.ParentIssueNumber(ctx, next.Issue)
		if err != nil {
			return err
		}
		if linked != 0 && linked != parent {
			return fmt.Errorf("issue #%d belongs to conflicting parent #%d", next.Issue, linked)
		}
	}
	st.RoadmapCreations[key] = next
	return m.roadmapCAS(ctx, parent, rev, st)
}
