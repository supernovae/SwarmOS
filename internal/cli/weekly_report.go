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
	"github.com/supernovae/swarmos/internal/gitcredential"
	"github.com/supernovae/swarmos/internal/registry"
	"github.com/supernovae/swarmos/internal/workflow"
	"github.com/supernovae/swarmos/internal/workspace"
)

func newWeeklyReportCmd(opts *RootOptions) *cobra.Command {
	var week string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "weekly-report --week YYYY-MM-DD",
		Short: "Summarize retained work for a UTC week",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return errors.New("weekly-report takes no positional arguments")
			}
			return nil
		},
		// Resolve the checkout without the ordinary pre-run's path notices
		// or retry output. The report controls diagnostic projection here.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			start, err := time.Parse(time.DateOnly, week)
			if err != nil || start.Format(time.DateOnly) != week || start.Weekday() != time.Monday || start.Year() < 1 || start.AddDate(0, 0, 7).Year() > 9999 {
				return errors.New("--week requires a Monday in YYYY-MM-DD format")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
			defer cancel()
			resolved, err := weeklyReportOptions(ctx, opts, cmd)
			if err != nil {
				return fmt.Errorf("weekly report options: %w", err)
			}
			tr, err := resolved.resolveTracker(cmd)
			if err != nil {
				return errors.New("weekly report tracker setup failed. Check the tracker in .swarm/config.yaml and, for GitHub, verify the upstream remote, repository selection, and authentication")
			}
			slug := ""
			if tr.BackendName() != "local" {
				slug = resolved.detectUpstreamSlug(resolved.RepoRoot)
			}
			report, err := workflow.CollectWeeklyReport(ctx, resolved.RepoRoot, tr, slug, start)
			if err != nil {
				return fmt.Errorf("weekly report collector: %w", err)
			}
			if asJSON {
				return writeJSON(cmd, report)
			}
			return renderWeeklyReportMarkdown(cmd.OutOrStdout(), report)
		},
	}
	cmd.Flags().StringVar(&week, "week", "", "Monday that starts the UTC reporting week")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the report as JSON")
	return cmd
}

func weeklyReportOptions(ctx context.Context, opts *RootOptions, cmd *cobra.Command) (RootOptions, error) {
	resolved := *opts
	if resolved.Repo != "" {
		if err := registry.ValidateRepoSlug(resolved.Repo); err != nil {
			return resolved, errors.New("--repo requires an owner/repo identifier")
		}
	}
	if cmd.Flags().Changed("fork-remote") && !resolved.Fork {
		return resolved, errors.New("unexpected fork remote")
	}
	if err := resolved.loadUpstreamRemote(cmd); err != nil {
		return resolved, errors.New("check the upstream remote in the node profile or pass a valid --upstream-remote")
	}
	if resolved.Fork {
		if err := resolved.checkForkRemoteName(); err != nil {
			return resolved, errors.New("--fork-remote must name a valid Git remote distinct from the upstream remote")
		}
	}
	if resolved.RepoRoot == "" {
		resolved.RepoRoot = "."
		if resolved.Repo != "" {
			remaining := int64(2 << 20)
			entries, err := registry.New(resolved.registryPath()).ReadSnapshot(ctx, 2000, func(n int64) error {
				if n < 0 || n > remaining {
					return errors.New("registry budget exceeded")
				}
				remaining -= n
				return nil
			})
			if err != nil && !os.IsNotExist(err) {
				return resolved, errors.New("cannot read the repository registry. Check the registry or pass --root for the main checkout")
			}
			for _, entry := range entries {
				if strings.EqualFold(entry.Repo, resolved.Repo) {
					if info, err := os.Stat(entry.Path); err == nil && info.IsDir() {
						resolved.RepoRoot = entry.Path
					}
					break
				}
			}
		}
	}
	root, _, err := workspace.ResolveCoordinatorRoot(gitcredential.WithLocalObservation(ctx), resolved.RepoRoot)
	if err != nil {
		// The shared resolver includes local paths in its diagnostic.
		return resolved, errors.New("cannot verify the main checkout from the managed worktree. Run from the main checkout or pass --root <main-checkout>")
	}
	resolved.RepoRoot = root
	return resolved, nil
}

func renderWeeklyReportMarkdown(w io.Writer, report workflow.WeeklyReport) error {
	number := func(n *int) string {
		if n == nil {
			return "Not observable"
		}
		return fmt.Sprint(*n)
	}
	// Buffer both the header and tables into one write so output errors propagate.
	var output strings.Builder
	fmt.Fprintf(&output, "# Weekly work report\n\nUTC start (inclusive) | UTC end (exclusive)\n--- | ---\n%s | %s\n\n", report.Start.Format(time.RFC3339), report.End.Format(time.RFC3339))
	fmt.Fprintln(&output, "Observation | Unit | Count | Denominator | Denominator unit | Unknown\n--- | --- | ---: | ---: | --- | ---:")
	for _, m := range report.Metrics {
		fmt.Fprintf(&output, "%s | %s | %s | %s | %s | %s\n", m.Name, m.Unit, number(m.Count), number(m.Denominator), m.DenominatorUnit, number(m.Unknown))
	}
	fmt.Fprintln(&output, "\nRole | Harness | Observed model | Policy revision | Runs | Total runs | Small sample\n--- | --- | --- | --- | ---: | ---: | ---")
	for _, g := range report.Groups {
		fmt.Fprintf(&output, "%s | %s | %s | %s | %d | %d | %t\n", g.Role, g.Harness, g.Model, g.Policy, g.Count, g.Denominator, g.SmallSample)
	}
	fmt.Fprintln(&output, "\n## Comparison factors")
	for _, factor := range report.ComparisonFactors {
		fmt.Fprintf(&output, "- %s\n", factor)
	}
	fmt.Fprintln(&output, "\n## Coverage")
	for _, code := range report.Coverage {
		fmt.Fprintf(&output, "- %s\n", code)
	}
	fmt.Fprintln(&output, "\n## Contributor references")
	for _, ref := range report.References {
		fmt.Fprintf(&output, "- %s %d", ref.Kind, ref.Number)
		if ref.URL != "" {
			fmt.Fprintf(&output, " <%s>", ref.URL)
		}
		fmt.Fprintf(&output, " · `%s`\n", ref.Command)
	}
	_, err := io.WriteString(w, output.String())
	return err
}
