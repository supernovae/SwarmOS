package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/validation"
	"github.com/supernovae/swarmos/internal/workflow"
	"github.com/supernovae/swarmos/internal/workspace"
)

type stoppedAt struct {
	LastCompletedRole  string     `json:"last_completed_role,omitempty"`
	CompletedAt        *time.Time `json:"completed_at,omitempty"`
	NextMissingRole    string     `json:"next_missing_role"`
	TesterStatus       string     `json:"tester_status"`
	ClaimStatus        string     `json:"claim_status"`
	ExpiresAt          time.Time  `json:"expires_at"`
	FreshClaimRequired bool       `json:"fresh_claim_required"`
}

func recordedStop(st *lease.IssueState, now time.Time) *stoppedAt {
	p := &stoppedAt{NextMissingRole: "developer", TesterStatus: "not run", ClaimStatus: st.Lease.Status, ExpiresAt: st.Lease.ExpiresAt}
	if p.ClaimStatus == "active" && !p.ExpiresAt.After(now) {
		p.ClaimStatus = "expired"
	}
	p.FreshClaimRequired = p.ClaimStatus != "active" && p.ClaimStatus != "completed"
	if a := workflow.RecordedImplementation(st); a != nil {
		p.LastCompletedRole, p.NextMissingRole = "developer", "tester"
		if !a.CreatedAt.IsZero() {
			at := a.CreatedAt
			p.CompletedAt = &at
		}
	}
	for i := len(st.Artifacts) - 1; i >= 0; i-- {
		a := st.Artifacts[i]
		if a.Type != contract.ArtifactValidation {
			continue
		}
		md := a.Metadata
		if md["validation_trusted_origin"] == "coordinator" && md["validation_trusted_owner"] == st.Lease.Owner && md["validation_trusted_claim"] == st.Lease.ClaimID && st.Lease.ClaimID != "" && md["head_sha"] == st.HeadSHA && md["base_sha"] == st.BaseSHA {
			p.TesterStatus = "recorded"
			if a.Verdict == "FAIL" {
				p.TesterStatus = "failed"
			}
			if a.Verdict == "PASS" {
				p.LastCompletedRole, p.NextMissingRole, p.CompletedAt = "tester", "", nil
				if !a.CreatedAt.IsZero() {
					at := a.CreatedAt
					p.CompletedAt = &at
				}
			}
		}
		break
	}
	for _, run := range lease.RoleRuns(st) {
		if run.Role == "tester" && p.TesterStatus == "not run" {
			p.TesterStatus = "attempted"
		}
	}
	return p
}

type issueStatus struct {
	RoadmapDraft    *lease.RoadmapDraftStatus  `json:"roadmap_draft,omitempty"`
	KnownGaps       []validation.AcceptanceGap `json:"known_gaps,omitempty"`
	StoppedAt       *stoppedAt                 `json:"stopped_at,omitempty"`
	NextAction      *NextAction                `json:"next_action,omitempty"`
	Readiness       *validation.Readiness      `json:"readiness,omitempty"`
	Decomposition   *lease.DecompositionStatus `json:"decomposition,omitempty"`
	humanPlanAction *NextAction
	PlanReview      *planReviewDisplay `json:"plan_review,omitempty"`
	ClaimBudget     *lease.ClaimBudget `json:"claim_budget,omitempty"`
	// Set for a fork-mode claim whose upstream coordinator predates budgets.
	ClaimBudgetUnavailable bool                        `json:"claim_budget_unavailable,omitempty"`
	PlanReplanLimit        *int                        `json:"plan_replan_limit,omitempty"`
	Checkpoint             *workspace.CheckpointState  `json:"checkpoint,omitempty"`
	CheckpointScope        *checkpointScope            `json:"checkpoint_scope,omitempty"`
	Repository             string                      `json:"repository"`
	Issue                  *tracker.Issue              `json:"issue"`
	State                  *lease.IssueState           `json:"state"`
	Provenance             []contract.RoleAttestation  `json:"provenance"`
	RoleRuns               []contract.RoleRunTelemetry `json:"role_runs"`
	// Repair is the trusted summary of a failed validation, read from the
	// recorded validation artifact; status never reruns checks.
	Repair *validation.RepairSummary `json:"repair,omitempty"`
}

// writeRoleRuns prints the compact per-run telemetry table shared with pr status.
func writeRoleRuns(w io.Writer, runs []contract.RoleRunTelemetry) {
	if len(runs) == 0 {
		fmt.Fprintln(w, "Role runs: none recorded")
		return
	}
	fmt.Fprintln(w, "Role runs:")
	fmt.Fprint(w, lease.RoleRunTable(runs))
}

func newStatusCmd(options *RootOptions) *cobra.Command {
	var all, asJSON bool
	cmd := &cobra.Command{Use: "status [<issue-number>]", Short: "Inspect authoritative task approvals, claims, artifacts, and submissions", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		defer func() { reportJSONFailure(cmd, asJSON, "status", runErr) }()
		if all && len(args) != 0 {
			return fmt.Errorf("--all and an issue number are mutually exclusive")
		}
		var issueNumber int
		if len(args) != 0 {
			var err error
			issueNumber, err = parseNumberArg(args[0], "issue")
			if err != nil {
				return err
			}
		}
		targets, err := options.resolveTargets(all)
		if err != nil {
			return err
		}
		entries := make([]issueStatus, 0)
		for _, target := range targets {
			tr, manager, _, err := options.resolveTargetLeaseManager(cmd, target)
			if err != nil {
				return err
			}
			var issues []*tracker.Issue
			if issueNumber != 0 {
				issue, err := tr.GetIssue(cmd.Context(), issueNumber)
				if err != nil {
					return err
				}
				issues = []*tracker.Issue{issue}
			} else {
				issues, err = tr.ListIssues(cmd.Context(), tracker.IssueFilter{State: "open"})
				if err != nil {
					return err
				}
			}
			for _, issue := range issues {
				state, err := manager.GetCurrentState(cmd.Context(), issue.Number)
				if err != nil && !errors.Is(err, coordination.ErrNotFound) {
					return fmt.Errorf("read %s #%d state: %w", target.Repo, issue.Number, err)
				}
				provenance := make([]contract.RoleAttestation, 0)
				if state != nil {
					provenance = append(provenance, state.Attestations...)
				}
				entry := issueStatus{PlanReplanLimit: new(int), Repository: target.Repo, Issue: issue, State: state, Provenance: provenance, RoleRuns: lease.RoleRuns(state)}
				entry.RoadmapDraft, err = manager.InspectRoadmapDraft(cmd.Context(), state, issue)
				if err != nil {
					return err
				}
				if draft := entry.RoadmapDraft; draft != nil {
					entry.PlanReplanLimit = nil
					if draft.Kind == lease.RoadmapNeedsApproval && !options.Fork {
						selected := *options
						selected.Repo, selected.RepoRoot = target.Repo, target.Path
						entry.NextAction = (stopContext{opts: &selected}).taskApproval(issue.Number)
					}
					entries = append(entries, entry)
					continue
				}
				wu, parseErr := manager.ResolveWorkUnit(cmd.Context(), state, issue)
				if parseErr == nil {
					r := lease.RecordedReadiness(state, wu.Acceptance)
					entry.Readiness = &r
					entry.KnownGaps = lease.KnownGaps(state, wu)
				} else {
					if issueNumber != 0 && state != nil && (state.Roadmap != nil || state.RoadmapPending != "") {
						return parseErr
					}
					wu = nil
				}
				if issueNumber != 0 && state != nil && state.Branch != "" {
					remote := manager.UpstreamRemote()
					if options.Fork {
						remote = options.effectiveForkRemote()
					}
					observed := workspace.InspectCheckpoint(cmd.Context(), target.Path, remote, issueNumber, state.Branch, state.HeadSHA)
					entry.Checkpoint = &observed
				}
				baseUnavailable := false
				if issueNumber != 0 && state != nil && hasGitLedger(manager.Store()) {
					ctx := cmd.Context()
					baseUnavailable = state.BaseSHA != "" && !verifyCheckpointCommit(ctx, target.Path, state.BaseSHA)
					if err := ctx.Err(); err != nil {
						return err
					}
					scope := observeCheckpointScope(ctx, target.Path, state, entry.Checkpoint, wu, baseUnavailable)
					entry.CheckpointScope = &scope
					if baseUnavailable {
						entry.PlanReplanLimit = nil
					}
				}
				if state != nil {
					if state.EffectiveGate == contract.GateHuman && parseErr != nil {
						return parseErr
					}
					entry.Decomposition = manager.InspectDecomposition(cmd.Context(), state)
					entry.Repair = validation.RepairFromArtifact(state.Artifacts, state.BaseSHA)
					if !options.Fork && parseErr == nil {
						entry.StoppedAt = recordedStop(state, options.now())
					}
				}
				if state != nil && !baseUnavailable {
					if state.EffectiveGate == contract.GateHuman {
						cfg, err := harness.LoadConfigAtContext(cmd.Context(), target.Path, state.BaseSHA)
						if err != nil {
							return err
						}
						if needsHumanPlanDecision(state, wu, cfg) {
							selected := *options
							selected.Repo, selected.RepoRoot = target.Repo, target.Path
							entry.humanPlanAction = (stopContext{opts: &selected}).planApproval(issue.Number)
						}
					}
					entry.ClaimBudget, err = manager.BudgetContext(cmd.Context(), state)
					if err != nil {
						return err
					}
					entry.ClaimBudgetUnavailable = entry.ClaimBudget == nil && manager.HasWorkerGateway() && !state.Lease.ClaimedAt.IsZero()
					displayOpts := *options
					displayOpts.RepoRoot = target.Path
					entry.PlanReview = directPlanReviewDisplayContext(cmd.Context(), &displayOpts, state)
					if entry.PlanReview != nil {
						copyState := *state
						copyState.Lease.NextPhase = entry.PlanReview.NextPhase
						entry.State = &copyState
					}
					limit, err := manager.PlanReplanLimitContext(cmd.Context(), state)
					if err != nil {
						return err
					}
					entry.PlanReplanLimit = &limit
				}
				if !options.Fork && state != nil && !baseUnavailable && parseErr == nil {
					cfg, cfgErr := harness.LoadConfigAtContext(cmd.Context(), target.Path, state.BaseSHA)
					if cfgErr != nil {
						return cfgErr
					}
					owner, ownerErr := tr.CurrentUser(cmd.Context())
					if ownerErr != nil {
						return ownerErr
					}
					token, tokenErr := lease.LoadClaimToken(target.Path, issue.Number)
					if tokenErr != nil && !os.IsNotExist(tokenErr) {
						return tokenErr
					}
					selected := *options
					selected.Repo, selected.RepoRoot = target.Repo, target.Path
					c := stopContext{opts: &selected, resource: "issue", number: issue.Number}
					now := options.now()
					var repairAction *NextAction
					if issueNumber != 0 && manager.SupportsRepairCompletion() {
						receipt, receiptErr := manager.InspectCheckpointCompletion(cmd.Context(), issue.Number)
						repairAction = c.pendingRepairAction(state, receipt, receiptErr, owner, token, now)
					}
					entry.NextAction = c.statusAction(state, wu, cfg, entry.humanPlanAction, entry.Readiness, owner, token, now, repairAction)
				}
				entries = append(entries, entry)
			}
		}
		if asJSON {
			return writeJSON(cmd, map[string]any{"kind": "status", "issues": entries})
		}
		for _, entry := range entries {
			if entry.State == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "%s #%d draft/unapproved: %s\n", entry.Repository, entry.Issue.Number, entry.Issue.Title)
				continue
			}
			if draft := entry.RoadmapDraft; draft != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "%s #%d %s\n", entry.Repository, entry.Issue.Number, draft.Reason)
				if b := draft.Binding; b != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "  Roadmap %s @ %s, parent #%d, WorkUnit %s\n", b.Path, b.Commit, b.Parent, b.Digest)
				}
				if entry.NextAction != nil {
					fmt.Fprintln(cmd.OutOrStdout(), strings.TrimPrefix(renderNextAction(entry.NextAction), "\n"))
				}
				continue
			}
			if d := entry.Decomposition; d != nil {
				fmt.Fprintln(cmd.OutOrStdout(), "Decomposition:")
				for _, c := range d.Children {
					fmt.Fprintf(cmd.OutOrStdout(), "  #%d %s: %s %s\n", c.Number, c.Title, c.State, c.Reason)
				}
				if d.AllMerged {
					fmt.Fprintln(cmd.OutOrStdout(), "All children merged; reconcile parent to complete.")
				} else if d.Next > 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "Next child #%d: %s\n", d.Next, d.NextState)
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "No child currently workable; inspect blockers above.")
				}
			}
			if entry.Readiness != nil {
				fmt.Fprint(cmd.OutOrStdout(), entry.Readiness.Text())
				fmt.Fprint(cmd.OutOrStdout(), lease.KnownGapsText(entry.KnownGaps))
			}
			if p := entry.StoppedAt; p != nil {
				completion := "no trusted completion recorded"
				if p.LastCompletedRole != "" {
					at := "unknown time"
					if p.CompletedAt != nil {
						at = p.CompletedAt.Format(time.RFC3339)
					}
					completion = p.LastCompletedRole + " completed at " + at
				}
				fresh := ""
				if p.FreshClaimRequired {
					fresh = "; will be replaced by a fresh claim"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Stopped at: %s; tester %s; claim %s at %s%s\n", completion, p.TesterStatus, p.ClaimStatus, p.ExpiresAt.Format(time.RFC3339), fresh)
			}
			if entry.NextAction != nil {
				fmt.Fprintln(cmd.OutOrStdout(), strings.TrimPrefix(renderNextAction(entry.NextAction), "\n"))
			}
			state := entry.State
			if b := entry.ClaimBudget; b != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Claim budget: %d renewals used, %d remaining; total allowance left=%s deadline=%s; available=%s current expiry=%s (active=%t)\n", b.RenewalsUsed, b.RenewalsRemaining, b.Remaining, b.Deadline.Format(time.RFC3339), b.Available, state.Lease.ExpiresAt.Format(time.RFC3339), b.Active)
			} else if entry.ClaimBudgetUnavailable {
				fmt.Fprintln(cmd.OutOrStdout(), "claim budget: unavailable from upstream coordinator")
			}
			if o := state.PROutcome; o != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "PR outcome: %s (merge=%s)\n", o.Status, o.MergeCommitSHA)
			}
			if entry.PlanReplanLimit != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Automatic plan retries: %d/%d\n", state.PlanReplanCount, *entry.PlanReplanLimit)
			}
			d := entry.PlanReview
			if d != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Plan review round: %d; operator decision needed: %t\n", d.Round, d.OperatorDecision)
			}
			if state.NextPhaseReason != "" && (d == nil || !d.OperatorDecision) {
				fmt.Fprintf(cmd.OutOrStdout(), "Next phase: %s (%s)\n", state.Lease.NextPhase, state.NextPhaseReason)
			} else if d != nil && d.NextPhase != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Next phase: %s\n", d.NextPhase)
			}
			if entry.humanPlanAction != nil {
				if entry.NextAction == nil {
					fmt.Fprintln(cmd.OutOrStdout(), "Plan approval required."+renderNextAction(entry.humanPlanAction))
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "Plan approval required.")
				}
			}
			if entry.humanPlanAction == nil && d != nil && len(d.RecoveryCommands) > 0 {
				fmt.Fprintln(cmd.OutOrStdout(), strings.Join(d.RecoveryCommands, "; "))
			}
			status := state.Lease.Status
			if status == "" {
				status = "approved"
			}
			if status == "active" && !state.Lease.ExpiresAt.After(options.now()) {
				status = "expired"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s #%d %s: owner=%s phase=%s gate=%s\n", entry.Repository, entry.Issue.Number, status, state.Lease.Owner, state.Lease.Phase, state.EffectiveGate)
			if issueNumber != 0 {
				fmt.Fprint(cmd.OutOrStdout(), lease.PlanSummary(state, false))
				if entry.Checkpoint != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "Checkpoint: %s\n", entry.Checkpoint.String())
				}
				if entry.CheckpointScope != nil {
					fmt.Fprint(cmd.OutOrStdout(), entry.CheckpointScope.text())
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Base: %s\nTask: %s\nApproved by: %s\n", state.BaseSHA, state.TaskDigest, state.ApprovedBy)
				if reason, ok := lease.SupersededReview(state); ok {
					fmt.Fprintf(cmd.OutOrStdout(), "Plan: %s\n", reason)
					if len(state.ChangedPolicyPaths) > 0 {
						fmt.Fprintf(cmd.OutOrStdout(), "Policy paths: %s\n", strings.Join(state.ChangedPolicyPaths, ", "))
					}

				}
				if fs := state.FreshStart; fs != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "Fresh start: next claim begins on %s at the approved base\n", fs.Branch)
				}
				for _, d := range state.DiscardedCheckpoints {
					fmt.Fprintf(cmd.OutOrStdout(), "Discarded checkpoint: %s (branch %s, base %s) by %s at %s; retained at %s\n", d.HeadSHA, d.Branch, d.BaseSHA, d.DiscardedBy, d.DiscardedAt.Format(time.RFC3339), d.RetentionRef)
				}
				for _, artifact := range state.Artifacts {
					fmt.Fprintf(cmd.OutOrStdout(), "  %s: %s (%s)\n", artifact.Type, artifact.Verdict, artifact.Producer)
					fmt.Fprintf(cmd.OutOrStdout(), "    %s\n", artifact.Summary)
					if artifact.Metadata["operator_steered"] == "true" {
						fmt.Fprintf(cmd.OutOrStdout(), "    Operator-steered: %s messages; SHA-256 %s\n", artifact.Metadata["guidance_count"], artifact.Metadata["guidance_sha256"])
					}
				}
				for _, role := range []string{"planner", "reviewer", "developer", "tester"} {
					fmt.Fprintf(cmd.OutOrStdout(), "  %s production: %s\n", role, lease.RoleProductionSummary(state, role))
				}
				if len(entry.Provenance) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "Provenance: none recorded")
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "Provenance:")
					for _, record := range entry.Provenance {

						value := func(s string) string {
							if s == "" {
								return "-"
							}
							return s
						}
						fmt.Fprintf(cmd.OutOrStdout(), "  %s: Agent: %s; Harness: %s; Version: %s; Model: %s; Sandbox boundary: %s; Artifact type: %s; Artifact SHA-256: %s\n",
							record.Role, value(record.Agent), value(record.Harness), value(record.HarnessVersion), value(record.Model), value(record.Sandbox), value(record.ArtifactType), value(record.ArtifactDigest))
					}
				}
				fmt.Fprint(cmd.OutOrStdout(), validation.RepairStatusText(entry.Repair))
				writeRoleRuns(cmd.OutOrStdout(), entry.RoleRuns)
				if state.PRNumber != 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "PR #%d: %s\n", state.PRNumber, state.PRURL)
				}
			}
		}
		if len(entries) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No open tasks.")
		}
		return nil
	}}
	cmd.Flags().BoolVar(&all, "all", false, "Inspect all registered repositories")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit structured authoritative status")
	return cmd
}

func observeCheckpointScope(ctx context.Context, root string, state *lease.IssueState, observed *workspace.CheckpointState, unit *contract.WorkUnit, baseUnavailable bool) checkpointScope {
	unavailable := func(reason string) checkpointScope {
		return unavailableCheckpointScope(state.BaseSHA, state.HeadSHA, reason)
	}
	if baseUnavailable {
		return unavailable("approved base commit could not be verified locally")
	}
	if observed == nil || state.HeadSHA == "" {
		return unavailable("no recorded checkpoint to compare")
	}
	if observed.Error != "" || observed.Worktree.Error != "" || observed.LocalBranch.Error != "" || observed.RemoteBranch.Error != "" {
		return unavailable("checkpoint lookup failed")
	}
	if observed.Rebasing {
		return unavailable("checkpoint worktree is rebasing")
	}
	if observed.RemoteBranch.SHA != state.HeadSHA ||
		((!observed.Worktree.Missing || observed.AttachedBranch != "") && observed.Worktree.SHA != state.HeadSHA) ||
		(!observed.LocalBranch.Missing && observed.LocalBranch.SHA != state.HeadSHA) {
		return unavailable("observed heads do not agree with the recorded checkpoint")
	}
	if unit == nil || state.TaskDigest != contract.DigestWorkUnit(unit) {
		return unavailable("current WorkUnit does not match the approved task")
	}
	cfg, err := harness.LoadConfigAtContext(ctx, root, state.BaseSHA)
	if err != nil || !lease.TaskApprovalCurrent(state, unit, cfg) {
		return unavailable("approved task policy could not be verified")
	}
	return compareCheckpointScope(ctx, root, state.BaseSHA, state.HeadSHA, unit.ExpectedWrites)
}

func hasGitLedger(store coordination.Store) bool {
	switch store.(type) {
	case *coordination.GitStore, *coordination.ForkIndexedStore:
		return true
	default:
		return false
	}
}
