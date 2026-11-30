package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/workflow"
)

func newLessonsCmd(rootOpts *RootOptions) *cobra.Command {
	var limit int
	var apply bool
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "lessons",
		Short: "Propose additions to .swarm/rules/lessons.md from what agents learned in merged PRs",
		Long: "Collects the \"What we learned\" notes agents recorded in recently merged SwarmOS PRs, skips lessons " +
			".swarm/rules/lessons.md already has, and lists the rest. With --apply, appends them to the local file " +
			"so you can review and commit them like any other change.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			defer func() { reportJSONFailure(cmd, asJSON, "lessons", runErr) }()
			if limit <= 0 {
				return fmt.Errorf("--limit must be a positive number of pull requests")
			}
			repoRoot := rootOpts.resolveRepoRoot()
			tr, mgr, cfg, err := rootOpts.resolveLeaseManager(cmd)
			if err != nil {
				return err
			}
			eng := workflow.NewEngineWithManagerOptions(repoRoot, tr, mgr, cfg, rootOpts.Fork, rootOpts.effectiveForkRemote(), rootOpts.engineOptions())
			report, err := eng.HarvestLessons(cmd.Context(), repoRoot, limit, apply)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd, map[string]any{"kind": "lessons", "report": report})
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Checked %d recently closed PRs (%d merged).\n", report.ScannedPRs, report.MergedPRs)
			if len(report.Proposed) == 0 {
				fmt.Fprintf(out, "No new lessons to add to %s.\n", report.Path)
				return nil
			}
			verb := "New lessons for"
			if report.Applied {
				verb = "Added to"
			}
			fmt.Fprintf(out, "%s %s:\n", verb, report.Path)
			for _, l := range report.Proposed {
				fmt.Fprintf(out, "  - %s (learned in #%d, PR #%d)\n", l.Text, l.IssueNumber, l.PRNumber)
			}
			if report.Applied {
				fmt.Fprintln(out, "Review the change with `git diff`, edit anything that reads wrong, and commit it. New tasks pick it up once it is merged.")
			} else {
				fmt.Fprintln(out, "Run again with --apply to append these to the file.")
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "How many recently closed pull requests to check")
	cmd.Flags().BoolVar(&apply, "apply", false, "Append new lessons to .swarm/rules/lessons.md in the local checkout")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the lessons report as JSON")
	return cmd
}

func newReviewLessonCmd(opts *RootOptions) *cobra.Command {
	var requestPath, proposalPath string
	var asJSON bool
	cmd := &cobra.Command{
		Use:               "review-lesson (--request REQUEST.json | --check PROPOSAL.json)",
		Short:             "Review a committed lesson against retrospective and Git evidence",
		Args:              cobra.NoArgs,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) (runErr error) {
			defer func() {
				diagnostic := runErr
				var pathErr *os.PathError
				if asJSON && errors.As(runErr, &pathErr) {
					diagnostic = fmt.Errorf("lesson review file: %w", pathErr.Err)
				}
				reportJSONFailure(cmd, asJSON, "review-lesson", diagnostic)
			}()
			requestMode := cmd.Flags().Changed("request")
			checkMode := cmd.Flags().Changed("check")
			if requestMode == checkMode {
				return errors.New("provide exactly one of --request or --check")
			}
			root := opts.resolveRepoRoot()
			if requestMode {
				var request workflow.LessonReviewRequest
				if err := readLessonReviewJSON(requestPath, 2<<20, &request); err != nil {
					return err
				}
				proposal, err := workflow.PreviewLessonReview(cmd.Context(), root, request)
				if err != nil {
					return err
				}
				return writeJSON(cmd, proposal)
			}
			var saved workflow.LessonReviewProposal
			if err := readLessonReviewJSON(proposalPath, 32<<20, &saved); err != nil {
				return err
			}
			proposal, err := workflow.CheckLessonReview(cmd.Context(), root, saved)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd, proposal)
			}
			diagnostic := cmd.ErrOrStderr()
			r := proposal.Request
			fmt.Fprintf(diagnostic, "%s %s:%d (%s), owner %+q, base %s, evidence window [%s, %s)\n",
				proposal.Status, proposal.Path, r.Line, r.Decision, r.Owner, r.Base, r.Retrospective.Start, r.Retrospective.End)
			for _, cite := range r.Outcomes {
				fmt.Fprintf(diagnostic, "  Saved %s #%d (%s) %+q\n", cite.Kind, cite.Number, cite.Position, cite.Note)
			}
			for _, cite := range proposal.SourceExcerpts {
				fmt.Fprintf(diagnostic, "  Git %s:%+q:%d (%s) %+q\n    %+q\n", cite.Commit, cite.Path, cite.Line, cite.Position, cite.Excerpt, cite.Note)
			}
			if r.EvidenceGap != "" {
				fmt.Fprintf(diagnostic, "  Evidence gap %+q\n", r.EvidenceGap)
			}
			for _, note := range proposal.Limitations {
				fmt.Fprintln(diagnostic, " ", note)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), proposal.Patch)
			return err
		},
	}
	cmd.Flags().StringVar(&requestPath, "request", "", "Path to a JSON request file")
	cmd.Flags().StringVar(&proposalPath, "check", "", "Path to a saved JSON proposal file")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit JSON, including the result and patch when rechecking")
	return cmd
}

func readLessonReviewJSON(path string, limit int64, dst any) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("lesson review input must be a regular JSON file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > limit || !utf8.Valid(data) {
		return errors.New("lesson review input must be bounded UTF-8 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("decode lesson review JSON: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("lesson review input must contain a single JSON value")
	}
	return nil
}
