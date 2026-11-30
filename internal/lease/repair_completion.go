package lease

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/progress"
	"github.com/supernovae/swarmos/internal/workspace"
)

type repairCompletionBinding struct {
	Reservation RetryReservation
	Key         string
	Count       int
}

// SupportsRepairCompletion limits settlement to direct GitHub-backed Git publication.
func (m *Manager) SupportsRepairCompletion() bool {
	_, publishes := m.store.(coordination.PublishingStore)
	_, expected := m.store.(coordination.ExpectedCheckpointPublishingStore)
	return m.gateway == nil && m.tracker != nil && strings.HasPrefix(m.tracker.BackendName(), "github (") && publishes && expected
}

// RepairSelector returns the authenticated selector for a reserved repair, if any.
func (c *CheckpointCompletion) RepairSelector() string {
	if c == nil || c.Repair == nil {
		return ""
	}
	return c.receiptID
}

// MatchesRepair checks the binding against state for read-only status guidance.
func (c *CheckpointCompletion) MatchesRepair(st *IssueState) bool {
	if c.RepairSelector() == "" || !repairState(st) || c.Claim != st.Lease.ClaimID || c.Owner != st.Lease.Owner ||
		c.Branch != st.Branch || c.Approval != completionApproval(st) {
		return false
	}
	if st.HeadSHA == c.Candidate {
		return c.matchesSettledRepair(settledRepairCompletion(st, c.receiptID))
	}
	return completionPredecessorMatches(st, c) && c.Repair.matches(st)
}

func repairState(st *IssueState) bool {
	return directIssue(st) && st.HeadSHA != "" && st.Branch != "" && st.PRURL == "" &&
		st.PROutcome == nil && st.SubmittedHeadSHA == "" && st.Cleanup == nil && st.DroppedCheckpoint == nil
}

func (b *repairCompletionBinding) matches(st *IssueState) bool {
	r := st.RepairRetryReservation
	return r != nil && *r == b.Reservation && r.ID != "" && r.ClaimID == st.Lease.ClaimID &&
		r.Binding == retryBinding(st) && b.Count > 0 && b.Count == st.ValidationRepairCount &&
		b.Key == st.ValidationRepairKey && b.Key == validationRepairKey(st)
}

// SaveRepairCompletion uses the last admitted snapshot. Live state is read
// again only after the receipt has reached private durable storage.
func (m *Manager) SaveRepairCompletion(ctx context.Context, st *IssueState, n int, owner, reservationID, candidate, report string, art contract.Artifact) (_ string, resultErr error) {
	defer func() { resultErr = completionPublicError(resultErr) }()
	if !m.SupportsRepairCompletion() || !repairState(st) || st.Lease.IssueNumber != n ||
		st.RepairRetryReservation == nil || st.RepairRetryReservation.ID != reservationID {
		return "", ErrClaimFence
	}
	if err := m.checkClaimFence(n, owner, st); err != nil {
		return "", err
	}
	b := &repairCompletionBinding{*st.RepairRetryReservation, st.ValidationRepairKey, st.ValidationRepairCount}
	if !b.matches(st) {
		return "", ErrClaimFence
	}
	return m.saveCheckpointCompletion(ctx, st, n, owner, st.HeadSHA, candidate, art, b, report)
}

const repairMetadata = "implementation_trusted_repair_"

func (c *CheckpointCompletion) stampRepair(art *contract.Artifact) {
	md := art.Metadata
	md[repairMetadata+"receipt"] = c.receiptID
	md[repairMetadata+"predecessor"] = c.Predecessor
	md[repairMetadata+"report"] = c.Report
	md[repairMetadata+"approval"] = c.Approval
	md[repairMetadata+"reservation"] = c.Repair.Reservation.ID
	md[repairMetadata+"binding"] = c.Repair.Reservation.Binding
	md[repairMetadata+"key"] = c.Repair.Key
	md[repairMetadata+"count"] = fmt.Sprint(c.Repair.Count)
}

func settledRepairCompletion(st *IssueState, selector string) *CheckpointCompletion {
	if st.RepairRetryReservation != nil || st.ValidationRepairCount <= 0 || st.ValidationRepairKey != validationRepairKey(st) {
		return nil
	}
	for _, art := range st.Artifacts {
		md := art.Metadata
		if art.Type != contract.ArtifactImplementation || md[repairMetadata+"receipt"] != selector {
			continue
		}
		c := &CheckpointCompletion{
			Issue: st.Lease.IssueNumber, Claim: md["implementation_trusted_claim"], Owner: md["implementation_trusted_owner"],
			Predecessor: md[repairMetadata+"predecessor"], Candidate: md["implementation_trusted_head"],
			Tree: md["implementation_trusted_tree"], Branch: md["implementation_trusted_branch"],
			Report: md[repairMetadata+"report"], Approval: md[repairMetadata+"approval"],
			Artifact: art, Bindings: ReviewBindings(st), receiptID: selector,
			Repair: &repairCompletionBinding{
				RetryReservation{ID: md[repairMetadata+"reservation"], ClaimID: md["implementation_trusted_claim"], Binding: md[repairMetadata+"binding"]},
				md[repairMetadata+"key"], st.ValidationRepairCount,
			},
		}
		if c.Repair.Key == st.ValidationRepairKey && md[repairMetadata+"count"] == fmt.Sprint(st.ValidationRepairCount) &&
			isCompletionHex(c.Repair.Reservation.ID, 64) && isCompletionHex(c.Repair.Reservation.Binding, 64) &&
			VerifyTrustedImplementation(st, c.Candidate, c.Tree, c.Branch) == nil {
			return c
		}
	}
	return nil
}

func (c *CheckpointCompletion) matchesSettledRepair(settled *CheckpointCompletion) bool {
	return settled != nil && c.Candidate == settled.Candidate && c.Report == settled.Report && c.Tree == settled.Tree &&
		c.Approval == settled.Approval && c.Predecessor == settled.Predecessor && *c.Repair == *settled.Repair &&
		c.Artifact.Producer == settled.Artifact.Producer && c.Artifact.Body == settled.Artifact.Body
}

// RecoverRepairCompletion settles or confirms exactly one observed repair. A
// failed push permits one retry from a freshly verified predecessor, followed
// by confirmation only if that retry also loses its acknowledgement.
func (m *Manager) RecoverRepairCompletion(ctx context.Context, n int, owner, selector string) (_ *IssueState, resultErr error) {
	defer func() { resultErr = completionPublicError(resultErr) }()
	if !m.SupportsRepairCompletion() || !isCompletionHex(selector, 64) {
		return nil, fmt.Errorf("repair recovery requires direct GitHub issue work and a full receipt SHA-256")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	actor, err := m.tracker.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	if actor == "" || actor != owner {
		return nil, ErrClaimFence
	}

	var prior error
	var published bool
	for attempt := range 3 {
		st, rev, err := m.load(ctx, n)
		if err != nil {
			return nil, errors.Join(prior, err)
		}
		if !repairState(st) {
			return nil, errors.Join(prior, ErrClaimFence)
		}
		c, err := m.InspectCheckpointCompletion(ctx, n)
		if err != nil {
			return nil, errors.Join(prior, err)
		}
		settled := settledRepairCompletion(st, selector)
		pending := c != nil
		if !pending {
			c = settled
		}
		if c.RepairSelector() != selector || c.Owner != owner {
			return nil, errors.Join(prior, ErrClaimFence)
		}
		if err = m.checkCompletion(ctx, st, c); err != nil {
			return nil, errors.Join(prior, err)
		}
		observed := workspace.InspectCheckpoint(ctx, m.repoRoot, m.UpstreamRemote(), n, c.Branch, st.HeadSHA)
		if observed.RemoteBranch.Error != "" || observed.RemoteBranch.Missing {
			return nil, errors.Join(prior, fmt.Errorf("repair checkpoint remote head unavailable"))
		}
		switch {
		case settled != nil:
			if observed.RemoteBranch.SHA != c.Candidate || !c.matchesSettledRepair(settled) {
				return nil, errors.Join(prior, ErrClaimFence)
			}
			// Ensure the ledger remained unchanged across the branch observation.
			latest, latestRev, err := m.load(ctx, n)
			if err != nil {
				return nil, errors.Join(prior, err)
			}
			if latestRev != rev || m.checkClaimFence(n, owner, latest) != nil {
				return nil, errors.Join(prior, ErrClaimFence)
			}
			if published {
				m.project(ctx, n, st)
			}
			if pending {
				if err := m.removeCheckpointCompletion(ctx, c); err != nil {
					return nil, errors.Join(prior, err)
				}
			}
			return st, nil
		case !pending || !completionPredecessorMatches(st, c) || !c.Repair.matches(st) ||
			observed.RemoteBranch.SHA != c.Predecessor:
			return nil, errors.Join(prior, ErrClaimFence)
		case published:
			return nil, fmt.Errorf("%w: acknowledged repair is absent from the ledger", ErrClaimFence)
		case attempt == 2:
			return nil, prior
		}

		if err := m.checkGapPublication(ctx, st, ""); err != nil {
			return nil, errors.Join(prior, err)
		}
		if err := m.prepareRecordedCheckpoint(ctx, st, n, c.Branch, c.Candidate); err != nil {
			return nil, errors.Join(prior, err)
		}
		art := c.Artifact
		art.Metadata = normalizeArtifactMetadata(art)
		if err := m.prepareArtifact(ctx, st, n, art, false, false, true); err != nil {
			return nil, errors.Join(prior, err)
		}
		for i := range st.Artifacts {
			if st.Artifacts[i].Type == contract.ArtifactImplementation {
				c.stampRepair(&st.Artifacts[i])
			}
		}
		// Recheck the exact local evidence and expiry immediately before CAS.
		if err := m.completionEligibility(ctx, st, c); err != nil {
			return nil, errors.Join(prior, err)
		}
		raw, err := marshalCoordinatorState(st)
		if err != nil {
			return nil, errors.Join(prior, err)
		}
		if err := m.denyResume(n); err != nil {
			return nil, errors.Join(prior, err)
		}
		if err := m.checkClaimFence(n, owner, st); err != nil {
			return nil, errors.Join(prior, err)
		}
		store := m.store.(coordination.ExpectedCheckpointPublishingStore)
		end := progress.Begin(ctx, progress.OpCheckpoint, time.Now())
		_, err = store.CompareAndSwapAndPublishExpected(ctx, n, rev, raw, c.Branch, c.Candidate, c.Predecessor)
		end()
		if err == nil {
			published = true
		} else {
			prior = errors.Join(prior, err)
			if !errors.Is(err, coordination.ErrPublicationUnknown) && !errors.Is(err, coordination.ErrConflict) {
				return nil, prior
			}
		}
	}
	return nil, prior
}
