package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/registry"
	"github.com/supernovae/swarmos/internal/sandbox"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/validation"
	"github.com/supernovae/swarmos/internal/workflow"
)

func newWorkCmd(rootOpts *RootOptions) *cobra.Command {
	var agentName, plannerAgent, reviewerAgent, developerAgent, testerAgent, phase, gate, instructions string
	var roleInstructions workflow.WorkOptions
	var headless, handoff, nextReady, allRepos, jsonOutput, dryRun bool
	var progressOutput, planCheckpoint bool
	var expectedHead, candidateHead, recoverPlanRetry, recoverRepair string
	var outputFormat string
	cmd := &cobra.Command{
		Use:   "work [<issue-number>]",
		Short: "Run an approved task through planning, review, and implementation",
		Args:  cobra.MaximumNArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if outputFormat != "json" && outputFormat != "text" {
				return fmt.Errorf("--format must be json or text")
			}
			if cmd.Flags().Changed("format") && !dryRun {
				return fmt.Errorf("--format requires --dry-run")
			}
			if jsonOutput && outputFormat == "text" {
				return fmt.Errorf("--json conflicts with --format=text")
			}
			if cmd.Flags().Changed("recover-repair") {
				if phase != "implement" || len(args) != 1 || nextReady || allRepos || handoff || rootOpts.Fork || dryRun ||
					cmd.Flags().Changed("recover-plan-retry") || cmd.Flags().Changed("plan-checkpoint") ||
					cmd.Flags().Changed("expected-head") || cmd.Flags().Changed("candidate-head") ||
					agentName != "" || plannerAgent != "" || reviewerAgent != "" || developerAgent != "" || testerAgent != "" || gate != "" ||
					instructions != "" || roleInstructions.DeveloperInstructions != "" || roleInstructions.TesterInstructions != "" ||
					roleInstructions.PlannerInstructions != "" || roleInstructions.ReviewerInstructions != "" {
					return fmt.Errorf("--recover-repair requires an explicit direct issue and --phase implement without role overrides")
				}
				if len(recoverRepair) != 64 || strings.Trim(recoverRepair, "0123456789abcdef") != "" {
					return fmt.Errorf("--recover-repair requires a full receipt SHA-256")
				}
			}
			if cmd.Flags().Changed("recover-plan-retry") {
				if recoverPlanRetry == "" || phase != "plan" || len(args) != 1 || nextReady || allRepos || handoff || rootOpts.Fork || dryRun || planCheckpoint || expectedHead != "" || candidateHead != "" {
					return fmt.Errorf("--recover-plan-retry requires an explicit direct issue and --phase plan")
				}
			}
			if planCheckpoint || expectedHead != "" || candidateHead != "" {
				if !planCheckpoint || phase != "plan" || len(args) != 1 || nextReady || allRepos || handoff || rootOpts.Fork || expectedHead == "" || candidateHead == "" {
					return fmt.Errorf("--plan-checkpoint requires an explicit issue, --phase plan, --expected-head and --candidate-head; fork, next, all and handoff are unavailable")
				}
			}
			if len(args) > 0 && nextReady {
				return fmt.Errorf("<issue-number> and --next are mutually exclusive")
			}
			if len(args) == 0 && !nextReady {
				return fmt.Errorf("issue number is required (or pass --next)")
			}
			if allRepos && !nextReady {
				return fmt.Errorf("--all requires --next")
			}
			if phase == "test" && nextReady && !dryRun {
				return fmt.Errorf("--phase test requires an explicit issue number")
			}
			if phase == "test" && rootOpts.Fork {
				return fmt.Errorf("--phase test is unavailable in fork mode")
			}
			if err := contract.ValidateWorkPhase(phase); err != nil {
				return fmt.Errorf("invalid --phase: %w", err)
			}
			if err := contract.ValidateGate(contract.GateMode(gate)); err != nil {
				return fmt.Errorf("invalid --gate: %w", err)
			}
			if dryRun && nextReady {
				return fmt.Errorf("--dry-run requires an explicit issue number")
			}
			if handoff && phase != "plan" && phase != "review" {
				return fmt.Errorf("--handoff requires --phase plan or --phase review")
			}
			if jsonOutput && !headless && recoverPlanRetry == "" && recoverRepair == "" {
				return fmt.Errorf("--json requires headless execution")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			if recoverRepair != "" {
				return runRepairRecovery(cmd, rootOpts, args[0], recoverRepair, jsonOutput)
			}
			if recoverPlanRetry != "" {
				return runPlanRetryRecovery(cmd, rootOpts, args[0], recoverPlanRetry, jsonOutput)
			}
			if planCheckpoint {
				return runCheckpointPlan(cmd, rootOpts, args[0], workflow.WorkOptions{Version: Version, PlanCheckpoint: true, ExpectedHead: expectedHead, CandidateHead: candidateHead, Phase: phase, PlannerAgent: plannerAgent, AgentName: agentName, Instructions: instructions, PlannerInstructions: roleInstructions.PlannerInstructions, Gate: contract.GateMode(gate)}, dryRun, jsonOutput, progressOutput)
			}
			var failedReport *validation.ValidationReport
			defer func() { reportJSONFailureWithReport(cmd, jsonOutput, "work", runErr, failedReport) }()
			guidanceOpts := *rootOpts
			stops := stopContext{opts: &guidanceOpts, resource: "issue"}
			defer func() {
				if !dryRun {
					runErr = stops.stop(runErr)
				}
			}()
			opts := workflow.WorkOptions{Version: Version,
				IssueContinuation: phase == "all" && !rootOpts.Fork, RequestedPhase: phase,
				OnBaseChange: baseChangePrinter(progressWriter(cmd)),
				AgentName:    agentName, PlannerAgent: plannerAgent, ReviewerAgent: reviewerAgent,
				DeveloperAgent: developerAgent, TesterAgent: testerAgent, Phase: phase,
				DeveloperInstructions: roleInstructions.DeveloperInstructions, TesterInstructions: roleInstructions.TesterInstructions, PlannerInstructions: roleInstructions.PlannerInstructions, ReviewerInstructions: roleInstructions.ReviewerInstructions,
				Instructions: instructions, Gate: contract.GateMode(gate), Headless: headless, Handoff: handoff,
				ForkMode: rootOpts.Fork, ForkRemote: rootOpts.effectiveForkRemote(),
			}
			if progressOutput && !dryRun {
				printer := workProgressPrinter(progressWriter(cmd))
				opts.SetupProgress = rootOpts.newProgressReporter(cmd.Context(), printer)
				defer opts.SetupProgress.Close()
				if headless {
					opts.OnProgress = printer
				}
			}
			var tr tracker.Tracker
			var mgr *lease.Manager
			var cfg *contract.SwarmConfig
			var err error
			var skipped []skippedIssue
			var selection *overlapSelection
			if nextReady {
				pulled, err := pullNextReadyIssue(cmd.Context(), cmd, rootOpts, allRepos, opts, 0)
				if err != nil {
					return err
				}
				skipped = pulled.SkippedIssues
				selection = pulled.Overlap
				opts.IssueNumber, opts.RepoRoot, opts.Phase, opts.ClaimID = pulled.Issue.Number, pulled.RepoRoot, pulled.TargetPhase, pulled.State.Lease.ClaimID
				if opts.IssueContinuation {
					opts.Phase = opts.RequestedPhase
				}
				guidanceOpts.Repo, guidanceOpts.RepoRoot = pulled.Repo, pulled.RepoRoot
				tr, mgr, cfg, err = rootOpts.resolveTargetLeaseManager(cmd, registry.RepoEntry{Repo: pulled.Repo, Path: pulled.RepoRoot, Backend: pulled.Backend})
				if err != nil {
					return err
				}
			} else {
				opts.IssueNumber, err = parseNumberArg(args[0], "issue")
				if err != nil {
					return err
				}
				opts.RepoRoot = rootOpts.resolveRepoRoot()
				tr, mgr, cfg, err = rootOpts.resolveLeaseManager(cmd)
				if err != nil {
					return err
				}
			}
			opts.AssessPromptScaffold = !nextReady
			opts.OnPromptScaffoldAdvisory = func(report *workflow.PromptScaffoldReport) {
				fmt.Fprintln(cmd.ErrOrStderr(), "Warning: Prompt scaffold needs attention")
				writePromptScaffoldReport(cmd.ErrOrStderr(), report)
			}
			opts.CompareRoleRouting = true
			opts.OnRoleRoutingDrift = func(comparison *workflow.RoleRoutingComparison) {
				fmt.Fprint(cmd.ErrOrStderr(), "Warning: ")
				writeRoleRoutingComparison(cmd.ErrOrStderr(), comparison)
			}
			stops.number = opts.IssueNumber
			engine := workflow.NewEngineWithManagerOptions(opts.RepoRoot, tr, mgr, cfg, rootOpts.Fork, rootOpts.effectiveForkRemote(), rootOpts.engineOptions())
			if !dryRun {
				lock, err := lease.LockClaim(opts.RepoRoot, opts.IssueNumber)
				if err != nil {
					return err
				}
				defer lease.UnlockClaim(lock)
				var pendingRepair bool
				if !rootOpts.Fork && mgr.SupportsRepairCompletion() {
					receipt, inspectErr := mgr.InspectCheckpointCompletion(cmd.Context(), opts.IssueNumber)
					if inspectErr != nil {
						return workflow.RepairRecoveryAction(opts.IssueNumber, "", inspectErr)
					}
					pendingRepair = receipt.RepairSelector() != ""
				}
				if opts.ClaimID == "" {
					claimID, tokenErr := lease.LoadClaimToken(opts.RepoRoot, opts.IssueNumber)
					if tokenErr == nil && pendingRepair {
						opts.ClaimID = claimID
					} else if tokenErr == nil {
						state, err := engine.LeaseManager.GetCurrentState(cmd.Context(), opts.IssueNumber)
						if err != nil {
							return err
						}
						if state.Lease.Status == "active" && state.Lease.ExpiresAt.After(rootOpts.now()) && state.Lease.ClaimID == claimID {
							opts.ClaimID = claimID
						}
					} else if !os.IsNotExist(tokenErr) {
						return fmt.Errorf("load persisted claim: %w", tokenErr)
					}
				}
				opts.OnClaim = func(state *lease.IssueState) error {
					return lease.SaveClaimToken(opts.RepoRoot, opts.IssueNumber, state.Lease.ClaimID, state.BaseSHA)
				}
			}
			if dryRun {
				opts.InspectOnly = true
				opts.InspectionTime = rootOpts.now()
				preflight, err := engine.Preflight(cmd.Context(), opts)
				if err != nil {
					return err
				}
				if outputFormat == "text" {
					if c := preflight.Continuation; c != nil {
						fmt.Fprintf(cmd.OutOrStdout(), "Claim: %s (%s); expiry=%s\nResume at: %s\nValidation reuse: %s (%s)\nAcceptance evidence: %s\nSubmission ready: %t\n", c.Claim, c.ClaimReason, c.ExpiresAt.Format(time.RFC3339), c.ResumeRole, c.ValidationReuse, c.ValidationReason, c.AcceptanceEvidence, c.SubmissionReady)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "Issue #%d; policy=approved_task (approved task policy); base=%s; execution=%s/%s\n", opts.IssueNumber, preflight.BaseSHA, preflight.Execution.Mode, preflight.Execution.Backend)
					writeReadiness(cmd.OutOrStdout(), preflight.Readiness)
					for _, row := range preflight.RolePreview {
						detail := row.Reason
						if row.Disposition == "selected" {
							detail = formatRoleSelection(row)
						}
						fmt.Fprintf(cmd.OutOrStdout(), "%s: %s (%s)\n", row.Role, row.Disposition, detail)
					}
					for _, role := range []string{"planner", "developer", "tester", "reviewer"} {
						if report, ok := preflight.ToolCapabilities[role]; ok {
							fmt.Fprint(cmd.OutOrStdout(), sandbox.FormatToolCapabilities(report))
						}
					}
					if comparison := preflight.RoleRoutingComparison; comparison != nil {
						writeRoleRoutingComparison(cmd.OutOrStdout(), comparison)
					}
					if report := preflight.PromptScaffold; report != nil {
						writePromptScaffoldReport(cmd.OutOrStdout(), report)
					}
					for _, blocker := range preflight.Blockers {
						fmt.Fprintln(cmd.OutOrStdout(), "Blocker: "+blocker)
					}
					return nil
				}
				return writeJSON(cmd, map[string]any{"kind": "work-dry-run", "issue_number": opts.IssueNumber, "effective_plan": preflight})
			}
			result, err := engine.ExecuteWork(cmd.Context(), opts)
			if result != nil {
				if result.PlanRetryRecoveryWarning != "" && !jsonOutput && err == nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "Warning: "+result.PlanRetryRecoveryWarning)
				}
				writeValidationSkipNotice(cmd, result.Validation)
				if result.Validation != nil && result.Validation.Reused {
					fmt.Fprintln(cmd.ErrOrStderr(), result.Validation.Artifact.Summary)
					if !jsonOutput {
						writeValidationChecks(cmd, result.Validation)
					}
				}
			}
			opts.SetupProgress.Close()
			if errors.Is(err, workflow.ErrPlanReviewRejected) && !errors.Is(err, workflow.ErrPlanRetryRecovery) && result != nil {
				recovery := planReviewRecovery(&guidanceOpts, result.State, "issue", opts.IssueNumber)
				if jsonOutput {
					return &planRecoveryError{err: err, recovery: recovery, display: directPlanReviewDisplayContext(cmd.Context(), &guidanceOpts, result.State)}
				}
				fmt.Fprintln(cmd.OutOrStdout(), planReviewSummary(&guidanceOpts, result.State))
			}
			if err != nil {
				if failedReport = failedWorkValidation(result); !jsonOutput {
					writeWorkValidationFailure(cmd, result)
				}
				return err
			}
			guidance := claimBudgetGuidance(&guidanceOpts, result, "issue", result.IssueNumber)
			split := splitGuidance(&guidanceOpts, result, result.IssueNumber)
			if result.WorkUnitCorrectionRequired {
				split = workUnitCorrectionGuidance(&guidanceOpts, result, result.IssueNumber)
			}
			status := result.Outcome()
			if jsonOutput {
				outcome := map[string]any{"kind": "work", "status": status, "result": result}
				if selection != nil {
					outcome["selection"] = selection
					outcome["skipped_issues"] = skipped
				}
				return writeJSON(cmd, outcome)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Issue #%d %s: phase=%s branch=%s validation=%t\n", result.IssueNumber, status, result.PhaseCompleted, result.BranchName, result.ValidationPassed)
			if guidance != "" {
				fmt.Fprintln(cmd.OutOrStdout(), guidance)
			}
			if split != "" {
				fmt.Fprintln(cmd.OutOrStdout(), split)
			}
			decision := false
			if !result.WorkUnitCorrectionRequired && result.State != nil && result.State.EffectiveGate == contract.GateHuman && result.PhaseCompleted != "awaiting-plan" {
				issue, err := tr.GetIssue(cmd.Context(), result.IssueNumber)
				if err != nil {
					return err
				}
				wu, err := engine.LeaseManager.ResolveWorkUnit(cmd.Context(), result.State, issue)
				if err != nil {
					return err
				}
				approvedCfg, err := harness.LoadConfigAtContext(cmd.Context(), opts.RepoRoot, result.State.BaseSHA)
				if err != nil {
					return err
				}
				decision = needsHumanPlanDecision(result.State, wu, approvedCfg)
			}
			if decision {
				fmt.Fprintln(cmd.OutOrStdout(), "Plan approval required."+renderNextAction((stopContext{opts: &guidanceOpts}).planApproval(result.IssueNumber)))
			}
			if result.PausedForHuman {
				if result.PhaseCompleted == "awaiting-plan" {
					fmt.Fprintf(cmd.OutOrStdout(), "Interactive plan required: write .swarm/active/PLAN.md and .swarm/active/TEST_PLAN.md in %s, then run: swarm issue stage %d --phase plan\n", result.WorktreePath, result.IssueNumber)
				} else {

					if len(result.PlanReviewers) > 0 {
						fmt.Fprintf(cmd.OutOrStdout(), "Reviewers requested: %s\n", strings.Join(result.PlanReviewers, ", "))
					}
					if result.ReviewerNoticeError != "" {
						fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not notify plan reviewers: %s\n", result.ReviewerNoticeError)
					}
				}
			}
			if result.HandedOffToPhase != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Next phase: %s\n", result.HandedOffToPhase)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&recoverRepair, "recover-repair", "", "Settle a retained developer repair using its full receipt SHA-256")
	cmd.Flags().StringVar(&recoverPlanRetry, "recover-plan-retry", "", "Settle a retained planner retry under its original claim")
	cmd.Flags().BoolVar(&planCheckpoint, "plan-checkpoint", false, "Plan an explicitly selected preserved checkpoint without reconciling it")
	cmd.Flags().StringVar(&expectedHead, "expected-head", "", "Full authoritative predecessor checkpoint SHA (requires --plan-checkpoint)")
	cmd.Flags().StringVar(&candidateHead, "candidate-head", "", "Full clean candidate SHA (requires --plan-checkpoint)")
	cmd.Flags().StringVar(&agentName, "agent", "", "Configured agent for all roles")
	cmd.Flags().StringVar(&plannerAgent, "planner-agent", "", "Configured planner override")
	cmd.Flags().StringVar(&reviewerAgent, "reviewer-agent", "", "Configured reviewer override")
	cmd.Flags().StringVar(&developerAgent, "developer-agent", "", "Configured developer override")
	cmd.Flags().StringVar(&testerAgent, "tester-agent", "", "Configured tester override")
	cmd.Flags().StringVar(&roleInstructions.DeveloperInstructions, "developer-instructions", "", "Additional operator guidance for the developer role")
	cmd.Flags().StringVar(&roleInstructions.TesterInstructions, "tester-instructions", "", "Additional operator guidance for the tester role")
	cmd.Flags().StringVar(&roleInstructions.PlannerInstructions, "planner-instructions", "", "Additional operator guidance for the planner role")
	cmd.Flags().StringVar(&roleInstructions.ReviewerInstructions, "reviewer-instructions", "", "Additional operator guidance for the reviewer role")
	cmd.Flags().StringVar(&instructions, "instructions", "", "Additional operator instructions for the run")
	cmd.Flags().StringVar(&phase, "phase", "all", "Phase: all, plan, review, implement, or test (test requires an explicit number)")
	cmd.Flags().StringVar(&gate, "gate", "", "Require gate none, agent, or human; cannot weaken policy")
	cmd.Flags().BoolVar(&headless, "headless", true, "Run agents non-interactively (false requires a terminal)")
	cmd.Flags().BoolVar(&handoff, "handoff", false, "Checkpoint and release to the next phase")
	cmd.Flags().BoolVar(&nextReady, "next", false, "Claim the next approved ready task")
	cmd.Flags().BoolVar(&allRepos, "all", false, "With --next, scan registered repositories")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Emit a structured outcome")
	cmd.Flags().StringVar(&outputFormat, "format", "json", "Dry-run output format: json or text")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the effective policy without claiming or running agents")
	cmd.Flags().BoolVar(&progressOutput, "progress", true, "Report setup, headless stages, and a 15-second heartbeat to stderr (false disables)")
	return cmd
}

func formatRoleSelection(row workflow.RolePreview) string {
	harness, model, effort := row.Harness, row.Model, row.Effort
	if harness == "" {
		harness = "unresolved"
	}
	if model == "" {
		model = "harness default"
	}
	if effort == "" {
		effort = "harness default"
	}
	return fmt.Sprintf("entry=%s, source=%s, harness=%s, model=%s, effort=%s", row.Entry, row.Source, harness, model, effort)
}

func writeRoleRoutingComparison(out io.Writer, comparison *workflow.RoleRoutingComparison) {
	if comparison.Unavailable {
		fmt.Fprintf(out, "Role routing comparison unavailable (approval %s): %s\n", comparison.ApprovedSHA, comparison.Reason)
		return
	}
	fmt.Fprintf(out, "Role routing drift on %s (approval %s, target %s): %s\n", comparison.Branch, comparison.ApprovedSHA, comparison.TargetSHA, comparison.Reason)
	for _, change := range comparison.Changes {
		fmt.Fprintf(out, "  %s: approved (%s), target (%s)\n", change.Approved.Role, formatRoleSelection(change.Approved), formatRoleSelection(change.Target))
	}
	fmt.Fprintln(out, comparison.Guidance)
}

func writePromptScaffoldReport(out io.Writer, report *workflow.PromptScaffoldReport) {
	fmt.Fprintf(out, "Prompt scaffold checkout: %s\n", report.Checkout.Summary())
	fmt.Fprintf(out, "Prompt scaffold approved commit %s: %s\n", report.ApprovedSHA, report.Approved.Summary())
	if report.TargetBranch != "" {
		fmt.Fprintf(out, "Prompt scaffold target branch: %s\n", report.TargetBranch)
	}
	for _, action := range report.NextActions {
		fmt.Fprintln(out, action)
	}
}

func writeReadiness(out io.Writer, report *sandbox.ReadinessReport) {
	if report == nil || report.Outcome == "" {
		return
	}
	fmt.Fprintf(out, "Project readiness (%s): %s\n", report.Input, report.Outcome)
	for _, row := range report.Rows {
		fmt.Fprintf(out, "  %s (%s/%s) %s %s %s: %s (%s)", row.Role, row.Agent, row.Boundary, row.Project, row.Ecosystem, row.Check, row.Status, row.Reason)
		fmt.Fprintf(out, " [source %q]", row.Source)
		if row.Observed != "" {
			fmt.Fprintf(out, " [%q]", row.Observed)
		}
		fmt.Fprintln(out)
	}
}
