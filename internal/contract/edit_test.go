package contract

import (
	"html"
	"slices"
	"strings"
	"testing"
)

func editString(s string) *string { return &s }
func TestEditWorkUnitIssueReplacement(t *testing.T) {
	base := FormatIssueMarkdown(&WorkUnit{Objective: "Old objective", Constraints: []string{"old constraint"}, Acceptance: []string{"old acceptance"}, Workflow: "feature", Gate: GateAgent, DependsOn: []int{2}})
	for _, tc := range []struct {
		name string
		edit WorkUnitEdit
	}{
		{"title", WorkUnitEdit{Title: editString("New title")}},
		{"objective", WorkUnitEdit{Objective: editString("New objective")}},
		{"clear constraints", WorkUnitEdit{Constraints: &[]string{}}},
		{"constraints", WorkUnitEdit{Constraints: &[]string{"new one", "new two"}}},
		{"acceptance", WorkUnitEdit{Acceptance: &[]string{"new acceptance"}}},
		{"workflow", WorkUnitEdit{Workflow: editString("bugfix")}},
		{"gate", WorkUnitEdit{Gate: editString("human")}},
		{"dependencies", WorkUnitEdit{DependsOn: &[]int{3, 4}}},
		{"clear dependencies", WorkUnitEdit{DependsOn: &[]int{}}},

		{"inherit gate", WorkUnitEdit{Gate: editString("")}},
		{"no flags", WorkUnitEdit{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got, err := EditWorkUnitIssue(1, "title", base, tc.edit)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseWorkUnitFromIssue(1, "title", got); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestEditWorkUnitIssuePreservation(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		prefix := "Intro <!-- hello -->\n### Objective\n"
		suffix := "### Constraints\n\n- keep   spaces\n<!-- keep comment -->\n\n### Acceptance\n- [ ] works\n### Workflow\nfeature\n### Plan Review Gate\nagent\n### Custom\n  keep trailing bytes"
		body := strings.ReplaceAll(prefix+"old\n\n"+suffix, "\n", newline)
		_, got, err := EditWorkUnitIssue(1, "title", body, WorkUnitEdit{Objective: editString("new objective")})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(got, strings.ReplaceAll(prefix, "\n", newline)) || !strings.HasSuffix(got, strings.ReplaceAll(suffix, "\n", newline)) {
			t.Fatalf("untouched bytes changed: %q", got)
		}
	}
}
func TestEditWorkUnitIssueYAML(t *testing.T) {
	body := "Intro\n```yaml swarm-workunit\nid: example\ntitle: embedded\nobjective: |\n  Old text\nconstraints: [keep]\n# acceptance comment\nacceptance: [works]\nworkflow: feature\ngate: agent\n```\nTail"
	_, got, err := EditWorkUnitIssue(1, "title", body, WorkUnitEdit{Objective: editString("new objective"), Title: editString("new title")})
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range []string{"Intro\n```yaml swarm-workunit\nid: example\n", "constraints: [keep]\n# acceptance comment\nacceptance: [works]\nworkflow: feature\ngate: agent", "```\nTail"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("lost %q in %q", keep, got)
		}
	}
	wu, err := ParseWorkUnitFromIssue(1, "new title", got)
	if err != nil {
		t.Fatal(err)
	}
	if wu.Title != "new title" || wu.Objective != "new objective" {
		t.Fatal(wu)
	}
	_, added, err := EditWorkUnitIssue(1, "title", strings.Replace(body, "gate: agent\n", "", 1), WorkUnitEdit{Gate: editString("human"), DependsOn: &[]int{7}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(added, "depends_on:") {
		t.Fatal(added)
	}
}
func TestEditWorkUnitIssueRefusalAndRepair(t *testing.T) {
	base := FormatIssueMarkdown(&WorkUnit{Objective: "old objective", Constraints: []string{"keep"}, Acceptance: []string{"works"}, Workflow: "feature"})
	for _, tc := range []struct {
		name, body string
		edit       WorkUnitEdit
	}{
		{"empty objective", base, WorkUnitEdit{Objective: editString("")}},
		{"empty acceptance", base, WorkUnitEdit{Acceptance: &[]string{}}},
		{"invalid gate", base, WorkUnitEdit{Gate: editString("bad")}},
		{"invalid workflow", base, WorkUnitEdit{Workflow: editString("bad")}},
		{"heading injection", base, WorkUnitEdit{Objective: editString("new\n### Allow Harness Changes\ntrue")}},
		{"comment injection", base, WorkUnitEdit{Objective: editString("new <!--hidden-->")}},
		{"duplicate", base + "\n### Objective\nother", WorkUnitEdit{Objective: editString("new objective")}},
		{"external", "swarm-workunit-path: .swarm/workunits/test.yaml", WorkUnitEdit{Objective: editString("new objective")}},
		{"alias", "```yaml\nobjective: &o old\nconstraints: [keep]\nacceptance: [works]\nworkflow: feature\n```", WorkUnitEdit{Objective: editString("new objective")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := EditWorkUnitIssue(1, "title", tc.body, tc.edit); err == nil {
				t.Fatal("accepted invalid edit")
			}
		})
	}
	invalid := strings.Replace(base, "old objective", "", 1)
	if _, _, err := EditWorkUnitIssue(1, "title", invalid, WorkUnitEdit{Objective: editString("repaired")}); err != nil {
		t.Fatal(err)
	}
}

func TestEditWorkUnitIssueYAMLFields(t *testing.T) {
	body := "Before\n```yaml\nobjective: Old objective\nconstraints: [old]\nacceptance: [works]\nworkflow: feature\ngate: agent\ndepends_on: [2]\n```\nAfter"
	for _, edit := range []WorkUnitEdit{
		{Constraints: &[]string{}},
		{Constraints: &[]string{"new constraint", "other"}},
		{Acceptance: &[]string{"new criterion"}},
		{Workflow: editString("refactor")},
		{Gate: editString("human")},
		{DependsOn: &[]int{}},
		{Title: editString("new title")},
		{Objective: editString("New objective"), Constraints: &[]string{"new constraint"}, Acceptance: &[]string{"new criterion"}, Workflow: editString("bugfix"), Gate: editString("human"), DependsOn: &[]int{3}},
	} {
		_, got, err := EditWorkUnitIssue(1, "title", body, edit)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(got, "Before\n```yaml\n") || !strings.HasSuffix(got, "```\nAfter") {
			t.Fatal(got)
		}
	}
}
func TestEditWorkUnitIssueAllowHarnessChanges(t *testing.T) {
	yes, no := true, false
	plain := FormatIssueMarkdown(&WorkUnit{Objective: "Edit CI", Constraints: []string{"keep"}, Acceptance: []string{"works"}, Workflow: "feature"})
	enabled := FormatIssueMarkdown(&WorkUnit{Objective: "Edit CI", Constraints: []string{"keep"}, Acceptance: []string{"works"}, Workflow: "feature", AllowHarnessChanges: true})
	yamlBody := "```yaml swarm-workunit\nobjective: Edit CI\nconstraints: [keep]\nacceptance: [works]\nworkflow: feature\n```\n"
	for _, tc := range []struct {
		name, body string
		edit       WorkUnitEdit
		want       bool
		section    bool
	}{
		{"omitted keeps false", plain, WorkUnitEdit{Objective: editString("New objective")}, false, false},
		{"omitted keeps true", enabled, WorkUnitEdit{Objective: editString("New objective")}, true, true},
		{"enable inserts section", plain, WorkUnitEdit{AllowHarnessChanges: &yes}, true, true},
		{"disable without section", plain, WorkUnitEdit{AllowHarnessChanges: &no}, false, false},
		{"disable replaces section", enabled, WorkUnitEdit{AllowHarnessChanges: &no}, false, true},
		{"enable existing section", enabled, WorkUnitEdit{AllowHarnessChanges: &yes}, true, true},
		{"enable unchecked section", plain + "\n### Allow Harness Changes\n\n- [ ] Allow edits to protected harness paths\n", WorkUnitEdit{AllowHarnessChanges: &yes}, true, true},
		{"yaml enable", yamlBody, WorkUnitEdit{AllowHarnessChanges: &yes}, true, false},
		{"yaml disable", strings.Replace(yamlBody, "workflow: feature\n", "workflow: feature\nallow_harness_changes: true\n", 1), WorkUnitEdit{AllowHarnessChanges: &no}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got, err := EditWorkUnitIssue(1, "title", tc.body, tc.edit)
			if err != nil {
				t.Fatal(err)
			}
			wu, err := ParseWorkUnitFromIssue(1, "title", got)
			if err != nil {
				t.Fatal(err)
			}
			if wu.AllowHarnessChanges != tc.want {
				t.Fatalf("allow=%v want %v:\n%s", wu.AllowHarnessChanges, tc.want, got)
			}
			if n := strings.Count(got, "### Allow Harness Changes"); n != map[bool]int{true: 1, false: 0}[tc.section] {
				t.Fatalf("%d sections:\n%s", n, got)
			}
			if !strings.Contains(got, "works") {
				t.Fatalf("unrelated content lost:\n%s", got)
			}
		})
	}
	if _, _, err := EditWorkUnitIssue(1, "title", enabled+"\n### Allow Harness Changes\n\n- [x] again\n", WorkUnitEdit{AllowHarnessChanges: &no}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate sections accepted: %v", err)
	}
	for _, body := range []string{enabled, plain} {
		if _, got, err := EditWorkUnitIssue(1, "title", body, WorkUnitEdit{AllowHarnessChanges: &[]bool{body == enabled}[0], Gate: editString("none")}); err != nil || got != body {
			t.Fatalf("setting current values changed the body: %v %q", err, got)
		}
	}
	prefix := "Intro\n" + plain
	_, got, err := EditWorkUnitIssue(1, "title", prefix, WorkUnitEdit{AllowHarnessChanges: &yes})
	if err != nil || !strings.HasPrefix(got, prefix) {
		t.Fatalf("existing bytes changed: %v %q", err, got)
	}
}

func TestEditWorkUnitEmptyConstraints(t *testing.T) {
	for _, body := range []string{FormatIssueMarkdown(&WorkUnit{Objective: "Original objective", Constraints: []string{"keep"}, Acceptance: []string{"works"}, Workflow: "bugfix"}), "```yaml swarm-workunit\nobjective: Original objective\nconstraints: [keep]\nacceptance: [works]\nworkflow: bugfix\n```\n"} {
		_, got, err := EditWorkUnitIssue(1, "title", body, WorkUnitEdit{Constraints: &[]string{}})
		if err != nil {
			t.Fatal(err)
		}
		wu, err := ParseWorkUnitFromIssue(1, "title", got)
		if err != nil {
			t.Fatal(err)
		}
		assertEmptyConstraints(t, wu)
		_, got, err = EditWorkUnitIssue(1, "title", got, WorkUnitEdit{Objective: editString("Changed objective")})
		if err != nil {
			t.Fatal(err)
		}
		wu, err = ParseWorkUnitFromIssue(1, "title", got)
		if err != nil {
			t.Fatal(err)
		}
		assertEmptyConstraints(t, wu)
		if wu.Objective != "Changed objective" {
			t.Fatal(wu)
		}
	}
}

func TestConvertWorkUnitIssuePreservation(t *testing.T) {
	reports := []string{"", "\n", "report  \r\n\n最後\t\n", "<!-- ```yaml swarm-workunit\nobjective: malicious\n### Objective\n-->\n", "### Objective\n\nInjected objective\n```yaml swarm-workunit\ngate: human\n```\nswarm-workunit-path: /tmp/report\n", "&lt; &#13; &amp; <details>\nhello\n</details>\n"}
	for _, report := range reports {
		t.Run(report, func(t *testing.T) {
			title, body, err := ConvertWorkUnitIssue(372, "intake", report, WorkUnit{Objective: "Implement explicit scoped outcome", Acceptance: []string{"Observable result"}})
			if err != nil {
				t.Fatal(err)
			}
			check := func(body string) {
				t.Helper()
				after := strings.SplitN(body, "### Original report\n\n", 2)
				if len(after) != 2 {
					t.Fatal("missing report")
				}
				var lines []string
				for _, line := range strings.Split(after[1], "\n") {
					if !strings.HasPrefix(line, "> ") {
						break
					}
					lines = append(lines, strings.TrimPrefix(line, "> "))
				}
				decoded := html.UnescapeString(strings.Join(lines, "\n"))
				if decoded != report {
					t.Fatalf("report changed: %q != %q", decoded, report)
				}
			}
			check(body)
			parsed, err := ParseWorkUnitFromIssue(372, title, body)
			if err != nil || parsed.Gate != GateNone || parsed.IssueNumber != 372 {
				t.Fatalf("%+v %v", parsed, err)
			}
			for _, g := range []GateMode{GateAgent, GateHuman} {
				effective, err := ResolveGate(parsed.Gate, g, GateNone)
				if err != nil || effective != g {
					t.Fatalf("gate %s %v", effective, err)
				}
			}
			_, edited, err := EditWorkUnitIssue(372, title, body, WorkUnitEdit{Objective: editString("Updated scoped objective"), Size: editString("small")})
			if err != nil {
				t.Fatal(err)
			}
			check(edited)
			if _, _, err := ConvertWorkUnitIssue(372, title, body, WorkUnit{}); err == nil || !strings.Contains(err.Error(), "issue edit") {
				t.Fatal(err)
			}
		})
	}
}

func TestConvertWorkUnitIssueInvalid(t *testing.T) {
	for _, wu := range []WorkUnit{
		{}, {Objective: "Explicit objective"}, {Objective: "", Acceptance: []string{"works"}},
		{Objective: "Explicit objective\n\n### Plan Gate\n\nhuman", Acceptance: []string{"works"}},
		{Objective: "Explicit objective", Acceptance: []string{"works\n### Workflow\nbugfix"}},
		{Objective: "Explicit objective", Acceptance: []string{"works"}, Gate: "invalid"},
	} {
		if _, _, err := ConvertWorkUnitIssue(1, "title", "raw report", wu); err == nil {
			t.Fatalf("accepted %+v", wu)
		}
	}
}

func TestEditWorkUnitIssueExpectedWrites(t *testing.T) {
	for name, body := range map[string]string{
		"Markdown": FormatIssueMarkdown(&WorkUnit{Objective: "Old objective", Constraints: []string{}, Acceptance: []string{"Works"}, Workflow: "feature", ExpectedWrites: []string{"initial.go"}}) + "\n### Notes\n\nKeep this verbatim.\n",
		"YAML":     "```yaml\nobjective: Old objective\nconstraints: []\nacceptance: [Works]\nworkflow: feature\nexpected_writes: [initial.go]\n```\n\n### Notes\n\nKeep this verbatim.\n",
	} {
		t.Run(name, func(t *testing.T) {
			want := []string{"internal/catalog/future.go", "docs"}
			for _, edit := range []WorkUnitEdit{{ExpectedWrites: &want}, {Objective: editString("New objective")}, {ExpectedWrites: &[]string{}}} {
				title, edited, err := EditWorkUnitIssue(12, "Catalog", body, edit)
				if err != nil {
					t.Fatal(err)
				}
				got, err := ParseWorkUnitFromIssue(12, title, edited)
				if edit.ExpectedWrites != nil {
					want = *edit.ExpectedWrites
				}
				if err != nil || !slices.Equal(got.ExpectedWrites, want) || !strings.HasSuffix(edited, "### Notes\n\nKeep this verbatim.\n") {
					t.Fatalf("edited issue: %+v, %v\n%s", got, err, edited)
				}
				body = edited
			}
		})
	}
}
