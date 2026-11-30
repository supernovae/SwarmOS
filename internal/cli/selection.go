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

// overlapSelection explains how declared write overlap ordered a --next
// selection. It is advisory: it reorders candidates but never refuses one.
type overlapSelection struct {
	workflow.TouchpointOverlap
	// Complete is false when comparison coverage is incomplete, so the
	// score may undercount overlap.
	Complete bool `json:"complete"`
	// InFlight is the number of active claims considered for comparison.
	InFlight int `json:"in_flight"`
	// Deferred lists candidates the ready order placed earlier that were
	// moved behind this one because they have higher overlap scores.
	Deferred  []int            `json:"deferred,omitempty"`
	PRMatches []pendingPRMatch `json:"pr_matches,omitempty"`
	Reason    string           `json:"reason"`
	pending   int
}

type pendingPRMatch struct {
	IssueNumber       int      `json:"issue_number"`
	PRNumber          int      `json:"pr_number"`
	Paths             []string `json:"paths"`
	DeferredCandidate int      `json:"deferred_candidate,omitempty"`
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
			wu, err := lease.ResolveLedgerWorkUnit(ctx, target.Path, state, issue)
			if err != nil {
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
				if errors.Is(err, workflow.ErrRepairRecovery) {
					block(err, issue.Number, target.Repo, target.Path, target.Backend)
					continue
				}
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
			if overlap.InFlight > 0 || overlap.pending > 0 || len(overlap.PRMatches) > 0 || !overlap.Complete {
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

const pendingPRLookupLimit = 20

type pendingPRLink struct {
	issue *tracker.Issue
	state *lease.IssueState
}

// observePendingPR reports whether a recorded PR is pending and whether the
// observation was conclusive. Terminal PRs need no head comparison.
func observePendingPR(ctx context.Context, tr tracker.Tracker, upstream string, state *lease.IssueState) (pending, known bool) {
	if upstream == "" || state.PRURL == "" || state.Branch == "" {
		return false, false
	}
	pr, err := tr.GetPullRequest(ctx, state.PRNumber)
	if err != nil || pr == nil || pr.Number != state.PRNumber || pr.HTMLURL != state.PRURL {
		return false, false
	}
	branch := pr.Head
	if _, suffix, ok := strings.Cut(branch, ":"); ok {
		branch = suffix
	}
	if branch != state.Branch || !strings.EqualFold(pr.BaseRepo, upstream) ||
		!strings.EqualFold(pr.HeadRepo, cmp.Or(state.ForkRepo, upstream)) {
		return false, false
	}
	switch strings.ToLower(pr.State) {
	case "closed":
		return false, pr.Merged || pr.MergedAt == nil
	case "open":
		if pr.Merged || pr.MergedAt != nil {
			return false, false
		}
		head := state.SubmittedHeadSHA
		if head == "" && state.Lease.Status == "completed" && state.Lease.Phase == "submitted" {
			head = state.HeadSHA
		}
		matches := pr.HeadSHA != "" && pr.HeadSHA == head
		return matches, matches
	default:
		return false, false
	}
}

// orderByOverlap stable-sorts ready candidates by the number of open issues
// with overlapping writes from active leases or verified pending PRs. Only
// the first 20 distinct linked PR numbers can be looked up in one pass, so
// later links can remain unknown while earlier links stay in the population.
// Eligibility shares the advisory snapshot. Claiming reads fresh state.
func orderByOverlap(ctx context.Context, tr tracker.Tracker, readState func(context.Context, int) (*lease.IssueState, error), repoRoot string, issues []*tracker.Issue, now time.Time, stderr io.Writer) ([]*tracker.Issue, map[int]*overlapSelection, error) {
	active := make(map[int]bool)
	contributors := make(map[int][]string)
	links := make(map[int]map[int]pendingPRLink)
	pending := make(map[int]int)
	backend := tr.BackendName()
	github := backend == "github" || strings.HasPrefix(backend, "github (")
	complete, failed := true, 0
	var firstErr error
	var firstFailed int
	recordFailure := func(n int, err error) {
		failed++
		if firstErr == nil || n < firstFailed {
			firstErr, firstFailed = fmt.Errorf("#%d: %w", n, err), n
		}
	}
	recordWrites := func(issue *tracker.Issue, state *lease.IssueState) {
		contributors[issue.Number] = nil
		wu, err := lease.ResolveLedgerWorkUnit(ctx, repoRoot, state, issue)
		if err != nil {
			recordFailure(issue.Number, err)
		} else if contract.DigestWorkUnit(wu) == state.TaskDigest {
			contributors[issue.Number] = wu.ExpectedWrites
		}
	}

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
		if err != nil {
			complete = false
			recordFailure(issue.Number, err)
			continue
		}
		if state.Lease.Status == "active" && state.Lease.ExpiresAt.After(now) {
			active[issue.Number] = true
			recordWrites(issue, state)
		}
		if github && state.PRNumber > 0 {
			if links[state.PRNumber] == nil {
				links[state.PRNumber] = make(map[int]pendingPRLink)
			}
			links[state.PRNumber][issue.Number] = pendingPRLink{issue, state}
		}
	}

	var upstream string
	if provider, ok := tr.(interface{ UpstreamRepo() string }); github && ok {
		upstream = provider.UpstreamRepo()
	}
	remaining := pendingPRLookupLimit
	for _, pr := range slices.Sorted(maps.Keys(links)) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		linked := links[pr]
		for n, link := range linked {
			var isPending, known bool
			if len(linked) == 1 && remaining > 0 {
				remaining--
				isPending, known = observePendingPR(ctx, tr, upstream, link.state)
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
			}
			switch {
			case !known:
				complete = false
				if !active[n] {
					contributors[n] = nil
				}
			case isPending:
				pending[n] = pr
				if !active[n] {
					recordWrites(link.issue, link.state)
				}
			}
		}
	}
	if failed > 0 {
		fmt.Fprintf(stderr, "warning: overlap scheduling signal is partial; %d issue(s) unreadable: %v\n", failed, firstErr)
	}

	out := append([]*tracker.Issue(nil), issues...)
	overlaps := make(map[int]*overlapSelection, len(out))
	for _, issue := range out {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		peers := contributors
		if _, ok := contributors[issue.Number]; ok {
			peers = maps.Clone(contributors)
			delete(peers, issue.Number)
		}
		var writes []string
		state, err := readState(ctx, issue.Number)
		if err == nil || errors.Is(err, coordination.ErrNotFound) {
			if wu, err := lease.ResolveLedgerWorkUnit(ctx, repoRoot, state, issue); err == nil {
				writes = wu.ExpectedWrites
			}
		}
		overlap := workflow.AssessTouchpointOverlap(writes, peers)
		o := &overlapSelection{
			TouchpointOverlap: overlap,
			Complete:          complete && len(overlap.UnknownWith) == 0,
			InFlight:          len(active),
			pending:           len(pending),
		}
		if active[issue.Number] {
			o.InFlight--
		}
		if pending[issue.Number] != 0 {
			o.pending--
		}
		for _, n := range overlap.Issues {
			if pr := pending[n]; pr != 0 {
				match := workflow.AssessTouchpointOverlap(writes, map[int][]string{n: peers[n]})
				o.PRMatches = append(o.PRMatches, pendingPRMatch{IssueNumber: n, PRNumber: pr, Paths: match.Paths})
			}
		}
		overlaps[issue.Number] = o
	}
	// Walk backwards so earlier candidates still contain only their direct matches.
	for i := len(out) - 1; i >= 0; i-- {
		issue := out[i]
		o := overlaps[issue.Number]
		for _, earlier := range out[:i] {
			if overlaps[earlier.Number].Score > o.Score {
				o.Deferred = append(o.Deferred, earlier.Number)
				for _, match := range overlaps[earlier.Number].PRMatches {
					match.DeferredCandidate = earlier.Number
					o.PRMatches = append(o.PRMatches, match)
				}
			}
		}
		slices.SortFunc(o.PRMatches, func(a, b pendingPRMatch) int {
			return cmp.Or(cmp.Compare(a.DeferredCandidate, b.DeferredCandidate), cmp.Compare(a.IssueNumber, b.IssueNumber))
		})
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
	case o.Score == 0 && o.pending > 0:
		reason = fmt.Sprintf("overlap score 0; no declared write overlap with %d in-flight claim(s) or %d pending PR(s)", o.InFlight, o.pending)
	case o.Score == 0:
		reason = fmt.Sprintf("overlap score 0; no declared write overlap with %d in-flight claim(s)", o.InFlight)
	case len(o.PRMatches) > 0 && o.PRMatches[0].DeferredCandidate == 0:
		reason = fmt.Sprintf("overlap score %d; shares %s with issues %s; lower scores were tried first and ties keep ready order",
			o.Score, strings.Join(o.Paths, ", "), issueRefs(o.Issues))
	default:
		reason = fmt.Sprintf("overlap score %d; shares %s with in-flight %s; lower scores were tried first and ties keep ready order",
			o.Score, strings.Join(o.Paths, ", "), issueRefs(o.Issues))
	}
	if len(o.Deferred) > 0 {
		if len(o.PRMatches) > 0 {
			reason += fmt.Sprintf("; preferred over %s, which have higher overlap scores", issueRefs(o.Deferred))
		} else {
			reason += fmt.Sprintf("; preferred over %s, which overlap more in-flight work", issueRefs(o.Deferred))
		}
	} else if o.Score == 0 {
		reason += "; ties keep ready order"
	}
	for _, match := range o.PRMatches {
		if match.DeferredCandidate != 0 {
			reason += fmt.Sprintf("; candidate #%d overlaps", match.DeferredCandidate)
		} else {
			reason += "; overlaps"
		}
		reason += fmt.Sprintf(" PR #%d for issue #%d on %s", match.PRNumber, match.IssueNumber, strings.Join(match.Paths, ", "))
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
