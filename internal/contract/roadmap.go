package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"gopkg.in/yaml.v3"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type Roadmap struct {
	Source string
	YAML   bool
	Units  []WorkUnit
}

// DecodeRoadmap normalizes a roadmap. A nonempty issueRoot retains the legacy
// Markdown issue-file reference behavior for filesystem plans.
func DecodeRoadmap(raw, rawSource, displayPath string, defaultConstraints []string, cfg *SwarmConfig, issueRoot string) (*Roadmap, error) {
	defaultGate := GateAgent
	if cfg != nil && cfg.DefaultGate != "" {
		defaultGate = cfg.DefaultGate
	}

	// 1. Try YAML list or wrapper struct
	ext := strings.ToLower(filepath.Ext(displayPath))
	trimmedRaw := strings.TrimSpace(raw)
	looksLikeYAML := ext == ".yaml" || ext == ".yml" ||
		strings.HasPrefix(trimmedRaw, "- ") ||
		strings.HasPrefix(trimmedRaw, "work_Units:") ||
		strings.HasPrefix(trimmedRaw, "tasks:") ||
		strings.HasPrefix(trimmedRaw, "subtasks:")
	if looksLikeYAML {
		if issueRoot == "" && (ext == ".yaml" || ext == ".yml") {
			decoder := yaml.NewDecoder(strings.NewReader(raw))
			var doc yaml.Node
			if err := decoder.Decode(&doc); err != nil {
				return nil, fmt.Errorf("parse YAML roadmap %s: %w", displayPath, err)
			}
			if err := decoder.Decode(&doc); err != io.EOF {
				return nil, fmt.Errorf("parse YAML roadmap %s: expected one document", displayPath)
			}
		}
		if err := rejectNullRoadmapWrites(raw); err != nil {
			return nil, fmt.Errorf("parse YAML roadmap %s: %w", displayPath, err)
		}
		var list []WorkUnit
		listErr := yaml.Unmarshal([]byte(raw), &list)
		if listErr == nil && len(list) > 0 && (list[0].Title != "" || list[0].Objective != "" || list[0].ID != "") {
			return &Roadmap{
				Source: rawSource,
				YAML:   ext == ".yaml" || ext == ".yml" || !strings.Contains(rawSource, "\n## "),
				Units:  normalizeProposedUnits(list, defaultConstraints, defaultGate, true),
			}, nil
		}
		var wrapper struct {
			WorkUnits []WorkUnit `yaml:"work_units"`
			Tasks     []WorkUnit `yaml:"tasks"`
			Subtasks  []WorkUnit `yaml:"subtasks"`
		}
		wrapErr := yaml.Unmarshal([]byte(raw), &wrapper)
		for _, err := range []error{listErr, wrapErr} {
			if errors.Is(err, ErrExpectedWrites) {
				return nil, fmt.Errorf("parse YAML roadmap %s: %w", displayPath, err)
			}
		}
		if wrapErr == nil {
			combined := append(append(wrapper.WorkUnits, wrapper.Tasks...), wrapper.Subtasks...)
			if len(combined) > 0 {
				return &Roadmap{
					Source: rawSource,
					YAML:   ext == ".yaml" || ext == ".yml" || !strings.Contains(rawSource, "\n## "),
					Units:  normalizeProposedUnits(combined, defaultConstraints, defaultGate, true),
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
	units, err := parseMarkdownRoadmap(raw, displayPath, defaultConstraints, defaultGate, issueRoot)
	if err != nil {
		return nil, err
	}
	return &Roadmap{
		Source: rawSource,
		YAML:   false,
		Units:  units,
	}, nil
}

func normalizeProposedUnits(units []WorkUnit, defaultConstraints []string, defaultGate GateMode, isYAML bool) []WorkUnit {
	out := make([]WorkUnit, 0, len(units))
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
				u.ID = Slugify(u.Title)
			}
		} else if u.Title != "" {
			u.ID = "PLAN-" + Slugify(u.Title)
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
			u.Workflow = InferRoadmapWorkflow(u.Title + " " + u.Objective)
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

func parseMarkdownRoadmap(raw, sourcePath string, defaultConstraints []string, defaultGate GateMode, issueRoot string) ([]WorkUnit, error) {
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

	var units []WorkUnit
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
		writes, err := ParseMarkdownExpectedWrites(body)
		if err != nil {
			return nil, fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, sec.title, err)
		}
		wu, structuredErr := parseWorkUnitFromIssue(stepNum, sec.title, body, issueRoot, issueRoot != "")
		if structuredErr == nil {
			if len(writes) > 0 && !slices.Equal(writes, wu.ExpectedWrites) {
				return nil, fmt.Errorf("%s step %d (%s): ambiguous Expected Writes declaration", sourcePath, stepNum, sec.title)
			}
			wu.IssueNumber = 0
			wu.ParentIssue = 0
			wu.Title = sec.title
			wu.ID = "PLAN-" + Slugify(sec.title)
			if len(preExtractedDeps) > 0 {
				wu.DependsOn = preExtractedDeps
			}
			units = append(units, *wu)
			continue
		}

		if errors.Is(structuredErr, ErrExpectedWrites) ||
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
				g := GateMode(strings.ToLower(strings.TrimSpace(t[len("gate:"):])))
				if err := ValidateGate(g); err != nil {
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
					g := GateMode(strings.ToLower(cleanItem))
					if err := ValidateGate(g); err != nil {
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
		units = append(units, WorkUnit{
			ID:             "PLAN-" + Slugify(sec.title),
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

func ValidateRoadmapUnits(sourcePath string, units []WorkUnit) error {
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
		if err := ValidateGate(u.Gate); err != nil {
			return fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, u.Title, err)
		}
		if err := ValidateWorkUnit(u); err != nil {
			return fmt.Errorf("%s step %d (%s): %w", sourcePath, stepNum, u.Title, err)
		}
		if _, err := FormatIssueMarkdownWithWriteCheck(u); err != nil {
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

		slugKey := Slugify(u.Title)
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

func InferRoadmapWorkflow(text string) string {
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

func truncateStr(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

var nonSlugRegex = regexp.MustCompile(`[^a-z0-9]+`)

func Slugify(title string) string {
	s := strings.ToLower(strings.TrimSpace(title))
	s = strings.TrimPrefix(s, "[swarm]")
	s = strings.TrimSpace(s)
	s = nonSlugRegex.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	if s == "" {
		return "workunit"
	}
	return s
}

// RoadmapInputDigest identifies a normalized step before tracker numbering.
func RoadmapInputDigest(unit WorkUnit) string {
	unit.IssueNumber, unit.ParentIssue = 0, 0
	raw, _ := json.Marshal(unit)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
