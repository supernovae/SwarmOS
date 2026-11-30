package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workflow"
)

func TestIssueDecompositionWavesCLI(t *testing.T) {
	f := newCLIFixture(t)
	ctx := t.Context()
	newParent := func(proposal string) string {
		t.Helper()
		w := &contract.WorkUnit{ID: "parent", Objective: "Deliver feature", Acceptance: []string{"Core works", "Integration works"}, Workflow: "feature"}
		parent, err := f.tracker.CreateIssue(ctx, "parent", contract.FormatIssueMarkdown(w), nil)
		if err != nil {
			t.Fatal(err)
		}
		number := strconv.Itoa(parent.Number)
		f.must(t, "issue", "approve", number)
		if proposal == "" {
			return number
		}
		store := f.manager.Store()
		raw, revision, err := store.Load(ctx, parent.Number)
		if err != nil {
			t.Fatal(err)
		}
		var state lease.IssueState
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
		body := "Split recommendation: required\n\n```yaml\nsplit_proposal_version: 1\nchildren:\n" + proposal + "```\n"
		state.Artifacts = append(state.Artifacts, contract.Artifact{Type: contract.ArtifactDesign, Body: body})
		raw, err = json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CompareAndSwap(ctx, parent.Number, revision, raw); err != nil {
			t.Fatal(err)
		}
		return number
	}

	run := func(parent string, flags ...string) string {
		t.Helper()
		out, stderr, err := f.runSplit(append([]string{"issue", "decompose", parent}, flags...)...)
		if err != nil || stderr != "" {
			t.Fatalf("decompose %v: %v\nstdout: %s\nstderr: %s", flags, err, out, stderr)
		}
		return out
	}
	type snapshot struct {
		ledger, revision, tracker string
	}
	takeSnapshot := func(parent string) snapshot {
		t.Helper()
		state, revision, err := f.manager.Store().Load(ctx, mustAtoi(t, parent))
		if err != nil {
			t.Fatal(err)
		}
		// The whole tracker file captures issues, labels, comments, links, and dependencies.
		raw, err := os.ReadFile(filepath.Join(f.root, ".swarm", "local-tracker", "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		return snapshot{string(state), revision, string(raw)}
	}
	checkPreview := func(parent string, waves [][]string, waveLines, reasons []string, scheduling []workflow.DecompositionChildScheduling, flags ...string) {
		t.Helper()
		before := takeSnapshot(parent)
		args := append([]string{"--dry-run"}, flags...)
		md := run(parent, args...)
		var gotWaves []string
		for _, line := range strings.Split(md, "\n") {
			if strings.HasPrefix(line, "- Wave ") {
				gotWaves = append(gotWaves, line)
			}
		}
		if !slices.Equal(gotWaves, waveLines) {
			t.Fatalf("Markdown waves %v, want %v", gotWaves, waveLines)
		}
		for _, reason := range reasons {
			if !strings.Contains(md, reason) {
				t.Fatalf("missing Markdown reason %q:\n%s", reason, md)
			}
		}
		var envelope struct {
			Kind    string
			Preview workflow.DecompositionPreview
		}
		out := run(parent, append(args, "--json")...)
		decoder := json.NewDecoder(strings.NewReader(out))
		if err := decoder.Decode(&envelope); err != nil {
			t.Fatalf("decode preview: %v\n%s", err, out)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			t.Fatalf("expected EOF after preview, got %v\n%s", err, out)
		}
		p := envelope.Preview
		if envelope.Kind != "decomposition-preview" || p.ParentIssue != mustAtoi(t, parent) || len(p.Children) != len(scheduling) ||
			!reflect.DeepEqual(p.ExecutionWaves, waves) || !reflect.DeepEqual(p.ChildScheduling, scheduling) {
			t.Fatalf("unexpected JSON preview:\n%s", out)
		}
		if !strings.Contains(out, `"uncovered"`) || len(p.Uncovered) != 0 || !strings.Contains(md, "Uncovered parent criteria: []") {
			t.Fatalf("missing or unexpected coverage: %s\n%s", md, out)
		}
		for i, child := range p.Children {
			if child.WorkUnit.ID != scheduling[i].ChildID || !slices.Equal(child.Dependencies, scheduling[i].HardDependencies) || child.WorkUnit.Title == "" {
				t.Fatalf("unexpected JSON child: %+v", child)
			}
		}
		if after := takeSnapshot(parent); after != before {
			t.Fatal("dry-run changed authoritative state or tracker data")
		}
	}

	proposal := newParent(`  - {id: blue-door, title: Change B, objective: Consume the restore fact for blue, acceptance: [Blue works], depends_on: [restore], covers: [2], expected_writes: [game/doors/blue]}
  - {id: finale, title: Change D, objective: Consume the restore fact and door outcomes, acceptance: [Finale works], depends_on: [blue-door, red-door, restore], covers: [2]}
  - {id: red-door, title: Change C, objective: Consume the restore fact for red, acceptance: [Red works], depends_on: [restore], covers: [2], expected_writes: [game/doors]}
  - {id: restore, title: Change A, objective: Publish the restore fact, acceptance: [Fact available], depends_on: [], covers: [1], expected_writes: [game/restore]}
`)
	checkPreview(proposal,
		[][]string{{"restore"}, {"blue-door"}, {"red-door"}, {"finale"}},
		[]string{"- Wave 1: ` restore `", "- Wave 2: ` blue-door `", "- Wave 3: ` red-door `", "- Wave 4: ` finale `"},
		[]string{"Hard dependencies: ` restore `", "Shared writes with: ` red-door `", "Unknown write scope", "Unknown write overlap with: ` finale `"},
		[]workflow.DecompositionChildScheduling{
			{ChildID: "restore", HardDependencies: []string{}, SharedWritesWith: []string{}, WritesKnown: true, UnknownWith: []string{"finale"}},
			{ChildID: "blue-door", HardDependencies: []string{"restore"}, SharedWritesWith: []string{"red-door"}, WritesKnown: true, UnknownWith: []string{"finale"}},
			{ChildID: "red-door", HardDependencies: []string{"restore"}, SharedWritesWith: []string{"blue-door"}, WritesKnown: true, UnknownWith: []string{"finale"}},
			{ChildID: "finale", HardDependencies: []string{"blue-door", "red-door", "restore"}, SharedWritesWith: []string{}, UnknownWith: []string{"restore", "blue-door", "red-door"}},
		})

	fallback := newParent("")
	first, second := "ISSUE-"+fallback+"-SUB-1", "ISSUE-"+fallback+"-SUB-2"
	reasons := []workflow.DecompositionChildScheduling{
		{ChildID: first, HardDependencies: []string{}, SharedWritesWith: []string{}, UnknownWith: []string{second}},
		{ChildID: second, HardDependencies: []string{first}, SharedWritesWith: []string{}, UnknownWith: []string{first}},
	}
	checkPreview(fallback, [][]string{{first}, {second}},
		[]string{"- Wave 1: ` " + first + " `", "- Wave 2: ` " + second + " `"},
		[]string{"Hard dependencies: ` " + first + " `", "Unknown write scope"}, reasons)
	reasons[1].HardDependencies = []string{}
	checkPreview(fallback, [][]string{{first, second}},
		[]string{"- Wave 1: ` " + first + " `, ` " + second + " `"},
		[]string{"Unknown write scope"}, reasons, "--sequential=false")

	order := newParent("  - {id: 'prod`ucer*', title: First task, objective: Produce output, acceptance: [Output available], depends_on: [], covers: [1]}\n" +
		"  - {id: dependent, title: Second task, objective: Use output, acceptance: [Output used], depends_on: ['prod`ucer*'], covers: [2]}\n" +
		"  - {id: independent, title: Third task, objective: Independent change, acceptance: [Independent result], depends_on: [], covers: [2]}\n")
	md := run(order, "--dry-run")
	if !strings.Contains(md, "- Wave 1: `` prod`ucer* ``, ` independent `\n- Wave 2: ` dependent `") ||
		!strings.Contains(md, "Hard dependencies: `` prod`ucer* ``") {
		t.Fatalf("unexpected preview order or ID formatting:\n%s", md)
	}
	decodeApply := func(out string) []*tracker.Issue {
		t.Helper()
		var result struct {
			Kind     string
			Parent   int `json:"parent_issue"`
			Children []*tracker.Issue
		}
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		if result.Kind != "decomposition" || result.Parent != mustAtoi(t, order) || len(result.Children) != 3 {
			t.Fatalf("unexpected apply envelope: %s", out)
		}
		return result.Children
	}
	applied := decodeApply(run(order, "--json"))
	textRetry := run(order)
	jsonRetry := decodeApply(run(order, "--json"))
	last := -1
	for i, title := range []string{"First task", "Second task", "Third task"} {
		child := applied[i]
		line := fmt.Sprintf("+ #%d: %s", child.Number, title)
		index := strings.Index(textRetry, line)
		if index <= last || child.Title != title || child.Number != jsonRetry[i].Number ||
			(i > 0 && child.Number <= applied[i-1].Number) {
			t.Fatalf("apply order changed: %v\n%s", applied, textRetry)
		}
		last = index
	}
}
