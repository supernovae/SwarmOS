package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/supernovae/swarmos/internal/agent"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/safefs"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workspace"
	"gopkg.in/yaml.v3"
)

type ProjectPlanOptions struct {
	RepoRoot     string
	Epic         bool      // opt in to organization Epic issue type
	FromFile     string    // path to markdown/YAML project roadmap or plan
	ScanOpen     bool      // scan and sense-make open tracker issues
	Normalize    bool      // when ScanOpen && Apply, rewrite raw open issues into structured WorkUnit markdown and label swarm:draft
	AgentName    string    // optional agent to draft/enrich plan; deterministic analyzer when empty or mock
	Apply        bool      // create/update draft WorkUnit issues, apply triage labels, or post sense-making report on tracker
	Ready        bool      // when Apply is true, also approve created/normalized WorkUnits (requires maintainer auth)
	PublishIssue int       // optional tracking issue number to post the sense-making & goal attestation report to
	StaleDays    int       // with ScanOpen, days without activity before an issue lands in the quiet lane; 0 disables
	Now          time.Time // clock for quiet-day math; zero means time.Now
}

type IssueSenseItem struct {
	IssueNumber         int               `yaml:"issue_number" json:"issue_number"`
	Title               string            `yaml:"title" json:"title"`
	ValidWorkUnit       bool              `yaml:"valid_work_unit" json:"valid_work_unit"`
	Approved            bool              `yaml:"approved" json:"approved"`
	RecommendedLabel    string            `yaml:"recommended_label" json:"recommended_label"` // "swarm:ready", "swarm:draft", "swarm:needs-scope", "swarm:blocked"
	Workflow            string            `yaml:"workflow" json:"workflow"`
	Gate                contract.GateMode `yaml:"gate" json:"gate"`
	DependsOn           []int             `yaml:"depends_on,omitempty" json:"depends_on,omitempty"`
	Touchpoints         []string          `yaml:"touchpoints,omitempty" json:"touchpoints,omitempty"`
	ExpectedWrites      []string          `yaml:"expected_writes,omitempty" json:"expected_writes,omitempty"`
	WritesKnown         bool              `yaml:"writes_known" json:"writes_known"`
	UnknownWith         []int             `yaml:"unknown_with,omitempty" json:"unknown_with,omitempty"`
	OverlapsWith        []int             `yaml:"overlaps_with,omitempty" json:"overlaps_with,omitempty"`
	GoalAlignment       string            `yaml:"goal_alignment" json:"goal_alignment"` // "PASS", "NEEDS_SCOPE", "RISK_FLAGGED"
	SafetyNotes         []string          `yaml:"safety_notes,omitempty" json:"safety_notes,omitempty"`
	SuggestedDimensions Dimensions        `yaml:"suggested_dimensions" json:"suggested_dimensions"`
	Signals             []string          `yaml:"signals,omitempty" json:"signals,omitempty"`
	Hints               []string          `yaml:"hints,omitempty" json:"hints,omitempty"`
	QuietDays           int               `yaml:"quiet_days,omitempty" json:"quiet_days,omitempty"`
	DuplicateOf         int               `yaml:"duplicate_of,omitempty" json:"duplicate_of,omitempty"`
	Lane                string            `yaml:"lane,omitempty" json:"lane,omitempty"`

	labels          []string           // labels on the issue when scanned
	originalBody    string             // body before any normalization
	SuggestedUpdate *contract.WorkUnit `yaml:"suggested_work_unit,omitempty" json:"suggested_work_unit,omitempty"`
}

type parentChildStatus string

const (
	childMerged         parentChildStatus = "merged"
	childCanceled       parentChildStatus = "canceled"
	childClosedUnmerged parentChildStatus = "closed-unmerged"
	childUnknown        parentChildStatus = "unknown"
	childActive         parentChildStatus = "active"
	childBlocked        parentChildStatus = "blocked"
	childDraft          parentChildStatus = "draft"
	childReady          parentChildStatus = "ready"
)

var parentChildStatuses = [...]parentChildStatus{
	childMerged, childCanceled, childClosedUnmerged, childUnknown, childActive, childBlocked, childDraft, childReady,
}

type parentRollupReason string

const (
	rollupListFailed     parentRollupReason = "Could not list linked children"
	rollupInvalidChild   parentRollupReason = "Invalid linked child data"
	rollupForeignChild   parentRollupReason = "Linked child belongs to another repository"
	rollupUnverifiedRepo parentRollupReason = "Could not verify linked child repository"
	rollupNoChildren     parentRollupReason = "No linked children"
	rollupStateFailed    parentRollupReason = "Could not read child state"
	rollupPRFailed       parentRollupReason = "Could not verify recorded pull request"
	rollupClosedPR       parentRollupReason = "Pull request closed without merge"
	rollupNoDelivery     parentRollupReason = "No verified delivery"
	rollupUnknownState   parentRollupReason = "Unsupported child issue state"
	rollupCanceled       parentRollupReason = "Child closed as not planned"
)

type parentDisposition string

const (
	parentOwnerDecision parentDisposition = "Owner decision"
	parentClosureReview parentDisposition = "Closure-review candidate"
	parentInProgress    parentDisposition = "In progress"
)

type parentChildRollup struct {
	IssueNumber int                `yaml:"issue_number" json:"issue_number"`
	IssueURL    string             `yaml:"issue_url,omitempty" json:"issue_url,omitempty"`
	Status      parentChildStatus  `yaml:"status" json:"status"`
	Reason      parentRollupReason `yaml:"reason,omitempty" json:"reason,omitempty"`
	PRNumber    int                `yaml:"pr_number,omitempty" json:"pr_number,omitempty"`
	PRURL       string             `yaml:"pr_url,omitempty" json:"pr_url,omitempty"`
}

type parentChildCounts map[parentChildStatus]int

type parentRollup struct {
	IssueNumber int                  `yaml:"issue_number" json:"issue_number"`
	IssueURL    string               `yaml:"issue_url,omitempty" json:"issue_url,omitempty"`
	Complete    bool                 `yaml:"complete" json:"complete"`
	Disposition parentDisposition    `yaml:"disposition" json:"disposition"`
	Reasons     []parentRollupReason `yaml:"reasons,omitempty" json:"reasons,omitempty"`
	Counts      parentChildCounts    `yaml:"counts" json:"counts"`
	Children    []parentChildRollup  `yaml:"children" json:"children"`
}

type ProjectPlanReport struct {
	ParentRollups   []parentRollup            `yaml:"parent_rollups,omitempty" json:"parent_rollups,omitempty"`
	Warnings        []string                  `yaml:"warnings,omitempty" json:"warnings,omitempty"`
	Mode            string                    `yaml:"mode" json:"mode"` // "from-plan" or "backlog-scan"
	BaseSHA         string                    `yaml:"base_sha" json:"base_sha"`
	PolicyDigest    string                    `yaml:"policy_digest" json:"policy_digest"`
	GoalsDigest     string                    `yaml:"goals_digest" json:"goals_digest"`
	ParentIssue     *tracker.Issue            `yaml:"parent_issue,omitempty" json:"parent_issue,omitempty"`
	ParentCreated   bool                      `yaml:"parent_created" json:"parent_created"`
	EpicIssue       *tracker.Issue            `yaml:"epic_issue,omitempty" json:"epic_issue,omitempty"`
	EpicCreated     bool                      `yaml:"epic_created" json:"epic_created"`
	ProposedUnits   []contract.WorkUnit       `yaml:"proposed_units,omitempty" json:"proposed_units,omitempty"`
	CreatedIssues   []*tracker.Issue          `yaml:"created_issues,omitempty" json:"created_issues,omitempty"`
	ExistingIssues  []*tracker.Issue          `yaml:"existing_issues,omitempty" json:"existing_issues,omitempty"`
	LeftoverIssues  []*tracker.Issue          `yaml:"leftover_issues,omitempty" json:"leftover_issues,omitempty"`
	BacklogItems    []IssueSenseItem          `yaml:"backlog_items,omitempty" json:"backlog_items,omitempty"`
	WriteOverlaps   map[int]TouchpointOverlap `yaml:"write_overlaps,omitempty" json:"write_overlaps,omitempty"`
	ExecutionWaves  [][]int                   `yaml:"execution_waves,omitempty" json:"execution_waves,omitempty"`
	Lanes           []BacklogLane             `yaml:"lanes,omitempty" json:"lanes,omitempty"`
	PullRequests    []PRSenseItem             `yaml:"pull_requests,omitempty" json:"pull_requests,omitempty"`
	PRLanes         []BacklogLane             `yaml:"pr_lanes,omitempty" json:"pr_lanes,omitempty"`
	PRScanError     string                    `yaml:"pr_scan_error,omitempty" json:"pr_scan_error,omitempty"`
	SummaryMarkdown string                    `yaml:"summary_markdown" json:"summary_markdown"`

	// UnscheduledIssues contains cycle members and issues waiting on them.
	UnscheduledIssues []int `yaml:"unscheduled_issues,omitempty" json:"unscheduled_issues,omitempty"`
}

// ProjectPlanExportFormat returns the snapshot encoding selected by the file extension.
func ProjectPlanExportFormat(path string) (string, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		return "yaml", nil
	case ".json":
		return "json", nil
	default:
		return "", fmt.Errorf("project plan export requires a .yaml, .yml, or .json extension")
	}
}

// MarshalProjectPlanReport serializes a standalone snapshot without changing report order.
func MarshalProjectPlanReport(report *ProjectPlanReport, format string) ([]byte, error) {
	if report == nil {
		return nil, fmt.Errorf("cannot export a nil project plan report")
	}
	switch format {
	case "json":
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	case "yaml":
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(report); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	default:
		return nil, fmt.Errorf("unsupported project plan export format %q", format)
	}
}

func (e *Engine) RunProjectPlan(ctx context.Context, opts ProjectPlanOptions) (*ProjectPlanReport, error) {
	if opts.Epic && (opts.FromFile == "" || !opts.Apply || opts.ScanOpen) {
		return nil, fmt.Errorf("--epic requires --from and --apply, without --scan")
	}
	root := opts.RepoRoot
	if root == "" {
		root = e.repoRoot
	}
	if root == "" {
		root = "."
	}
	if opts.FromFile == "" && !opts.ScanOpen {
		return nil, fmt.Errorf("specify --from <file> to decompose a project plan or --scan to sense-make open issues")
	}

	baseSHA, _ := workspace.ResolveBaseFrom(root, e.upstreamRemote())
	cfg := e.Config
	if baseSHA != "" {
		if pinnedCfg, err := harness.LoadConfigAtContext(ctx, root, baseSHA); err == nil {
			cfg = pinnedCfg
		}
	}
	policyDigest := contract.DigestApprovedPolicy(baseSHA, cfg)
	goalsDigest, defaultConstraints := loadGoalsAndRules(root)
	valSpec, _ := harness.LoadValidationSpec(root)

	report := &ProjectPlanReport{
		BaseSHA:      baseSHA,
		PolicyDigest: policyDigest,
		GoalsDigest:  goalsDigest,
	}

	if opts.FromFile != "" {
		report.Mode = "from-plan"
		if opts.Apply {
			if err := e.Tracker.Authorize(ctx, "create-parent"); err != nil {
				return nil, err
			}
		}

		absRoot, absSource, relSourceSlash, inRepo, err := canonicalizePlanSource(root, opts.FromFile)
		if err != nil {
			return nil, err
		}
		if opts.Apply && !inRepo {
			return nil, fmt.Errorf("plan file %q must reside inside repository root %q when --apply is set", opts.FromFile, absRoot)
		}

		parsed, err := e.parseOrSynthesizeRoadmap(ctx, absRoot, absSource, opts.FromFile, opts.AgentName, defaultConstraints, cfg)
		if err != nil {
			return nil, err
		}
		units := parsed.units
		if len(units) == 0 {
			return nil, fmt.Errorf("no WorkUnit tasks found in %s", opts.FromFile)
		}
		if err := validateRoadmapUnits(opts.FromFile, units); err != nil {
			return nil, err
		}

		epicTitle := deriveRoadmapEpicTitle(absSource, parsed.rawSource, parsed.isYAML)
		epicBodyBeforeMarker := formatRoadmapEpicBody(parsed.rawSource, parsed.isYAML)

		if opts.Apply {
			if err := e.applyRoadmapEpicAndChildren(ctx, opts, relSourceSlash, epicTitle, epicBodyBeforeMarker, units, report); err != nil {
				return nil, err
			}
		}

		report.ProposedUnits = units
		var waveItems []IssueSenseItem
		for i, u := range units {
			num := u.IssueNumber
			if !opts.Apply {
				num = i + 1
			}
			waveItems = append(waveItems, IssueSenseItem{
				IssueNumber:    num,
				Title:          u.Title,
				DependsOn:      u.DependsOn,
				ExpectedWrites: u.ExpectedWrites,
			})
		}
		report.WriteOverlaps = populateOverlaps(waveItems)
		report.ExecutionWaves, report.UnscheduledIssues = computeExecutionWaves(waveItems)
		report.SummaryMarkdown = renderFromPlanMarkdown(report, epicTitle, opts.Apply, opts.Ready)
		return report, e.publishProjectPlan(ctx, opts, report)
	}

	// Backlog Sense-Making & Issue Import Mode (--scan)
	report.Mode = "backlog-scan"
	issues, err := e.Tracker.ListIssues(ctx, tracker.IssueFilter{State: "open"})
	if err != nil {
		return nil, err
	}

	readyLabel := "swarm:ready"
	if cfg != nil && cfg.Security.ReadyLabel != "" {
		readyLabel = cfg.Security.ReadyLabel
	}

	items := make([]IssueSenseItem, 0, len(issues))
	dimensionInputs := make([]DimensionInput, 0, len(issues))
	dupCands := make([]dupCandidate, 0, len(issues))
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	var parents []*tracker.Issue
	for _, iss := range issues {
		if iss.IsParent() {
			parents = append(parents, iss)
			continue
		}
		tps := extractTouchpoints(root, iss.Title+"\n"+iss.Body)
		wu, parseErr := contract.ParseWorkUnitFromIssueWithRoot(iss.Number, iss.Title, iss.Body, root)
		if parseErr == nil && wu != nil {
			tps = extractTouchpoints(root, wu.Title+"\n"+wu.Objective+"\n"+strings.Join(wu.Acceptance, "\n"))
		}
		item := IssueSenseItem{
			IssueNumber:  iss.Number,
			Title:        iss.Title,
			Touchpoints:  tps,
			QuietDays:    quietDays(now, iss.UpdatedAt, iss.CreatedAt),
			labels:       iss.Labels,
			originalBody: iss.Body,
		}
		dimensionIn := DimensionInput{Title: iss.Title, Touchpoints: tps}
		if parseErr != nil {
			suggested := synthesizeWorkUnitFromRawIssue(iss, defaultConstraints, cfg)
			dimensionIn.Objective, dimensionIn.Workflow = suggested.Objective, suggested.Workflow
			if strings.TrimSpace(contract.StripHTMLComments(iss.Body)) != "" {
				// Synthesized fallback criteria say nothing about the reporter's intent.
				dimensionIn.Acceptance = suggested.Acceptance
			}
			item.ValidWorkUnit = false
			item.Workflow = suggested.Workflow
			item.Gate = suggested.Gate
			item.GoalAlignment = "NEEDS_SCOPE"
			item.RecommendedLabel = "swarm:needs-scope"
			item.SuggestedUpdate = suggested
			item.SafetyNotes = append(item.SafetyNotes, "Raw issue missing structured WorkUnit sections (Objective/Constraints/Acceptance Criteria)")
			if touchesProtectedPath(tps, valSpec) {
				item.GoalAlignment = "RISK_FLAGGED"
				item.RecommendedLabel = "swarm:blocked"
				item.SafetyNotes = append(item.SafetyNotes, "Touches protected harness or CI paths without allow_harness_changes")
			}
		} else {
			item.ValidWorkUnit = true
			item.ExpectedWrites = wu.ExpectedWrites
			item.Workflow = wu.Workflow
			item.Gate = wu.Gate
			item.DependsOn = wu.DependsOn
			dimensionIn.Objective, dimensionIn.Acceptance, dimensionIn.Workflow, dimensionIn.DependsOn = wu.Objective, wu.Acceptance, wu.Workflow, wu.DependsOn
			st, stErr := e.LeaseManager.GetCurrentState(ctx, iss.Number)
			if stErr == nil && st != nil && st.TaskDigest == contract.DigestWorkUnit(wu) && st.PolicyDigest == policyDigest && slices.Contains(iss.Labels, readyLabel) {
				item.Approved = true
			}
			item.GoalAlignment = "PASS"
			if touchesProtectedPath(append(slices.Clone(tps), wu.ExpectedWrites...), valSpec) && !wu.AllowHarnessChanges {
				item.GoalAlignment = "RISK_FLAGGED"
				item.SafetyNotes = append(item.SafetyNotes, "Touches protected harness or CI paths without allow_harness_changes: true")
			}
			depsErr := e.LeaseManager.VerifyDependencies(ctx, wu)
			depsUnmet := errors.Is(depsErr, lease.ErrDependenciesUnmet)
			if depsUnmet {
				item.SafetyNotes = append(item.SafetyNotes, depsErr.Error())
			} else if depsErr != nil {
				return nil, depsErr
			}
			switch {
			case item.GoalAlignment == "RISK_FLAGGED" || depsUnmet:
				item.RecommendedLabel = "swarm:blocked"
			case item.Approved:
				item.RecommendedLabel = readyLabel
			default:
				item.RecommendedLabel = "swarm:draft"
			}
		}
		dimensionIn.Protected = item.GoalAlignment == "RISK_FLAGGED"
		items = append(items, item)
		dimensionInputs = append(dimensionInputs, dimensionIn)
		dupCands = append(dupCands, newDupCandidate(iss.Number, iss.Title, iss.Body))
	}

	populateOverlaps(items)
	for i := range items {
		dimensionInputs[i].Overlaps = len(items[i].OverlapsWith)
		applyDimensions(&items[i], AssessTaskDimensions(dimensionInputs[i]))
	}
	markDuplicates(items, dupCands)
	for i := range items {
		if len(items[i].OverlapsWith) > 0 {
			var refs []string
			for _, ov := range items[i].OverlapsWith {
				refs = append(refs, fmt.Sprintf("#%d", ov))
			}
			items[i].SafetyNotes = append(items[i].SafetyNotes, fmt.Sprintf("Overlapping expected writes with %s (schedule in sequential execution waves)", strings.Join(refs, ", ")))
		}
	}

	if len(parents) > 0 {
		signals := make(map[int]IssueSenseItem, len(items))
		for _, item := range items {
			signals[item.IssueNumber] = item
		}
		sort.Slice(parents, func(i, j int) bool { return parents[i].Number < parents[j].Number })
		for _, parent := range parents {
			rollup, err := e.collectParentRollup(ctx, parent, signals, now)
			if err != nil {
				return nil, err
			}
			report.ParentRollups = append(report.ParentRollups, rollup)
		}
	}

	if opts.Apply {
		var owner string
		if opts.Ready {
			owner, err = e.Tracker.CurrentUser(ctx)
			if err != nil || strings.TrimSpace(owner) == "" {
				return nil, fmt.Errorf("determine approving actor: %w", err)
			}
		}
		for i := range items {
			item := &items[i]
			if opts.Normalize && !item.ValidWorkUnit && item.SuggestedUpdate != nil {
				body := preserveOriginalReport(contract.FormatIssueMarkdown(item.SuggestedUpdate), item.originalBody)
				if _, err := e.Tracker.UpdateIssueBody(ctx, item.IssueNumber, body); err != nil {
					return nil, err
				}
				_ = e.Tracker.RemoveLabel(ctx, item.IssueNumber, "swarm:needs-scope")
				item.ValidWorkUnit = true
				if item.GoalAlignment != "RISK_FLAGGED" {
					item.GoalAlignment = "PASS"
					item.RecommendedLabel = "swarm:draft"
				}
			}
			// Re-adding a present label still bumps GitHub's updated_at, which
			// would hide quiet issues on the next scan.
			if item.RecommendedLabel != "" && !slices.Contains(item.labels, item.RecommendedLabel) {
				_ = e.Tracker.AddLabels(ctx, item.IssueNumber, []string{item.RecommendedLabel})
			}
			if opts.Ready && item.ValidWorkUnit && item.RecommendedLabel != "swarm:blocked" && !item.Approved {
				if _, err := e.LeaseManager.ApproveTask(ctx, item.IssueNumber, owner); err != nil {
					return nil, fmt.Errorf("approve issue #%d: %w", item.IssueNumber, err)
				}
				item.Approved = true
				item.RecommendedLabel = readyLabel
			}
		}
	}

	report.Lanes = assignLanes(items, opts.StaleDays)
	// Pull request triage is read-only and must not block issue triage.
	if prs, prLanes, err := e.triageOpenPullRequests(ctx, now, opts.StaleDays); err != nil {
		report.PRScanError = err.Error()
	} else {
		report.PullRequests, report.PRLanes = prs, prLanes
	}
	report.BacklogItems = items
	report.ExecutionWaves, report.UnscheduledIssues = computeExecutionWaves(items)
	report.SummaryMarkdown = renderBacklogScanMarkdown(report, opts.Apply, opts.Normalize)
	return report, e.publishProjectPlan(ctx, opts, report)
}

// A parsed reference is repository-scoped, including when it is foreign.
type rollupReference struct {
	host   string
	slug   string
	number int
}

var rollupRepoSegment = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
var rollupHost = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)

func parseRollupEvidence(raw, kind string, number int) (rollupReference, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !rollupHost.MatchString(u.Host) ||
		u.User != nil || strings.ContainsAny(raw, "%?#") {
		return rollupReference{}, false
	}
	parts := strings.Split(u.Path, "/")
	if len(parts) != 5 || parts[3] != kind || parts[4] != strconv.Itoa(number) {
		return rollupReference{}, false
	}
	for _, segment := range parts[1:3] {
		if !rollupRepoSegment.MatchString(segment) || segment == "." || segment == ".." {
			return rollupReference{}, false
		}
	}
	return rollupReference{strings.ToLower(u.Host), strings.ToLower(parts[1] + "/" + parts[2]), number}, true
}

func (p *parentRollup) markIncomplete(reason parentRollupReason) {
	p.Complete = false
	if !slices.Contains(p.Reasons, reason) {
		p.Reasons = append(p.Reasons, reason)
	}
}

func rollupCancellation(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func (e *Engine) collectParentRollup(ctx context.Context, parent *tracker.Issue, signals map[int]IssueSenseItem, now time.Time) (parentRollup, error) {
	p := parentRollup{IssueNumber: parent.Number, Complete: true,
		Counts: make(parentChildCounts, len(parentChildStatuses)), Children: []parentChildRollup{}}
	for _, status := range parentChildStatuses {
		p.Counts[status] = 0
	}
	local := e.Tracker.BackendName() == "local"
	parentRef, hasParentURL := parseRollupEvidence(parent.HTMLURL, "issues", parent.Number)
	upstream, hasUpstream := e.Tracker.(interface{ UpstreamRepo() string })
	verifiedParent := hasParentURL && (local || (hasUpstream && strings.EqualFold(parentRef.slug, upstream.UpstreamRepo())))
	if verifiedParent {
		p.IssueURL = parent.HTMLURL
	}

	rows, err := e.Tracker.ListSubIssues(ctx, parent.Number)
	if canceled := rollupCancellation(ctx, err); canceled != nil {
		return p, canceled
	}
	if err != nil {
		p.markIncomplete(rollupListFailed)
	}
	seen := make(map[rollupReference]bool, len(rows))
	for _, issue := range rows {
		if issue == nil || issue.Number <= 0 || issue.IsPullRequest {
			p.markIncomplete(rollupInvalidChild)
			continue
		}
		child := parentChildRollup{IssueNumber: issue.Number}
		ref, hasURL := parseRollupEvidence(issue.HTMLURL, "issues", issue.Number)
		key := rollupReference{number: issue.Number}
		if !local {
			if hasURL {
				key = ref
			}
			switch {
			case !verifiedParent || !hasURL || ref.host != parentRef.host:
				child.Reason = rollupUnverifiedRepo
			case ref.slug != parentRef.slug:
				child.Reason = rollupForeignChild
			}
		}
		if seen[key] || (child.Reason == "" && issue.Number == parent.Number) {
			p.markIncomplete(rollupInvalidChild)
			continue
		}
		seen[key] = true
		if child.Reason != "" {
			child.Status = childUnknown
			p.markIncomplete(child.Reason)
		} else {
			if hasURL {
				child.IssueURL = issue.HTMLURL
			}
			var err error
			child, err = e.classifyParentChild(ctx, child, issue, signals[issue.Number], now)
			if err != nil {
				return p, err
			}
			if child.PRNumber > 0 {
				prRef, safe := parseRollupEvidence(child.PRURL, "pull", child.PRNumber)
				if !safe || (!local && (prRef.host != parentRef.host || prRef.slug != parentRef.slug)) {
					child.PRURL = ""
				}
			}
			if child.Reason == rollupStateFailed || child.Reason == rollupPRFailed {
				p.markIncomplete(child.Reason)
			}
		}
		p.Children = append(p.Children, child)
		p.Counts[child.Status]++
	}
	if p.Complete && len(p.Children) == 0 {
		p.Reasons = append(p.Reasons, rollupNoChildren)
	}
	switch {
	case !p.Complete || len(p.Children) == 0 || p.Counts[childUnknown]+p.Counts[childCanceled]+p.Counts[childClosedUnmerged] > 0:
		p.Disposition = parentOwnerDecision
	case p.Counts[childMerged] == len(p.Children):
		p.Disposition = parentClosureReview
	default:
		p.Disposition = parentInProgress
	}
	return p, ctx.Err()
}

func (e *Engine) classifyParentChild(ctx context.Context, child parentChildRollup, issue *tracker.Issue, signal IssueSenseItem, now time.Time) (parentChildRollup, error) {
	switch issue.State {
	case "closed":
		if issue.StateReason == "not_planned" {
			child.Status, child.Reason = childCanceled, rollupCanceled
			return child, nil
		}
	case "open":
	default:
		child.Status, child.Reason = childUnknown, rollupUnknownState
		return child, nil
	}
	state, err := e.LeaseManager.GetCurrentState(ctx, issue.Number)
	if canceled := rollupCancellation(ctx, err); canceled != nil {
		return child, canceled
	}
	if err != nil && !errors.Is(err, coordination.ErrNotFound) {
		child.Status, child.Reason = childUnknown, rollupStateFailed
		return child, nil
	}
	if state != nil && (state.PRNumber != 0 || state.PRURL != "" || state.PROutcome != nil) {
		inspected, outcome, err := e.LeaseManager.InspectSubmission(ctx, issue.Number)
		if canceled := rollupCancellation(ctx, err); canceled != nil {
			return child, canceled
		}
		if err != nil {
			child.Status, child.Reason = childUnknown, rollupPRFailed
			if inspected == nil {
				child.Reason = rollupStateFailed
			}
			return child, nil
		}
		switch outcome.Status {
		case "merged":
			if outcome.MergedAt == nil || outcome.MergedAt.IsZero() || strings.TrimSpace(outcome.MergeCommitSHA) == "" ||
				outcome.SubmittedHeadSHA == "" || outcome.SubmittedHeadSHA != outcome.FinalHeadSHA ||
				outcome.TargetBranch == "" || (inspected.BaseBranch != "" && inspected.BaseBranch != outcome.TargetBranch) {
				child.Status, child.Reason = childUnknown, rollupPRFailed
				return child, nil
			}
			child.Status = childMerged
		case "closed-unmerged":
			child.Status, child.Reason = childClosedUnmerged, rollupClosedPR
		case "open":
			child.Status = childActive
			if issue.State == "closed" || issue.IsParent() {
				child.Status, child.Reason = childUnknown, rollupNoDelivery
			}
		}
		child.PRNumber, child.PRURL = outcome.Number, outcome.URL
		return child, nil
	}
	switch {
	case issue.State == "closed" || issue.IsParent():
		child.Status, child.Reason = childUnknown, rollupNoDelivery
	case state != nil && state.Lease.Status == "active" && state.Lease.ExpiresAt.After(now):
		child.Status = childActive
	case signal.RecommendedLabel == "swarm:blocked" || slices.Contains(issue.Labels, "swarm:blocked"):
		child.Status = childBlocked
	case signal.Approved:
		child.Status = childReady
	default:
		child.Status = childDraft
	}
	return child, nil
}

// publishProjectPlan posts the summary to the tracking issue. The report is
// still returned on failure because issues may already have been applied.
func (e *Engine) publishProjectPlan(ctx context.Context, opts ProjectPlanOptions, report *ProjectPlanReport) error {
	if opts.PublishIssue <= 0 || !opts.Apply {
		return nil
	}
	if _, err := e.Tracker.CreateComment(ctx, opts.PublishIssue, boundPublishedReport(report.SummaryMarkdown)); err != nil {
		return fmt.Errorf("publish project plan report to issue #%d: %w", opts.PublishIssue, err)
	}
	return nil
}

func loadGoalsAndRules(root string) (string, []string) {
	h := sha256.New()
	var constraints []string
	hasContent := false

	goalsPath := filepath.Join(root, ".swarm", "goals.md")
	if data, err := os.ReadFile(goalsPath); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		hasContent = true
		_, _ = h.Write(data)
		constraints = append(constraints, "Honor project mission and safety invariants in .swarm/goals.md")
	}

	rulesDir := filepath.Join(root, ".swarm", "rules")
	if entries, err := os.ReadDir(rulesDir); err == nil {
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			if data, err := os.ReadFile(filepath.Join(rulesDir, name)); err == nil && len(strings.TrimSpace(string(data))) > 0 {
				hasContent = true
				_, _ = h.Write(data)
			}
		}
		if len(names) > 0 {
			constraints = append(constraints, "Comply with repository rules in .swarm/rules/")
		}
	}

	if len(constraints) == 0 {
		constraints = []string{
			"Follow repository conventions in .swarm/conventions.md",
			"Do not modify protected harness or CI files",
		}
	}
	if !hasContent {
		return "none", constraints
	}
	return hex.EncodeToString(h.Sum(nil)), constraints
}

type parsedRoadmap struct {
	rawSource string
	isYAML    bool
	units     []contract.WorkUnit
}

func canonicalizePlanSource(root, fromFile string) (absRoot, absSource, relSlash string, inRepo bool, err error) {
	absRoot, err = filepath.Abs(root)
	if err != nil {
		return "", "", "", false, fmt.Errorf("resolve repository root %q: %w", root, err)
	}
	if evalRoot, evalErr := filepath.EvalSymlinks(absRoot); evalErr == nil {
		absRoot = evalRoot
	}

	sourceCandidate := fromFile
	if !filepath.IsAbs(sourceCandidate) {
		if _, statErr := os.Stat(sourceCandidate); statErr != nil {
			inRootCandidate := filepath.Join(absRoot, sourceCandidate)
			if _, inRootErr := os.Stat(inRootCandidate); inRootErr == nil {
				sourceCandidate = inRootCandidate
			}
		}
	}
	absSource, err = filepath.Abs(sourceCandidate)
	if err != nil {
		return "", "", "", false, fmt.Errorf("resolve plan file %q: %w", fromFile, err)
	}
	if evalSource, evalErr := filepath.EvalSymlinks(absSource); evalErr == nil {
		absSource = evalSource
	}

	rel, relErr := filepath.Rel(absRoot, absSource)
	relSlash = filepath.ToSlash(rel)
	inRepo = relErr == nil && relSlash != "." && relSlash != ".." && !strings.HasPrefix(relSlash, "../") && !filepath.IsAbs(rel)
	return absRoot, absSource, relSlash, inRepo, nil
}

func (e *Engine) parseOrSynthesizeRoadmap(ctx context.Context, root, absSource, displayPath, agentName string, defaultConstraints []string, cfg *contract.SwarmConfig) (*parsedRoadmap, error) {
	data, err := os.ReadFile(absSource)
	if err != nil {
		return nil, fmt.Errorf("read plan file %q: %w", displayPath, err)
	}
	rawSource := string(data)
	raw := rawSource

	// An explicitly requested agent must satisfy execution policy. Never hide a
	// failed boundary or authentication setup behind deterministic synthesis.
	if strings.TrimSpace(agentName) != "" && !strings.EqualFold(agentName, "mock") && cfg != nil {
		runner, err := agent.NewConfiguredRunnerWithOptions(agentName, cfg, e.Tracker.BackendName() == "local", e.runnerOptions(ctx))
		if err != nil {
			return nil, err
		}
		safe, err := safefs.Open(root)
		if err != nil {
			return nil, err
		}
		defer safe.Close()
		outPath := filepath.Join(".swarm", "active", "PROJECT_PLAN.yaml")
		if err := safe.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
			return nil, err
		}
		if err := safe.Remove(outPath); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		prompt := fmt.Sprintf("Read %s, .swarm/goals.md, and .swarm/rules/. Decompose the roadmap into a YAML list of SwarmOS WorkUnit objects at .swarm/active/PROJECT_PLAN.yaml.", displayPath)
		if _, runErr := runner.Run(ctx, agent.RunRequest{
			Agent:        agentName,
			Role:         "planner",
			Mode:         "headless",
			WorktreePath: root,
			TaskPrompt:   prompt,
			ProjectPlan:  true,
		}); runErr != nil {
			return nil, runErr
		}
		synthBytes, readErr := safe.ReadFile(outPath, 1<<20)
		if readErr != nil {
			return nil, readErr
		}
		if len(strings.TrimSpace(string(synthBytes))) == 0 {
			return nil, fmt.Errorf("planner produced an empty project plan")
		}
		raw = string(synthBytes)
	}

	defaultGate := contract.GateAgent
	if cfg != nil && cfg.DefaultGate != "" {
		defaultGate = cfg.DefaultGate
	}

	// 1. Try YAML list or wrapper struct
	ext := strings.ToLower(filepath.Ext(absSource))
	trimmedRaw := strings.TrimSpace(raw)
	looksLikeYAML := ext == ".yaml" || ext == ".yml" ||
		strings.HasPrefix(trimmedRaw, "- ") ||
		strings.HasPrefix(trimmedRaw, "work_units:") ||
		strings.HasPrefix(trimmedRaw, "tasks:") ||
		strings.HasPrefix(trimmedRaw, "subtasks:")
	if looksLikeYAML {
		if err := rejectNullRoadmapWrites(raw); err != nil {
			return nil, fmt.Errorf("parse YAML roadmap %s: %w", displayPath, err)
		}
		var list []contract.WorkUnit
		listErr := yaml.Unmarshal([]byte(raw), &list)
		if listErr == nil && len(list) > 0 && (list[0].Title != "" || list[0].Objective != "" || list[0].ID != "") {
			return &parsedRoadmap{
				rawSource: rawSource,
				isYAML:    ext == ".yaml" || ext == ".yml" || !strings.Contains(rawSource, "\n## "),
				units:     normalizeProposedUnits(list, defaultConstraints, defaultGate, true),
			}, nil
		}
		var wrapper struct {
			WorkUnits []contract.WorkUnit `yaml:"work_units"`
			Tasks     []contract.WorkUnit `yaml:"tasks"`
			Subtasks  []contract.WorkUnit `yaml:"subtasks"`
		}
		wrapErr := yaml.Unmarshal([]byte(raw), &wrapper)
		for _, err := range []error{listErr, wrapErr} {
			if errors.Is(err, contract.ErrExpectedWrites) {
				return nil, fmt.Errorf("parse YAML roadmap %s: %w", displayPath, err)
			}
		}
		if wrapErr == nil {
			combined := append(append(wrapper.WorkUnits, wrapper.Tasks...), wrapper.Subtasks...)
			if len(combined) > 0 {
				return &parsedRoadmap{
					rawSource: rawSource,
					isYAML:    ext == ".yaml" || ext == ".yml" || !strings.Contains(rawSource, "\n## "),
					units:     normalizeProposedUnits(combined, defaultConstraints, defaultGate, true),
				}, nil
			}
		}
		if ext == ".yaml" || ext == ".yml" {
			if listErr != nil {
				return nil, fmt.Errorf("parse YAML roadmap %s: %w", displayPath, listErr)
			}
			if wrapErr != nil {
				return nil, fmt.Errorf("parse YAML roadmap %s: %w", displayPath, wrapErr)
			}
			return nil, fmt.Errorf("no WorkUnit tasks found in YAML roadmap %s", displayPath)
		}
	}

	// 2. Parse Markdown roadmap sections (## <Task Title>)
	units, err := parseMarkdownRoadmap(raw, displayPath, defaultConstraints, defaultGate)
	if err != nil {
		return nil, err
	}
	return &parsedRoadmap{
		rawSource: rawSource,
		isYAML:    false,
		units:     units,
	}, nil
}

func normalizeProposedUnits(units []contract.WorkUnit, defaultConstraints []string, defaultGate contract.GateMode, isYAML bool) []contract.WorkUnit {
	out := make([]contract.WorkUnit, 0, len(units))
	for _, u := range units {
		u.Title = strings.TrimSpace(u.Title)
		u.Objective = strings.TrimSpace(u.Objective)
		u.ID = strings.TrimSpace(u.ID)
		if u.Title == "" && u.Objective != "" {
			u.Title = truncateStr(u.Objective, 60)
		}
		if u.Objective == "" {
			u.Objective = u.Title
		}
		if isYAML {
			if u.ID == "" && u.Title != "" {
				u.ID = workspace.Slugify(u.Title)
			}
		} else if u.Title != "" {
			u.ID = "PLAN-" + workspace.Slugify(u.Title)
		}
		if len(u.Constraints) == 0 {
			u.Constraints = append([]string(nil), defaultConstraints...)
		} else {
			var cleanConstraints []string
			for _, c := range u.Constraints {
				if tc := strings.TrimSpace(c); tc != "" {
					cleanConstraints = append(cleanConstraints, tc)
				}
			}
			u.Constraints = cleanConstraints
		}
		var cleanAcceptance []string
		for _, a := range u.Acceptance {
			if ta := strings.TrimSpace(a); ta != "" {
				cleanAcceptance = append(cleanAcceptance, ta)
			}
		}
		u.Acceptance = cleanAcceptance
		if u.Workflow == "" {
			u.Workflow = inferWorkflowFromText(u.Title + " " + u.Objective)
		}
		if u.Gate == "" {
			u.Gate = defaultGate
		}
		u.IssueNumber = 0
		u.ParentIssue = 0
		out = append(out, u)
	}
	return out
}

// Check the YAML nodes before decoding, which treats null and omitted slices alike.
func rejectNullRoadmapWrites(raw string) error {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		// Let the existing roadmap parser handle malformed YAML and Markdown fallback.
		return nil
	}

	visited := make(map[*yaml.Node]bool)
	var check func(*yaml.Node) error
	check = func(node *yaml.Node) error {
		if visited[node] {
			return nil
		}
		visited[node] = true
		switch node.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, child := range node.Content {
				if err := check(child); err != nil {
					return err
				}
			}
		case yaml.AliasNode:
			return check(node.Alias)
		case yaml.MappingNode:
			for i := 0; i < len(node.Content); i += 2 {
				key, value := node.Content[i], node.Content[i+1]
				switch key.Value {
				case "expected_writes":
					if value.ShortTag() == "!!null" {
						return fmt.Errorf("expected_writes must be a list, got null at line %d", value.Line)
					}
				case "work_units", "tasks", "subtasks", "<<":
					if err := check(value); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	return check(&root)
}

var positiveDepTokenRegex = regexp.MustCompile(`^#?([1-9]\d*)$`)

func parseRoadmapDepTokens(rawVal string, allowEmpty bool) ([]int, error) {
	cleaned := strings.TrimSpace(rawVal)
	for _, p := range []string{"- [ ] ", "- [x] ", "- [X] ", "* [ ] ", "* [x] ", "- ", "* "} {
		if strings.HasPrefix(cleaned, p) {
			cleaned = strings.TrimSpace(strings.TrimPrefix(cleaned, p))
			break
		}
	}
	if cleaned == "" {
		if allowEmpty {
			return nil, nil
		}
		return nil, fmt.Errorf("empty depends_on directive")
	}
	if strings.EqualFold(cleaned, "none") || strings.EqualFold(cleaned, "_no response_") {
		return nil, nil
	}
	normalized := strings.ReplaceAll(cleaned, ",", " ")
	fields := strings.Fields(normalized)
	if len(fields) == 0 {
		if allowEmpty {
			return nil, nil
		}
		return nil, fmt.Errorf("empty depends_on directive")
	}
	var deps []int
	for _, tok := range fields {
		if strings.EqualFold(tok, "step") || strings.EqualFold(tok, "issue") {
			continue
		}
		m := positiveDepTokenRegex.FindStringSubmatch(tok)
		if len(m) != 2 {
			return nil, fmt.Errorf("malformed depends_on reference %q", tok)
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("malformed depends_on reference %q", tok)
		}
		deps = append(deps, n)
	}
	if len(deps) == 0 {
		return nil, fmt.Errorf("malformed depends_on reference %q", rawVal)
	}
	return deps, nil
}

var roadmapYAMLFence = regexp.MustCompile("(?m)^[ \t]*```yaml[ \t]*\n([\\s\\S]*?)^[ \t]*```[ \t]*$")

func parseMarkdownRoadmap(raw, sourcePath string, defaultConstraints []string, defaultGate contract.GateMode) ([]contract.WorkUnit, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	type section struct {
		title string
		lines []string
	}
	var sections []section
	var current *section

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") && !strings.HasPrefix(trimmed, "### ") {
			title := strings.TrimSpace(strings.TrimPrefix(trimmed, "## "))
			if title == "" {
				return nil, fmt.Errorf("%s: empty '##' task heading", sourcePath)
			}
			sections = append(sections, section{title: title})
			current = &sections[len(sections)-1]
			continue
		}
		if trimmed == "##" {
			return nil, fmt.Errorf("%s: empty '##' task heading", sourcePath)
		}
		if current != nil {
			current.lines = append(current.lines, line)
		}
	}

	if len(sections) == 0 {
		return nil, fmt.Errorf("%s: roadmap must contain at least one '## <Task Title>' section", sourcePath)
	}

	var units []contract.WorkUnit
	for idx, sec := range sections {
		stepNum := idx + 1
		var strippedLines []string
		var preExtractedDeps []int
		inDepsSection, inWritesSection := false, false

		for _, l := range sec.lines {
			t := strings.TrimSpace(l)
			lower := strings.ToLower(t)
			if strings.HasPrefix(lower, "### ") {
				hdr := strings.TrimSpace(strings.TrimPrefix(lower, "### "))
				inDepsSection = hdr == "depends on" || hdr == "dependencies"
				inWritesSection = hdr == "expected writes"
				strippedLines = append(strippedLines, l)
				continue
			}
			if !inWritesSection && (strings.HasPrefix(lower, "depends on:") || strings.HasPrefix(lower, "depends_on:")) {
				val := strings.TrimSpace(t[len("depends on:"):])
				parsedDeps, err := parseRoadmapDepTokens(val, false)
				if err != nil {
					return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, err)
				}
				preExtractedDeps = append(preExtractedDeps, parsedDeps...)
				continue
			}
			if inDepsSection && t != "" {
				parsedDeps, err := parseRoadmapDepTokens(t, true)
				if err != nil {
					return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, err)
				}
				preExtractedDeps = append(preExtractedDeps, parsedDeps...)
				continue
			}
			strippedLines = append(strippedLines, l)
		}

		body := strings.Join(strippedLines, "\n")
		for _, fence := range roadmapYAMLFence.FindAllStringSubmatch(body, -1) {
			if err := rejectNullRoadmapWrites(fence[1]); err != nil {
				return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, err)
			}
		}
		writes, err := contract.ParseMarkdownExpectedWrites(body)
		if err != nil {
			return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, err)
		}
		wu, structuredErr := contract.ParseWorkUnitFromIssue(stepNum, sec.title, body)
		if structuredErr == nil {
			if len(writes) > 0 && !slices.Equal(writes, wu.ExpectedWrites) {
				return nil, fmt.Errorf("%s step %d (%s): ambiguous Expected Writes declaration", sourcePath, stepNum, sec.title)
			}
			wu.IssueNumber = 0
			wu.ParentIssue = 0
			wu.Title = sec.title
			wu.ID = "PLAN-" + workspace.Slugify(sec.title)
			if len(preExtractedDeps) > 0 {
				wu.DependsOn = preExtractedDeps
			}
			units = append(units, *wu)
			continue
		}

		if errors.Is(structuredErr, contract.ErrExpectedWrites) ||
			(strings.Contains(body, "```yaml") && strings.Contains(body, "expected_writes")) {
			return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, structuredErr)
		}
		var objectiveParts []string
		var constraints []string
		var acceptance []string
		dependsOn := append([]int(nil), preExtractedDeps...)
		workflowName := ""
		gate := defaultGate
		mode := ""

		for _, l := range strippedLines {
			t := strings.TrimSpace(l)
			if t == "" {
				continue
			}
			lower := strings.ToLower(t)
			switch {
			case strings.HasPrefix(lower, "### ") && strings.TrimSpace(strings.TrimPrefix(lower, "### ")) == "expected writes":
				mode = "expected_writes"
				continue
			case mode == "expected_writes" && !strings.HasPrefix(lower, "### "):
				continue
			case strings.HasPrefix(lower, "### objective") || strings.HasPrefix(lower, "**objective**"):
				mode = "objective"
				continue
			case strings.HasPrefix(lower, "### constraint") || strings.HasPrefix(lower, "**constraint"):
				mode = "constraints"
				continue
			case strings.HasPrefix(lower, "### acceptance") || strings.HasPrefix(lower, "**acceptance"):
				mode = "acceptance"
				continue
			case strings.HasPrefix(lower, "### depends on") || strings.HasPrefix(lower, "### dependencies"):
				mode = "depends_on"
				continue
			case strings.HasPrefix(lower, "### workflow"):
				mode = "workflow"
				continue
			case strings.HasPrefix(lower, "### plan gate") || strings.HasPrefix(lower, "### plan review gate") || strings.HasPrefix(lower, "### gate"):
				mode = "gate"
				continue
			case strings.HasPrefix(lower, "workflow:"):
				workflowName = strings.TrimSpace(t[len("workflow:"):])
				continue
			case strings.HasPrefix(lower, "gate:"):
				g := contract.GateMode(strings.ToLower(strings.TrimSpace(t[len("gate:"):])))
				if err := contract.ValidateGate(g); err != nil {
					return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, err)
				}
				if g != "" {
					gate = g
				}
				continue
			case mode == "expected_writes":
				mode = ""
			}

			isBullet := strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")
			isCheck := strings.HasPrefix(t, "- [ ] ") || strings.HasPrefix(t, "- [x] ") || strings.HasPrefix(t, "- [X] ") || strings.HasPrefix(t, "* [ ] ") || strings.HasPrefix(t, "* [x] ")
			cleanItem := t
			for _, p := range []string{"- [ ] ", "- [x] ", "- [X] ", "* [ ] ", "* [x] ", "- ", "* "} {
				if strings.HasPrefix(cleanItem, p) {
					cleanItem = strings.TrimSpace(strings.TrimPrefix(cleanItem, p))
					break
				}
			}

			switch mode {
			case "constraints":
				if cleanItem != "" {
					constraints = append(constraints, cleanItem)
				}
			case "acceptance":
				if cleanItem != "" {
					acceptance = append(acceptance, cleanItem)
				}
			case "objective":
				if cleanItem != "" {
					objectiveParts = append(objectiveParts, cleanItem)
				}
			case "workflow":
				if cleanItem != "" {
					workflowName = strings.ToLower(cleanItem)
				}
			case "gate":
				if cleanItem != "" && !strings.EqualFold(cleanItem, "_no response_") {
					g := contract.GateMode(strings.ToLower(cleanItem))
					if err := contract.ValidateGate(g); err != nil {
						return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, err)
					}
					gate = g
				}
			case "depends_on":
				// Handled in pre-scan above
			default:
				if isCheck || isBullet {
					if cleanItem != "" {
						acceptance = append(acceptance, cleanItem)
					}
				} else {
					objectiveParts = append(objectiveParts, t)
				}
			}
		}

		obj := strings.TrimSpace(strings.Join(objectiveParts, " "))
		if obj == "" && len(acceptance) > 0 {
			obj = fmt.Sprintf("%s: %s", sec.title, strings.Join(acceptance, "; "))
		}
		if obj == "" {
			obj = sec.title
		}
		units = append(units, contract.WorkUnit{
			ID:             "PLAN-" + workspace.Slugify(sec.title),
			Title:          sec.title,
			Objective:      obj,
			Constraints:    constraints,
			Acceptance:     acceptance,
			Workflow:       workflowName,
			Gate:           gate,
			DependsOn:      dependsOn,
			ExpectedWrites: writes,
		})
	}

	return normalizeProposedUnits(units, defaultConstraints, defaultGate, false), nil
}

var hasAlphaNumRegex = regexp.MustCompile(`[a-zA-Z0-9]`)

func validateRoadmapUnits(sourcePath string, units []contract.WorkUnit) error {
	seenIDs := make(map[string]int, len(units))
	seenSlugs := make(map[string]int, len(units))
	seenTitles := make(map[string]int, len(units))

	for i := range units {
		stepNum := i + 1
		u := &units[i]
		u.IssueNumber = 0
		u.ParentIssue = 0

		if strings.TrimSpace(u.Title) == "" || !hasAlphaNumRegex.MatchString(u.Title) {
			return fmt.Errorf("%s step %d: task title %q must contain alphanumeric characters", sourcePath, stepNum, u.Title)
		}
		if len(u.Acceptance) == 0 {
			return fmt.Errorf("%s step %d (%s): at least one non-blank acceptance criterion is required", sourcePath, stepNum, u.Title)
		}
		for _, acc := range u.Acceptance {
			if strings.TrimSpace(acc) == "" {
				return fmt.Errorf("%s step %d (%s): acceptance criteria must not contain blank items", sourcePath, stepNum, u.Title)
			}
		}
		if err := contract.ValidateGate(u.Gate); err != nil {
			return fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, u.Title, err)
		}
		if err := contract.ValidateWorkUnit(u); err != nil {
			return fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, u.Title, err)
		}
		if _, err := contract.FormatIssueMarkdownWithWriteCheck(u); err != nil {
			return fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, u.Title, err)
		}

		idKey := strings.ToLower(strings.TrimSpace(u.ID))
		if prev, exists := seenIDs[idKey]; exists {
			return fmt.Errorf("%s step %d (%s): duplicate task ID %q (collides with step %d)", sourcePath, stepNum, u.Title, u.ID, prev)
		}
		seenIDs[idKey] = stepNum

		titleKey := strings.ToLower(strings.TrimSpace(u.Title))
		if prev, exists := seenTitles[titleKey]; exists {
			return fmt.Errorf("%s step %d (%s): duplicate task title (collides with step %d)", sourcePath, stepNum, u.Title, prev)
		}
		seenTitles[titleKey] = stepNum

		slugKey := workspace.Slugify(u.Title)
		if prev, exists := seenSlugs[slugKey]; exists {
			return fmt.Errorf("%s step %d (%s): task title slug %q collides with step %d", sourcePath, stepNum, u.Title, slugKey, prev)
		}
		seenSlugs[slugKey] = stepNum

		seenDeps := make(map[int]bool, len(u.DependsOn))
		for _, dep := range u.DependsOn {
			if dep <= 0 {
				return fmt.Errorf("%s step %d (%s): invalid depends_on reference %d", sourcePath, stepNum, u.Title, dep)
			}
			if seenDeps[dep] {
				return fmt.Errorf("%s step %d (%s): duplicate depends_on reference %d", sourcePath, stepNum, u.Title, dep)
			}
			seenDeps[dep] = true
			if dep == stepNum {
				return fmt.Errorf("%s step %d (%s): self-referential depends_on step %d", sourcePath, stepNum, u.Title, dep)
			}
			if dep > stepNum && dep <= len(units) {
				return fmt.Errorf("%s step %d (%s): forward depends_on reference to step %d", sourcePath, stepNum, u.Title, dep)
			}
		}
	}
	return nil
}

func deriveRoadmapEpicTitle(absSource, rawSource string, isYAML bool) string {
	if !isYAML {
		for _, line := range strings.Split(strings.ReplaceAll(rawSource, "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "# ") && !strings.HasPrefix(trimmed, "## ") {
				if title := strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")); title != "" {
					return title
				}
			}
		}
	}
	base := filepath.Base(absSource)
	ext := filepath.Ext(base)
	name := strings.TrimSpace(strings.TrimSuffix(base, ext))
	if name == "" {
		return base
	}
	return name
}

func formatRoadmapEpicBody(rawSource string, isYAML bool) string {
	normalized := strings.ReplaceAll(rawSource, "\r\n", "\n")
	trimmedRight := strings.TrimRight(normalized, "\n")
	if isYAML {
		return "```yaml\n" + trimmedRight + "\n```"
	}
	return trimmedRight
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func computeChildInputHash(u contract.WorkUnit) (string, error) {
	cp := u
	cp.IssueNumber = 0
	cp.ParentIssue = 0
	raw, err := json.Marshal(cp)
	if err != nil {
		return "", err
	}
	return sha256Hex(string(raw)), nil
}

var (
	epicMarkerLineRegex  = regexp.MustCompile(`(?m)^<!-- swarm:project-plan-epic:v1 source=([0-9a-f]{64}) body=([0-9a-f]{64}) -->\s*$`)
	childMarkerLineRegex = regexp.MustCompile(`(?m)^<!-- swarm:project-plan:v1 source=([0-9a-f]{64}) key=([0-9a-f]{64}) input=([0-9a-f]{64}) body=([0-9a-f]{64}) -->\s*$`)
)

type epicMarkerInfo struct {
	sourceHash string
	bodyHash   string
	bodyBefore string
}

type childMarkerInfo struct {
	sourceHash string
	keyHash    string
	inputHash  string
	bodyHash   string
	bodyBefore string
}

func parseEpicMarker(body string) (*epicMarkerInfo, bool, error) {
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	if !strings.Contains(normalized, "<!-- swarm:project-plan-epic:v1") {
		return nil, false, nil
	}
	loc := epicMarkerLineRegex.FindStringSubmatchIndex(normalized)
	if loc == nil {
		return nil, true, fmt.Errorf("malformed swarm:project-plan-epic:v1 metadata comment")
	}
	if strings.TrimSpace(normalized[loc[1]:]) != "" {
		return nil, true, fmt.Errorf("unexpected content after swarm:project-plan-epic:v1 metadata comment")
	}
	bodyBefore := normalized[:loc[0]]
	bodyBefore = strings.TrimSuffix(bodyBefore, "\n")
	return &epicMarkerInfo{
		sourceHash: normalized[loc[2]:loc[3]],
		bodyHash:   normalized[loc[4]:loc[5]],
		bodyBefore: bodyBefore,
	}, true, nil
}

func parseChildMarker(body string) (*childMarkerInfo, bool, error) {
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	if !strings.Contains(normalized, "<!-- swarm:project-plan:v1") {
		return nil, false, nil
	}
	loc := childMarkerLineRegex.FindStringSubmatchIndex(normalized)
	if loc == nil {
		return nil, true, fmt.Errorf("malformed swarm:project-plan:v1 metadata comment")
	}
	if strings.TrimSpace(normalized[loc[1]:]) != "" {
		return nil, true, fmt.Errorf("unexpected content after swarm:project-plan:v1 metadata comment")
	}
	bodyBefore := normalized[:loc[0]]
	bodyBefore = strings.TrimSuffix(bodyBefore, "\n")
	return &childMarkerInfo{
		sourceHash: normalized[loc[2]:loc[3]],
		keyHash:    normalized[loc[4]:loc[5]],
		inputHash:  normalized[loc[6]:loc[7]],
		bodyHash:   normalized[loc[8]:loc[9]],
		bodyBefore: bodyBefore,
	}, true, nil
}

func (e *Engine) applyRoadmapEpicAndChildren(
	ctx context.Context,
	opts ProjectPlanOptions,
	relSourceSlash string,
	epicTitle string,
	epicBodyBeforeMarker string,
	units []contract.WorkUnit,
	report *ProjectPlanReport,
) error {
	if opts.Epic {
		if err := e.Tracker.CheckIssueType(ctx, "Epic"); err != nil {
			return err
		}
	}
	var owner string
	if opts.Ready {
		var err error
		owner, err = e.Tracker.CurrentUser(ctx)
		if err != nil || strings.TrimSpace(owner) == "" {
			return fmt.Errorf("determine approving actor: %w", err)
		}
		if err := e.Tracker.Authorize(ctx, "approve-task"); err != nil {
			return err
		}
	}

	allIssues, err := e.Tracker.ListIssues(ctx, tracker.IssueFilter{State: "all"})
	if err != nil {
		return err
	}
	issuesByNum := make(map[int]*tracker.Issue, len(allIssues))
	for _, iss := range allIssues {
		issuesByNum[iss.Number] = iss
	}

	// Check external dependencies (> N) exist before any writes.
	for i, u := range units {
		stepNum := i + 1
		for _, dep := range u.DependsOn {
			if dep > len(units) {
				extIss, ok := issuesByNum[dep]
				if !ok {
					return fmt.Errorf("%s step %d (%s): external depends_on issue #%d does not exist", opts.FromFile, stepNum, u.Title, dep)
				}
				if extIss.IsParent() {
					return fmt.Errorf("%s step %d (%s): external depends_on issue #%d is an parent and cannot be a WorkUnit dependency", opts.FromFile, stepNum, u.Title, dep)
				}
			}
		}
	}

	sourceHash := sha256Hex(relSourceSlash)
	expectedEpicBodyHash := sha256Hex(epicBodyBeforeMarker)

	// Check Epic title does not collide with any proposed task title in the same plan.
	for i, u := range units {
		if strings.EqualFold(strings.TrimSpace(u.Title), strings.TrimSpace(epicTitle)) {
			return fmt.Errorf("%s step %d (%s): task title collides with parent title %q", opts.FromFile, i+1, u.Title, epicTitle)
		}
	}

	type matchedChild struct {
		issue  *tracker.Issue
		marker *childMarkerInfo
		parent int
	}
	var existingEpic *tracker.Issue
	var existingEpicMarker *epicMarkerInfo
	existingChildrenByKey := make(map[string]*matchedChild)

	for _, iss := range allIssues {
		epicM, hasEpicM, epicErr := parseEpicMarker(iss.Body)
		if epicErr != nil {
			return fmt.Errorf("issue #%d: %w", iss.Number, epicErr)
		}
		childM, hasChildM, childErr := parseChildMarker(iss.Body)
		if childErr != nil {
			return fmt.Errorf("issue #%d: %w", iss.Number, childErr)
		}
		if hasEpicM && hasChildM {
			return fmt.Errorf("issue #%d contains both parent and child project-plan markers", iss.Number)
		}
		if hasEpicM && epicM.sourceHash == sourceHash {
			if existingEpic != nil {
				return fmt.Errorf("duplicate roadmap parent issues #%d and #%d for %s", existingEpic.Number, iss.Number, relSourceSlash)
			}
			if !iss.IsParent() {
				return fmt.Errorf("existing roadmap parent issue #%d is missing swarm:parent or Epic type (got %q)", iss.Number, iss.Type)
			}
			if strings.TrimSpace(iss.Title) != strings.TrimSpace(epicTitle) {
				return fmt.Errorf("existing roadmap parent issue #%d title %q was edited or does not match %q", iss.Number, iss.Title, epicTitle)
			}
			if sha256Hex(epicM.bodyBefore) != epicM.bodyHash {
				return fmt.Errorf("existing roadmap parent issue #%d body was manually modified (body hash mismatch)", iss.Number)
			}
			existingEpic = iss
			existingEpicMarker = epicM
		}
		if hasChildM && childM.sourceHash == sourceHash {
			if iss.IsParent() {
				return fmt.Errorf("parent issue #%d carries a child WorkUnit marker", iss.Number)
			}
			if prev, dup := existingChildrenByKey[childM.keyHash]; dup {
				return fmt.Errorf("duplicate roadmap child issues #%d and #%d for same task key in %s", prev.issue.Number, iss.Number, relSourceSlash)
			}
			if sha256Hex(childM.bodyBefore) != childM.bodyHash {
				return fmt.Errorf("existing roadmap child issue #%d body was manually modified (body hash mismatch)", iss.Number)
			}
			parentNum, err := e.Tracker.ParentIssueNumber(ctx, iss.Number)
			if err != nil {
				return fmt.Errorf("check parent of issue #%d: %w", iss.Number, err)
			}
			existingChildrenByKey[childM.keyHash] = &matchedChild{
				issue:  iss,
				marker: childM,
				parent: parentNum,
			}
		}
	}

	if existingEpic == nil && len(existingChildrenByKey) > 0 {
		for _, ch := range existingChildrenByKey {
			return fmt.Errorf("existing child issue #%d references roadmap %s, but no matching parent issue exists", ch.issue.Number, relSourceSlash)
		}
	}

	// Check native parent consistency for all existing same-source children (including leftovers).
	for _, ch := range existingChildrenByKey {
		if ch.parent != 0 && existingEpic != nil && ch.parent != existingEpic.Number {
			return fmt.Errorf("roadmap child issue #%d is linked to conflicting parent #%d (expected parent #%d)", ch.issue.Number, ch.parent, existingEpic.Number)
		}
		if wu, err := contract.ParseWorkUnitFromIssue(ch.issue.Number, ch.issue.Title, ch.issue.Body); err == nil && wu != nil {
			if existingEpic != nil && wu.ParentIssue != 0 && wu.ParentIssue != existingEpic.Number {
				return fmt.Errorf("roadmap child issue #%d body specifies parent #%d (expected parent #%d)", ch.issue.Number, wu.ParentIssue, existingEpic.Number)
			}
		}
	}

	// Check Epic title collision with any unmatching existing issue.
	for _, iss := range allIssues {
		if existingEpic != nil && iss.Number == existingEpic.Number {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(iss.Title), strings.TrimSpace(epicTitle)) {
			return fmt.Errorf("epic title %q collides with existing issue #%d (%s)", epicTitle, iss.Number, iss.Title)
		}
	}

	proposedKeys := make(map[string]bool, len(units))
	inputHashes := make([]string, len(units))
	keyHashes := make([]string, len(units))
	stepExistingNum := make(map[int]int, len(units))

	for i, u := range units {
		stepNum := i + 1
		keyHash := sha256Hex(u.ID)
		inputHash, err := computeChildInputHash(u)
		if err != nil {
			return fmt.Errorf("%s step %d (%s): %w", opts.FromFile, stepNum, u.Title, err)
		}
		keyHashes[i] = keyHash
		inputHashes[i] = inputHash
		proposedKeys[keyHash] = true

		if existing, ok := existingChildrenByKey[keyHash]; ok {
			if existing.marker.inputHash != inputHash {
				return fmt.Errorf("%s step %d (%s): conflicts with existing issue #%d (task definition changed)", opts.FromFile, stepNum, u.Title, existing.issue.Number)
			}
			if strings.TrimSpace(existing.issue.Title) != strings.TrimSpace(u.Title) {
				return fmt.Errorf("%s step %d (%s): title conflicts with existing issue #%d (%s)", opts.FromFile, stepNum, u.Title, existing.issue.Number, existing.issue.Title)
			}
			stepExistingNum[stepNum] = existing.issue.Number
			for _, other := range allIssues {
				if other.Number == existing.issue.Number {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(other.Title), strings.TrimSpace(u.Title)) {
					return fmt.Errorf("%s step %d (%s): task title collides with existing issue #%d (%s)", opts.FromFile, stepNum, u.Title, other.Number, other.Title)
				}
			}
		} else {
			// Proposed new task: refuse case-folded trimmed title collision with any existing issue (including Epics).
			for _, other := range allIssues {
				if strings.EqualFold(strings.TrimSpace(other.Title), strings.TrimSpace(u.Title)) {
					return fmt.Errorf("%s step %d (%s): proposed task title collides with existing issue #%d (%s)", opts.FromFile, stepNum, u.Title, other.Number, other.Title)
				}
			}
		}
	}

	// Verify existing children's formatted bodies match resolved dependencies before any writes.
	if existingEpic != nil {
		for i, u := range units {
			stepNum := i + 1
			existing, ok := existingChildrenByKey[keyHashes[i]]
			if !ok {
				continue
			}
			expectedUnit := u
			expectedUnit.ParentIssue = existingEpic.Number
			var resolvedDeps []int
			for _, dep := range u.DependsOn {
				if dep <= len(units) {
					depIssueNum, depExists := stepExistingNum[dep]
					if !depExists {
						return fmt.Errorf("%s step %d (%s): existing issue #%d cannot depend on newly added uncreated step %d", opts.FromFile, stepNum, u.Title, existing.issue.Number, dep)
					}
					resolvedDeps = append(resolvedDeps, depIssueNum)
				} else {
					resolvedDeps = append(resolvedDeps, dep)
				}
			}
			expectedUnit.DependsOn = resolvedDeps
			expectedFormatted := strings.TrimSuffix(contract.FormatIssueMarkdown(&expectedUnit), "\n")
			if sha256Hex(expectedFormatted) != existing.marker.bodyHash {
				return fmt.Errorf("%s step %d (%s): existing issue #%d body hash does not match resolved parent/dependencies", opts.FromFile, stepNum, u.Title, existing.issue.Number)
			}
		}
	}

	// Collect leftover issues (same source, missing from current plan).
	var leftovers []*tracker.Issue
	for keyHash, ch := range existingChildrenByKey {
		if !proposedKeys[keyHash] {
			leftovers = append(leftovers, ch.issue)
		}
	}
	sort.Slice(leftovers, func(i, j int) bool {
		return leftovers[i].Number < leftovers[j].Number
	})
	report.LeftoverIssues = leftovers

	if opts.Epic && existingEpic != nil && !existingEpic.IsEpic() {
		return fmt.Errorf("existing parent #%d is untyped; apply without --epic", existingEpic.Number)
	}
	// Preflight succeeded! Now reconcile or create parent.
	epicMarker := fmt.Sprintf("<!-- swarm:project-plan-epic:v1 source=%s body=%s -->", sourceHash, expectedEpicBodyHash)
	fullEpicBody := epicBodyBeforeMarker + "\n" + epicMarker
	if existingEpic != nil {
		report.EpicCreated = false
		if existingEpicMarker.bodyHash != expectedEpicBodyHash {
			updated, err := e.Tracker.UpdateIssueBody(ctx, existingEpic.Number, fullEpicBody)
			if err != nil {
				return fmt.Errorf("refresh parent issue #%d body: %w", existingEpic.Number, err)
			}
			existingEpic = updated
		}
		report.EpicIssue = existingEpic
	} else {
		var createdEpic *tracker.Issue
		var err error
		if opts.Epic {
			createdEpic, err = e.Tracker.CreateTypedIssue(ctx, epicTitle, fullEpicBody, []string{tracker.ParentLabel}, "Epic")
		} else {
			createdEpic, err = e.Tracker.CreateIssue(ctx, epicTitle, fullEpicBody, []string{tracker.ParentLabel})
		}
		if err != nil {
			return err
		}
		existingEpic = createdEpic
		report.EpicIssue = createdEpic
		report.EpicCreated = true
	}

	warn := func(message string) { report.Warnings = append(report.Warnings, message) }
	var orderedChildren []int
	report.ParentIssue = report.EpicIssue
	report.ParentCreated = report.EpicCreated
	// Create or reuse child issues in file order and link to parent.
	stepToIssueNum := make(map[int]int, len(units))
	var createdNums []int
	for i := range units {
		stepNum := i + 1
		u := &units[i]
		u.ParentIssue = existingEpic.Number
		var mappedDeps []int
		for _, dep := range u.DependsOn {
			if dep >= 1 && dep <= len(units) {
				mappedDeps = append(mappedDeps, stepToIssueNum[dep])
			} else {
				mappedDeps = append(mappedDeps, dep)
			}
		}
		u.DependsOn = mappedDeps

		keyHash := keyHashes[i]
		inputHash := inputHashes[i]
		if existing, ok := existingChildrenByKey[keyHash]; ok {
			childIss := existing.issue
			u.IssueNumber = childIss.Number
			stepToIssueNum[stepNum] = childIss.Number
			if err := e.Tracker.LinkSubIssue(ctx, existingEpic.Number, childIss.Number); err != nil {
				return fmt.Errorf("link existing child issue #%d to parent #%d (created children: %v): %w", childIss.Number, existingEpic.Number, createdNums, err)
			}
			projectIssueDependencies(ctx, e.Tracker, childIss, warn)
			orderedChildren = append(orderedChildren, childIss.Number)
			report.ExistingIssues = append(report.ExistingIssues, childIss)
			continue
		}

		formattedBody, err := contract.FormatIssueMarkdownWithWriteCheck(u)
		if err != nil {
			return fmt.Errorf("format child step %d (%s): %w", stepNum, u.Title, err)
		}
		formattedBody = strings.TrimSuffix(formattedBody, "\n")
		bodyHash := sha256Hex(formattedBody)
		childMarker := fmt.Sprintf("<!-- swarm:project-plan:v1 source=%s key=%s input=%s body=%s -->", sourceHash, keyHash, inputHash, bodyHash)
		fullChildBody := formattedBody + "\n" + childMarker

		childIss, err := e.Tracker.CreateIssue(ctx, u.Title, fullChildBody, []string{"swarm:draft"})
		if err != nil {
			return fmt.Errorf("create child step %d (%s) under parent #%d (created children: %v): %w", stepNum, u.Title, existingEpic.Number, createdNums, err)
		}
		createdNums = append(createdNums, childIss.Number)
		u.IssueNumber = childIss.Number
		stepToIssueNum[stepNum] = childIss.Number

		if err := e.Tracker.LinkSubIssue(ctx, existingEpic.Number, childIss.Number); err != nil {
			return fmt.Errorf("link created child issue #%d to parent #%d (created children: %v): %w", childIss.Number, existingEpic.Number, createdNums, err)
		}
		projectIssueDependencies(ctx, e.Tracker, childIss, warn)
		orderedChildren = append(orderedChildren, childIss.Number)
		if opts.Ready {
			if _, err := e.LeaseManager.ApproveTask(ctx, childIss.Number, owner); err != nil {
				return fmt.Errorf("approve created child issue #%d under parent #%d (created children: %v): %w", childIss.Number, existingEpic.Number, createdNums, err)
			}
			if refreshed, refErr := e.Tracker.GetIssue(ctx, childIss.Number); refErr == nil && refreshed != nil {
				childIss = refreshed
			}
		}
		report.CreatedIssues = append(report.CreatedIssues, childIss)
	}
	projectChildOrder(ctx, e.Tracker, existingEpic.Number, orderedChildren, warn)
	return nil
}

func synthesizeWorkUnitFromRawIssue(iss *tracker.Issue, defaultConstraints []string, cfg *contract.SwarmConfig) *contract.WorkUnit {
	cleanBody := strings.TrimSpace(contract.StripHTMLComments(iss.Body))
	var bullets []string
	var paragraphs []string
	for _, line := range strings.Split(strings.ReplaceAll(cleanBody, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			item := t
			for _, p := range []string{"- [ ] ", "- [x] ", "- [X] ", "* [ ] ", "* [x] ", "- ", "* "} {
				if strings.HasPrefix(item, p) {
					item = strings.TrimSpace(strings.TrimPrefix(item, p))
					break
				}
			}
			if item != "" {
				bullets = append(bullets, item)
			}
		} else {
			paragraphs = append(paragraphs, t)
		}
	}
	objective := strings.TrimSpace(strings.Join(paragraphs, " "))
	if objective == "" {
		objective = iss.Title
	}
	acceptance := bullets
	if len(acceptance) == 0 {
		acceptance = []string{
			fmt.Sprintf("Resolve #%d (%s) with automated test coverage", iss.Number, iss.Title),
			"`swarm issue validate` passes",
		}
	}
	gate := contract.GateAgent
	if cfg != nil && cfg.DefaultGate != "" {
		gate = cfg.DefaultGate
	}
	return &contract.WorkUnit{
		ID:          fmt.Sprintf("ISSUE-%d", iss.Number),
		IssueNumber: iss.Number,
		Title:       iss.Title,
		Objective:   objective,
		Constraints: append([]string(nil), defaultConstraints...),
		Acceptance:  acceptance,
		Workflow:    inferWorkflowFromText(iss.Title + " " + objective),
		Gate:        gate,
	}
}

func inferWorkflowFromText(text string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "bug") || strings.Contains(lower, "fix") || strings.Contains(lower, "crash") || strings.Contains(lower, "regression"):
		return "bugfix"
	case strings.Contains(lower, "refactor") || strings.Contains(lower, "cleanup") || strings.Contains(lower, "extract"):
		return "refactor"
	default:
		return "feature"
	}
}

var pathTokenRegex = regexp.MustCompile(`\.?[A-Za-z0-9_./-]+\.[A-Za-z0-9]+|\.?[A-Za-z0-9_-]+/[A-Za-z0-9_./-]+`)

func extractTouchpoints(repoRoot, text string) []string {
	seen := make(map[string]bool)
	var out []string
	matches := pathTokenRegex.FindAllString(text, -1)
	for _, tok := range matches {
		tok = strings.TrimLeft(tok, ",:;()[]\"'`")
		tok = strings.TrimRight(tok, ".,:;()[]\"'`")
		if tok == "" || strings.Contains(tok, "://") || strings.HasPrefix(tok, "http") {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(tok))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			continue
		}
		if strings.HasPrefix(clean, ".swarm/active") || strings.HasPrefix(clean, ".swarm/worktrees") {
			continue
		}
		if isLikelyRepoTouchpoint(repoRoot, clean) && !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	sort.Strings(out)
	return out
}

func isLikelyRepoTouchpoint(repoRoot, rel string) bool {
	if _, err := os.Stat(filepath.Join(repoRoot, rel)); err == nil {
		return true
	}
	for _, prefix := range []string{"cmd/", "internal/", "pkg/", "src/", "docs/", ".github/", ".swarm/"} {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	ext := strings.ToLower(filepath.Ext(rel))
	switch ext {
	case ".go", ".rs", ".py", ".ts", ".js", ".tsx", ".jsx", ".yaml", ".yml", ".json", ".md", ".sh", ".toml":
		if strings.Contains(rel, "/") || fileExistsInRepo(repoRoot, rel) {
			return true
		}
	}
	return false
}

func fileExistsInRepo(repoRoot, rel string) bool {
	_, err := os.Stat(filepath.Join(repoRoot, rel))
	return err == nil
}

func touchesProtectedPath(touchpoints []string, spec *contract.ValidationSpec) bool {
	var patterns []string
	if spec != nil && len(spec.ProtectedPaths) > 0 {
		patterns = spec.ProtectedPaths
	} else {
		patterns = contract.DefaultProtectedPaths()
	}
	for _, tp := range touchpoints {
		for _, p := range patterns {
			prefix := strings.TrimSuffix(p, "/**")
			prefix = strings.TrimSuffix(prefix, "/*")
			if tp == prefix || strings.HasPrefix(tp, prefix+"/") {
				return true
			}
		}
	}
	return false
}

func populateOverlaps(items []IssueSenseItem) map[int]TouchpointOverlap {
	writes := make(map[int][]string, len(items))
	for _, item := range items {
		writes[item.IssueNumber] = item.ExpectedWrites
	}
	overlaps := make(map[int]TouchpointOverlap, len(items))
	for i := range items {
		item := &items[i]
		delete(writes, item.IssueNumber)
		overlap := AssessTouchpointOverlap(item.ExpectedWrites, writes)
		writes[item.IssueNumber] = item.ExpectedWrites
		item.OverlapsWith = overlap.Issues
		item.WritesKnown = overlap.WritesKnown
		item.UnknownWith = overlap.UnknownWith
		overlaps[item.IssueNumber] = overlap
	}
	return overlaps
}

// Only prerequisites inside this report participate in its relative ordering.
func computeExecutionWaves(items []IssueSenseItem) (waves [][]int, unscheduled []int) {
	byNumber := make(map[int]IssueSenseItem, len(items))
	for _, item := range items {
		byNumber[item.IssueNumber] = item
	}
	pending := make(map[int]int, len(items))
	dependents := make(map[int][]int)
	var ready []int
	for _, item := range items {
		n := item.IssueNumber
		for _, dep := range item.DependsOn {
			if _, inReport := byNumber[dep]; inReport {
				pending[n]++
				dependents[dep] = append(dependents[dep], n)
			}
		}
		if pending[n] == 0 {
			ready = append(ready, n)
		}
	}

	// Choose disjoint work from the ready set. An overlap lasts one wave;
	// it never creates a dependency that could contradict the WorkUnit.
	for len(ready) > 0 {
		sort.Ints(ready)
		var wave, next []int
		conflicts := make(map[int]bool)
		for _, n := range ready {
			if conflicts[n] {
				next = append(next, n)
				continue
			}
			wave = append(wave, n)
			for _, other := range byNumber[n].OverlapsWith {
				conflicts[other] = true
			}
			for _, child := range dependents[n] {
				pending[child]--
				if pending[child] == 0 {
					next = append(next, child)
				}
			}
		}
		waves = append(waves, wave)
		ready = next
	}
	for n, count := range pending {
		if count > 0 {
			unscheduled = append(unscheduled, n)
		}
	}
	sort.Ints(unscheduled)
	return waves, unscheduled
}

func renderFromPlanMarkdown(report *ProjectPlanReport, epicTitle string, applied, ready bool) string {
	var sb strings.Builder
	sb.WriteString("### 🗺️ SwarmOS Project Plan & Decomposition Report\n\n")
	sb.WriteString(fmt.Sprintf("- **Base SHA**: `%s`\n", shortHash(report.BaseSHA)))
	sb.WriteString(fmt.Sprintf("- **Policy Digest**: `%s`\n", shortHash(report.PolicyDigest)))
	sb.WriteString(fmt.Sprintf("- **Goals Digest**: `%s`\n", shortHash(report.GoalsDigest)))
	if applied && report.EpicIssue != nil {
		epicAction := "reused"
		if report.EpicCreated {
			epicAction = "created"
		}
		sb.WriteString(fmt.Sprintf("- **Parent Issue**: `#%d` %s (state: `%s`, %s, %s)\n",
			report.EpicIssue.Number, report.EpicIssue.Title, report.EpicIssue.State, epicAction, report.EpicIssue.HTMLURL))
		sb.WriteString(fmt.Sprintf("- **Child WorkUnits**: `%d` total (`%d` created, `%d` existing, `%d` leftover)\n\n",
			len(report.ProposedUnits), len(report.CreatedIssues), len(report.ExistingIssues), len(report.LeftoverIssues)))
	} else {
		sb.WriteString(fmt.Sprintf("- **Parent Preview**: %s (preview only — not yet published)\n", epicTitle))
		sb.WriteString(fmt.Sprintf("- **Proposed WorkUnits**: `%d`\n\n", len(report.ProposedUnits)))
	}

	createdByNum := make(map[int]*tracker.Issue, len(report.CreatedIssues))
	for _, iss := range report.CreatedIssues {
		createdByNum[iss.Number] = iss
	}
	existingByNum := make(map[int]*tracker.Issue, len(report.ExistingIssues))
	for _, iss := range report.ExistingIssues {
		existingByNum[iss.Number] = iss
	}

	sb.WriteString("| Issue / Step | Title | Workflow | Gate | Depends On | Expected Writes | Write Overlap | Status |\n")
	sb.WriteString("| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |\n")
	for idx, u := range report.ProposedUnits {
		deps := "-"
		if len(u.DependsOn) > 0 {
			var parts []string
			for _, d := range u.DependsOn {
				if !applied && d <= len(report.ProposedUnits) {
					parts = append(parts, fmt.Sprintf("Step %d", d))
				} else {
					parts = append(parts, fmt.Sprintf("#%d", d))
				}
			}
			deps = strings.Join(parts, ", ")
		}
		stepLabel := fmt.Sprintf("`Step %d`", idx+1)
		status := "preview"
		if applied {
			stepLabel = fmt.Sprintf("`#%d`", u.IssueNumber)
			if iss, ok := createdByNum[u.IssueNumber]; ok {
				label := "`swarm:draft`"
				if ready {
					label = "`swarm:ready`"
				}
				status = fmt.Sprintf("created (%s, `%s`, %s)", label, iss.State, iss.HTMLURL)
			} else if iss, ok := existingByNum[u.IssueNumber]; ok {
				status = fmt.Sprintf("reused (`%s`, %s)", iss.State, iss.HTMLURL)
			}
		}
		num := u.IssueNumber
		if !applied {
			num = idx + 1
		}
		overlap := report.WriteOverlaps[num]
		sb.WriteString(fmt.Sprintf("| %s | %s | `%s` | `%s` | %s | %s | %s | %s |\n",
			stepLabel, u.Title, u.Workflow, u.Gate, deps, renderExpectedWrites(u.ExpectedWrites),
			renderWriteOverlap(overlap.Issues, overlap.UnknownWith, !applied), status))
	}

	if len(report.LeftoverIssues) > 0 {
		sb.WriteString("\n#### 📌 Leftover Roadmap Issues (Not in Current Plan)\n\n")
		for _, iss := range report.LeftoverIssues {
			sb.WriteString(fmt.Sprintf("- `#%d` %s (`%s`, %s)\n", iss.Number, iss.Title, iss.State, iss.HTMLURL))
		}
	}

	renderWavesSection(&sb, report, !applied)
	return sb.String()
}

func rollupEvidenceLink(label, evidenceURL string) string {
	if evidenceURL == "" {
		return label
	}
	return fmt.Sprintf("[%s](<%s>)", label, evidenceURL)
}

func renderParentRollups(sb *strings.Builder, rollups []parentRollup) {
	if len(rollups) == 0 {
		return
	}
	sb.WriteString("\n#### Parent completion\n\n")
	for _, p := range rollups {
		countsLabel := "Children"
		if !p.Complete {
			countsLabel = "Observed children (incomplete)"
		}
		fmt.Fprintf(sb, "- **%s — %s**\n", rollupEvidenceLink(fmt.Sprintf("#%d", p.IssueNumber), p.IssueURL), p.Disposition)
		counts := make([]string, 0, len(parentChildStatuses))
		for _, status := range parentChildStatuses {
			counts = append(counts, fmt.Sprintf("%d %s", p.Counts[status], status))
		}
		fmt.Fprintf(sb, "  - %s (%d) · %s\n", countsLabel, len(p.Children), strings.Join(counts, ", "))
		for _, reason := range p.Reasons {
			fmt.Fprintf(sb, "  - %s\n", reason)
		}
		for _, child := range p.Children {
			fmt.Fprintf(sb, "  - %s · %s", rollupEvidenceLink(fmt.Sprintf("#%d", child.IssueNumber), child.IssueURL), child.Status)
			if child.PRNumber != 0 {
				fmt.Fprintf(sb, " · %s", rollupEvidenceLink(fmt.Sprintf("PR #%d", child.PRNumber), child.PRURL))
			}
			if child.Reason != "" {
				fmt.Fprintf(sb, " · %s", child.Reason)
			}
			sb.WriteByte('\n')
		}
	}
}

func renderBacklogScanMarkdown(report *ProjectPlanReport, applied, normalized bool) string {
	var readyCount, draftCount, needsScopeCount, blockedCount int
	for _, it := range report.BacklogItems {
		switch it.RecommendedLabel {
		case "swarm:ready":
			readyCount++
		case "swarm:draft":
			draftCount++
		case "swarm:needs-scope":
			needsScopeCount++
		case "swarm:blocked":
			blockedCount++
		}
	}

	var sb strings.Builder
	sb.WriteString("### 🧭 SwarmOS Backlog Sense-Making & Goal Attestation\n\n")
	sb.WriteString(fmt.Sprintf("- **Base SHA**: `%s` | **Policy Digest**: `%s` | **Goals Digest**: `%s`\n",
		shortHash(report.BaseSHA), shortHash(report.PolicyDigest), shortHash(report.GoalsDigest)))
	sb.WriteString(fmt.Sprintf("- **Open Issues**: `%d` (`%d` ready, `%d` draft, `%d` needs-scope, `%d` blocked)\n",
		len(report.BacklogItems), readyCount, draftCount, needsScopeCount, blockedCount))
	if applied {
		sb.WriteString(fmt.Sprintf("- **Tracker Actions Applied**: labels synced (`normalize=%t`)\n", normalized))
	}
	if line := renderDimensionTally(report.BacklogItems); line != "" {
		sb.WriteString(line)
	}
	renderParentRollups(&sb, report.ParentRollups)
	renderLanesSection(&sb, report.Lanes, report.BacklogItems)
	renderPRSection(&sb, report.PRLanes, report.PullRequests)
	if report.PRScanError != "" {
		sb.WriteString("\n> [!NOTE]\n> Open pull requests were skipped: " + escapeLaneText(report.PRScanError) + "\n")
	}
	if len(report.Lanes) > 0 {
		sb.WriteString("\n#### All Open Issues\n")
	}
	sb.WriteString("\n| Issue | Recommended Label | Suggested dimensions | Goal Alignment | Touchpoints | Expected Writes | Write Overlap | Depends On | Next Action |\n")
	sb.WriteString("| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |\n")

	for _, it := range report.BacklogItems {
		tps := "-"
		if len(it.Touchpoints) > 0 {
			tps = "`" + strings.Join(it.Touchpoints, "`, `") + "`"
		}

		deps := "-"
		if len(it.DependsOn) > 0 {
			var parts []string
			for _, d := range it.DependsOn {
				parts = append(parts, fmt.Sprintf("#%d", d))
			}
			deps = strings.Join(parts, ", ")
		}
		var nextAction string
		switch it.RecommendedLabel {
		case "swarm:ready":
			nextAction = fmt.Sprintf("`swarm issue work %d`", it.IssueNumber)
		case "swarm:draft":
			nextAction = fmt.Sprintf("`swarm issue approve %d`", it.IssueNumber)
		case "swarm:needs-scope":
			nextAction = "`swarm repo plan --scan --apply --normalize`"
		case "swarm:blocked":
			nextAction = "Resolve dependencies / review protected paths"
		}
		if note := dimensionNextStep(it.SuggestedDimensions); note != "" && nextAction != "" {
			nextAction += " (" + note + ")"
		}
		sb.WriteString(fmt.Sprintf("| `#%d` %s | `%s` | %s | `%s` | %s | %s | %s | %s | %s |\n",
			it.IssueNumber, it.Title, it.RecommendedLabel, it.SuggestedDimensions.String(), it.GoalAlignment, tps, renderExpectedWrites(it.ExpectedWrites), renderWriteOverlap(it.OverlapsWith, it.UnknownWith, false), deps, nextAction))
	}

	renderWavesSection(&sb, report, false)
	return sb.String()
}

func renderExpectedWrites(writes []string) string {
	if len(writes) == 0 {
		return "unknown"
	}
	return "`" + strings.Join(writes, "`, `") + "`"
}

func renderWriteOverlap(confirmed, unknown []int, steps bool) string {
	prefix := "#"
	if steps {
		prefix = "Step "
	}
	refs := func(numbers []int) string {
		parts := make([]string, 0, len(numbers))
		for _, num := range numbers {
			parts = append(parts, fmt.Sprintf("%s%d", prefix, num))
		}
		return strings.Join(parts, ", ")
	}
	var parts []string
	if len(confirmed) > 0 {
		parts = append(parts, refs(confirmed))
	}
	if len(unknown) > 0 {
		parts = append(parts, "unknown with "+refs(unknown))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, "<br>")
}

func renderWavesSection(sb *strings.Builder, report *ProjectPlanReport, useStepPrefix bool) {
	if len(report.ExecutionWaves) == 0 && len(report.UnscheduledIssues) == 0 {
		return
	}

	sb.WriteString("\n#### 🌊 Recommended Execution Waves\n\n")
	for idx, wave := range report.ExecutionWaves {
		var parts []string
		for _, num := range wave {
			if useStepPrefix {
				parts = append(parts, fmt.Sprintf("`Step %d`", num))
			} else {
				parts = append(parts, fmt.Sprintf("`#%d`", num))
			}
		}
		mode := "Parallel"
		if len(wave) == 1 {
			mode = "Single"
		}
		sb.WriteString(fmt.Sprintf("- **Wave %d (%s)**: %s\n", idx+1, mode, strings.Join(parts, ", ")))
	}
	if len(report.UnscheduledIssues) > 0 {
		sb.WriteString("\nBlocked by a dependency cycle (including downstream issues):")
		for _, n := range report.UnscheduledIssues {
			fmt.Fprintf(sb, " #%d", n)
		}
		sb.WriteString("\n")
	}
}

func shortHash(s string) string {
	if s == "" {
		return "-"
	}
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
