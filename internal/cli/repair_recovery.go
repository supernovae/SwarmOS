package cli

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/workflow"
)

func runRepairRecovery(cmd *cobra.Command, root *RootOptions, arg, selector string, asJSON bool) (runErr error) {
	n, err := parseNumberArg(arg, "issue")
	if err != nil {
		return err
	}
	stops := stopContext{opts: root, resource: "issue", number: n}
	defer func() {
		runErr = stops.stop(runErr)
		reportJSONFailureWithReport(cmd, asJSON, "work", runErr, nil)
	}()
	tr, manager, err := root.resolveCheckpointManager(cmd)
	if err != nil {
		return workflow.RepairRecoveryAction(n, "", err)
	}
	if !manager.SupportsRepairCompletion() {
		return fmt.Errorf("--recover-repair requires a direct GitHub issue")
	}
	repo := root.resolveRepoRoot()
	lock, err := lease.LockClaim(repo, n)
	if err != nil {
		return workflow.RepairRecoveryAction(n, "", err)
	}
	defer lease.UnlockClaim(lock)
	token, err := lease.LoadClaimToken(repo, n)
	if errors.Is(err, os.ErrNotExist) {
		err = lease.ErrClaimFence
	}
	if err != nil {
		return workflow.RepairRecoveryAction(n, "", err)
	}
	engine := workflow.NewEngineWithManagerOptions(repo, tr, manager, nil, false, "", root.engineOptions())
	result, err := engine.ExecuteWork(cmd.Context(), workflow.WorkOptions{
		IssueNumber: n, RepoRoot: repo, ClaimID: token, Phase: "implement", RecoverRepair: selector,
	})
	if err != nil {
		return err
	}
	next := &NextAction{Reason: "tester_retry_available", Argv: stops.argv(false, "issue", "work", arg, "--phase", "test")}
	if asJSON {
		return writeJSON(cmd, map[string]any{"kind": "repair-recovery", "status": result.Outcome(), "result": result, "next_action": next})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Issue #%d developer repair settled.%s\n", n, renderNextAction(next))
	return nil
}

func (c stopContext) pendingRepairAction(st *lease.IssueState, receipt *lease.CheckpointCompletion, err error, owner, token string, now time.Time) *NextAction {
	if err != nil {
		return c.classify(workflow.RepairRecoveryAction(c.number, "", err))
	}
	selector := receipt.RepairSelector()
	if selector == "" {
		return nil
	}
	if (st.Lease.ClaimID != "" && st.Lease.ClaimID != receipt.Claim) || st.Lease.Status == "released" || st.Lease.Status == "revoked" {
		return &NextAction{Reason: ReasonCompletionInputsChanged, HumanRequired: true,
			Argv: c.pathFreeArgv("issue", "archive-completion", strconv.Itoa(c.number), "--expected-receipt", selector)}
	}
	if receipt.MatchesRepair(st) && st.Lease.Status == "active" && st.Lease.ExpiresAt.After(now) && owner == receipt.Owner && token == receipt.Claim {
		return c.classify(workflow.RepairRecoveryAction(c.number, selector, workflow.ErrRepairRecovery))
	}
	return c.classify(workflow.RepairRecoveryAction(c.number, "", lease.ErrClaimFence))
}
