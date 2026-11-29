package workflow

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/tracker"
)

const (
	weeklyRecords    = 2000
	weeklyRevisions  = 32
	weeklyStateBytes = 2 << 20
)

type WeeklyReport struct {
	Start             time.Time         `json:"start"`
	End               time.Time         `json:"end_exclusive"`
	Metrics           []WeeklyMetric    `json:"metrics"`
	Groups            []WeeklyGroup     `json:"groups"`
	Coverage          []string          `json:"coverage"`
	ComparisonFactors []string          `json:"comparison_factors"`
	References        []WeeklyReference `json:"references"`
}

type WeeklyMetric struct {
	Name            string `json:"name"`
	Unit            string `json:"unit"`
	Count           *int   `json:"count"`
	Denominator     *int   `json:"denominator"`
	DenominatorUnit string `json:"denominator_unit"`
	Unknown         *int   `json:"unknown"`
}

type weeklyGroupKey struct {
	Role    string `json:"role"`
	Harness string `json:"harness"`
	Model   string `json:"observed_model"`
	Policy  string `json:"policy_revision"`
}

type WeeklyGroup struct {
	weeklyGroupKey
	Count       int  `json:"count"`
	Denominator int  `json:"denominator"`
	SmallSample bool `json:"small_sample"`
}

type WeeklyReference struct {
	Kind    string `json:"kind"`
	Number  int    `json:"number"`
	URL     string `json:"url,omitempty"`
	Command string `json:"command"`
}

type weeklyRecovery struct {
	Head string
	Date time.Time
}

type weeklyRevocation struct {
	ClaimID   string    `json:"claim_id"`
	RevokedAt time.Time `json:"revoked_at"`
}

// Only this projection is retained across state reads. Artifact bodies are
// used once to validate a receipt and never retained in the history.
type weeklyState struct {
	InvalidRuns     bool `json:"invalid_runs,omitempty"`
	InvalidRecovery bool `json:"invalid_recovery,omitempty"`
	Lease           struct {
		IssueNumber int    `json:"issue_number"`
		ClaimID     string `json:"claim_id"`
		Status      string `json:"status"`
	} `json:"lease"`
	Task        string                      `json:"task_digest"`
	Policy      string                      `json:"policy_digest"`
	BaseSHA     string                      `json:"base_sha"`
	Head        string                      `json:"head_sha"`
	Heads       []string                    `json:"checkpoint_heads"`
	PR          int                         `json:"pr_number"`
	Runs        []contract.RoleRunTelemetry `json:"role_runs"`
	Revocations []weeklyRevocation          `json:"claim_revocations"`
	Recoveries  []weeklyRecovery            `json:"recoveries,omitempty"`
}

func decodeWeeklyState(_ context.Context, r io.Reader, reserve func(int64) error) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, weeklyStateBytes+1))
	if err != nil {
		return nil, err
	}
	if err := reserve(int64(len(data))); err != nil {
		return nil, err
	}
	if len(data) > weeklyStateBytes {
		return nil, tracker.ErrInventoryLimit
	}
	projected, err := projectWeeklyState(data)
	if err != nil {
		return nil, err
	}
	return json.Marshal(projected)
}

func readWeeklyProjection(data []byte, number int) (weeklyState, error) {
	var st weeklyState
	if err := json.Unmarshal(data, &st); err != nil {
		return weeklyState{}, err
	}
	if st.Lease.IssueNumber != number || st.PR < 0 {
		return weeklyState{}, errors.New("invalid state identity")
	}
	return st, nil
}

func projectWeeklyState(data []byte) (weeklyState, error) {
	var raw struct {
		weeklyState
		Artifacts []contract.Artifact `json:"artifacts"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return weeklyState{}, err
	}
	s := raw.weeklyState
	s.Recoveries = nil
	s.InvalidRuns = false
	s.InvalidRecovery = false
	for _, art := range raw.Artifacts {
		if art.Producer != "swarm:checkpoint-reconciler" || art.Type != contract.ArtifactImplementation {
			continue
		}
		head := art.Metadata["head_sha"]
		if art.CreatedAt.IsZero() || art.Version != 1 || art.Verdict != "PASS" || art.IssueNumber != s.Lease.IssueNumber ||
			!weeklyObject.MatchString(head) || (s.Head != head && !slices.Contains(s.Heads, head)) ||
			!weeklyDigest.MatchString(s.Task) || !weeklyDigest.MatchString(s.Policy) ||
			art.Metadata["task_digest"] != s.Task || art.Metadata["policy_digest"] != s.Policy ||
			!weeklyObject.MatchString(s.BaseSHA) || art.Metadata["base_sha"] != s.BaseSHA ||
			art.Metadata["content_sha256"] != fmt.Sprintf("%x", sha256.Sum256([]byte(art.Body))) {
			s.InvalidRecovery = true
			continue
		}
		s.Recoveries = append(s.Recoveries, weeklyRecovery{head, art.CreatedAt})
	}
	for i := range s.Runs {
		run := &s.Runs[i]
		if run.Validate() != nil {
			s.InvalidRuns = true
			*run = contract.RoleRunTelemetry{}
			continue
		}
		if run.ActualModel != nil && (len(*run.ActualModel) > 64 || !weeklyModel.MatchString(*run.ActualModel)) {
			run.ActualModel = nil
		}
		switch run.Harness {
		case "codex", "claude", "opencode", "omp", "mock":
		default:
			run.Harness = "unknown"
		}
		run.Effort = nil
	}
	s.Runs = slices.DeleteFunc(s.Runs, func(run contract.RoleRunTelemetry) bool { return run.RunID == "" })
	s.Heads = nil
	s.BaseSHA = ""
	return s, nil
}

type weeklyCollection struct {
	report                                                   WeeklyReport
	coverage                                                 map[string]bool
	groups                                                   map[weeklyGroupKey]int
	tasks                                                    map[string]bool
	roles                                                    map[string]bool
	prs                                                      map[int]weeklyPR
	links                                                    map[int][]int // recorded PR number to verified issue numbers
	relevant                                                 map[int]bool
	verified                                                 map[int]bool
	claims, interruptions, unknownInterruptions              int
	states, recoveries                                       int
	runs, repeats, unknownRepeats, failures, unknownFailures int
}

type weeklyPR struct {
	issueHint int
	mergedAt  time.Time
}

var (
	weeklySlug   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`)
	weeklyDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	weeklyObject = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	// Only recognized provider model families with numeric versions and known
	// suffixes are projected. Arbitrary configured selectors remain private.
	weeklyModel = regexp.MustCompile(`^(?:gpt-[3456](?:\.[0-9]{1,2})?(?:-(?:turbo|mini|nano|codex|pro|sol|astra|terra|luna|[0-9]{4}-[0-9]{2}-[0-9]{2}))*|o[134](?:-(?:mini|pro|[0-9]{4}-[0-9]{2}-[0-9]{2}))*|claude-(?:opus|sonnet|haiku)-[1-9](?:-[0-9]|-[0-9]{8})*|gemini-[12](?:\.[0-9])?-(?:flash|pro)(?:-lite)?|grok-[1-4](?:\.[0-9])?(?:-mini|-fast)?)$`)
)

// CollectWeeklyReport observes pinned coordinator evidence and tracker metadata.
// It performs no fetch, ordinary lease load, harness invocation or write.
func CollectWeeklyReport(ctx context.Context, root string, tr tracker.Tracker, slug string, start time.Time) (WeeklyReport, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	start = start.UTC()
	c := weeklyCollection{
		report:   WeeklyReport{Start: start, End: start.AddDate(0, 0, 7), Groups: []WeeklyGroup{}, References: []WeeklyReference{}, Coverage: []string{}, ComparisonFactors: []string{}},
		coverage: map[string]bool{}, groups: map[weeklyGroupKey]int{}, tasks: map[string]bool{}, roles: map[string]bool{},
		prs: map[int]weeklyPR{}, links: map[int][]int{}, relevant: map[int]bool{}, verified: map[int]bool{},
	}
	local := tr.BackendName() == "local"
	if !local {
		upstream, ok := tr.(interface{ UpstreamRepo() string })
		if !weeklySlug.MatchString(slug) || strings.HasSuffix(slug, "/.") || strings.HasSuffix(slug, "/..") ||
			!ok || !strings.EqualFold(slug, upstream.UpstreamRepo()) {
			return WeeklyReport{}, errors.New("invalid report repository")
		}
	}
	remaining := coordination.InventoryInputLimit
	exhausted := false
	reserve := func(n int64) error {
		if exhausted || (!local && remaining == 0) || n < 0 || n > remaining {
			exhausted = true
			return tracker.ErrInventoryLimit
		}
		remaining -= n
		return ctx.Err()
	}
	budget := tracker.InventoryBudget{Records: weeklyRecords, Pages: 20, Bytes: coordination.InventoryInputLimit,
		Reserve: func(int64) error { return reserve(0) }, Workspace: func(int64) error { return ctx.Err() }, Input: reserve}
	if local {
		c.readLocal(ctx, root, tr, budget, reserve)
		c.readPRs(ctx, tr, budget, slug, true)
	} else {
		c.readPRs(ctx, tr, budget, slug, false)
		c.readGitHub(ctx, root, tr, budget, reserve)
	}
	if ctx.Err() != nil {
		c.coverage["collection_cancelled"] = true
	}
	if exhausted || remaining == 0 {
		c.coverage["input_budget_exhausted"] = true
	}
	return c.finish(slug, local), nil
}

func (c *weeklyCollection) readLocal(ctx context.Context, root string, tr tracker.Tracker, b tracker.InventoryBudget, reserve func(int64) error) {
	c.coverage["local_snapshot_only"] = true
	c.coverage["local_revocations_unavailable"] = true
	if source, ok := tr.(interface {
		VisitIssueIdentities(context.Context, tracker.InventoryBudget, func(int) error) error
	}); ok {
		verified := map[int]bool{}
		err := source.VisitIssueIdentities(ctx, b, func(n int) error { verified[n] = true; return nil })
		if err == nil || errors.Is(err, tracker.ErrInventoryLimit) {
			c.verified = verified
		}
		if err != nil {
			c.coverage["issue_inventory_incomplete"] = true
		}
	} else {
		c.coverage["issue_inventory_incomplete"] = true
	}
	snapshot, err := coordination.NewFileStore(root).ReadInventorySnapshot(ctx, weeklyRecords, reserve, decodeWeeklyState)
	if err != nil {
		c.coverage["state_inventory_incomplete"] = true
	}
	for _, number := range sortedWeeklyIDs(snapshot) {
		state, err := readWeeklyProjection(snapshot[number], number)
		if err != nil {
			c.coverage["state_unavailable"] = true
			continue
		}
		if c.verified[number] {
			c.observeIssue(number, []weeklyState{state}, false, true)
		} else {
			c.coverage["issue_identity_unavailable"] = true
		}
	}
}

func (c *weeklyCollection) readGitHub(ctx context.Context, root string, tr tracker.Tracker, b tracker.InventoryBudget, reserve func(int64) error) {
	if reserve(0) != nil {
		c.coverage["state_inventory_incomplete"] = true
		return
	}
	refs := map[int]string{}
	source, ok := tr.(tracker.StateRefVisitor)
	if !ok {
		c.coverage["state_inventory_incomplete"] = true
		return
	}
	err := source.VisitStateRefs(ctx, b, func(n int, sha string) error { refs[n] = sha; return nil })
	if err != nil {
		c.coverage["state_inventory_incomplete"] = true
		var conflict tracker.InventoryIdentityConflict
		if errors.As(err, &conflict) {
			delete(refs, conflict.Number)
		}
	}
	verifier, ok := tr.(interface {
		VerifyIssueIdentity(context.Context, tracker.InventoryBudget, int) error
	})
	if !ok {
		c.coverage["issue_inventory_incomplete"] = true
		return
	}
	store := coordination.NewGitStore(root)
	type head struct {
		number int
		coordination.InventoryCommitMetadata
	}
	heads := make([]head, 0, len(refs))
	revisions := 0
	for _, number := range sortedWeeklyIDs(refs) {
		if reserve(0) != nil {
			c.coverage["state_inventory_incomplete"] = true
			return
		}
		if revisions == weeklyRecords {
			c.coverage["state_revision_limit"] = true
			break
		}
		revisions++
		metadata, err := store.InventoryCommit(ctx, refs[number], reserve)
		if err != nil {
			c.coverage["history_object_unavailable"] = true
			continue
		}
		heads = append(heads, head{number, metadata})
	}
	priority := func(date time.Time) int {
		switch {
		case date.IsZero():
			return 3
		case c.inWeek(date):
			return 0
		case !date.Before(c.report.End):
			return 1
		default:
			return 2
		}
	}
	slices.SortFunc(heads, func(a, b head) int {
		ap, bp := priority(a.CommittedAt), priority(b.CommittedAt)
		if ap != bp {
			return cmp.Compare(ap, bp)
		}
		order := a.CommittedAt.Compare(b.CommittedAt)
		if ap != 1 {
			order = -order
		}
		if order != 0 {
			return order
		}
		return cmp.Compare(a.number, b.number)
	})
	for _, head := range heads {
		if reserve(0) != nil {
			c.coverage["state_inventory_incomplete"] = true
			return
		}
		number := head.number
		if err := verifier.VerifyIssueIdentity(ctx, b, number); err != nil {
			c.coverage["issue_identity_unavailable"] = true
			continue
		}
		c.verified[number] = true
		states := make([]weeklyState, 0, weeklyRevisions)
		sha, parent := refs[number], head.Parent
		for sha != "" && len(states) < weeklyRevisions {
			if reserve(0) != nil {
				break
			}
			if len(states) > 0 {
				if revisions == weeklyRecords {
					c.coverage["state_revision_limit"] = true
					break
				}
				revisions++
				var err error
				parent, err = store.InventoryParent(ctx, sha, reserve)
				if err != nil {
					c.coverage["history_object_unavailable"] = true
					break
				}
				if reserve(0) != nil {
					break
				}
			}
			data, err := store.LoadInventoryObject(ctx, sha, reserve, decodeWeeklyState)
			if err != nil {
				c.coverage["state_unavailable"] = true
				break
			}
			st, err := readWeeklyProjection(data, number)
			if err != nil {
				c.coverage["state_unavailable"] = true
				break
			}
			states = append(states, st)
			sha = parent
		}
		if sha != "" {
			c.coverage["history_incomplete"] = true
		}
		slices.Reverse(states)
		if len(states) > 0 {
			// A root has no adjacent predecessor either.
			c.observeIssue(number, states, sha == "", false)
		}
	}
}

func sortedWeeklyIDs[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for n := range m {
		keys = append(keys, n)
	}
	slices.Sort(keys)
	return keys
}

func (c *weeklyCollection) inWeek(t time.Time) bool {
	return !t.Before(c.report.Start) && t.Before(c.report.End)
}

func (c *weeklyCollection) observeIssue(number int, states []weeklyState, complete, local bool) {
	c.states++
	claims := map[string]bool{}
	revoked := map[string]bool{}
	ambiguous := map[string]bool{}
	confirmed := map[string]bool{}
	seenReceipts := map[string]bool{}
	recovered := map[string]bool{}
	seenRuns := map[string]bool{}
	previousAttempts := map[[3]string]time.Time{}
	for i, st := range states {
		if pr, ok := recordedPRNumber(st.PR); ok && !slices.Contains(c.links[pr], number) {
			c.links[pr] = append(c.links[pr], number)
		}
		claim := st.Lease.ClaimID
		if !local {
			if claim != "" {
				claims[claim] = true
				if (st.Lease.Status == "revoked" || st.Lease.Status == "expired") && !confirmed[claim] {
					ambiguous[claim] = true
				}
			}
			for _, receipt := range st.Revocations {
				id := receipt.ClaimID
				if id == "" {
					c.coverage["revocation_identity_unavailable"] = true
					continue
				}
				if seenReceipts[id] {
					continue
				}
				seenReceipts[id] = true
				if !receipt.RevokedAt.IsZero() && !c.inWeek(receipt.RevokedAt) {
					// A dated receipt outside this window cannot contribute an interruption.
					confirmed[id] = true
					delete(ambiguous, id)
					continue
				}
				claims[id] = true
				// Only an adjacent revision can establish that the receipt wasn't
				// already carried, and that the same claim was active before revocation.
				if !receipt.RevokedAt.IsZero() && id == claim && st.Lease.Status == "revoked" &&
					i > 0 && states[i-1].Lease.ClaimID == claim && states[i-1].Lease.Status == "active" {
					confirmed[id] = true
					delete(ambiguous, id)
					if st.PR == 0 && states[i-1].PR == 0 {
						revoked[id] = true
					}
				} else {
					ambiguous[id] = true
				}
			}
		}
		if st.InvalidRecovery {
			c.coverage["reconciliation_evidence_unavailable"] = true
		}
		for _, recovery := range st.Recoveries {
			if c.inWeek(recovery.Date) {
				recovered[recovery.Head] = true
			}
		}
		if st.InvalidRuns {
			c.coverage["invalid_role_run"] = true
		}
		runs := slices.Clone(st.Runs)
		slices.SortStableFunc(runs, func(a, b contract.RoleRunTelemetry) int { return a.StartedAt.Compare(b.StartedAt) })
		for _, run := range runs {
			if run.Validate() != nil {
				c.coverage["invalid_role_run"] = true
				continue
			}
			if seenRuns[run.RunID] {
				continue
			}
			seenRuns[run.RunID] = true
			policy, task, runClaim := "unknown", "unknown", ""
			if i > 0 && st.Task == states[i-1].Task && claim == states[i-1].Lease.ClaimID {
				if weeklyDigest.MatchString(st.Task) {
					task, runClaim = st.Task, claim
				}
				if st.Policy == states[i-1].Policy && weeklyDigest.MatchString(st.Policy) {
					policy = st.Policy
				}
			}
			key := [3]string{task, runClaim, run.Role}
			known := task != "unknown" && runClaim != ""
			earliest := previousAttempts[key]
			previous := known && !earliest.IsZero() && earliest.Before(run.StartedAt)
			if known && (earliest.IsZero() || run.StartedAt.Before(earliest)) {
				previousAttempts[key] = run.StartedAt
			}
			if !c.inWeek(run.StartedAt) {
				continue
			}
			c.runs++
			c.relevant[number] = true
			if previous || weeklyRetry(run) {
				c.repeats++
			} else if !known || !complete {
				c.unknownRepeats++
			}
			switch run.FailureClass {
			case "capacity", "usage_limit", "rate_limit", "network":
				c.failures++
			default:
				c.unknownFailures++
			}
			harness, model := "unknown", "unknown"
			switch run.Harness {
			case "codex", "claude", "opencode", "omp", "mock":
				harness = run.Harness
			}
			if run.ActualModel != nil && len(*run.ActualModel) <= 64 && weeklyModel.MatchString(*run.ActualModel) {
				model = *run.ActualModel
			}
			if model == "unknown" {
				c.coverage["role_model_unavailable"] = true
			}
			if harness == "unknown" {
				c.coverage["role_harness_unavailable"] = true
			}
			if policy == "unknown" || task == "unknown" {
				c.coverage["role_attribution_unknown"] = true
			}
			c.groups[weeklyGroupKey{run.Role, harness, model, policy}]++
			c.tasks[task] = true
			c.roles[run.Role] = true
		}
	}
	c.claims += len(claims)
	c.interruptions += len(revoked)
	for id := range ambiguous {
		if !revoked[id] {
			c.coverage["revocation_timing_or_pr_unavailable"] = true
			c.unknownInterruptions++
		}
	}
	c.recoveries += len(recovered)
	if len(revoked) > 0 || len(recovered) > 0 {
		c.relevant[number] = true
	}
}

func weeklyRetry(run contract.RoleRunTelemetry) bool {
	return (run.Role == "developer" && run.RepairAttempt != nil && *run.RepairAttempt > 0) ||
		(run.Role == "planner" && run.ReplanCount != nil && *run.ReplanCount > 0)
}

func (c *weeklyCollection) readPRs(ctx context.Context, tr tracker.Tracker, b tracker.InventoryBudget, slug string, local bool) {
	source, ok := tr.(tracker.PullRequestVisitor)
	if !ok {
		c.coverage["pr_inventory_incomplete"] = true
		return
	}
	seen := map[int]bool{}
	err := source.VisitPullRequests(ctx, b, func(pr *tracker.PullRequest) error {
		if seen[pr.Number] {
			delete(c.prs, pr.Number)
			c.coverage["duplicate_pr_identity"] = true
			return nil
		}
		seen[pr.Number] = true
		if !local && !strings.EqualFold(pr.BaseRepo, slug) {
			c.coverage["pr_base_identity_unavailable"] = true
			return nil
		}
		if !pr.Merged && pr.State != "open" && pr.State != "closed" && pr.State != "merged" {
			return nil
		}
		p := weeklyPR{}
		if local {
			p.issueHint = pr.IssueNumber
		}
		if !local && pr.State == "open" && pr.Merged {
			c.coverage["invalid_pr_merge_evidence"] = true
		} else if pr.MergedAt != nil && (pr.Merged || pr.State == "merged") {
			p.mergedAt = *pr.MergedAt
		}
		if (pr.Merged || pr.State == "merged") && p.mergedAt.IsZero() {
			c.coverage["merge_date_unavailable"] = true
		}
		c.prs[pr.Number] = p
		return nil
	})
	if err != nil {
		c.coverage["pr_inventory_incomplete"] = true
		if local && !errors.Is(err, tracker.ErrInventoryLimit) {
			clear(c.prs)
		}
	}
}

func weeklyMetric(name, unit, denomUnit string, count, denom, unknown int) WeeklyMetric {
	return WeeklyMetric{name, unit, &count, &denom, denomUnit, &unknown}
}

func (c *weeklyCollection) finish(slug string, local bool) WeeklyReport {
	merges, eligible, unknown := 0, 0, 0
	for n, pr := range c.prs {
		if !c.inWeek(pr.mergedAt) {
			continue
		}
		eligible++
		issues := c.links[n]
		if len(issues) != 1 || (pr.issueHint > 0 && pr.issueHint != issues[0]) {
			unknown++
			continue
		}
		merges++
		c.relevant[issues[0]] = true
	}
	if unknown > 0 {
		c.coverage["merged_pr_link_unavailable"] = true
	}
	for _, issue := range sortedWeeklyIDs(c.relevant) {
		if c.verified[issue] {
			c.reference("issue", issue, slug)
		}
	}
	for _, pr := range sortedWeeklyIDs(c.prs) {
		issues := c.links[pr]
		if len(issues) == 1 && c.relevant[issues[0]] && (c.prs[pr].issueHint == 0 || c.prs[pr].issueHint == issues[0]) {
			c.reference("pr", pr, slug)
		}
	}
	interrupted := weeklyMetric("Interruptions without a PR", "claims", "retained GitHub claims", c.interruptions, c.claims, c.unknownInterruptions)
	if local {
		interrupted.Count, interrupted.Denominator, interrupted.Unknown = nil, nil, nil
	}
	c.report.Metrics = []WeeklyMetric{
		weeklyMetric("Verified merges", "PRs", "same-repository PRs dated in week", merges, eligible, unknown),
		interrupted,
		weeklyMetric("Checkpoint reconciliations", "issue/checkpoint pairs", "verified issues with retained state", c.recoveries, c.states, 0),
		weeklyMetric("Role runs", "role runs", "validated role runs dated in week", c.runs, c.runs, 0),
		weeklyMetric("Repeated role attempts", "role runs", "validated role runs dated in week", c.repeats, c.runs, c.unknownRepeats),
		weeklyMetric("Recorded failure classes", "role runs", "validated role runs dated in week", c.failures, c.runs, c.unknownFailures),
	}
	if !local {
		c.markIncompleteMetrics()
	}

	policies, models := map[string]bool{}, map[[2]string]bool{}
	for key, count := range c.groups {
		c.report.Groups = append(c.report.Groups, WeeklyGroup{key, count, c.runs, count < 5})
		policies[key.Policy] = true
		models[[2]string{key.Harness, key.Model}] = true
	}
	slices.SortFunc(c.report.Groups, func(a, b WeeklyGroup) int {
		return strings.Compare(strings.Join([]string{a.Role, a.Harness, a.Model, a.Policy}, " "), strings.Join([]string{b.Role, b.Harness, b.Model, b.Policy}, " "))
	})
	c.report.ComparisonFactors = []string{
		fmt.Sprintf("%d policy revision groups (includes unknown = %t)", len(policies), policies["unknown"]),
		fmt.Sprintf("%d harness and model groups", len(models)),
		fmt.Sprintf("Task mix spans %d revision groups (includes unknown = %t)", len(c.tasks), c.tasks["unknown"]),
		fmt.Sprintf("Role mix spans %d roles", len(c.roles)),
	}
	for key := range c.coverage {
		c.report.Coverage = append(c.report.Coverage, key)
	}
	slices.Sort(c.report.Coverage)
	return c.report
}

// Preserve the observed samples while leaving unestablished zeros unset.
func (c *weeklyCollection) markIncompleteMetrics() {
	hasGap := func(codes ...string) bool {
		for _, code := range codes {
			if c.coverage[code] {
				return true
			}
		}
		return false
	}
	ledger := hasGap("state_inventory_incomplete", "issue_inventory_incomplete", "issue_identity_unavailable",
		"history_object_unavailable", "state_unavailable", "history_incomplete", "state_revision_limit")
	prs := hasGap("pr_inventory_incomplete", "duplicate_pr_identity", "pr_base_identity_unavailable",
		"invalid_pr_merge_evidence", "merge_date_unavailable")
	runs := ledger || hasGap("invalid_role_run")
	interruptions := ledger || hasGap("revocation_identity_unavailable", "revocation_timing_or_pr_unavailable")
	reconciliations := ledger || hasGap("reconciliation_evidence_unavailable")
	gaps := [][3]bool{
		{ledger || prs || hasGap("merged_pr_link_unavailable"), prs, ledger || prs},
		{interruptions, interruptions, interruptions},
		{reconciliations, ledger, reconciliations},
		{runs, runs, runs},
		{runs || hasGap("role_attribution_unknown"), runs, runs},
		{runs, runs, runs},
	}
	for i, gap := range gaps {
		metric := &c.report.Metrics[i]
		for j, value := range []**int{&metric.Count, &metric.Denominator, &metric.Unknown} {
			if gap[j] && **value == 0 {
				*value = nil
			}
		}
	}
}

func (c *weeklyCollection) reference(kind string, n int, slug string) {
	r := WeeklyReference{Kind: kind, Number: n, Command: fmt.Sprintf("swarm %s status %d", kind, n)}
	if slug != "" {
		segment := "issues"
		if kind == "pr" {
			segment = "pull"
		}
		r.URL = fmt.Sprintf("https://github.com/%s/%s/%d", slug, segment, n)
	}
	c.report.References = append(c.report.References, r)
}
