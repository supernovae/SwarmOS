package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workflow"
	"github.com/supernovae/swarmos/internal/workspace"
)

func (o *RootOptions) resolvePolicyRefresh(cmd *cobra.Command) (tracker.Tracker, *lease.Manager, error) {
	if o.Fork {
		return nil, nil, fmt.Errorf("policy refresh requires direct upstream coordination")
	}
	ctx := cmd.Context()
	root, remote := o.resolveRepoRoot(), o.effectiveUpstreamRemote()
	_, base, err := workspace.ResolveTrustedTargetBranch(ctx, root, remote, "")
	if err != nil {
		return nil, nil, fmt.Errorf("resolve committed upstream policy: %w", err)
	}
	cfg, err := harness.LoadConfigAtContext(ctx, root, base)
	if err != nil {
		return nil, nil, err
	}
	backend, err := contract.ResolveTracker(cfg)
	if err != nil {
		return nil, nil, err
	}
	tr, err := o.resolveTrackerBackend(root, backend)
	if err != nil {
		return nil, nil, err
	}
	mgr := lease.NewManager(tr, cfg.Security)
	if o.nowFn != nil {
		mgr.SetNowFunc(o.nowFn)
	}
	mgr.SetUpstreamRemote(remote)
	if err := mgr.ConfigureStore(root); err != nil {
		return nil, nil, err
	}
	return tr, mgr, nil
}

func newRepoPolicyStatusCmd(opts *RootOptions) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "policy-status",
		Short: "Compare WorkUnit approvals with committed upstream policy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (runErr error) {
			defer func() { reportJSONFailure(cmd, asJSON, "policy-status", runErr) }()
			_, mgr, err := opts.resolvePolicyRefresh(cmd)
			if err != nil {
				return err
			}
			reports, err := mgr.PolicyInventory(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				rows := make([]policyRefreshOutput, 0, len(reports))
				for _, report := range reports {
					rows = append(rows, newPolicyRefreshOutput(report))
				}
				return encodePolicyRefresh(out, rows)
			}
			for _, report := range reports {
				writePolicyRefresh(out, newPolicyRefreshOutput(report))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print inventory as JSON")
	return cmd
}

func newIssueRefreshCmd(opts *RootOptions) *cobra.Command {
	var asJSON, apply bool
	var expect string
	cmd := &cobra.Command{
		Use:   "refresh <issue-number>",
		Short: "Preview or apply a WorkUnit approval against committed upstream policy",
		Long: "Preview the committed policy changes for one WorkUnit. " +
			"To apply them, rerun with --apply --expect <digest> from that preview.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			defer func() { reportJSONFailure(cmd, asJSON, "policy-refresh", runErr) }()
			if apply != (expect != "") {
				return fmt.Errorf("--apply and --expect <preview-digest> must be used together")
			}
			n, err := parseNumberArg(args[0], "issue")
			if err != nil {
				return err
			}
			tr, mgr, err := opts.resolvePolicyRefresh(cmd)
			if err != nil {
				return err
			}
			var report lease.PolicyRefreshReport
			if apply {
				owner, err := tr.CurrentUser(cmd.Context())
				if err != nil {
					return err
				}
				report, err = mgr.ApplyPolicyRefresh(cmd.Context(), n, owner, expect)
				if err != nil {
					return err
				}
			} else {
				report, err = mgr.PreviewPolicyRefresh(cmd.Context(), n)
				if err != nil {
					return err
				}
			}
			output := newPolicyRefreshOutput(report)
			if asJSON {
				return encodePolicyRefresh(cmd.OutOrStdout(), output)
			}
			writePolicyRefresh(cmd.OutOrStdout(), output)
			return nil
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "Approve this issue at the reviewed target")
	cmd.Flags().StringVar(&expect, "expect", "", "Expectation digest from the preview")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the comparison as JSON")
	return cmd
}

type policyRefreshOutput struct {
	lease.PolicyRefreshReport
	ApprovedRoutes []workflow.RolePreview `json:"approved_routes,omitempty"`
	TargetRoutes   []workflow.RolePreview `json:"target_routes,omitempty"`
}

func newPolicyRefreshOutput(report lease.PolicyRefreshReport) policyRefreshOutput {
	out := policyRefreshOutput{PolicyRefreshReport: report}
	for _, role := range [...]string{"planner", "reviewer", "developer", "tester"} {
		if cfg := report.Approved.Config(); cfg != nil {
			out.ApprovedRoutes = append(out.ApprovedRoutes, workflow.SelectedRolePreview(cfg, role, workflow.WorkOptions{}))
		}
		if cfg := report.Target.Config(); cfg != nil {
			out.TargetRoutes = append(out.TargetRoutes, workflow.SelectedRolePreview(cfg, role, workflow.WorkOptions{}))
		}
	}
	return out
}

func encodePolicyRefresh(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func writePolicyRefresh(out io.Writer, row policyRefreshOutput) {
	status := row.Classification
	if row.Result != "" {
		status = row.Result
	}
	fmt.Fprintf(out, "#%d %s\n", row.Issue, status)
	if row.Reason != "" {
		fmt.Fprintf(out, "  %s\n", row.Reason)
	}
	fmt.Fprintf(out, "  Next action: %s\n", row.Action)
	if row.IssueRevision != "" {
		fmt.Fprintf(out, "  Issue revision: %s\n", row.IssueRevision)
	}
	if row.LedgerRevision != "" {
		fmt.Fprintf(out, "  Ledger revision: %s\n", row.LedgerRevision)
	}
	if row.RoadmapDraft != nil && row.RoadmapDraft.Binding != nil {
		b := row.RoadmapDraft.Binding
		fmt.Fprintf(out, "  Roadmap %s @ %s, parent #%d, WorkUnit %s\n", b.Path, b.Commit, b.Parent, b.Digest)
	}
	if row.Target.Base != "" {
		a, b := row.Approved, row.Target
		fmt.Fprintf(out, "  Task: %s -> %s (edited: %t)\n", a.Task, b.Task, row.TaskEdited)
		if row.ContentEdited {
			fmt.Fprintln(out, "  Issue title or body changed since the last refresh.")
		}
		fmt.Fprintf(out, "  Branch/base: %s @ %s -> %s @ %s\n", policyBranchLabel(a), a.Base, policyBranchLabel(b), b.Base)
		fmt.Fprintf(out, "  Policy: %s -> %s\n  Policy tree: %s -> %s\n  Plan gate: %s -> %s\n", a.Policy, b.Policy, a.Tree, b.Tree, a.Gate, b.Gate)
		for _, path := range row.ChangedPaths {
			fmt.Fprintf(out, "  Changed policy file: %q\n", path)
		}
		for i, target := range row.TargetRoutes {
			approved := "unavailable"
			if i < len(row.ApprovedRoutes) {
				approved = formatPolicyRoute(row.ApprovedRoutes[i])
			}
			fmt.Fprintf(out, "  %s: %s -> %s\n", target.Role, approved, formatPolicyRoute(target))
		}
	}
	if row.PlanReview != "" {
		fmt.Fprintf(out, "  Review: %s\n", row.PlanReview)
	}
	if row.Checkpoint != "" {
		fmt.Fprintf(out, "  Checkpoint: %s", row.Checkpoint)
		if row.CheckpointHead != "" {
			fmt.Fprintf(out, " (%q @ %s)", row.CheckpointRef, row.CheckpointHead)
		}
		fmt.Fprintln(out)
	}
	if row.PRStatus != "" {
		fmt.Fprintf(out, "  Submission: #%d %s\n", row.PRNumber, row.PRStatus)
	}
	if row.Expect != "" {
		fmt.Fprintf(out, "  Expect: %s\n", row.Expect)
	}
}

func policyBranchLabel(b lease.PolicyBaseline) string {
	switch {
	case b.Branch != "":
		return b.Branch
	case b.DefaultBranch != "":
		return b.DefaultBranch + " (upstream default)"
	default:
		return "upstream default"
	}
}

func formatPolicyRoute(r workflow.RolePreview) string {
	return fmt.Sprintf("%q (harness %q, model %q, effort %q)", r.Entry, r.Harness, r.Model, r.Effort)
}
