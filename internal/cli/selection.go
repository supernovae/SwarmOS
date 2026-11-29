package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/node"
	"github.com/supernovae/swarmos/internal/registry"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workflow"
	"github.com/supernovae/swarmos/internal/workspace"
)

var errNoReadyWork = errors.New("no approved ready work matches this node")

type skippedIssue struct {
	Repo        string `json:"repo"`
	IssueNumber int    `json:"issue_number"`
	Reason      string `json:"reason"`
	NextStep    string `json:"next_step"`
}

// noReadyError retains candidate context without changing claim/node exit semantics.
type noReadyError struct {
	skipped    []skippedIssue
	showAction bool
	guidance   string
	cause      error
	action     *NextAction
	text       string
}

func (e *noReadyError) Error() string {
	if e.showAction {
		return e.human()
	}
	return e.text
}
func (e *noReadyError) Unwrap() error { return e.cause }
func (e *noReadyError) Is(target error) bool {
	return target == errNoReadyWork || errors.Is(e.cause, target)
}
func (e *noReadyError) human() string { return e.text + e.guidance + renderNextAction(e.action) }

type pulledWorkUnit struct {
	SkippedIssues []skippedIssue `json:"skipped_issues,omitempty"`
	Repo          string
	RepoRoot      string
	Backend       string
	Issue         *tracker.Issue
	WorkUnit      *contract.WorkUnit
	State         *lease.IssueState
	TargetPhase   string
	WorktreePath  string
	BranchName    string
	Overlap       *overlapSelection
}

// overlapSelection explains how in-flight write overlap ordered a --next
// selection. It is advisory: it reorders candidates but never refuses one.
type overlapSelection struct {
	workflow.TouchpointOverlap
	// Complete is false when comparison coverage is incomplete, so the
	// score may undercount overlap.
	Complete bool `json:"complete"`
	// InFlight is the number of active claims considered for comparison.
	InFlight int `json:"in_flight"`
	// Deferred lists candidates the ready order placed earlier that were
	// moved behind this one because they overlap more in-flight work.
	Deferred []int  `json:"deferred,omitempty"`
	Reason   string `json:"reason"`
}

func pullNextReadyIssue(ctx context.Context, cmd *cobra.Command, rootOpts *RootOptions, allRepos bool, opts workflow.WorkOptions, durOverride time.Duration) (*pulledWorkUnit, error) {
	return pullNextReadyIssueResolved(ctx, cmd, rootOpts, allRepos, opts, durOverride, rootOpts.resolveTargetLeaseManager)
}

func pullNextReadyIssueResolved(ctx context.Context, cmd *cobra.Command, rootOpts *RootOptions, allRepos bool, opts workflow.WorkOptions, durOverride time.Duration, resolve func(*cobra.Command, registry.RepoEntry) (tracker.Tracker, *lease.Manager, *contract.SwarmConfig, error), policies ...*nodeSelectionPolicy) (*pulledWorkUnit, error) {
	var policy *nodeSelectionPolicy
	if len(policies) > 0 {
		policy = policies[0]
	}
	if err := contract.ValidatePhase(opts.Phase); err != nil {
		return nil, err
	}
	if err := contract.ValidateGate(opts.Gate); err != nil {
		return nil, err
	}
	targets, err := rootOpts.resolveTargets(allRepos)
	if err != nil {
		return nil, err
	}
	nodeProf, err := node.LoadOrDetectProfile(rootOpts.nodeConfigPath())
	if err != nil {
		return nil, err
	}
	var skipped []skippedIssue
	var pending *noReadyError
	reserveFinal := false
	defer func() {
		if pending != nil && !reserveFinal {
			fmt.Fprintln(progressWriter(cmd), pending.human())
		}
	}()
	block := func(err error, number int, repo, path, backend string) {
		if pending != nil {
			fmt.Fprintln(progressWriter(cmd), pending.human())
		}
		selected := *rootOpts
		selected.Repo, selected.RepoRoot = repo, ""
		c := stopContext{opts: &selected, resource: "issue", number: number}
		pending = &noReadyError{cause: err, action: c.classify(err), text: fmt.Sprintf("Issue #%d: %s", number, messageOnly(err))}
		var stopped *stopError
		if errors.As(c.stop(err), &stopped) {
			pending.guidance = stopped.guidance
		}

		next := strings.TrimSpace(pending.guidance + renderNextAction(pending.action))
		if next == "" {
			next = messageOnly(err)
		}
		skipped = append(skipped, skippedIssue{Repo: repo, IssueNumber: number, Reason: messageOnly(err), NextStep: next})
		pending.skipped = skipped
	}
	for _, target := range targets {
		tr, mgr, cfg, err := resolve(cmd, target)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", target.Repo, err)
		}
		mgr.SetNodeProfile(nodeProf)
		issues, err := tr.ListIssues(ctx, tracker.IssueFilter{State: "open", Labels: []string{cfg.Security.ReadyLabel}})
		if err != nil {
			return nil, err
		}
		issues, err = orderReadyIssues(ctx, tr, issues, cmd.ErrOrStderr())
		if err != nil {
			return nil, err
		}
		readState, err := selectionStateReader(ctx, mgr, cmd.ErrOrStderr())
		if err != nil {
			return nil, err
		}
		issues, overlaps, err := orderByOverlap(ctx, tr, readState, target.Path, issues, rootOpts.now(), cmd.ErrOrStderr())
		if err != nil {
			return nil, err
		}
		owner, err := tr.CurrentUser(ctx)
		if err != nil || owner == "" {
			return nil, fmt.Errorf("resolve worker identity: %w", err)
		}
		engine := workflow.NewEngineWithManagerOptions(target.Path, tr, mgr, cfg, rootOpts.Fork, rootOpts.effectiveForkRemote(), rootOpts.engineOptions())
		for _, issue := range issues {
			if policy != nil && policy.excluded(target.Repo, issue.Number) {
				continue
			}
			if issue.IsParent() || slices.Contains(issue.Labels, "swarm:pr-open") {
				continue
			}
			wu, err := contract.ParseWorkUnitFromIssueWithRoot(issue.Number, issue.Title, issue.Body, target.Path)
			if err != nil {
				continue
			}
			state, err := readState(ctx, issue.Number)
			if errors.Is(err, coordination.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if state == nil || state.Decomposition != nil || state.Lease.Status == "completed" ||
				state.Lease.Status == "active" && state.Lease.ExpiresAt.After(rootOpts.now()) {
				continue
			}
			if err := mgr.VerifyDependencies(ctx, wu); err != nil {
				if errors.Is(err, lease.ErrDependenciesUnmet) {
					block(err, issue.Number, target.Repo, target.Path, target.Backend)
					continue
				}
				return nil, err
			}
			if !node.MatchesCapabilities(nodeProf, wu.RequiredCapabilities) {
				continue
			}

			approvedCfg, err := harness.LoadConfigAtContext(ctx, target.Path, state.BaseSHA)
			if err != nil {
				return nil, err
			}
			if !lease.TaskApprovalCurrent(state, wu, approvedCfg) {
				block(&lease.TaskApprovalError{IssueNumber: issue.Number}, issue.Number, target.Repo, target.Path, target.Backend)
				continue
			}

			if err := engine.CheckIssueContinuationContext(ctx, state, cfg, opts); err != nil {
				block(err, issue.Number, target.Repo, target.Path, target.Backend)
				continue
			}
			phase := opts.Phase
			if phase == "" {
				phase = "all"
			}
			if !opts.IssueContinuation && phase == "all" && state.Lease.Status == "handoff" && state.Lease.NextPhase != "" {
				phase = state.Lease.NextPhase
			}
			if !opts.IssueContinuation && (phase == "all" || phase == "plan") {
				if err := mgr.CheckPlanReplanContext(ctx, state); err != nil {
					if errors.Is(err, lease.ErrPlanReplanLimit) {
						block(err, issue.Number, target.Repo, target.Path, target.Backend)
						if policy != nil {
							policy.exhausted(target, issue.Number, err)
						}
						continue
					}
					return nil, err
				}
			}
			if state.EffectiveGate == contract.GateHuman && phase != "plan" {
				hasPlan := false
				for _, artifact := range state.Artifacts {
					hasPlan = hasPlan || artifact.Type == contract.ArtifactDesign
				}
				if hasPlan {
					if err := lease.VerifyApproval(state, wu); err != nil {
						block(err, issue.Number, target.Repo, target.Path, target.Backend)
						continue // A human decision unblocks this task.
					}
					if phase == "review" {
						phase = "implement"
					}
				}
			}
			if !node.SupportsPhaseCapability(nodeProf, phase) {
				continue
			}
			// Match issue admission: explicit PR work uses its own revision path.
			if opts.PRNumber == 0 && state.PRRevision != nil {
				block(fmt.Errorf("pending PR revision #%d", state.PRRevision.Number), issue.Number, target.Repo, target.Path, target.Backend)
				selected := *rootOpts
				selected.Repo, selected.RepoRoot = target.Repo, ""
				pending.action = &NextAction{Reason: "pending_pr_revision", Argv: (stopContext{opts: &selected}).argv(false, "pr", "work", strconv.Itoa(state.PRRevision.Number))}
				skipped[len(skipped)-1].NextStep = strings.TrimSpace(renderNextAction(pending.action))
				continue
			}
			selection := opts
			selection.RepoRoot, selection.IssueNumber, selection.Phase = target.Path, issue.Number, phase
			preflight, err := engine.PreflightForClaim(ctx, selection)
			if err != nil {
				return nil, err
			}
			duration := durOverride
			if duration <= 0 {
				duration, err = time.ParseDuration(preflight.Config.Lease.Duration)
				if err != nil {
					return nil, err
				}
			}
			lock, err := lease.LockClaim(target.Path, issue.Number)
			if err != nil {
				continue
			}
			role := workflow.LeadRole(phase)
			var claimed *lease.IssueState
			err = opts.SetupProgress.ReportSetupPhase(ctx, issue.Number, "claim", func() error {
				claimed, err = engine.AcquireAfterPreflight(ctx, selection, preflight, owner, preflight.Agents[role], phase, duration)
				return err
			})
			if err != nil {
				lease.UnlockClaim(lock)
				var refusal *lease.ClaimBaseApprovalError
				if errors.As(err, &refusal) {
					block(err, issue.Number, target.Repo, target.Path, target.Backend)
					continue
				}
				if errors.Is(err, lease.ErrApprovalRequired) {
					block(&lease.TaskApprovalError{IssueNumber: issue.Number, Err: err}, issue.Number, target.Repo, target.Path, target.Backend)
					continue
				}
				if errors.Is(err, lease.ErrAlreadyClaimed) || errors.Is(err, lease.ErrClaimRaceLost) {
					continue
				}
				return nil, err
			}
			if claimed.ClaimPreviousBase != "" {
				fmt.Fprintf(progressWriter(cmd), "Issue #%d: base %s -> %s\n", issue.Number, claimed.ClaimPreviousBase, claimed.BaseSHA)
			}
			overlap := overlaps[issue.Number]
			if overlap.InFlight > 0 || !overlap.Complete {
				fmt.Fprintf(progressWriter(cmd), "Issue #%d selected: %s\n", issue.Number, overlap.Reason)
			}
			setup := func() (*pulledWorkUnit, error) {
				if err := lease.SaveClaimToken(target.Path, issue.Number, claimed.Lease.ClaimID, claimed.BaseSHA); err != nil {
					return nil, err
				}
				checkpointRemote, targetBranch := workspace.ClaimCheckpointFrom(mgr.UpstreamRemote(), rootOpts.Fork, rootOpts.effectiveForkRemote(), issue.Number, issue.Title, claimed.Lease.ClaimID, claimed.Branch)
				var worktree, branch string
				err = opts.SetupProgress.ReportSetupPhase(ctx, issue.Number, "workspace", func() error {
					worktree, branch, err = mgr.ProvisionIssueWorkspace(ctx, claimed, owner, issue.Title, checkpointRemote, targetBranch, rootOpts.Fork)
					return err
				})
				if err != nil {
					return nil, err
				}
				if err := opts.SetupProgress.ReportSetupPhase(ctx, issue.Number, "bundle", func() error {
					wf, err := harness.LoadWorkflowAtContext(ctx, target.Path, wu.Workflow, claimed.BaseSHA)
					if err != nil {
						return err
					}
					return workspace.CompileHarnessBundleAt(worktree, wu, wf, claimed.Artifacts, role, claimed.EffectiveGate, claimed.BaseSHA)
				}); err != nil {
					return nil, err
				}
				return &pulledWorkUnit{Repo: target.Repo, RepoRoot: target.Path, Backend: target.Backend, Issue: issue,
					SkippedIssues: skipped, WorkUnit: wu, State: claimed, TargetPhase: phase, WorktreePath: worktree, BranchName: branch, Overlap: overlap}, nil
			}
			pulled, err := setup()
			if err != nil {
				_, releaseErr := mgr.Release(ctx, issue.Number, owner, "claim setup failed")
				lease.UnlockClaim(lock)
				return nil, errors.Join(err, releaseErr)
			}
			lease.UnlockClaim(lock)
			return pulled, nil
		}
	}
	if pending != nil {
		reserveFinal = true
		return nil, pending
	}
	return nil, errNoReadyWork
}

func (o *RootOptions) resolveTargets(allRepos bool) ([]registry.RepoEntry, error) {
	if allRepos {
		reg := registry.New(o.registryPath())
		entries, err := reg.List()
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("no repositories registered (run `swarm repo add` first)")
		}
		// Resolve every target before any is used, so one unknown main
		// checkout cannot leave earlier targets half processed.
		for i := range entries {
			root, _, err := workspace.ResolveCoordinatorRoot(context.Background(), entries[i].Path)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", entries[i].Repo, err)
			}
			entries[i].Path = root
			entries[i].Backend, err = harness.ConfiguredTracker(root)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", entries[i].Repo, err)
			}
		}
		return entries, nil
	}

	root := o.resolveRepoRoot()
	slug := o.Repo
	if slug == "" {
		slug = o.detectUpstreamSlug(root)
		if slug == "" {
			slug = "local/repo"
		}
	}
	backend, err := harness.ConfiguredTracker(root)
	if err != nil {
		return nil, err
	}
	return []registry.RepoEntry{
		{
			Repo:    slug,
			Path:    root,
			Backend: backend,
		},
	}, nil
}

// orderByOverlap stable-sorts candidates (already in ready order) by how many
// in-flight claims their declared writes overlap, so equal scores keep the
// ready order. In-flight work is read from every open issue, ready or not,
// with an active unexpired lease. Read failures other than cancellation degrade
// to a warning and a partial signal. Eligibility shares the advisory snapshot;
// claiming independently reads fresh state.
func orderByOverlap(ctx context.Context, tr tracker.Tracker, readState func(context.Context, int) (*lease.IssueState, error), repoRoot string, issues []*tracker.Issue, now time.Time, stderr io.Writer) ([]*tracker.Issue, map[int]*overlapSelection, error) {
	inFlight := make(map[int][]string)
	complete, failed := true, 0
	var firstErr error
	open, listErr := tr.ListIssues(ctx, tracker.IssueFilter{State: "open"})
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if listErr != nil {
		open = nil
		complete = false
		fmt.Fprintf(stderr, "warning: cannot list open issues for overlap scheduling; using ready order: %v\n", listErr)
	}
	for _, issue := range open {
		if issue == nil || issue.IsParent() {
			continue
		}
		state, err := readState(ctx, issue.Number)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if errors.Is(err, coordination.ErrNotFound) || err == nil && state == nil {
			continue
		}
		if err == nil && (state.Lease.Status != "active" || !state.Lease.ExpiresAt.After(now)) {
			continue
		}
		var wu *contract.WorkUnit
		if err == nil {
			inFlight[issue.Number] = nil
			wu, err = contract.ParseWorkUnitFromIssueWithRoot(issue.Number, issue.Title, issue.Body, repoRoot)
		} else {
			complete = false
		}
		if err != nil {
			failed++
			firstErr = cmp.Or(firstErr, fmt.Errorf("#%d: %w", issue.Number, err))
			continue
		}
		if contract.DigestWorkUnit(wu) == state.TaskDigest {
			inFlight[issue.Number] = wu.ExpectedWrites
		}
	}
	if failed > 0 {
		fmt.Fprintf(stderr, "warning: overlap scheduling signal is partial; %d in-flight issue(s) unreadable: %v\n", failed, firstErr)
	}

	out := append([]*tracker.Issue(nil), issues...)
	overlaps := make(map[int]*overlapSelection, len(out))
	for _, issue := range out {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		active := inFlight
		if _, ok := inFlight[issue.Number]; ok {
			active = maps.Clone(inFlight)
			delete(active, issue.Number)
		}
		var writes []string
		if wu, err := contract.ParseWorkUnitFromIssueWithRoot(issue.Number, issue.Title, issue.Body, repoRoot); err == nil {
			writes = wu.ExpectedWrites
		}
		overlap := workflow.AssessTouchpointOverlap(writes, active)
		overlaps[issue.Number] = &overlapSelection{TouchpointOverlap: overlap, Complete: complete && len(overlap.UnknownWith) == 0, InFlight: len(active)}
	}
	for i, issue := range out {
		o := overlaps[issue.Number]
		for _, earlier := range out[:i] {
			if overlaps[earlier.Number].Score > o.Score {
				o.Deferred = append(o.Deferred, earlier.Number)
			}
		}
		o.Reason = overlapReason(o)
		if listErr != nil {
			o.Reason = "overlap signal unavailable; kept ready order"
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return overlaps[out[i].Number].Score < overlaps[out[j].Number].Score })
	return out, overlaps, nil
}

func overlapReason(o *overlapSelection) string {
	var reason string
	switch {
	case o.Score == 0 && (!o.Complete || !o.WritesKnown):
		reason = "overlap score 0; no confirmed overlaps with available write declarations"
	case o.Score == 0:
		reason = fmt.Sprintf("overlap score 0; no declared write overlap with %d in-flight claim(s)", o.InFlight)
	default:
		reason = fmt.Sprintf("overlap score %d; shares %s with in-flight %s; lower scores were tried first and ties keep ready order",
			o.Score, strings.Join(o.Paths, ", "), issueRefs(o.Issues))
	}
	if len(o.Deferred) > 0 {
		reason += fmt.Sprintf("; preferred over %s, which overlap more in-flight work", issueRefs(o.Deferred))
	} else if o.Score == 0 {
		reason += "; ties keep ready order"
	}
	if !o.WritesKnown {
		reason += "; candidate write declaration is unknown"
	}
	if len(o.UnknownWith) > 0 {
		reason += "; unknown write overlap with " + issueRefs(o.UnknownWith)
	}
	if !o.Complete {
		reason += " (partial signal)"
	}
	return reason
}

func issueRefs(numbers []int) string {
	refs := make([]string, len(numbers))
	for i, n := range numbers {
		refs[i] = fmt.Sprintf("#%d", n)
	}
	return strings.Join(refs, ", ")
}

// orderReadyIssues permutes only supplied candidates. Each parent retains its
// numeric slots, avoiding a cyclic comparator for mixed standalone/sibling work.
func orderReadyIssues(ctx context.Context, tr tracker.Tracker, issues []*tracker.Issue, stderr io.Writer) ([]*tracker.Issue, error) {
	out := append([]*tracker.Issue(nil), issues...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	groups := make(map[int][]int)
	var parents []int
	warn := func(n int, err error) {
		fmt.Fprintf(stderr, "warning: cannot read sub-issue order for #%d; using issue-number order: %v\n", n, err)
	}
	for i, issue := range out {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		parent, err := tr.ParentIssueNumber(ctx, issue.Number)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			warn(issue.Number, err)
			continue
		}
		if parent != 0 {
			if len(groups[parent]) == 0 {
				parents = append(parents, parent)
			}
			groups[parent] = append(groups[parent], i)
		}
	}
	for _, parent := range parents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slots := groups[parent]
		if len(slots) < 2 {
			continue
		}
		epic, err := tr.GetIssue(ctx, parent)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			warn(parent, err)
			continue
		}
		if epic == nil {
			warn(parent, fmt.Errorf("missing parent"))
			continue
		}
		if !epic.IsParent() {
			continue
		}
		children, err := tr.ListSubIssues(ctx, parent)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			warn(parent, err)
			continue
		}
		candidates := make(map[int]*tracker.Issue)
		for _, slot := range slots {
			candidates[out[slot].Number] = out[slot]
		}
		seen := make(map[int]bool)
		var ordered []*tracker.Issue
		valid := true
		for _, child := range children {
			if child == nil || child.Number <= 0 || seen[child.Number] {
				valid = false
				break
			}
			seen[child.Number] = true
			if candidate := candidates[child.Number]; candidate != nil {
				ordered = append(ordered, candidate)
			}
		}
		if !valid || len(ordered) != len(slots) {
			warn(parent, fmt.Errorf("incomplete or duplicate sibling list"))
			continue
		}
		for i, slot := range slots {
			out[slot] = ordered[i]
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func selectionStateReader(ctx context.Context, mgr *lease.Manager, stderr io.Writer) (func(context.Context, int) (*lease.IssueState, error), error) {
	read, err := mgr.SelectionStateReader(ctx)
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if err != nil {
		fmt.Fprintln(stderr, "warning: batched selection state unavailable; using per-issue reads")
		return mgr.GetCurrentState, nil
	}
	return read, nil
}
