package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/gitcredential"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/progress"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/validation"
	"github.com/supernovae/swarmos/internal/workspace"
	"os/exec"
	"strings"
)

func newSubmitCmd(rootOpts *RootOptions) *cobra.Command {
	var baseBranch string
	var acknowledged []int
	var asJSON bool
	var showProgress bool
	cmd := &cobra.Command{
		Use:   "submit [<issue-number>]",
		Short: "Validate the exact checkpoint and idempotently open its draft PR",
		Long: `Validate the exact checkpoint and idempotently open its linked draft PR.

The issue remains the approved work contract; the PR is its proposed implementation.
Submission completes the SwarmOS execution attempt, not final acceptance review.
The PR includes the plan, test plan, and validation evidence. A maintainer checks
each acceptance criterion against the implementation and observed results,
records the decision in the PR, and uses GitHub to mark it ready for review.
swarm issue review-plan approves the implementation plan, not the finished PR.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			p := rootOpts.operationProgress(cmd.Context(), cmd.ErrOrStderr(), showProgress)
			cmd.SetContext(p.RetryContext(progress.WithActivity(cmd.Context(), p.Activity())))
			defer func() {
				status := "completed"
				if runErr != nil {
					status = "failed"
				}
				p.Finish(status)
			}()
			var failedReport *validation.ValidationReport
			var readiness *validation.Readiness
			defer func() {
				if runErr != nil && failedReport != nil {
					if asJSON {
						outcome := map[string]any{"kind": "submission", "status": "failed", "error": messageOnly(runErr), "report": failedReport, "readiness": readiness}
						if action := nextActionOf(runErr); action != nil {
							outcome["next_action"] = action
						}
						_ = writeJSON(cmd, outcome)
					} else {
						writeValidationChecks(cmd, failedReport)
					}
				} else {
					if runErr != nil && readiness != nil && asJSON {
						_ = writeJSON(cmd, map[string]any{"kind": "submission", "status": "failed", "error": messageOnly(runErr), "readiness": readiness})
					} else {
						reportJSONFailure(cmd, asJSON, "submission", runErr)
					}
				}
			}()
			stops := stopContext{opts: rootOpts, resource: "issue"}
			defer func() { runErr = stops.stop(runErr) }()
			root := rootOpts.resolveRepoRoot()
			issue, worktree, err := resolveIssueAndWorktree(root, rootOpts.issueArgs(args))
			if err != nil {
				return err
			}
			stops.number = issue
			lock, err := lease.LockClaim(root, issue)
			if err != nil {
				return err
			}
			defer lease.UnlockClaim(lock)
			if err := refuseEmptySubmitEarly(cmd.Context(), root, worktree, issue); err != nil {
				return err
			}
			tr, manager, _, err := rootOpts.resolveLeaseManager(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if cmd.Flags().Changed("acknowledge-gap") && (rootOpts.Fork || manager.HasWorkerGateway()) {
				return fmt.Errorf("--acknowledge-gap is available only for direct upstream issues")
			}
			owner, claim, err := bindPersistedClaim(ctx, root, tr, manager, issue)
			if err != nil {
				return err
			}
			state, err := manager.GetCurrentState(ctx, issue)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("acknowledge-gap") {
				if state.ForkRepo != "" {
					return fmt.Errorf("--acknowledge-gap is unavailable for fork issues")
				}
				if err := manager.AuthorizeGapAcknowledgment(ctx, owner); err != nil {
					return err
				}
			}
			// Reject stale workers before default-branch discovery can update refs.
			if state.Lease.Status != "completed" {
				if err := manager.CheckClaim(ctx, issue, owner); err != nil {
					return err
				}
			}
			if err := requireIssueWorkspace(state); err != nil {
				return err
			}
			iss, unit, err := loadWorkUnit(ctx, tr, issue)
			if err != nil {
				return err
			}
			approvalCfg, _, err := approvedLeasePolicyContext(cmd.Context(), root, manager.UpstreamRemote(), state.BaseSHA)
			if err != nil {
				return err
			}
			if !lease.TaskApprovalCurrent(state, unit, approvalCfg) {
				return &lease.TaskApprovalError{IssueNumber: issue}
			}
			if err := lease.VerifyApproval(state, unit); err != nil {
				return fmt.Errorf("submission gate: %w", err)
			}
			expectedBase := state.BaseBranch
			if expectedBase == "" {
				expectedBase, err = defaultBaseBranch(root, manager.UpstreamRemote())
			}
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("base") && baseBranch != expectedBase {
				return fmt.Errorf("explicit --base %q differs from approved branch %q", baseBranch, expectedBase)
			}
			baseBranch = expectedBase
			if state.BaseBranch != "" {
				if _, err := workspace.ResolveBranchFrom(root, manager.UpstreamRemote(), state.BaseBranch); err != nil {
					return err
				}
			}
			if err := exec.CommandContext(ctx, "git", "check-ref-format", "--branch", baseBranch).Run(); err != nil {
				return fmt.Errorf("invalid PR base branch %q", baseBranch)
			}
			advisoryOut := cmd.OutOrStdout()
			if asJSON {
				advisoryOut = cmd.ErrOrStderr()
			}
			if state.Lease.Status == "completed" {
				if state.Lease.Owner != owner || state.Lease.ClaimID != claim || state.PRNumber == 0 {
					return fmt.Errorf("completed task has no submission for this claim")
				}
				if err := requireCleanHead(ctx, worktree, state.HeadSHA); err != nil {
					return err
				}
				r := lease.RecordedReadiness(state, unit.Acceptance)
				readiness = &r
				fmt.Fprint(advisoryOut, r.Text())
				// A completed fork receipt already passed first-submit gates and
				// coordinator PR verification. Imported validation stays advisory.
				if state.ForkRepo != "" {
					if state.SubmittedHeadSHA == "" || state.SubmittedHeadSHA != state.HeadSHA {
						return fmt.Errorf("completed fork submission does not match recorded head")
					}
				} else {
					if err := issueGapAdmission(ctx, manager, issue, owner, state.HeadSHA, unit, state, acknowledged, cmd.Flags().Changed("acknowledge-gap"), rootOpts.Fork, nil); err != nil {
						return err
					}
					if r.RequiredChecks != "passed" {
						return fmt.Errorf("trusted required checks are %s", r.RequiredChecks)
					}
				}
				if !rootOpts.Fork && state.ForkRepo == "" {
					if err := projectSubmitted(ctx, tr, issue); err != nil {
						return err
					}
				}

				if asJSON {
					outcome := map[string]any{"kind": "submission", "status": "submitted", "issue_number": issue, "pr_number": state.PRNumber, "pr_url": state.PRURL, "head_sha": state.HeadSHA}
					outcome["readiness"] = readiness
					return writeJSON(cmd, outcome)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Draft PR #%d already submitted for issue #%d (%s)\n", state.PRNumber, issue, state.PRURL)
				return nil
			}
			if err := manager.CheckClaim(ctx, issue, owner); err != nil {
				return err
			}
			cfg, duration, err := approvedLeasePolicyContext(cmd.Context(), root, manager.UpstreamRemote(), state.BaseSHA)
			if err != nil {
				return err
			}
			heartbeat := manager.StartHeartbeat(ctx, issue, owner, duration)
			defer heartbeat.Stop()
			ctx = heartbeat.Context()
			_, branch := workspace.ClaimCheckpointFrom(manager.UpstreamRemote(), rootOpts.Fork, rootOpts.effectiveForkRemote(), issue, iss.Title, state.Lease.ClaimID, state.Branch)
			p.Next("checkpoint")
			head, err := workspace.Checkpoint(ctx, worktree, branch, workspace.CheckpointOptions{
				WorkUnit: unit, Purpose: "submit", Detail: cfg.CommitMessageDetail(),
			})
			if err != nil {
				return err
			}
			if head == state.BaseSHA {
				return emptySubmitError(issue, state.BaseSHA)
			}
			p.Next("validation")
			validatedApproval := state
			validationOpts := validation.ValidateOptions{DirectIssueReuse: !rootOpts.Fork && !manager.HasWorkerGateway(), Version: Version, ClaimID: state.Lease.ClaimID, OnProgress: p.Observe, BaseSHA: state.BaseSHA, ForkMode: rootOpts.Fork || manager.HasWorkerGateway(), LookupEnv: rootOpts.lookupEnv, DependencyPolicy: rootOpts.dependencyPolicy(worktree)}
			acceptanceBefore, _ := validation.AcceptanceCandidateIdentity(ctx, worktree, validationOpts)
			report, reason, valErr := validation.ReuseWithReason(ctx, worktree, validationOpts, owner, state.Artifacts)
			if valErr == nil && report == nil {
				if validationOpts.DirectIssueReuse {
					fmt.Fprintln(cmd.ErrOrStderr(), "Running required checks: "+reason)
				}
				report, valErr = validation.Validate(ctx, worktree, unit, validationOpts)
			}
			writeValidationSkipNotice(cmd, report)
			if report != nil && report.Passed && !asJSON {
				writeValidationChecks(cmd, report)
			}
			if report != nil && report.Reused {
				fmt.Fprintln(cmd.ErrOrStderr(), report.Artifact.Summary)
			}
			var admission *submitAcceptance
			if report != nil {
				failedReport = report
				if acceptanceBefore != nil {
					after, identityErr := validation.AcceptanceCandidateIdentity(ctx, worktree, validationOpts)
					stable := identityErr == nil
					for k, v := range acceptanceBefore {
						if after[k] != v {
							stable = false
						}
					}
					if stable {
						if rootOpts.Fork || manager.HasWorkerGateway() {
							admission = captureSubmitAcceptance(state, after, report)
						}
						for k, v := range after {
							report.Artifact.Metadata[k] = v
						}
					}
				}
				report.Artifact.Metadata = lease.TesterMetadata(state, report.Artifact.Metadata)
				lease.PreserveTesterGuidance(state, &report.Artifact)
				lease.PreserveAcceptanceEvidence(state, &report.Artifact)
				if admission != nil {
					admission.report = report.Artifact
				}
				if _, err := manager.RecordTrustedValidation(ctx, issue, owner, report.Artifact); err != nil {
					return errors.Join(valErr, err)
				}
			}
			checks := "unavailable"
			snapshot := validation.AcceptanceSnapshot{State: "missing"}
			if report != nil {
				checks = "failed"
				if report.Passed {
					checks = "passed"
				}
				snapshot = validation.AcceptanceSnapshotFromMetadata(report.Artifact.Metadata)
			}
			r := validation.NewReadiness(checks, unit.Acceptance, snapshot)
			readiness = &r
			fmt.Fprint(advisoryOut, r.Text())
			if valErr != nil {
				return errors.Join(fmt.Errorf("trusted validation failed: %w", valErr), r.SubmissionError(issue, rootOpts.Fork))
			}
			if checks != "passed" {
				return fmt.Errorf("trusted required checks are %s", checks)
			}
			state, err = manager.GetCurrentState(ctx, issue)
			if err != nil {
				return err
			}
			if err := issueGapAdmission(ctx, manager, issue, owner, head, unit, state, acknowledged, cmd.Flags().Changed("acknowledge-gap"), rootOpts.Fork, admission); err != nil {
				return err
			}

			if !rootOpts.Fork && !manager.HasWorkerGateway() {
				ctx = lease.WithGapSubmission(ctx, head)
			}
			if err := requireCleanHead(ctx, worktree, head); err != nil {
				return fmt.Errorf("validation changed the candidate; review and rerun submission: %w", err)
			}
			freshness := checkSubmissionFreshnessFrom(ctx, root, manager.UpstreamRemote(), baseBranch, state.BaseSHA, head)

			fmt.Fprint(advisoryOut, freshness.advisory())
			var policyWarning *workspace.HarnessPolicyWarning
			if unit.AllowHarnessChanges && freshness.TargetSHA != "" {
				policyWarning, _ = workspace.ObserveHarnessPolicy(ctx, root, state.BaseSHA, state.PolicyTreeDigest, freshness.TargetSHA)
				fmt.Fprint(advisoryOut, prepareHarnessPolicyWarning(policyWarning, issue, state.PRNumber, rootOpts))
			}
			if state.BaseBranch != "" {
				if _, err := workspace.ResolveBranchFrom(root, manager.UpstreamRemote(), baseBranch); err != nil {
					return err
				}
			}
			if err := manager.BeginPublicationAttempt(ctx, issue, owner); err != nil {
				return err
			}
			p.Next("checkpoint push/record")
			// GitHub publishes this head and the fenced state in one atomic Git push.
			if rootOpts.Fork {
				if err := workspace.PushForkCheckpointFrom(ctx, root, manager.UpstreamRemote(), rootOpts.effectiveForkRemote(), branch, head); err != nil {
					return err
				}
			}
			state, err = manager.RecordCheckpoint(ctx, issue, owner, branch, head)
			if err != nil {
				return err
			}
			if err := manager.CheckClaim(ctx, issue, owner); err != nil {
				return err
			}
			prTitle := fmt.Sprintf("%s (#%d)", iss.Title, issue)
			stateRef := manager.LedgerLayout().StateRef(issue)
			prSection := draftPRSectionWithContext(unit, state, stateRef, lease.PublicProjectionContext(tr), manager.UpstreamRemote())
			if !rootOpts.Fork && !manager.HasWorkerGateway() && state.ForkRepo == "" {
				scope := unavailableCheckpointScope(state.BaseSHA, state.HeadSHA, "recorded checkpoint or approval differs from validation")
				if state.HeadSHA == head && report.HeadSHA == head && state.BaseSHA == report.BaseSHA &&
					state.BaseSHA == validatedApproval.BaseSHA &&
					state.BaseBranch == validatedApproval.BaseBranch && state.TaskDigest == validatedApproval.TaskDigest &&
					state.PolicyDigest == validatedApproval.PolicyDigest && state.PolicyTreeDigest == validatedApproval.PolicyTreeDigest &&
					state.EffectiveGate == validatedApproval.EffectiveGate && state.ApprovedBy == validatedApproval.ApprovedBy &&
					state.ApprovedAt.Equal(validatedApproval.ApprovedAt) {
					scope = compareCheckpointScope(ctx, root, state.BaseSHA, head, unit.ExpectedWrites)
				}
				prSection += scope.description()
			}
			retryCommand := strings.Split(submissionRecoveryCommand(0, rootOpts), " pr rebase ")[0] + fmt.Sprintf(" issue submit %d", issue)
			prHead := branch
			if rootOpts.Fork {
				forkOwner := owner
				if parts := strings.Split(strings.TrimSpace(state.ForkRepo), "/"); len(parts) == 2 && parts[0] != "" {
					forkOwner = parts[0]
				}
				prHead = forkOwner + ":" + branch
			}
			p.Next("draft PR create/update")
			pr, err := tr.FindDraftPR(ctx, prHead, baseBranch)
			if err != nil {
				return err
			}
			outside := ""
			if pr != nil {
				outside = pr.Body
			}
			number := 0
			if pr != nil {
				number = pr.Number
			}
			prBody, err := lease.ComposePRDescription(outside, "issue-description", prSection+lease.DescriptionText(freshness.conflictNote(number, issue, rootOpts)), stateRef, issue)
			if err != nil {
				return err
			}
			if err := manager.BeginPublicationAttempt(ctx, issue, owner); err != nil {
				return err
			}
			if pr == nil {
				pr, err = tr.CreateDraftPR(ctx, tracker.DraftPRRequest{IssueNumber: issue, Title: prTitle, Body: prBody, Head: prHead, Base: baseBranch})
			} else {
				pr, err = tr.UpdateDraftPR(ctx, pr.Number, prTitle, prBody)
			}
			if err != nil || pr == nil {
				if err == nil {
					err = fmt.Errorf("tracker returned no PR")
				}
				return fmt.Errorf("PR publication/description update failed; a PR may already exist; retry the same command: %s: %w", retryCommand, err)
			}
			if note := freshness.conflictNote(pr.Number, issue, rootOpts); note != "" {
				fmt.Fprint(advisoryOut, note)
				prBody, err = lease.ComposePRDescription(prBody, "issue-description", prSection+lease.DescriptionText(note), stateRef, issue)
				if err != nil {
					return err
				}
				if err := manager.BeginPublicationAttempt(ctx, issue, owner); err != nil {
					return err
				}
				updated, updateErr := tr.UpdateDraftPR(ctx, pr.Number, prTitle, prBody)
				if updateErr != nil || updated == nil {
					if updateErr == nil {
						updateErr = fmt.Errorf("tracker returned no PR")
					}
					return fmt.Errorf("PR #%d was published but description update failed; retry the same command: %s: %w", pr.Number, retryCommand, updateErr)
				}
				pr = updated
			}
			p.Next("submission record")
			submittedState, err := manager.RecordSubmission(ctx, issue, owner, pr.Number, pr.HTMLURL)
			if err != nil {
				return err
			}
			if submittedState != nil && strings.TrimSpace(submittedState.PRURL) != "" {
				pr.HTMLURL = submittedState.PRURL
			}
			if asJSON {
				outcome := map[string]any{"kind": "submission", "status": "submitted", "issue_number": issue, "pr_number": pr.Number, "pr_url": pr.HTMLURL, "head_sha": head, "base_freshness": freshness, "report": report}
				outcome["readiness"] = readiness
				if policyWarning != nil {
					prepareHarnessPolicyWarning(policyWarning, issue, pr.Number, rootOpts)
					outcome["harness_policy_warning"] = policyWarning
				}
				return writeJSON(cmd, outcome)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Submitted draft PR #%d for issue #%d on %s (%s)\n", pr.Number, issue, branch, pr.HTMLURL)
			return nil
		},
	}
	cmd.Flags().IntSliceVar(&acknowledged, "acknowledge-gap", nil, "Acknowledge every unmet one-based criterion index (repeat for each gap; maintainer only)")
	cmd.Flags().StringVar(&baseBranch, "base", "", "Target branch name for the draft PR (must match the approved target)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the durable submission identity")
	cmd.Flags().BoolVar(&showProgress, "progress", true, "Report progress on stderr")
	return cmd
}

func requireCleanHead(ctx context.Context, root, expected string) error {
	head, err := gitcredential.Output(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(head)) != expected {
		return fmt.Errorf("candidate HEAD changed from checkpoint %s", expected)
	}
	status, err := gitcredential.Output(ctx, root, "status", "--porcelain")
	if err != nil {
		return err
	}
	if len(status) != 0 {
		return fmt.Errorf("candidate has uncheckpointed changes")
	}
	return nil
}

func projectSubmitted(ctx context.Context, tr tracker.Tracker, issue int) error {
	for _, label := range []string{"swarm:in-progress", "swarm:claimed"} {
		if err := tr.RemoveLabel(ctx, issue, label); err != nil {
			return err
		}
	}
	return tr.AddLabels(ctx, issue, []string{"swarm:pr-open"})
}

// defaultBaseBranch retains legacy default-only submission during a failed refresh.
// Explicit recorded targets use ResolveBranchFrom and never enter this fallback.
func defaultBaseBranch(root, upstreamRemote string) (string, error) {
	if hasSubmissionRemote(context.Background(), root, upstreamRemote) {
		_, _ = workspace.ResolveBaseFrom(root, upstreamRemote)
		out, err := gitcredential.Output(context.Background(), root, "symbolic-ref", "--quiet", "--short", "refs/remotes/"+upstreamRemote+"/HEAD")
		if err != nil {
			return "", fmt.Errorf("cannot discover remote default branch")
		}
		return strings.TrimPrefix(strings.TrimSpace(string(out)), upstreamRemote+"/"), nil
	}
	return workspace.BaseBranchName(root, upstreamRemote, "")
}

func draftPRSection(unit *contract.WorkUnit, state *lease.IssueState, stateRef string, remote ...string) string {
	return draftPRSectionWithContext(unit, state, stateRef, lease.ProjectionContext{}, remote...)
}

func draftPRSectionWithContext(unit *contract.WorkUnit, state *lease.IssueState, stateRef string, context lease.ProjectionContext, remote ...string) string {
	return lease.DescriptionIssueSection(unit, state, stateRef, context, remote...)
}

func formatDraftPRBody(unit *contract.WorkUnit, state *lease.IssueState, stateRef string) string {
	body, _ := lease.ComposePRDescription("", "issue-description", draftPRSection(unit, state, stateRef), stateRef, unit.IssueNumber)
	return body
}

func emptySubmitError(issue int, base string) error {
	return fmt.Errorf("issue #%d has no commits beyond approved base %s; run swarm issue work %d --phase implement", issue, base, issue)
}
func refuseEmptySubmitEarly(ctx context.Context, root, worktree string, issue int) error {
	base, err := lease.LoadClaimBaseHint(root, issue)
	if err != nil || base == "" {
		return nil
	}
	count, err := workspace.CommitsBeyond(ctx, worktree, base)
	if err != nil || count != 0 {
		return nil
	}
	dirty, err := workspace.HasCheckpointableChanges(ctx, worktree)
	if err != nil || dirty {
		return nil
	}
	return emptySubmitError(issue, base)
}

func issueGapAdmission(ctx context.Context, manager *lease.Manager, issue int, owner, head string, unit *contract.WorkUnit, state *lease.IssueState, indices []int, explicit, fork bool, preserved *submitAcceptance) error {
	candidate := *state
	candidate.HeadSHA = head
	r := lease.RecordedReadiness(&candidate, unit.Acceptance)
	if (fork || manager.HasWorkerGateway()) && preserved != nil && preserved.matches(state, head) {
		checks := "failed"
		if preserved.report.Verdict == "PASS" {
			checks = "passed"
		}
		r = validation.NewReadiness(checks, unit.Acceptance, preserved.snapshot)
		if r.RequiredChecks != "passed" {
			return fmt.Errorf("trusted required checks are %s", r.RequiredChecks)
		}
	}
	if explicit {
		var err error
		state, err = manager.RecordGapAcknowledgment(ctx, issue, owner, head, indices)
		if err != nil {
			return err
		}
		candidate = *state
		candidate.HeadSHA = head
	}
	if !fork && !manager.HasWorkerGateway() && len(lease.KnownGaps(&candidate, unit)) > 0 {
		return nil
	}
	if err := r.SubmissionError(issue, fork); err != nil {
		if !fork && !manager.HasWorkerGateway() {
			return fmt.Errorf("%w; an authorized maintainer may repeat --acknowledge-gap <index> for every unmet criterion", err)
		}
		return err
	}
	return nil
}

// submitAcceptance is ephemeral admission authority. It is never written into
// the imported report or used by readiness projections outside this submit.
type submitAcceptance struct {
	before          lease.IssueState
	identity        map[string]string
	snapshot        validation.AcceptanceSnapshot
	previousVersion int
	report          contract.Artifact
}

var submitIdentityKeys = []string{"head_sha", "base_sha", "validation_claim", "validation_base", "validation_tree", "validation_policy"}

func latestSubmitValidation(st *lease.IssueState) *contract.Artifact {
	for i := len(st.Artifacts) - 1; i >= 0; i-- {
		if st.Artifacts[i].Type == contract.ArtifactValidation {
			return &st.Artifacts[i]
		}
	}
	return nil
}

func captureSubmitAcceptance(st *lease.IssueState, identity map[string]string, report *validation.ValidationReport) *submitAcceptance {
	dst := contract.Artifact{Metadata: map[string]string{
		"head_sha": report.HeadSHA, "base_sha": report.BaseSHA,
	}}
	if report.HeadSHA == "" || report.BaseSHA != st.BaseSHA ||
		report.Artifact.Metadata["head_sha"] != report.HeadSHA ||
		report.Artifact.Metadata["base_sha"] != report.BaseSHA {
		return nil
	}
	for _, k := range submitIdentityKeys[2:] {
		if identity[k] == "" {
			return nil
		}
		dst.Metadata[k] = identity[k]
	}
	lease.PreserveAcceptanceEvidence(st, &dst)
	if _, ok := dst.Metadata[validation.AcceptanceEvidenceKey]; !ok {
		return nil
	}
	snapshot := validation.AcceptanceSnapshotFromMetadata(dst.Metadata)
	if snapshot.State != "valid" {
		return nil
	}
	previous := latestSubmitValidation(st)
	if previous == nil {
		return nil
	}
	return &submitAcceptance{before: *st, identity: dst.Metadata, snapshot: snapshot, previousVersion: previous.Version, report: report.Artifact}
}

func (s *submitAcceptance) matches(st *lease.IssueState, head string) bool {
	before := &s.before
	if st.Lease.Owner != before.Lease.Owner || st.Lease.ClaimID != before.Lease.ClaimID ||
		st.TaskDigest != before.TaskDigest || st.PolicyDigest != before.PolicyDigest ||
		st.PolicyTreeDigest != before.PolicyTreeDigest || st.BaseSHA != before.BaseSHA ||
		st.HeadSHA != before.HeadSHA || head != s.identity["head_sha"] {
		return false
	}
	latest := latestSubmitValidation(st)
	// Validation artifacts replace their predecessor and increment its version.
	// Exactly one recording must separate capture and admission, and that report
	// must be the one this submit produced.
	if latest == nil || latest.Version != s.previousVersion+1 ||
		latest.Body != s.report.Body || latest.Verdict != s.report.Verdict {
		return false
	}
	for _, k := range submitIdentityKeys {
		if latest.Metadata[k] != s.identity[k] {
			return false
		}
	}
	return true
}
