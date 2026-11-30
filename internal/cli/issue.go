package cli

import (
	"errors"
	"fmt"
	"github.com/supernovae/swarmos/internal/lease"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workflow"
)

func newIssueCmd(rootOpts *RootOptions) *cobra.Command {
	issueCmd := &cobra.Command{
		Use:   "issue",
		Short: "Manage issue-backed WorkUnits and their execution lifecycle",
		Long:  "An issue is the approved WorkUnit contract. approve authorizes execution; review-plan approves the implementation plan; submit opens the linked draft PR for final GitHub code and acceptance review.",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	var title, objective, workflowName, gate, size, uncertainty, risk string
	var constraints, acceptance, capabilities, writes []string
	var ready, allowHarnessChanges bool
	var dependsOn []int
	var parentIssue int
	var asJSON bool
	createCmd := &cobra.Command{Use: "create", Short: "Create a draft structured SwarmOS WorkUnit issue", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		defer func() { reportJSONFailure(cmd, asJSON, "issue", runErr) }()
		if strings.TrimSpace(title) == "" {
			return fmt.Errorf("--title is required")
		}
		if err := contract.ValidateGate(contract.GateMode(gate)); err != nil {
			return fmt.Errorf("invalid --gate: %w", err)
		}
		if parentIssue < 0 {
			return fmt.Errorf("invalid --parent %d", parentIssue)
		}
		if constraints == nil {
			constraints = []string{}
		}
		wu := &contract.WorkUnit{ID: "ISSUE-NEW", ParentIssue: parentIssue, DependsOn: dependsOn, RequiredCapabilities: capabilities, ExpectedWrites: writes, Title: title, Objective: objective, Constraints: constraints, Acceptance: acceptance, Workflow: workflowName, Gate: contract.GateMode(gate), AllowHarnessChanges: allowHarnessChanges, Size: size, Uncertainty: uncertainty, Risk: risk}
		if err := contract.ValidateWorkUnit(wu); err != nil {
			return err
		}
		body, err := contract.FormatIssueMarkdownWithWriteCheck(wu)
		if err != nil {
			return err
		}
		tr, err := rootOpts.resolveTracker(cmd)
		if err != nil {
			return err
		}
		if parentIssue > 0 {
			if _, err := tr.GetIssue(cmd.Context(), parentIssue); err != nil {
				return fmt.Errorf("verify parent issue #%d: %w", parentIssue, err)
			}
		}
		initialLabels := []string{"swarm:draft"}
		if ready {
			initialLabels = []string{}
		}
		iss, err := tr.CreateIssue(cmd.Context(), title, body, initialLabels)
		if err != nil {
			return err
		}
		if parentIssue > 0 {
			if err := tr.LinkSubIssue(cmd.Context(), parentIssue, iss.Number); err != nil {
				return fmt.Errorf("created child issue #%d (%s), but failed to link as sub-issue of parent #%d (maintainer can retry linking #%d -> #%d): %w", iss.Number, iss.HTMLURL, parentIssue, parentIssue, iss.Number, err)
			}
		}
		workflow.ProjectDependencies(cmd.Context(), tr, iss.Number, wu.DependsOn, func(message string) { fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", message) })
		kind := "draft"
		if ready {
			_, mgr, _, err := rootOpts.resolveLeaseManager(cmd)
			if err != nil {
				return err
			}
			owner, err := tr.CurrentUser(cmd.Context())
			if err != nil || strings.TrimSpace(owner) == "" {
				return fmt.Errorf("determine approving actor: %w", err)
			}
			if _, err := mgr.ApproveTask(cmd.Context(), iss.Number, owner); err != nil {
				return fmt.Errorf("approve newly created issue: %w", err)
			}
			if refreshed, refreshErr := tr.GetIssue(cmd.Context(), iss.Number); refreshErr == nil && refreshed != nil {
				iss = refreshed
			}
			kind = "approved"
		}
		if asJSON {
			return writeJSON(cmd, map[string]any{"kind": "issue", "status": kind, "issue": iss, "allow_harness_changes": allowHarnessChanges})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Created %s issue #%d: %s (%s)\n", kind, iss.Number, iss.Title, iss.HTMLURL)
		return nil
	}}
	createCmd.Flags().StringVar(&title, "title", "", "Issue title")
	createCmd.Flags().StringVar(&objective, "objective", "", "WorkUnit objective")
	createCmd.Flags().StringArrayVar(&constraints, "constraint", nil, "Constraint bullet (may be specified multiple times)")
	createCmd.Flags().StringArrayVar(&writes, "write-path", nil, "Expected repository-relative file or directory (repeatable)")
	createCmd.Flags().StringArrayVar(&acceptance, "acceptance", nil, "Acceptance criterion (may be specified multiple times)")
	createCmd.Flags().StringVar(&workflowName, "workflow", "feature", "Workflow name (feature, bugfix, refactor)")
	createCmd.Flags().StringVar(&gate, "gate", "", "Plan review gate (none, agent, human; omitted inherits policy)")
	createCmd.Flags().BoolVar(&ready, "ready", false, "Approve the immutable task revision after creation")
	createCmd.Flags().IntSliceVar(&dependsOn, "depends-on", nil, "Prerequisite issue numbers that must complete first")
	createCmd.Flags().StringSliceVar(&capabilities, "capability", nil, "Required volunteer node capabilities (e.g., coding,testing,docs)")
	createCmd.Flags().BoolVar(&allowHarnessChanges, "allow-harness-changes", false, "Allow the WorkUnit to edit protected harness paths")
	createCmd.Flags().StringVar(&size, "size", "", "WorkUnit size (small, multi_area)")
	createCmd.Flags().StringVar(&uncertainty, "uncertainty", "", "WorkUnit uncertainty (known, unknown)")
	createCmd.Flags().StringVar(&risk, "risk", "", "WorkUnit risk (standard, sensitive, urgent)")
	createCmd.Flags().IntVar(&parentIssue, "parent", 0, "Parent issue or WorkUnit issue number")
	createCmd.Flags().BoolVar(&asJSON, "json", false, "Emit structured issue results")
	approveCmd := &cobra.Command{Use: "approve <issue-number>", Short: "Approve the current immutable WorkUnit revision for execution", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		defer func() { reportJSONFailure(cmd, asJSON, "task-approval", runErr) }()
		number, err := parseNumberArg(args[0], "issue")
		if err != nil {
			return err
		}
		tr, mgr, _, err := rootOpts.resolveLeaseManager(cmd)
		if err != nil {
			return err
		}
		owner, err := tr.CurrentUser(cmd.Context())
		if err != nil || strings.TrimSpace(owner) == "" {
			return fmt.Errorf("determine approving actor: %w", err)
		}
		// Dimension advice is printed before approving so oversized work gets split
		// first. It never blocks approval; ApproveTask stays authoritative.
		assessment, assessmentErr := approvalDimensions(cmd, tr, rootOpts.resolveRepoRoot(), number)
		advice := cmd.OutOrStdout()
		if asJSON {
			advice = cmd.ErrOrStderr()
		}
		if assessmentErr != nil {
			fmt.Fprintf(advice, "Suggested dimensions: unavailable (%v)\n", assessmentErr)
		} else {
			writeDimensionAdvice(advice, assessment)
		}
		st, err := mgr.ApproveTask(cmd.Context(), number, owner)
		if err != nil {
			var claimed *lease.AlreadyClaimedError
			if errors.As(err, &claimed) && claimed.Owner == owner {
				state, inspectErr := mgr.GetCurrentState(cmd.Context(), number)
				if inspectErr != nil {
					return fmt.Errorf("%w; inspect current approval: %v", err, inspectErr)
				}
				issue, inspectErr := tr.GetIssue(cmd.Context(), number)
				if inspectErr != nil {
					return fmt.Errorf("%w; inspect WorkUnit: %v", err, inspectErr)
				}
				wu, inspectErr := contract.ParseWorkUnitFromIssue(issue.Number, issue.Title, issue.Body)
				if inspectErr != nil {
					return fmt.Errorf("%w; inspect WorkUnit: %v", err, inspectErr)
				}
				cfg, inspectErr := harness.LoadConfigAtContext(cmd.Context(), rootOpts.resolveRepoRoot(), state.BaseSHA)
				if inspectErr != nil {
					return fmt.Errorf("%w; inspect approved policy: %v", err, inspectErr)
				}
				if needsHumanPlanDecision(state, wu, cfg) {
					return &approvalRefusalError{err: fmt.Errorf("%w; plan approval required", err), action: (stopContext{opts: rootOpts}).planApproval(number)}
				}
				if lease.TaskApprovalCurrent(state, wu, cfg) {
					return fmt.Errorf("%w; task approval is current", err)
				}
				return fmt.Errorf("%w; task reapproval required; release your claim with swarm issue release %d", err, number)
			}
			return err
		}
		if asJSON {
			result := map[string]any{"kind": "task-approval", "issue_number": number, "state": st}
			if assessmentErr == nil {
				result["suggested_dimensions"] = assessment.SuggestedDimensions
				result["signals"] = assessment.Signals
				result["hints"] = assessment.Hints
			}
			return writeJSON(cmd, result)
		}
		if st.CheckpointDropped {
			fmt.Fprintln(cmd.OutOrStdout(), "Dropped empty checkpoint already contained in the approved base.")
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Approved issue #%d (task=%s policy=%s base=%s)\n", number, st.TaskDigest, st.PolicyDigest, st.BaseSHA)
		return nil
	}}
	approveCmd.Flags().BoolVar(&asJSON, "json", false, "Emit structured approval results")
	lintCmd := &cobra.Command{Use: "lint <issue-number>", Short: "Validate an existing issue against the SwarmOS WorkUnit JSON schema", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		defer func() { reportJSONFailure(cmd, asJSON, "issue-lint", runErr) }()
		num, err := parseNumberArg(args[0], "issue")
		if err != nil {
			return err
		}
		tr, err := rootOpts.resolveTracker(cmd)
		if err != nil {
			return err
		}
		iss, err := tr.GetIssue(cmd.Context(), num)
		if err != nil {
			return err
		}
		wu, err := contract.ParseWorkUnitFromIssue(iss.Number, iss.Title, iss.Body)
		if err != nil {
			return err
		}
		cfg, err := harness.LoadConfig(rootOpts.resolveRepoRoot())
		if err != nil {
			return err
		}
		wf, err := harness.LoadWorkflow(rootOpts.resolveRepoRoot(), wu.Workflow)
		if err != nil {
			return err
		}
		effectiveGate, err := contract.ResolveGate(wu.Gate, wf.DefaultGate, cfg.DefaultGate)
		if err != nil {
			return err
		}
		taskGate := wu.Gate
		if taskGate == "" {
			taskGate = contract.GateNone
		}
		assessment := assessDimensions(rootOpts.resolveRepoRoot(), wu)
		warnings := dependencyDriftWarnings(cmd.Context(), tr, iss, wu.DependsOn)
		if asJSON {
			return writeJSON(cmd, map[string]any{"kind": "issue-lint", "status": "valid", "effective_gate": effectiveGate, "warnings": warnings, "work_unit": wu, "allow_harness_changes": wu.AllowHarnessChanges, "signals": assessment.Signals, "hints": assessment.Hints, "dimensions": workflow.Dimensions{Size: wu.Size, Uncertainty: wu.Uncertainty, Risk: wu.Risk}, "suggested_dimensions": assessment.SuggestedDimensions})
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Issue #%d (%s) is a valid WorkUnit [workflow=%s, gate=%s, task_gate=%s, constraints=%d, acceptance=%d, depends_on=%v, capabilities=%v, allow_harness_changes=%t]\n", wu.IssueNumber, wu.ID, wu.Workflow, effectiveGate, taskGate, len(wu.Constraints), len(wu.Acceptance), wu.DependsOn, wu.RequiredCapabilities, wu.AllowHarnessChanges)
		fmt.Fprintf(out, "Dimensions: size=%s uncertainty=%s risk=%s\n", wu.Size, wu.Uncertainty, wu.Risk)
		writeDimensionAdvice(out, assessment)
		for _, warning := range warnings {
			fmt.Fprintf(out, "warning: %s\n", warning)
		}
		return nil
	}}
	lintCmd.Flags().BoolVar(&asJSON, "json", false, "Emit structured lint results")
	issueCmd.AddCommand(newIssueRefreshCmd(rootOpts), newIssueConvertCmd(rootOpts), newIssueEditCmd(rootOpts), newReconcileCmd(rootOpts), newCleanupCmd(rootOpts), createCmd, approveCmd, newDiscardCheckpointCmd(rootOpts), newArchiveCompletionCmd(rootOpts), lintCmd, newDecomposeCmd(rootOpts), newIssueEpicCmd(rootOpts), newIssueParentCmd(rootOpts, false), newClaimCmd(rootOpts), newWorkCmd(rootOpts), newStageCmd(rootOpts), newReviewCmd(rootOpts), newValidateCmd(rootOpts), newSubmitCmd(rootOpts), newStatusCmd(rootOpts), newRenewCmd(rootOpts), newReleaseCmd(rootOpts), newRevokeCmd(rootOpts))
	return issueCmd
}

// assessDimensions suggests dimensions for lint and approval. Dimensions and hints are
// advisory and never change either result, so the working tree's protected
// paths are good enough here.
func assessDimensions(repoRoot string, wu *contract.WorkUnit) workflow.DimensionAssessment {
	spec, _ := harness.LoadValidationSpec(repoRoot)
	return workflow.AssessWorkUnitDimensions(repoRoot, wu, spec)
}

// approvalDimensions reads and parses the issue to assess its dimensions. An error only
// means the advice is unavailable; approval decides validity on its own.
func approvalDimensions(cmd *cobra.Command, tr tracker.Tracker, repoRoot string, number int) (workflow.DimensionAssessment, error) {
	iss, err := tr.GetIssue(cmd.Context(), number)
	if err != nil {
		return workflow.DimensionAssessment{}, err
	}
	wu, err := contract.ParseWorkUnitFromIssue(iss.Number, iss.Title, iss.Body)
	if err != nil {
		return workflow.DimensionAssessment{}, err
	}
	return assessDimensions(repoRoot, wu), nil
}

// writeDimensionAdvice prints the suggested dimensions, their signals, and any hints in
// the form swarm issue lint uses.
func writeDimensionAdvice(out io.Writer, assessment workflow.DimensionAssessment) {
	fmt.Fprintf(out, "Suggested dimensions: %s", assessment.SuggestedDimensions.String())
	if len(assessment.Signals) > 0 {
		fmt.Fprintf(out, " (%s)", strings.Join(assessment.Signals, "; "))
	}
	fmt.Fprintln(out)
	for _, hint := range assessment.Hints {
		fmt.Fprintf(out, "  hint: %s\n", hint)
	}
}

func newIssueEpicCmd(rootOpts *RootOptions) *cobra.Command { return newIssueParentCmd(rootOpts, true) }

func newIssueParentCmd(rootOpts *RootOptions, compatibility bool) *cobra.Command {
	kind := "parent"
	if compatibility {
		kind = "epic"
	}
	typed := compatibility
	epicCmd := &cobra.Command{
		Use:   kind,
		Short: "Create non-executable parent planning issues",
		// epic is kept as a compatibility alias of parent create --epic.
		Hidden: compatibility,
		Args:   cobra.NoArgs,
		RunE:   func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	var title string
	var bodyFile string
	var asJSON bool
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a parent issue from a body file (maintainer only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			defer func() { reportJSONFailure(cmd, asJSON, kind, runErr) }()
			if strings.TrimSpace(title) == "" {
				return fmt.Errorf("--title is required")
			}
			if strings.TrimSpace(bodyFile) == "" {
				return fmt.Errorf("--body-file is required")
			}
			rawBody, err := os.ReadFile(bodyFile)
			if err != nil {
				return fmt.Errorf("read parent body file %q: %w", bodyFile, err)
			}
			if strings.TrimSpace(string(rawBody)) == "" {
				return fmt.Errorf("parent body file %q is empty", bodyFile)
			}
			tr, err := rootOpts.resolveTracker(cmd)
			if err != nil {
				return err
			}
			if rootOpts.Fork {
				return fmt.Errorf("parent creation is maintainer-only and cannot be used with --fork")
			}
			if err := tr.Authorize(cmd.Context(), "create-parent"); err != nil {
				return err
			}
			var iss *tracker.Issue
			if typed {
				iss, err = tr.CreateTypedIssue(cmd.Context(), strings.TrimSpace(title), string(rawBody), []string{tracker.ParentLabel}, "Epic")
			} else {
				iss, err = tr.CreateIssue(cmd.Context(), strings.TrimSpace(title), string(rawBody), []string{tracker.ParentLabel})
			}
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd, map[string]any{"kind": kind, "status": "created", "issue": iss})
			}
			label := "parent"
			if compatibility {
				label = "Epic"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Created %s issue #%d: %s (%s)\n", label, iss.Number, iss.Title, iss.HTMLURL)
			return nil
		},
	}
	createCmd.Flags().StringVar(&title, "title", "", "Parent issue title")
	createCmd.Flags().StringVar(&bodyFile, "body-file", "", "Path to Markdown file containing the parent body")
	createCmd.Flags().BoolVar(&asJSON, "json", false, "Emit structured parent creation output")
	if !compatibility {
		createCmd.Flags().BoolVar(&typed, "epic", false, "Use the optional organization Epic issue type")
	}
	epicCmd.AddCommand(createCmd)
	return epicCmd
}

func decompositionMarkdownIDs(ids []string) string {
	codes := make([]string, len(ids))
	for i, id := range ids {
		id = strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(id)
		fence := strings.Repeat("`", strings.Count(id, "`")+1)
		codes[i] = fence + " " + id + " " + fence
	}
	return strings.Join(codes, ", ")
}

func newDecomposeCmd(rootOpts *RootOptions) *cobra.Command {
	var dryRun, acceptUncovered bool
	var sequential bool
	var asJSON bool
	cmd := &cobra.Command{Use: "decompose <issue-number>", Short: "Partition a parent WorkUnit issue into linked child WorkUnit issues", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		defer func() { reportJSONFailure(cmd, asJSON, "decomposition", runErr) }()
		parentNum, err := parseNumberArg(args[0], "issue")
		if err != nil {
			return err
		}
		repoRoot := rootOpts.resolveRepoRoot()
		if rootOpts.Fork {
			return fmt.Errorf("decomposition requires a repository operator")
		}
		tr, manager, err := rootOpts.resolveCheckpointManager(cmd)
		if err != nil {
			return err
		}
		eng := workflow.NewEngineWithManagerOptions(repoRoot, tr, manager, nil, false, "", rootOpts.engineOptions())
		opts := workflow.DecompositionOptions{DryRun: dryRun, AcceptUncovered: acceptUncovered, Sequential: sequential, SequentialExplicit: cmd.Flags().Changed("sequential")}
		if dryRun {
			preview, err := eng.PrepareDecomposition(cmd.Context(), repoRoot, parentNum, nil, opts)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd, map[string]any{"kind": "decomposition-preview", "preview": preview})
			}
			for _, c := range preview.Children {
				w := c.WorkUnit
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %s; depends_on=[%s] external=%v; size=%s uncertainty=%s risk=%s profile=%s allow_harness_changes=%t\n", decompositionMarkdownIDs([]string{w.ID}), w.Title, decompositionMarkdownIDs(c.Dependencies), w.DependsOn, w.Size, w.Uncertainty, w.Risk, c.Profile, w.AllowHarnessChanges)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Uncovered parent criteria: %v\n", preview.Uncovered)
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, "\n### Recommended execution waves")
			fmt.Fprintln(out)
			for i, wave := range preview.ExecutionWaves {
				fmt.Fprintf(out, "- Wave %d: %s\n", i+1, decompositionMarkdownIDs(wave))
			}
			fmt.Fprintln(out, "\n### Scheduling reasons")
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Hard dependencies are prerequisites. Shared writes can separate otherwise-ready children. Unknown write scopes do not delay a wave and merit review before running work in parallel.")
			fmt.Fprintln(out)
			for _, child := range preview.ChildScheduling {
				fmt.Fprintf(out, "- %s\n", decompositionMarkdownIDs([]string{child.ChildID}))
				if len(child.HardDependencies) > 0 {
					fmt.Fprintf(out, "  - Hard dependencies: %s\n", decompositionMarkdownIDs(child.HardDependencies))
				}
				if len(child.SharedWritesWith) > 0 {
					fmt.Fprintf(out, "  - Shared writes with: %s\n", decompositionMarkdownIDs(child.SharedWritesWith))
				}
				if !child.WritesKnown {
					fmt.Fprintln(out, "  - Unknown write scope")
				}
				if len(child.UnknownWith) > 0 {
					fmt.Fprintf(out, "  - Unknown write overlap with: %s\n", decompositionMarkdownIDs(child.UnknownWith))
				}
			}
			return nil
		}
		token, err := lease.LoadClaimToken(repoRoot, parentNum)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		eng.LeaseManager.BindClaim(parentNum, token)
		children, err := eng.ExecuteDecomposition(cmd.Context(), repoRoot, parentNum, nil, opts, func(message string) { fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", message) })
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSON(cmd, map[string]any{"kind": "decomposition", "parent_issue": parentNum, "children": children})
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Decomposed parent issue #%d into %d child WorkUnit issue(s):\n", parentNum, len(children))
		for _, ch := range children {
			fmt.Fprintf(out, "  + #%d: %s (%s)\n", ch.Number, ch.Title, ch.HTMLURL)
		}
		return nil
	}}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview decomposition without writing")
	cmd.Flags().BoolVar(&acceptUncovered, "accept-uncovered", false, "Explicitly accept and record uncovered parent criteria")
	cmd.Flags().BoolVar(&sequential, "sequential", true, "Chain child issues sequentially via depends_on")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit structured child issues")
	return cmd
}
