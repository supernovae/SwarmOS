package workflow

import (
	"context"
	"errors"
	"fmt"

	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/workspace"
)

var ErrRepairRecovery = errors.New("developer repair awaiting settlement")

// RepairRecoveryAction supplies the same arguments to execution and status.
func RepairRecoveryAction(n int, selector string, cause error) *IssueRecoveryError {
	action := &IssueRecoveryError{Err: fmt.Errorf("%w: %w", ErrRepairRecovery, cause), IssueNumber: n, Operation: "status"}
	if selector != "" {
		action.Operation = "work"
		action.Arguments = []string{"--phase", "implement", "--recover-repair", selector}
	}
	return action
}

func repairRecoveryError(n int, selector string, cause error) error {
	var stale *lease.CompletionInputsChangedError
	if errors.As(cause, &stale) {
		return cause
	}
	if errors.Is(cause, lease.ErrClaimFence) {
		selector = ""
	}
	return RepairRecoveryAction(n, selector, cause)
}

func (e *Engine) directRepairCompletion(opts WorkOptions) bool {
	return !e.ForkMode && !opts.ForkMode && opts.PRNumber == 0 && e.LeaseManager.SupportsRepairCompletion()
}

func (e *Engine) guardPendingRepair(ctx context.Context, opts WorkOptions) error {
	if !e.directRepairCompletion(opts) {
		return nil
	}
	receipt, err := e.LeaseManager.InspectCheckpointCompletion(ctx, opts.IssueNumber)
	if err != nil {
		return repairRecoveryError(opts.IssueNumber, "", err)
	}
	selector := receipt.RepairSelector()
	if selector == "" {
		return nil
	}
	if opts.ClaimID == "" || opts.ClaimID != receipt.Claim {
		return repairRecoveryError(opts.IssueNumber, "", lease.ErrClaimFence)
	}
	owner, err := e.Tracker.CurrentUser(ctx)
	if err != nil {
		return repairRecoveryError(opts.IssueNumber, "", err)
	}
	if owner == "" || owner != receipt.Owner {
		return repairRecoveryError(opts.IssueNumber, "", lease.ErrClaimFence)
	}
	e.LeaseManager.BindClaim(opts.IssueNumber, opts.ClaimID)
	st, err := e.LeaseManager.CheckClaimState(ctx, opts.IssueNumber, owner)
	if err != nil {
		return repairRecoveryError(opts.IssueNumber, "", err)
	}
	if !receipt.MatchesRepair(st) {
		return repairRecoveryError(opts.IssueNumber, "", lease.ErrClaimFence)
	}
	return repairRecoveryError(opts.IssueNumber, selector, fmt.Errorf("a previous developer repair finished in this checkout"))
}

func (e *Engine) recoverRepair(ctx context.Context, opts WorkOptions) (*WorkResult, error) {
	if !e.directRepairCompletion(opts) || opts.IssueNumber <= 0 ||
		opts.Phase != "implement" || opts.Handoff || opts.PlanCheckpoint || opts.ManualClaim || opts.InspectOnly ||
		opts.ExpectedHead != "" || opts.CandidateHead != "" || opts.RecoverPlanRetry != "" || opts.PRWorktree != "" ||
		opts.AgentName != "" || opts.PlannerAgent != "" || opts.ReviewerAgent != "" || opts.DeveloperAgent != "" ||
		opts.TesterAgent != "" || opts.Gate != "" || opts.Instructions != "" || opts.DeveloperInstructions != "" ||
		opts.PlannerInstructions != "" || opts.ReviewerInstructions != "" || opts.TesterInstructions != "" {
		return nil, fmt.Errorf("--recover-repair requires an explicit direct GitHub issue and --phase implement")
	}
	n := opts.IssueNumber
	if opts.ClaimID == "" {
		return nil, repairRecoveryError(n, "", lease.ErrClaimFence)
	}
	owner := opts.Owner
	if owner == "" {
		var err error
		owner, err = e.Tracker.CurrentUser(ctx)
		if err != nil {
			return nil, repairRecoveryError(n, "", err)
		}
	}
	e.LeaseManager.BindClaim(n, opts.ClaimID)
	st, err := e.LeaseManager.RecoverRepairCompletion(ctx, n, owner, opts.RecoverRepair)
	if err != nil {
		selector := ""
		if receipt, _ := e.LeaseManager.InspectCheckpointCompletion(ctx, n); receipt.RepairSelector() == opts.RecoverRepair {
			selector = opts.RecoverRepair
		}
		return nil, repairRecoveryError(n, selector, err)
	}
	return &WorkResult{
		IssueNumber: n, WorktreePath: workspace.WorktreePath(e.repoRoot, n), BranchName: st.Branch,
		BaseSHA: st.BaseSHA, HeadSHA: st.HeadSHA, State: st, PhaseCompleted: "implement",
	}, nil
}
