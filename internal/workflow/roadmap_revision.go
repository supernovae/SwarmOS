package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workspace"
)

type RoadmapDelta struct {
	Key      string             `json:"key" yaml:"key"`
	Issue    *tracker.Issue     `json:"issue,omitempty" yaml:"issue,omitempty"`
	Previous *contract.WorkUnit `json:"previous,omitempty" yaml:"previous,omitempty"`
	Proposed contract.WorkUnit  `json:"proposed" yaml:"proposed"`
}

type revisionChild struct {
	issue    *tracker.Issue
	marker   *childMarkerInfo
	state    *lease.IssueState
	revision string
	parent   int
}

func (e *Engine) runRoadmapRevision(ctx context.Context, root string, opts ProjectPlanOptions) (*ProjectPlanReport, error) {
	if opts.FromFile == "" || opts.ScanOpen || opts.Normalize || opts.Ready || opts.Epic || opts.AgentName != "" || opts.PublishIssue != 0 || e.ForkMode && opts.Apply {
		return nil, fmt.Errorf("--revision requires --from and cannot be combined with --scan, --normalize, --ready, --epic, --agent, --publish-issue or fork publication")
	}
	if opts.Apply != (opts.ExpectPreview != "") {
		return nil, fmt.Errorf("reviewed apply requires --apply and --expect-preview together")
	}
	source := filepath.Clean(opts.FromFile)
	if filepath.IsAbs(source) {
		var err error
		root, err = filepath.Abs(root)
		if err != nil {
			return nil, err
		}
		source, err = filepath.Rel(root, source)
		if err != nil {
			return nil, err
		}
	}
	source = filepath.ToSlash(source)
	oid := strings.ToLower(opts.Revision)
	if err := workspace.VerifyRoadmapCommit(ctx, root, e.upstreamRemote(), oid); err != nil {
		return nil, err
	}
	plan, err := lease.ReadRoadmap(ctx, root, oid, source)
	if err != nil {
		return nil, err
	}
	all, err := e.Tracker.ListIssues(ctx, tracker.IssueFilter{State: "all"})
	if err != nil {
		return nil, fmt.Errorf("list roadmap issues: %w", err)
	}
	sourceHash := sha256Hex(source)
	byNumber := map[int]*tracker.Issue{}
	var parent *tracker.Issue
	for _, issue := range all {
		byNumber[issue.Number] = issue
		marker, present, err := revisionEpicMarker(issue.Body)
		if err != nil {
			return nil, fmt.Errorf("issue #%d: %w", issue.Number, err)
		}
		if !present || marker.sourceHash != sourceHash {
			continue
		}
		if parent != nil {
			return nil, fmt.Errorf("ambiguous roadmap parents #%d and #%d; reconcile their markers", parent.Number, issue.Number)
		}
		parent = issue
	}
	if parent == nil {
		return nil, fmt.Errorf("no existing parent for %s; publish the baseline roadmap first", source)
	}
	parentNumber := parent.Number
	parent, err = e.Tracker.GetIssue(ctx, parentNumber)
	if err != nil {
		return nil, err
	}
	pm, _, err := revisionEpicMarker(parent.Body)
	if err != nil || pm == nil || parent.Number != parentNumber || pm.sourceHash != sourceHash || !parent.IsParent() || parent.State != "open" {
		return nil, fmt.Errorf("review roadmap parent #%d identity and open state", parent.Number)
	}
	n := parent.Number
	parentState, parentRev, err := e.LeaseManager.RoadmapState(ctx, n)
	if err != nil {
		return nil, err
	}
	var recorded *lease.RoadmapPublication
	if parentState != nil {
		recorded = parentState.RoadmapPublication
	}
	same := recorded != nil && recorded.Commit == oid && recorded.Path == source
	if same && recorded.Cancelled && opts.Apply && opts.ExpectPreview == recorded.Preview {
		if err := e.cancelUnstartedRoadmap(ctx, n, recorded); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("parent #%d publication was cancelled; run a fresh preview", n)
	}
	resume := same && !recorded.Cancelled && (recorded.Started || opts.ExpectPreview == recorded.Preview || !opts.Apply)
	if recorded != nil && !recorded.Complete && !resume {
		return nil, fmt.Errorf("parent #%d has an unfinished publication; resume commit %s with --expect-preview %s", n, recorded.Commit, recorded.Preview)
	}
	report := &ProjectPlanReport{Mode: "roadmap-revision", Revision: oid, ParentIssue: parent, EpicIssue: parent, ProposedUnits: plan.Units}
	journal := &lease.RoadmapPublication{Commit: oid, Path: source, Snapshots: map[int]string{n: lease.RoadmapIssueSnapshot(parent, 0)}, Revisions: map[int]string{}, Changes: map[int][]int{}}
	if resume {
		journal = recorded
		if journal.Snapshots[n] != lease.RoadmapIssueSnapshot(parent, 0) {
			return nil, fmt.Errorf("parent #%d changed; review the tracker text before resuming the recorded publication", n)
		}
	}
	children := map[string]revisionChild{}
	nativeChildren, err := e.Tracker.ListSubIssues(ctx, n)
	if err != nil {
		return nil, fmt.Errorf("list native children of roadmap parent #%d: %w", n, err)
	}
	linked := map[int]bool{}
	for _, child := range nativeChildren {
		linked[child.Number] = true
		if byNumber[child.Number] == nil {
			all = append(all, child)
			byNumber[child.Number] = child
		}
	}
	known := map[int]bool{}
	if parentState != nil {
		for key, creation := range parentState.RoadmapCreations {
			if strings.HasPrefix(key, sourceHash+":") && creation.Issue > 0 {
				known[creation.Issue] = true
			}
		}
	}
	if recorded != nil {
		for number := range recorded.Snapshots {
			if number != n {
				known[number] = true
			}
		}
	}
	for number := range known {
		if byNumber[number] != nil {
			continue
		}
		issue, err := e.Tracker.GetIssue(ctx, number)
		if err != nil {
			return nil, fmt.Errorf("review known roadmap child #%d under parent #%d: %w", number, n, err)
		}
		all = append(all, issue)
		byNumber[number] = issue
	}
	var unidentified []int
	for _, issue := range all {
		if issue.Number == n || issue.IsPullRequest {
			continue
		}
		marker, present, err := revisionChildMarker(issue.Body)
		if err != nil {
			return nil, fmt.Errorf("issue #%d: %w", issue.Number, err)
		}
		if (!present || marker.sourceHash != sourceHash) && !linked[issue.Number] && !known[issue.Number] {
			continue
		}
		child, err := e.readRevisionChild(ctx, issue.Number, n, sourceHash)
		if err != nil {
			return nil, err
		}
		if child.marker == nil {
			if known[issue.Number] {
				return nil, fmt.Errorf("known roadmap issue #%d lacks corroborating tracker or ledger identity; reconcile it before publication", issue.Number)
			}
			unidentified = append(unidentified, issue.Number)
			continue
		}
		if linked[issue.Number] && child.parent != n {
			return nil, fmt.Errorf("issue #%d has inconsistent native parent evidence for #%d; reconcile the relationship", issue.Number, n)
		}
		key := child.marker.keyHash
		if child.state != nil && child.state.Roadmap != nil && child.state.Roadmap.Key != key {
			return nil, fmt.Errorf("issue #%d roadmap marker conflicts with its ledger binding", issue.Number)
		}
		if previous, exists := children[key]; exists {
			return nil, fmt.Errorf("duplicate roadmap key on issues #%d and #%d; reconcile the child mapping", previous.issue.Number, issue.Number)
		}
		children[key] = child
	}
	if len(children) == 0 {
		return nil, fmt.Errorf("parent #%d has no corroborated roadmap children; reconcile the baseline before applying a revision", n)
	}
	steps := map[int]int{}
	keys := map[string]bool{}
	for i, unit := range plan.Units {
		key := sha256Hex(unit.ID)
		keys[key] = true
		if child, exists := children[key]; exists {
			steps[i+1] = child.issue.Number
		} else if len(unidentified) > 0 {
			slices.Sort(unidentified)
			return nil, fmt.Errorf("parent #%d has native children %v without roadmap identity; reconcile their markers before adding task %q", n, unidentified, unit.ID)
		}
		for _, issue := range all {
			if issue.Number != steps[i+1] && strings.EqualFold(strings.TrimSpace(issue.Title), strings.TrimSpace(unit.Title)) {
				return nil, fmt.Errorf("roadmap task %q collides with issue #%d; reconcile the child mapping", unit.ID, issue.Number)
			}
		}
	}
	external, err := e.verifyRoadmapGraph(ctx, n, plan.Units, steps)
	if err != nil {
		return nil, err
	}
	if resume && !maps.Equal(journal.External, external) {
		return nil, fmt.Errorf("prerequisite definitions for parent #%d changed; review the current dependencies before resuming", n)
	}
	if !resume {
		journal.External = external
	}

	for key, child := range children {
		if !keys[key] {
			return nil, fmt.Errorf("issue #%d has an unmatched roadmap key %s; reconcile the stable identity before applying", child.issue.Number, key)
		}
	}
	readyLabel := ""
	if e.Config != nil {
		readyLabel = e.Config.Security.ReadyLabel
	}
	var recovery map[int]string
	if resume {
		recovery, err = e.reviewRoadmapRecovery(ctx, root, plan, n, parentState, children, readyLabel, opts, report)
		if err != nil {
			return nil, err
		}
	}
	if resume {
		observed := map[int]bool{n: true}
		for _, child := range children {
			observed[child.issue.Number] = true
		}
		for number := range journal.Snapshots {
			if !observed[number] {
				return nil, fmt.Errorf("issue #%d is missing from the reviewed mapping for parent #%d; reconcile its tracker identity", number, n)
			}
		}
	}
	if !resume {
		previous, err := e.roadmapBaselines(ctx, root, source, oid, n, children)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			journal.Snapshots[child.issue.Number] = lease.RoadmapIssueSnapshot(child.issue, child.parent)
			journal.Revisions[child.issue.Number] = child.revision
		}
		for _, unit := range plan.Units {
			key := sha256Hex(unit.ID)
			child, exists := children[key]
			delta := RoadmapDelta{Key: unit.ID, Issue: child.issue, Previous: previous[key], Proposed: unit}
			if exists {
				old := previous[key]
				if child.state == nil || child.state.Roadmap == nil {
					if current, err := contract.ParseInlineWorkUnit(child.issue.Number, child.issue.Title, child.issue.Body); err == nil {
						delta.Previous = current
					}
				}
				proposedDeps := roadmapDependencies(unit.DependsOn, steps, len(plan.Units))
				if !validRoadmapDependencies(proposedDeps, child.issue.Number, n, true) {
					return nil, fmt.Errorf("issue #%d has invalid or duplicate resolved dependencies", child.issue.Number)
				}
				oldInput := child.marker.inputHash
				if child.state != nil && child.state.Roadmap != nil {
					oldInput = child.state.Roadmap.Input
				}
				if oldInput == contract.RoadmapInputDigest(unit) && slices.Equal(old.DependsOn, proposedDeps) {
					continue
				}
				if err := lease.RoadmapDraftAdmission(child.issue.Number, child.state, child.issue, readyLabel); err != nil {
					return nil, err
				}
				if child.state != nil && child.state.RoadmapPending != "" &&
					(recorded == nil || !recorded.Cancelled || child.state.RoadmapPending != recorded.Preview) {
					return nil, fmt.Errorf("issue #%d has a pending roadmap revision; reconcile its publication first", child.issue.Number)
				}
				if child.parent != n {
					return nil, fmt.Errorf("issue #%d has no verified link to parent #%d; reconcile the link first", child.issue.Number, n)
				}
				journal.Changes[child.issue.Number] = old.DependsOn
			} else {
				if _, err := roadmapCreationBody(unit, sourceHash, key, contract.RoadmapInputDigest(unit)); err != nil {
					return nil, err
				}
			}
			report.RevisionDeltas = append(report.RevisionDeltas, delta)
		}
		if len(journal.Changes) > 1 {
			var changed []int
			for number := range journal.Changes {
				changed = append(changed, number)
			}
			slices.Sort(changed)
			return nil, fmt.Errorf("reviewed apply revises one existing draft at a time; split changes to issues %v into separate committed roadmap revisions", changed)
		}
		payload, err := json.Marshal([]any{journal, parentRev, steps, plan.Units})
		if err != nil {
			return nil, err
		}
		journal.Preview = sha256Hex(string(payload))
	}
	for _, unit := range plan.Units {
		if child, ok := children[sha256Hex(unit.ID)]; ok && journal.Snapshots[child.issue.Number] != "" {
			report.ExistingIssues = append(report.ExistingIssues, child.issue)
		}
	}
	report.PreviewDigest = journal.Preview
	if len(recovery) > 0 {
		payload, err := json.Marshal([]any{"roadmap-recovery", journal.Preview, steps, recovery})
		if err != nil {
			return nil, err
		}
		report.PreviewDigest = sha256Hex(string(payload))
		report.Recovery = true
	}
	report.SummaryMarkdown = renderRoadmapRevision(report, opts.Apply)
	if !opts.Apply {
		return report, nil
	}
	if opts.ExpectPreview != report.PreviewDigest {
		return nil, fmt.Errorf("roadmap preview for parent #%d changed; run a fresh preview and review the current tracker content", n)
	}
	if err := e.Tracker.Authorize(ctx, "edit-task"); err != nil {
		return nil, err
	}
	if err := e.Tracker.Authorize(ctx, "create-parent"); err != nil {
		return nil, err
	}
	if resume && journal.Complete {
		return report, e.verifyRoadmapReplay(ctx, n, sourceHash, plan, children, parentState, steps)
	}
	if !resume && len(report.RevisionDeltas) == 0 {
		return report, nil
	}
	if !resume {
		if recorded != nil && recorded.Cancelled {
			for number := range recorded.Changes {
				child, _, err := e.LeaseManager.RoadmapState(ctx, number)
				if err != nil {
					return nil, err
				}
				if child != nil && child.RoadmapPending == recorded.Preview {
					if err := e.cancelUnstartedRoadmap(ctx, n, recorded); err != nil {
						return nil, err
					}
					return nil, fmt.Errorf("released cancelled reservation for issue #%d; run a fresh preview", number)
				}
			}
		}
		if err := e.LeaseManager.SaveRoadmapPublication(ctx, n, parentRev, journal, journal.Snapshots[n]); err != nil {
			return nil, err
		}
	}
	if err := e.applyReviewedRoadmap(ctx, plan, sourceHash, n, journal, children, steps, recovery, report); err != nil {
		return nil, err
	}
	report.SummaryMarkdown = renderRoadmapRevision(report, true)
	return report, nil
}

// reviewRoadmapRecovery checks live observations without changing the recorded intent.
func (e *Engine) reviewRoadmapRecovery(ctx context.Context, root string, plan *contract.Roadmap, parent int, st *lease.IssueState, children map[string]revisionChild, readyLabel string, opts ProjectPlanOptions, report *ProjectPlanReport) (map[int]string, error) {
	j := st.RoadmapPublication
	source := sha256Hex(j.Path)
	recovery := map[int]string{}
	var unknown string
	for _, unit := range plan.Units {
		key := sha256Hex(unit.ID)
		child, exists := children[key]
		creation := st.RoadmapCreations[source+":"+key]
		if !exists {
			unknown = unit.ID
			continue
		}
		n := child.issue.Number
		snapshot := j.Snapshots[n]
		_, changed := j.Changes[n]
		var previous *contract.WorkUnit
		if snapshot != "" {
			if snapshot == lease.RoadmapIssueSnapshot(child.issue, child.parent) {
				continue
			}
			if !j.Started {
				err := fmt.Errorf("issue #%d changed before publication started; retry with --apply --expect-preview %s to cancel the reservation, then preview again", n, j.Preview)
				if opts.Apply && opts.ExpectPreview == j.Preview {
					return nil, errors.Join(err, e.cancelUnstartedRoadmap(ctx, parent, j))
				}
				return nil, err
			}
			if !changed || child.parent != parent || child.state == nil ||
				(child.state.RoadmapPending != j.Preview && !completedRoadmapBinding(child.state, j)) {
				return nil, fmt.Errorf("issue #%d differs from the recorded mapping or reservation; reconcile it before resuming", n)
			}
			if !completedRoadmapBinding(child.state, j) {
				baseline := maps.Clone(children)
				maps.DeleteFunc(baseline, func(_ string, child revisionChild) bool {
					return j.Snapshots[child.issue.Number] == ""
				})
				previousUnits, err := e.roadmapBaselines(ctx, root, j.Path, j.Commit, parent, baseline)
				if err != nil {
					return nil, err
				}
				previous = previousUnits[key]
			}
		} else {
			if creation.Issue > 0 && creation.Issue != n {
				return nil, fmt.Errorf("issue #%d conflicts with the recorded sibling #%d for task %q", n, creation.Issue, unit.ID)
			}
			if creation.Issue != n || creation.Dispatching {
				unknown = unit.ID
				continue
			}
			if creation.Title == child.issue.Title && creation.Body == child.issue.Body {
				continue
			}
			if !completedRoadmapBinding(child.state, j) {
				marker, _, err := revisionChildMarker(creation.Body)
				if err != nil || marker == nil || child.marker.inputHash != marker.inputHash || child.marker.bodyHash != marker.bodyHash {
					return nil, fmt.Errorf("issue #%d roadmap marker differs from its recorded creation; reconcile its identity", n)
				}
			}
		}
		if child.state != nil && child.state.RoadmapPending != "" && child.state.RoadmapPending != j.Preview {
			return nil, fmt.Errorf("issue #%d has a different publication reservation; reconcile it before recovery", n)
		}
		if err := lease.RoadmapDraftAdmission(n, child.state, child.issue, readyLabel); err != nil {
			return nil, err
		}
		// For a recorded sibling, adding the verified parent link during recovery
		// must leave the reviewed digest usable for an identical replay.
		recovery[n] = lease.RoadmapIssueSnapshot(child.issue, parent)
		report.RevisionDeltas = append(report.RevisionDeltas, RoadmapDelta{Key: unit.ID, Issue: child.issue, Previous: previous, Proposed: unit})
	}
	if len(recovery) == 0 {
		return nil, nil
	}
	if unknown != "" {
		return nil, fmt.Errorf("parent #%d has no verified creation number for task %q; reconcile its creation before reviewing drift", parent, unknown)
	}
	// Bind the digest to all drafts affected by this publication, including
	// siblings whose creation text already matches.
	for _, unit := range plan.Units {
		child := children[sha256Hex(unit.ID)]
		n := child.issue.Number
		_, changed := j.Changes[n]
		if recovery[n] != "" || (!changed && j.Snapshots[n] != "") {
			continue
		}
		if !completedRoadmapBinding(child.state, j) {
			if child.state != nil && child.state.RoadmapPending != "" && child.state.RoadmapPending != j.Preview {
				return nil, fmt.Errorf("issue #%d has a different publication reservation; reconcile it before recovery", n)
			}
			if err := lease.RoadmapDraftAdmission(n, child.state, child.issue, readyLabel); err != nil {
				return nil, err
			}
		}
		recovery[n] = lease.RoadmapIssueSnapshot(child.issue, parent)
	}
	return recovery, nil
}

func revisionEpicMarker(body string) (*epicMarkerInfo, bool, error) {
	matches := epicMarkerLineRegex.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil, false, nil
	}
	if len(matches) != 1 {
		return nil, true, fmt.Errorf("multiple roadmap parent markers")
	}
	return &epicMarkerInfo{sourceHash: matches[0][1], bodyHash: matches[0][2]}, true, nil
}

func revisionChildMarker(body string) (*childMarkerInfo, bool, error) {
	matches := childMarkerLineRegex.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil, false, nil
	}
	if len(matches) != 1 {
		return nil, true, fmt.Errorf("multiple roadmap child markers")
	}
	return &childMarkerInfo{sourceHash: matches[0][1], keyHash: matches[0][2], inputHash: matches[0][3], bodyHash: matches[0][4]}, true, nil
}

func (e *Engine) readRevisionChild(ctx context.Context, number, parent int, source string) (revisionChild, error) {
	var child revisionChild
	issue, err := e.Tracker.GetIssue(ctx, number)
	if err != nil {
		return child, err
	}
	if issue.Number != number || issue.IsParent() || issue.IsPullRequest {
		return child, fmt.Errorf("issue #%d has ambiguous roadmap identity; reconcile the child marker", number)
	}
	marker, _, err := revisionChildMarker(issue.Body)
	if err != nil {
		return child, fmt.Errorf("issue #%d: %w", number, err)
	}
	linked, err := e.Tracker.ParentIssueNumber(ctx, number)
	if err != nil {
		return child, err
	}
	if linked != 0 && linked != parent {
		return child, fmt.Errorf("issue #%d has conflicting parent #%d; expected #%d", number, linked, parent)
	}
	st, rev, err := e.LeaseManager.RoadmapState(ctx, number)
	if err != nil {
		return child, err
	}
	if st != nil && st.Roadmap != nil {
		b := st.Roadmap
		if b.Parent == parent && b.Source == source {
			if marker == nil {
				marker = &childMarkerInfo{sourceHash: b.Source, keyHash: b.Key, inputHash: b.Input}
			}
			if marker.sourceHash != source || marker.keyHash != b.Key {
				return child, fmt.Errorf("issue #%d marker conflicts with its authoritative binding", number)
			}
		}
	}
	if marker != nil && marker.sourceHash != source {
		marker = nil
	}
	return revisionChild{issue: issue, marker: marker, state: st, revision: rev, parent: linked}, nil
}

// verifyRoadmapGraph checks both internal roadmap steps and dependencies that
// reference existing issues. A negative node denotes a stable roadmap step.
func (e *Engine) verifyRoadmapGraph(ctx context.Context, parent int, units []contract.WorkUnit, steps map[int]int) (map[int]string, error) {
	byNumber := map[int]int{}
	for step, n := range steps {
		if n > 0 {
			byNumber[n] = -step
		}
	}
	external := map[int]string{}
	visiting, done := map[int]bool{}, map[int]bool{}
	var visit func(int) error
	visit = func(node int) error {
		if visiting[node] {
			if node < 0 {
				return fmt.Errorf("roadmap dependency cycle involving task %q", units[-node-1].ID)
			}
			return fmt.Errorf("roadmap dependency cycle involving issue #%d", node)
		}
		if done[node] {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		visiting[node] = true
		var deps []int
		if node < 0 {
			deps = units[-node-1].DependsOn
		} else {
			if node == parent || node <= 0 {
				return fmt.Errorf("invalid roadmap prerequisite issue #%d", node)
			}
			if len(external) >= 256 {
				return fmt.Errorf("roadmap external dependency graph exceeds 256 issues; review the dependency chain")
			}
			issue, err := e.Tracker.GetIssue(ctx, node)
			if err != nil {
				return fmt.Errorf("verify roadmap prerequisite #%d: %w", node, err)
			}
			if issue.Number != node || issue.IsParent() || issue.IsPullRequest {
				return fmt.Errorf("invalid roadmap prerequisite issue #%d", node)
			}
			st, _, err := e.LeaseManager.RoadmapState(ctx, node)
			if err != nil {
				return fmt.Errorf("read roadmap prerequisite #%d: %w", node, err)
			}
			var wu *contract.WorkUnit
			if st != nil && (st.Roadmap != nil || st.RoadmapPending != "" || st.RoadmapApproved != "") {
				wu, err = e.LeaseManager.ResolveWorkUnit(ctx, st, issue)
			} else {
				wu, err = contract.ParseInlineWorkUnit(node, issue.Title, issue.Body)
			}
			if err != nil && st != nil && (st.Roadmap != nil || st.RoadmapPending != "" || st.TaskDigest != "") {
				return fmt.Errorf("resolve roadmap prerequisite #%d: %w", node, err)
			}
			external[node] = sha256Hex(issue.HTMLURL + "\x00" + contract.DigestWorkUnit(wu))
			if wu != nil {
				deps = wu.DependsOn
			}
		}
		for _, dep := range deps {
			if dep <= 0 {
				return fmt.Errorf("invalid roadmap prerequisite issue #%d", dep)
			}
			next := dep
			if node < 0 && dep <= len(units) {
				next = -dep
			} else if step := byNumber[dep]; step != 0 {
				next = step
			}
			if err := visit(next); err != nil {
				return err
			}
		}
		visiting[node], done[node] = false, true
		return nil
	}
	for i := range units {
		if err := visit(-(i + 1)); err != nil {
			return nil, err
		}
	}
	return external, nil
}

func roadmapDependencies(deps []int, steps map[int]int, count int) []int {
	var out []int
	for _, d := range deps {
		if d <= count {
			d = steps[d]
		}
		out = append(out, d)
	}
	return out
}

func validRoadmapDependencies(deps []int, issue, parent int, allowUnknown bool) bool {
	seen := map[int]bool{}
	for _, dep := range deps {
		if dep == 0 && allowUnknown {
			continue
		}
		if dep <= 0 || dep == issue || dep == parent || seen[dep] {
			return false
		}
		seen[dep] = true
	}
	return true
}

func (e *Engine) roadmapBaselines(ctx context.Context, root, source, oid string, parent int, children map[string]revisionChild) (map[string]*contract.WorkUnit, error) {
	previous := map[string]*contract.WorkUnit{}
	for key, child := range children {
		if child.state != nil && child.state.Roadmap != nil {
			b := child.state.Roadmap
			if b.Source != sha256Hex(source) || b.Parent != parent {
				return nil, fmt.Errorf("issue #%d binding conflicts with parent #%d or roadmap path", child.issue.Number, parent)
			}
			unit, err := e.LeaseManager.ResolveWorkUnit(ctx, child.state, child.issue)
			if err != nil {
				return nil, err
			}
			previous[key] = unit
		}
	}
	if len(previous) == len(children) {
		return previous, nil
	}
	history, err := workspace.RoadmapHistory(ctx, root, oid, source)
	if err != nil {
		return nil, err
	}
	for _, revision := range append([]string{oid}, history...) {
		plan, err := lease.ReadRoadmap(ctx, root, revision, source)
		if err != nil {
			continue
		}
		steps := map[int]int{}
		for i, unit := range plan.Units {
			if child, ok := children[sha256Hex(unit.ID)]; ok {
				steps[i+1] = child.issue.Number
			}
		}
		for i, unit := range plan.Units {
			key := sha256Hex(unit.ID)
			child, ok := children[key]
			if !ok || previous[key] != nil || child.marker.inputHash != contract.RoadmapInputDigest(unit) {
				continue
			}
			unit.ParentIssue, unit.IssueNumber = parent, steps[i+1]
			unit.DependsOn = roadmapDependencies(unit.DependsOn, steps, len(plan.Units))
			if !validRoadmapDependencies(unit.DependsOn, unit.IssueNumber, parent, false) {
				continue
			}
			body := strings.TrimSuffix(contract.FormatIssueMarkdown(&unit), "\n")
			if sha256Hex(body) == child.marker.bodyHash {
				previous[key] = &unit
			}
		}
		if len(previous) == len(children) {
			return previous, nil
		}
	}
	for key, child := range children {
		if previous[key] == nil {
			return nil, fmt.Errorf("issue #%d origin could not be verified in reachable roadmap history; reconcile its stable key and original marker", child.issue.Number)
		}
	}
	return previous, nil
}

func roadmapCreationBody(unit contract.WorkUnit, source, key, input string) (string, error) {
	formatted, err := contract.FormatIssueMarkdownWithWriteCheck(&unit)
	if err != nil {
		return "", err
	}
	if strings.Contains(formatted, "<!-- swarm:project-plan:") || strings.Contains(formatted, "<!-- swarm:project-plan-epic:") {
		return "", fmt.Errorf("task %q contains reserved project-plan metadata", unit.ID)
	}
	formatted = strings.TrimSuffix(formatted, "\n")
	return fmt.Sprintf("%s\n<!-- swarm:project-plan:v1 source=%s key=%s input=%s body=%s -->", formatted, source, key, input, sha256Hex(formatted)), nil
}

func (e *Engine) createRoadmapChild(ctx context.Context, parent int, key, token, title, body string) (*tracker.Issue, error) {
	marker, present, err := revisionChildMarker(body)
	if err != nil || !present {
		return nil, fmt.Errorf("parent #%d has invalid creation metadata for task %s", parent, key)
	}
	mgr := e.LeaseManager
	st, rev, err := mgr.RoadmapState(ctx, parent)
	if err != nil {
		return nil, err
	}
	var record lease.RoadmapCreation
	var exists bool
	if st != nil {
		record, exists = st.RoadmapCreations[key]
	}
	if exists && (record.Title != title || record.Body != body) {
		return nil, fmt.Errorf("parent #%d has a different creation reservation for task %s; reconcile it before publishing", parent, key)
	}
	if exists && record.Issue > 0 {
		return e.Tracker.GetIssue(ctx, record.Issue)
	}
	var child *tracker.Issue
	if !exists || !record.Dispatching {
		record = lease.RoadmapCreation{Title: title, Body: body, Dispatching: true}
		if err := mgr.SaveRoadmapCreation(ctx, parent, rev, key, token, record); err != nil {
			return nil, err
		}
		child, err = e.Tracker.CreateIssue(ctx, title, body, []string{"swarm:draft"})
		if errors.Is(err, tracker.ErrIssueNotCreated) {
			record.Dispatching = false
			_, rev, readErr := mgr.RoadmapState(ctx, parent)
			if readErr != nil {
				return nil, errors.Join(err, readErr)
			}
			if saveErr := mgr.SaveRoadmapCreation(ctx, parent, rev, key, token, record); saveErr != nil {
				return nil, errors.Join(err, saveErr)
			}
			return nil, err
		}
		if err != nil {
			return nil, fmt.Errorf("parent #%d task %s create outcome unknown; locate the exact created draft and retry reconciliation: %w", parent, key, err)
		}
	} else {
		issues, err := e.Tracker.ListIssues(ctx, tracker.IssueFilter{State: "all"})
		if err != nil {
			return nil, err
		}
		for _, issue := range issues {
			candidate, _, _ := revisionChildMarker(issue.Body)
			if candidate == nil || candidate.sourceHash != marker.sourceHash || candidate.keyHash != marker.keyHash {
				continue
			}
			if child != nil || issue.Title != title || issue.Body != body {
				return nil, fmt.Errorf("parent #%d task %s has conflicting creation evidence at issue #%d; reconcile the reserved operation", parent, key, issue.Number)
			}
			child = issue
		}
		if child == nil {
			return nil, fmt.Errorf("parent #%d task %s create outcome unknown; locate the exact draft on the tracker and retry reconciliation", parent, key)
		}
	}
	if child == nil || child.Number <= 0 {
		return nil, fmt.Errorf("parent #%d task %s creation returned no issue identity; reconcile the reserved operation", parent, key)
	}
	st, rev, err = mgr.RoadmapState(ctx, parent)
	if err != nil {
		return nil, err
	}
	if st != nil && st.RoadmapCreations[key].Issue == child.Number {
		return child, nil
	}
	record.Issue, record.Dispatching = child.Number, false
	if err := mgr.SaveRoadmapCreation(ctx, parent, rev, key, token, record); err != nil {
		return nil, err
	}
	return child, nil
}

func (e *Engine) applyReviewedRoadmap(ctx context.Context, plan *contract.Roadmap, source string, parent int, j *lease.RoadmapPublication, children map[string]revisionChild, steps map[int]int, recovery map[int]string, report *ProjectPlanReport) error {
	mgr := e.LeaseManager
	// Reserve every changed existing issue before creating or linking children.
	for i, unit := range plan.Units {
		child := children[sha256Hex(unit.ID)]
		n := steps[i+1]
		if _, changed := j.Changes[n]; !changed {
			continue
		}
		if child.state != nil && (child.state.RoadmapPending == j.Preview || completedRoadmapBinding(child.state, j)) {
			continue
		}
		if err := mgr.SaveRoadmapDraft(ctx, n, j.Revisions[n], parent, j.Snapshots[n], j.Preview, nil, false); err != nil {
			// A concurrent identical apply may have reserved this very draft.
			current, _, readErr := mgr.RoadmapState(ctx, n)
			if readErr == nil && current != nil && (current.RoadmapPending == j.Preview || completedRoadmapBinding(current, j)) {
				continue
			}
			return errors.Join(err, e.cancelUnstartedRoadmap(ctx, parent, j))
		}
	}
	if err := e.startRoadmapWrites(ctx, parent, j); err != nil {
		return err
	}
	for i, unit := range plan.Units {
		key := sha256Hex(unit.ID)
		child, known := children[key]
		if known && j.Snapshots[child.issue.Number] != "" {
			continue
		}
		unit.ParentIssue = parent
		unit.DependsOn = roadmapDependencies(unit.DependsOn, steps, len(plan.Units))
		if !validRoadmapDependencies(unit.DependsOn, steps[i+1], parent, false) {
			return fmt.Errorf("task %q has invalid mapped dependencies under parent #%d", unit.ID, parent)
		}
		body, err := roadmapCreationBody(unit, source, key, contract.RoadmapInputDigest(plan.Units[i]))
		if err != nil {
			return err
		}
		issue, err := e.createRoadmapChild(ctx, parent, source+":"+key, j.Preview, unit.Title, body)
		if err != nil {
			return fmt.Errorf("publish task %q: %w", unit.ID, err)
		}
		steps[i+1] = issue.Number
		if !known {
			child, err = e.readRevisionChild(ctx, issue.Number, parent, source)
			if err != nil {
				return err
			}
		}
		if recovery[issue.Number] == "" && (unit.Title != child.issue.Title || body != child.issue.Body) {
			return fmt.Errorf("created issue #%d changed; run a fresh revision preview for parent #%d", issue.Number, parent)
		}
		if child.issue.Number != issue.Number || child.marker == nil || child.marker.keyHash != key {
			return fmt.Errorf("issue #%d no longer matches sibling task %q under parent #%d", issue.Number, unit.ID, parent)
		}
		if completedRoadmapBinding(child.state, j) {
			continue
		}
		if child.state == nil || child.state.RoadmapPending != j.Preview {
			if err := mgr.SaveRoadmapDraft(ctx, issue.Number, child.revision, parent, lease.RoadmapIssueSnapshot(child.issue, child.parent), j.Preview, nil, false); err != nil {
				return err
			}
		}
		if child.parent == 0 {
			if err := e.Tracker.LinkSubIssue(ctx, parent, issue.Number); err != nil {
				return fmt.Errorf("link issue #%d to parent #%d: %w", issue.Number, parent, err)
			}
		}
		children[key] = child
		report.CreatedIssues = append(report.CreatedIssues, issue)
	}

	for i, unit := range plan.Units {
		key := sha256Hex(unit.ID)
		n := steps[i+1]
		oldDeps, changed := j.Changes[n]
		if !changed && j.Snapshots[n] != "" {
			continue
		}
		st, rev, err := mgr.RoadmapState(ctx, n)
		if err != nil {
			return err
		}
		if completedRoadmapBinding(st, j) {
			if err := e.verifyRoadmapBinding(ctx, parent, key, j, children[key], st, steps); err != nil {
				return err
			}
			continue
		}
		child := children[key]
		if st == nil || st.RoadmapPending != j.Preview ||
			(child.state != nil && child.state.RoadmapPending == j.Preview && child.revision != rev) {
			return fmt.Errorf("%w: issue #%d ledger changed; review the current publication", lease.ErrClaimFence, n)
		}
		b := &lease.RoadmapBinding{Commit: j.Commit, Path: j.Path, Source: source, Publication: j.Preview, Key: key, Parent: parent, Issue: n, Input: contract.RoadmapInputDigest(unit), Steps: steps}
		resolved, err := b.Bind(plan)
		if err != nil {
			return err
		}
		if err := reconcileRoadmapDependencies(ctx, e.Tracker, n, oldDeps, resolved.DependsOn); err != nil {
			return err
		}
		snapshot := j.Snapshots[n]
		if reviewed := recovery[n]; reviewed != "" {
			snapshot = reviewed
		}
		if snapshot == "" || child.parent == 0 {
			// The sibling's reviewed text stays fixed while its native link is added.
			snapshot = lease.RoadmapIssueSnapshot(child.issue, parent)
		}
		if err := mgr.SaveRoadmapDraft(ctx, n, rev, parent, snapshot, j.Preview, b, false); err != nil {
			return err
		}
	}
	st, rev, err := mgr.RoadmapState(ctx, parent)
	if err != nil {
		return err
	}
	if st == nil || st.RoadmapPublication == nil || st.RoadmapPublication.Preview != j.Preview {
		return fmt.Errorf("parent #%d publication journal changed", parent)
	}
	if st.RoadmapPublication.Complete {
		return nil
	}
	complete := *st.RoadmapPublication
	complete.Complete = true
	return mgr.SaveRoadmapPublication(ctx, parent, rev, &complete, j.Snapshots[parent])
}

func completedRoadmapBinding(st *lease.IssueState, j *lease.RoadmapPublication) bool {
	return st != nil && st.RoadmapPending == "" && st.Roadmap != nil && st.Roadmap.Commit == j.Commit && st.Roadmap.Path == j.Path && st.Roadmap.Publication == j.Preview
}

func (e *Engine) cancelUnstartedRoadmap(ctx context.Context, parent int, j *lease.RoadmapPublication) error {
	mgr := e.LeaseManager
	st, rev, err := mgr.RoadmapState(ctx, parent)
	if err != nil {
		return err
	}
	if st == nil || st.RoadmapPublication == nil || st.RoadmapPublication.Preview != j.Preview {
		return nil
	}
	if st.RoadmapPublication.Started {
		return fmt.Errorf("parent #%d publication has already started; run a recovery preview", parent)
	}
	if !st.RoadmapPublication.Cancelled {
		cancelled := *j
		cancelled.Complete, cancelled.Cancelled = true, true
		if err := mgr.SaveRoadmapPublication(ctx, parent, rev, &cancelled, j.Snapshots[parent]); err != nil {
			return err
		}
	}
	for n := range j.Changes {
		child, r, err := mgr.RoadmapState(ctx, n)
		if err != nil {
			return err
		}
		if completedRoadmapBinding(child, j) {
			return nil
		}
		if child != nil && child.RoadmapPending == j.Preview {
			if err := mgr.SaveRoadmapDraft(ctx, n, r, parent, "", j.Preview, nil, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) startRoadmapWrites(ctx context.Context, parent int, j *lease.RoadmapPublication) error {
	st, rev, err := e.LeaseManager.RoadmapState(ctx, parent)
	if err != nil {
		return err
	}
	if st == nil || st.RoadmapPublication == nil || st.RoadmapPublication.Preview != j.Preview || st.RoadmapPublication.Cancelled {
		return fmt.Errorf("parent #%d publication was superseded; run a fresh preview", parent)
	}
	if st.RoadmapPublication.Started {
		return nil
	}
	for n := range j.Changes {
		child, _, err := e.LeaseManager.RoadmapState(ctx, n)
		if err != nil {
			return err
		}
		linked, err := e.Tracker.ParentIssueNumber(ctx, n)
		if err != nil {
			return err
		}
		issue, err := e.Tracker.GetIssue(ctx, n)
		if err != nil {
			return err
		}
		if child == nil || child.RoadmapPending != j.Preview || linked != parent ||
			lease.RoadmapIssueSnapshot(issue, linked) != j.Snapshots[n] {
			return errors.Join(fmt.Errorf("%w: issue #%d changed before publication started; run a fresh preview after cancellation", lease.ErrClaimFence, n), e.cancelUnstartedRoadmap(ctx, parent, j))
		}
	}
	started := *j
	started.Started = true
	if err := e.LeaseManager.SaveRoadmapPublication(ctx, parent, rev, &started, j.Snapshots[parent]); err != nil {
		return err
	}
	return nil
}

func (e *Engine) verifyRoadmapReplay(ctx context.Context, parent int, source string, plan *contract.Roadmap, children map[string]revisionChild, st *lease.IssueState, steps map[int]int) error {
	j := st.RoadmapPublication
	if j.Cancelled {
		return fmt.Errorf("parent #%d publication was cancelled; run a fresh preview", parent)
	}
	for _, unit := range plan.Units {
		key := sha256Hex(unit.ID)
		child, exists := children[key]
		if !exists {
			return fmt.Errorf("parent #%d task %s no longer has a matching issue; run a fresh preview", parent, unit.ID)
		}
		_, changed := j.Changes[child.issue.Number]
		if !changed && j.Snapshots[child.issue.Number] != "" {
			continue
		}
		if j.Snapshots[child.issue.Number] == "" {
			created := st.RoadmapCreations[source+":"+key]
			if created.Issue != child.issue.Number || created.Dispatching {
				return fmt.Errorf("issue #%d lacks matching creation evidence; reconcile its identity", child.issue.Number)
			}
		}
		if err := e.verifyRoadmapBinding(ctx, parent, key, j, child, child.state, steps); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) verifyRoadmapBinding(ctx context.Context, parent int, key string, j *lease.RoadmapPublication, child revisionChild, st *lease.IssueState, steps map[int]int) error {
	n := child.issue.Number
	linked, err := e.Tracker.ParentIssueNumber(ctx, n)
	if err != nil {
		return err
	}
	if linked != parent || !completedRoadmapBinding(st, j) || st.Roadmap.Key != key ||
		st.Roadmap.Parent != parent || !maps.Equal(st.Roadmap.Steps, steps) {
		return fmt.Errorf("issue #%d differs from its completed roadmap binding; reconcile its identity", n)
	}
	resolved, err := e.LeaseManager.ResolveWorkUnit(ctx, st, child.issue)
	if err != nil {
		return err
	}
	if err := verifyRoadmapDependencies(ctx, e.Tracker, n, j.Changes[n], resolved.DependsOn); err != nil {
		return fmt.Errorf("%w; reconcile the native dependencies", err)
	}
	return nil
}

func renderRoadmapRevision(report *ProjectPlanReport, apply bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Reviewed roadmap for parent #%d\n\nCommit: `%s`\n\nPreview digest: `%s`\n", report.ParentIssue.Number, report.Revision, report.PreviewDigest)
	if report.Recovery {
		b.WriteString("\nReview the current tracker text to resume the recorded publication.\n")
	}
	for _, delta := range report.RevisionDeltas {
		if delta.Issue != nil {
			fmt.Fprintf(&b, "\n## Revise issue #%d (%s)\n\nCurrent title: %s\n\nCurrent body:\n\n%s\n", delta.Issue.Number, delta.Key, delta.Issue.Title, delta.Issue.Body)
			if delta.Previous != nil {
				fmt.Fprintf(&b, "\nPrevious contract:\n\n%s", contract.FormatIssueMarkdown(delta.Previous))
			}
		} else {
			fmt.Fprintf(&b, "\n## Add sibling (%s)\n", delta.Key)
		}
		fmt.Fprintf(&b, "\nProposed contract (dependencies use roadmap steps or external issue numbers):\n\n%s", contract.FormatIssueMarkdown(&delta.Proposed))
	}
	if apply {
		for _, issue := range report.CreatedIssues {
			fmt.Fprintf(&b, "\nPublished sibling #%d (%s).\n", issue.Number, issue.Title)
		}
	} else {
		b.WriteString("\nApply with `--apply --expect-preview` and this digest after reviewing the changes.\n")
	}
	return b.String()
}
