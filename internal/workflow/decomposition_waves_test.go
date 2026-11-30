package workflow

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/tracker"
)

func decompositionDiamond(redWrites, blueWrites string) string {
	return fmt.Sprintf("Split recommendation: required\n\n"+"```yaml\n"+`split_proposal_version: 1
children:
  - id: blue-door
    title: Change B
    objective: Consume the restore fact for the blue door
    acceptance: [Blue door works]
    depends_on: [restore]
    covers: [2]
%s  - id: finale
    title: Change D
    objective: Consume the restore fact and both door outcomes
    acceptance: [Finale works]
    depends_on: [blue-door, red-door, restore]
    covers: [2]
    expected_writes: [game/finale]
  - id: red-door
    title: Change C
    objective: Consume the restore fact for the red door
    acceptance: [Red door works]
    depends_on: [restore]
    covers: [2]
%s  - id: restore
    title: Change A
    objective: Publish the restore fact
    acceptance: [Restore fact available]
    depends_on: []
    covers: [1]
    expected_writes: [game/restore]
`+"```\n", blueWrites, redWrites)
}

const blueDoorWrites = "    expected_writes: [game/doors/blue]\n"
const sharedDoorWrites = "    expected_writes: [game/doors]\n"

func addDecompositionExternalPrerequisite(t *testing.T, e *Engine, tr *tracker.LocalTracker, parent int) int {
	t.Helper()
	ctx := t.Context()
	external, err := tr.CreateIssue(ctx, "External", "External prerequisite", nil)
	if err != nil {
		t.Fatal(err)
	}
	issue, err := tr.GetIssue(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	w, err := contract.ParseWorkUnitFromIssue(parent, issue.Title, issue.Body)
	if err != nil {
		t.Fatal(err)
	}
	w.DependsOn = []int{external.Number}
	if _, err := tr.UpdateIssueBody(ctx, parent, contract.FormatIssueMarkdown(w)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.LeaseManager.ApproveTask(ctx, parent, "maintainer"); err != nil {
		t.Fatal(err)
	}
	return external.Number
}

func TestDecompositionWaves(t *testing.T) {
	root, e, tr, n := decompositionFixture(t, "")
	external := addDecompositionExternalPrerequisite(t, e, tr, n)
	if external != 2 {
		t.Fatalf("external prerequisite should collide with the blue door position, got #%d", external)
	}
	for _, tc := range []struct {
		name, redWrites, blueWrites string
		overlap, unknown            bool
	}{
		{name: "disjoint", redWrites: "    expected_writes: [game/doors/red]\n", blueWrites: blueDoorWrites},
		{name: "shared directory", redWrites: sharedDoorWrites, blueWrites: blueDoorWrites, overlap: true},
		{name: "omitted and empty", redWrites: "    expected_writes: []\n", unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setDecompositionDesign(t, e, n, decompositionDiamond(tc.redWrites, tc.blueWrites))
			p, err := e.PrepareDecomposition(t.Context(), root, n, nil, DecompositionOptions{DryRun: true})
			if err != nil {
				t.Fatal(err)
			}
			want := [][]string{{"restore"}, {"blue-door", "red-door"}, {"finale"}}
			if tc.overlap {
				want = [][]string{{"restore"}, {"blue-door"}, {"red-door"}, {"finale"}}
			}
			if !reflect.DeepEqual(p.ExecutionWaves, want) {
				t.Fatalf("waves %v, want %v", p.ExecutionWaves, want)
			}
			wantEdges := [][]string{{}, {"restore"}, {"restore"}, {"blue-door", "red-door", "restore"}}
			wantIDs := []string{"restore", "blue-door", "red-door", "finale"}
			if len(p.ChildScheduling) != len(wantIDs) || !slices.Equal(p.Children[0].WorkUnit.DependsOn, []int{external}) {
				t.Fatalf("unexpected scheduling or external prerequisite: %+v", p)
			}
			for i, reason := range p.ChildScheduling {
				if reason.ChildID != wantIDs[i] || !slices.Equal(reason.HardDependencies, wantEdges[i]) {
					t.Fatalf("reason %d: %+v", i, reason)
				}
				door := i == 1 || i == 2
				if reason.WritesKnown != !(door && tc.unknown) {
					t.Fatalf("write scope: %+v", reason)
				}
				var shared, unknown []string
				if tc.overlap && door {
					shared = []string{wantIDs[3-i]}
				}
				if tc.unknown {
					for j, id := range wantIDs {
						if j != i && (door || j == 1 || j == 2) {
							unknown = append(unknown, id)
						}
					}
				}
				if !slices.Equal(reason.SharedWritesWith, shared) || !slices.Equal(reason.UnknownWith, unknown) {
					t.Fatalf("reason %+v, want shared %v unknown %v", reason, shared, unknown)
				}
			}
		})
	}

	t.Run("duplicate subtask IDs", func(t *testing.T) {
		p := &DecompositionPreview{Children: []lease.DecompositionChild{
			{WorkUnit: contract.WorkUnit{ID: "same"}},
			{WorkUnit: contract.WorkUnit{ID: "same"}, Dependencies: []string{"same"}},
		}}
		if err := populateDecompositionWaves(p); err == nil || !strings.Contains(err.Error(), "duplicate child ID") {
			t.Fatalf("expected duplicate child diagnostic, got %v", err)
		}
	})
}

func TestDecompositionWavesRetry(t *testing.T) {
	root, e, tr, n := decompositionFixture(t, "")
	external := addDecompositionExternalPrerequisite(t, e, tr, n)
	setDecompositionDesign(t, e, n, decompositionDiamond(sharedDoorWrites, blueDoorWrites))
	ctx := t.Context()
	preview := func() *DecompositionPreview {
		t.Helper()
		p, err := e.PrepareDecomposition(ctx, root, n, nil, DecompositionOptions{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	before := preview()
	failure := &decompositionRejectedTracker{Tracker: tr}
	e.Tracker = failure
	partial, err := e.ExecuteDecomposition(ctx, root, n, nil, DecompositionOptions{})
	if !errors.Is(err, tracker.ErrIssueNotCreated) || len(partial) != 1 {
		t.Fatalf("initial apply: %v %v", partial, err)
	}
	resumed := preview()
	if !slices.Equal(resumed.Children[1].WorkUnit.DependsOn, []int{partial[0].Number}) ||
		!reflect.DeepEqual(resumed.ExecutionWaves, before.ExecutionWaves) ||
		!reflect.DeepEqual(resumed.ChildScheduling, before.ChildScheduling) {
		t.Fatalf("resumed preview: %+v", resumed)
	}
	for i, child := range resumed.Children {
		if child.WorkUnit.ID != before.Children[i].WorkUnit.ID {
			t.Fatalf("resumed child %d: %+v", i, child)
		}
	}

	applied, err := e.ExecuteDecomposition(ctx, root, n, nil, DecompositionOptions{})
	if err != nil || len(applied) != 4 || applied[0].Number != partial[0].Number {
		t.Fatalf("resumed apply: %v %v", applied, err)
	}
	repeated, err := e.ExecuteDecomposition(ctx, root, n, nil, DecompositionOptions{})
	if err != nil || len(repeated) != len(applied) || failure.calls != 5 {
		t.Fatalf("repeated apply: %v %v (%d creation attempts)", repeated, err, failure.calls)
	}
	wantDeps := [][]int{{external}, {applied[0].Number}, {applied[0].Number}, {applied[1].Number, applied[2].Number, applied[0].Number}}
	for i, issue := range applied {
		w, err := contract.ParseWorkUnitFromIssue(issue.Number, issue.Title, issue.Body)
		if err != nil {
			t.Fatal(err)
		}
		if issue.Number != repeated[i].Number || issue.Title != before.Children[i].WorkUnit.Title ||
			!slices.Equal(w.DependsOn, wantDeps[i]) || w.ParentIssue != n || !slices.Equal(issue.Labels, []string{"swarm:draft"}) {
			t.Fatalf("applied child %d: %+v, prerequisites %v", i, issue, w.DependsOn)
		}
		_, _, err = e.LeaseManager.Store().Load(ctx, issue.Number)
		if !errors.Is(err, coordination.ErrNotFound) {
			t.Fatalf("expected no authoritative state for draft child #%d, got %v", issue.Number, err)
		}
	}
	issues, err := tr.ListIssues(ctx, tracker.IssueFilter{State: "all"})
	if err != nil || len(issues) != 6 {
		t.Fatalf("issues after retry: %v %v", issues, err)
	}
}
