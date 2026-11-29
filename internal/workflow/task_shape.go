package workflow

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/supernovae/swarmos/internal/contract"
)

// DimensionInput contains advisory issue assessment inputs.
type DimensionInput struct {
	Title       string
	Objective   string
	Acceptance  []string
	Workflow    string
	DependsOn   []int
	Touchpoints []string
	Overlaps    int
	Protected   bool
}

// DimensionAssessment never changes approved WorkUnit fields or selects profiles.
type DimensionAssessment struct {
	SuggestedDimensions Dimensions `yaml:"suggested_dimensions" json:"suggested_dimensions"`
	Signals             []string   `yaml:"signals,omitempty" json:"signals,omitempty"`
	Hints               []string   `yaml:"hints,omitempty" json:"hints,omitempty"`
}

var (
	urgentAnyWords    = wordPattern("outage", "data loss", "data corruption", "cve", "vulnerability", "exploit", "in production", "production down")
	urgentBugfixWords = wordPattern("regression", "crash", "crashes", "panic", "panics", "security", "broken", "hang", "hangs", "deadlock")
	exploratoryWords  = wordPattern("investigate", "explore", "spike", "evaluate", "research", "prototype", "figure out", "should we", "not sure", "unclear", "rfc")
	vagueWords        = wordPattern("improve", "improved", "better", "cleaner", "nicer", "faster", "simpler", "more robust", "user friendly", "user-friendly", "polish")
	checkableWords    = wordPattern("test", "tests", "returns", "exits", "fails", "passes", "prints", "outputs", "rejects", "accepts", "responds", "renders", "logs", "within", "under", "less than", "at most", "at least")
	reproWords        = wordPattern("repro", "reproduce", "reproduces", "reproduction", "regression test", "fails before", "failing test")
	digitPattern      = regexp.MustCompile(`\d`)
	regressionTests   = wordPattern("regression test", "regression tests")
)

func wordPattern(words ...string) *regexp.Regexp {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = regexp.QuoteMeta(w)
	}
	return regexp.MustCompile(`(?i)\b(` + strings.Join(quoted, "|") + `)\b`)
}

// AssessTaskDimensions suggests dimensions from issue text and scope.
func AssessTaskDimensions(in DimensionInput) DimensionAssessment {
	text := in.Title + "\n" + in.Objective
	var urgent, exploratory, involved []string

	// "Add a regression test" describes good practice, not a live regression.
	urgencyText := regressionTests.ReplaceAllString(text, "")
	if m := urgentAnyWords.FindString(urgencyText); m != "" {
		urgent = append(urgent, fmt.Sprintf("mentions %q", strings.ToLower(m)))
	} else if in.Workflow == "bugfix" {
		if m := urgentBugfixWords.FindString(urgencyText); m != "" {
			urgent = append(urgent, fmt.Sprintf("bugfix that mentions %q", strings.ToLower(m)))
		}
	}

	if m := exploratoryWords.FindString(text); m != "" {
		exploratory = append(exploratory, fmt.Sprintf("objective says %q", strings.ToLower(m)))
	} else if strings.HasSuffix(strings.TrimSpace(in.Title), "?") {
		exploratory = append(exploratory, "title is a question")
	}
	vague, checkable := 0, 0
	for _, a := range in.Acceptance {
		switch {
		case vagueWords.MatchString(a) && !hasConcreteAnchor(a):
			vague++
		case hasConcreteAnchor(a) || checkableWords.MatchString(a):
			checkable++
		}
	}
	if len(in.Acceptance) > 0 && vague == len(in.Acceptance) {
		exploratory = append(exploratory, "every acceptance criterion is open-ended (\"improve\", \"better\")")
	}

	if areas := touchpointAreas(in.Touchpoints); areas >= 3 {
		involved = append(involved, fmt.Sprintf("touches %d separate areas", areas))
	}
	if in.Overlaps > 0 {
		involved = append(involved, fmt.Sprintf("scope note: overlaps with %d other open issue(s)", in.Overlaps))
	}
	if len(in.DependsOn) > 0 {
		involved = append(involved, "scope note: depends on other issues")
	}
	if in.Protected {
		involved = append(involved, "touches protected harness or CI paths")
	}
	if len(in.Acceptance) >= 6 {
		involved = append(involved, fmt.Sprintf("scope note: %d acceptance criteria", len(in.Acceptance)))
	}

	out := DimensionAssessment{SuggestedDimensions: Dimensions{"small", "known", "standard"}}
	if touchpointAreas(in.Touchpoints) >= 3 {
		out.SuggestedDimensions.Size = "multi_area"
	}
	if len(exploratory) > 0 && len(urgent) == 0 {
		out.SuggestedDimensions.Uncertainty = "unknown"
	}
	if in.Protected {
		out.SuggestedDimensions.Risk = "sensitive"
	}
	if len(urgent) > 0 {
		out.SuggestedDimensions.Risk = "urgent"
	}
	out.Signals = append(out.Signals, urgent...)
	out.Signals = append(out.Signals, exploratory...)
	out.Signals = append(out.Signals, involved...)

	if len(in.Acceptance) > 0 && checkable == 0 {
		out.Hints = append(out.Hints, "No acceptance criterion names a command, test, or observable result; add one so reviewers can check the outcome.")
	} else if vague > 0 && vague < len(in.Acceptance) {
		out.Hints = append(out.Hints, fmt.Sprintf("%d acceptance criteria are open-ended (\"improve\", \"better\"); say how the improvement will be measured.", vague))
	}
	if in.Workflow == "bugfix" && !reproWords.MatchString(text+"\n"+strings.Join(in.Acceptance, "\n")) {
		out.Hints = append(out.Hints, "Bugfix has no reproduction step or failing test; add one so the fix can be confirmed.")
	}
	if touchpointAreas(in.Touchpoints) >= 3 {
		out.Hints = append(out.Hints, "Spans several areas; consider `swarm issue decompose` so parallel work merges cleanly.")
	}
	switch {
	case out.SuggestedDimensions.Uncertainty == "unknown":
		out.Hints = append(out.Hints, "The answer isn't known yet; write down the open question so the plan can start with a small probe.")
	case out.SuggestedDimensions.Risk == "urgent":
		out.Hints = append(out.Hints, "Users may be affected now; keep this task to the smallest mitigation and file the root cause separately.")
	}
	return out
}

// WorkUnitTouchpoints derives a WorkUnit's likely repository-relative
// touchpoints from its title, objective, and acceptance criteria, the same way
// backlog scans and dimension assessment do.
func WorkUnitTouchpoints(repoRoot string, wu *contract.WorkUnit) []string {
	if wu == nil {
		return nil
	}
	return extractTouchpoints(repoRoot, wu.Title+"\n"+wu.Objective+"\n"+strings.Join(wu.Acceptance, "\n"))
}

// TouchpointOverlap describes confirmed conflicts and comparisons with unknown writes.
type TouchpointOverlap struct {
	Score       int      `json:"score" yaml:"score"`
	Issues      []int    `json:"overlaps_with,omitempty" yaml:"overlaps_with,omitempty"`
	Paths       []string `json:"paths,omitempty" yaml:"paths,omitempty"`
	WritesKnown bool     `json:"writes_known" yaml:"writes_known"`
	UnknownWith []int    `json:"unknown_with,omitempty" yaml:"unknown_with,omitempty"`
}

func AssessTouchpointOverlap(candidate []string, inFlight map[int][]string) TouchpointOverlap {
	out := TouchpointOverlap{WritesKnown: len(candidate) > 0}
	paths := make(map[string]bool)
	for issue, writes := range inFlight {
		if len(candidate) == 0 || len(writes) == 0 {
			out.UnknownWith = append(out.UnknownWith, issue)
			continue
		}
		matched := false
		for _, a := range candidate {
			for _, b := range writes {
				if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
					matched, paths[a] = true, true
					break
				}
			}
		}
		if matched {
			out.Issues = append(out.Issues, issue)
		}
	}
	sort.Ints(out.Issues)
	sort.Ints(out.UnknownWith)
	for p := range paths {
		out.Paths = append(out.Paths, p)
	}
	sort.Strings(out.Paths)
	out.Score = len(out.Issues)
	return out
}

// AssessWorkUnitDimensions assesses a parsed WorkUnit, deriving touchpoints from its
// text the same way backlog scans do.
func AssessWorkUnitDimensions(repoRoot string, wu *contract.WorkUnit, spec *contract.ValidationSpec) DimensionAssessment {
	tps := WorkUnitTouchpoints(repoRoot, wu)
	return AssessTaskDimensions(DimensionInput{
		Title:       wu.Title,
		Objective:   wu.Objective,
		Acceptance:  wu.Acceptance,
		Workflow:    wu.Workflow,
		DependsOn:   wu.DependsOn,
		Touchpoints: tps,
		Protected:   touchesProtectedPath(append(slices.Clone(tps), wu.ExpectedWrites...), spec),
	})
}

// hasConcreteAnchor reports whether a criterion names a command or a number.
func hasConcreteAnchor(s string) bool {
	return strings.Contains(s, "`") || digitPattern.MatchString(s)
}

// touchpointAreas counts distinct top-level areas, treating each package under
// cmd/, internal/, and pkg/ as its own area.
func touchpointAreas(tps []string) int {
	areas := make(map[string]bool)
	for _, tp := range tps {
		parts := strings.Split(tp, "/")
		area := parts[0]
		if len(parts) > 2 && (area == "cmd" || area == "internal" || area == "pkg" || area == "src") {
			area += "/" + parts[1]
		}
		areas[area] = true
	}
	return len(areas)
}

// dimensionNextStep gives a short advisory next action.
func dimensionNextStep(d Dimensions) string {
	switch {
	case d.Risk == "urgent":
		return "stabilize first"
	case d.Uncertainty == "unknown":
		return "start with a probe"
	case d.Size == "multi_area" || d.Risk == "sensitive":
		return "plan should weigh alternatives"
	default:
		return "good first task"
	}
}

func applyDimensions(item *IssueSenseItem, a DimensionAssessment) {
	item.SuggestedDimensions, item.Signals, item.Hints = a.SuggestedDimensions, a.Signals, a.Hints
	if item.SuggestedUpdate == nil {
		return
	}
	switch {
	case a.SuggestedDimensions.Risk == "urgent":
		if item.SuggestedUpdate.Gate == "" || item.SuggestedUpdate.Gate == contract.GateNone {
			item.SuggestedUpdate.Gate = contract.GateAgent
		}
	case a.SuggestedDimensions.Uncertainty == "unknown":
		item.SuggestedUpdate.Gate = contract.GateHuman
	}
	item.Gate = item.SuggestedUpdate.Gate
}

func renderDimensionTally(items []IssueSenseItem) string {
	counts := make(map[string]int)
	for _, it := range items {
		counts[it.SuggestedDimensions.String()]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("`%d` %s", counts[k], k))
	}
	if len(parts) == 0 {
		return ""
	}
	return "- **Suggested Dimensions**: " + strings.Join(parts, "; ") + " (advisory until set by a maintainer)\n"
}

// Dimensions are advisory suggestions until a maintainer sets the WorkUnit fields.
type Dimensions struct {
	Size        string `json:"size" yaml:"size"`
	Uncertainty string `json:"uncertainty" yaml:"uncertainty"`
	Risk        string `json:"risk" yaml:"risk"`
}

func (d Dimensions) String() string {
	return fmt.Sprintf("size=%s uncertainty=%s risk=%s", d.Size, d.Uncertainty, d.Risk)
}
