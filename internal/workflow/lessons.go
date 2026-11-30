package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/coordination"
	"github.com/supernovae/swarmos/internal/gitcredential"
	"github.com/supernovae/swarmos/internal/lease"
	"github.com/supernovae/swarmos/internal/safefs"
	"github.com/supernovae/swarmos/internal/tracker"
	"github.com/supernovae/swarmos/internal/workspace"
)

// Agents may note surprises about the repository in .swarm/active/LESSONS.md.
// SwarmOS copies them into the implementation artifact, where reviewers see
// them, and `swarm repo lessons` proposes lessons from merged work for a
// maintainer to commit to .swarm/rules/lessons.md. Lessons never become policy
// on their own: rules load from the approved base commit like every other rule.
const (
	activeLessonsFile = "LESSONS.md"
	LessonsRulePath   = ".swarm/rules/lessons.md"
	lessonsHeading    = "## What we learned"
	maxLessons        = 10
	maxLessonBytes    = 280
	maxLessonsFile    = 16 << 10
)

// ReadActiveLessons returns the cleaned lessons an agent left in a worktree's
// active bundle, or nil when there are none.
func ReadActiveLessons(wtPath string) []string {
	data, err := safefs.ReadFile(wtPath, filepath.Join(".swarm", "active", activeLessonsFile), maxLessonsFile)
	if err != nil {
		return nil
	}
	return SanitizeLessons(string(data))
}

var lessonSpace = regexp.MustCompile(`\s+`)

// SanitizeLessons keeps only Markdown bullet lines, collapses whitespace,
// trims each lesson to a bounded length, and drops duplicates.
func SanitizeLessons(raw string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(contract.StripHTMLComments(raw), "\n") {
		t := strings.TrimSpace(line)
		var ok bool
		for _, p := range []string{"- [ ] ", "- [x] ", "- ", "* "} {
			if strings.HasPrefix(t, p) {
				t, ok = strings.TrimSpace(strings.TrimPrefix(t, p)), true
				break
			}
		}
		if !ok {
			continue
		}
		t = lessonSpace.ReplaceAllString(t, " ")
		if len(t) > maxLessonBytes {
			cut := maxLessonBytes
			for cut > 0 && !utf8.RuneStart(t[cut]) {
				cut--
			}
			t = strings.TrimSpace(t[:cut]) + "…"
		}
		key := lessonKey(t)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, t)
		if len(out) == maxLessons {
			break
		}
	}
	return out
}

func formatLessonsSection(lessons []string) string {
	if len(lessons) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(lessonsHeading + "\n\n")
	for _, l := range lessons {
		sb.WriteString("- " + l + "\n")
	}
	return sb.String()
}

// ExtractLessons reads the What we learned section from an implementation
// artifact body.
func ExtractLessons(body string) []string {
	_, rest, ok := strings.Cut(body, "\n"+lessonsHeading+"\n")
	if !ok {
		return nil
	}
	if end := strings.Index(rest, "\n## "); end >= 0 {
		rest = rest[:end]
	}
	return SanitizeLessons(rest)
}

func lessonKey(s string) string {
	return strings.Join(tokenSplit.Split(strings.ToLower(s), -1), " ")
}

// HarvestedLesson is a lesson from merged work, with where it came from.
type HarvestedLesson struct {
	Text        string `json:"text"`
	IssueNumber int    `json:"issue_number"`
	PRNumber    int    `json:"pr_number"`
}

// LessonsReport lists proposed additions to the lessons rule file.
type LessonsReport struct {
	Path        string            `json:"path"`
	ScannedPRs  int               `json:"scanned_prs"`
	MergedPRs   int               `json:"merged_prs"`
	Proposed    []HarvestedLesson `json:"proposed"`
	AlreadyKnow int               `json:"already_known"`
	Applied     bool              `json:"applied"`
}

var closingIssueRef = regexp.MustCompile(`(?im)^\s*(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+#(\d+)\b`)

// HarvestLessons collects lessons from recently merged pull requests. A PR
// counts only when its linked issue's coordination state records that exact PR,
// so a PR body cannot attribute lessons to work it did not do; merging is the
// maintainer's acceptance of that work. Lessons already in the rule file are
// skipped. With apply, new lessons are appended to the local rule file for the
// maintainer to review and commit.
func (e *Engine) HarvestLessons(ctx context.Context, repoRoot string, limit int, apply bool) (*LessonsReport, error) {
	prs, err := e.Tracker.ListPullRequests(ctx, tracker.PullRequestFilter{State: "closed", Limit: limit})
	if err != nil {
		return nil, err
	}
	safe, err := safefs.Open(repoRoot)
	if err != nil {
		return nil, err
	}
	defer safe.Close()
	existing, err := safe.ReadFile(LessonsRulePath, 1<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	known := make(map[string]bool)
	for _, line := range strings.Split(string(existing), "\n") {
		if t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- ")); t != "" {
			known[lessonKey(stripLessonSource(t))] = true
		}
	}

	report := &LessonsReport{Path: LessonsRulePath, ScannedPRs: len(prs)}
	for _, pr := range prs {
		if !pr.Merged {
			continue
		}
		report.MergedPRs++
		st, issueNum, err := e.linkedStateForPR(ctx, pr)
		if err != nil {
			return nil, err
		}
		if st == nil {
			continue
		}
		for _, a := range st.Artifacts {
			if a.Type != contract.ArtifactImplementation {
				continue
			}
			for _, text := range ExtractLessons(a.Body) {
				key := lessonKey(text)
				if known[key] {
					report.AlreadyKnow++
					continue
				}
				known[key] = true
				report.Proposed = append(report.Proposed, HarvestedLesson{Text: text, IssueNumber: issueNum, PRNumber: pr.Number})
			}
		}
	}
	if apply && len(report.Proposed) > 0 {
		if err := appendLessons(safe, existing, report.Proposed); err != nil {
			return nil, err
		}
		report.Applied = true
	}
	return report, nil
}

// linkedStateForPR returns the coordination state of the issue that records
// this PR, or nil when no hinted issue does.
func (e *Engine) linkedStateForPR(ctx context.Context, pr *tracker.PullRequest) (*lease.IssueState, int, error) {
	var hints []int
	if pr.IssueNumber > 0 {
		hints = append(hints, pr.IssueNumber)
	}
	for _, m := range closingIssueRef.FindAllStringSubmatch(pr.Body, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			hints = append(hints, n)
		}
	}
	for _, n := range hints {
		st, err := e.LeaseManager.GetCurrentState(ctx, n)
		if errors.Is(err, coordination.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		if st != nil {
			if number, recorded := recordedPRNumber(st.PRNumber); recorded && number == pr.Number {
				return st, n, nil
			}
		}
	}
	return nil, 0, nil
}

func recordedPRNumber(number int) (int, bool) {
	return number, number > 0
}

var lessonSource = regexp.MustCompile(`\s*\(learned in #\d+(?:, PR #\d+)?\)$`)

func stripLessonSource(s string) string { return lessonSource.ReplaceAllString(s, "") }

func appendLessons(safe *safefs.Root, existing []byte, lessons []HarvestedLesson) error {
	content := string(existing)
	if strings.TrimSpace(content) == "" {
		content = "# Lessons From This Repository\n\nThings that have surprised contributors here before. Agents read this file with every task.\n"
	}
	var sb strings.Builder
	sb.WriteString(strings.TrimRight(content, "\n") + "\n\n")
	for _, l := range lessons {
		sb.WriteString("- " + l.Text + " (learned in #" + strconv.Itoa(l.IssueNumber) + ", PR #" + strconv.Itoa(l.PRNumber) + ")\n")
	}
	return safe.WriteFile(LessonsRulePath, []byte(sb.String()), 0o644)
}

// LessonReviewRequest records the owner's interpretation of saved and committed evidence.
type LessonReviewRequest struct {
	Owner         string                  `json:"owner"`
	Base          string                  `json:"base"`
	Line          int                     `json:"line"`
	Text          string                  `json:"text"`
	Decision      string                  `json:"decision"`
	Replacement   string                  `json:"replacement,omitempty"`
	Rationale     string                  `json:"rationale"`
	Outcomes      []LessonOutcomeCitation `json:"outcomes"`
	Sources       []LessonSourceCitation  `json:"sources"`
	EvidenceGap   string                  `json:"evidence_gap,omitempty"`
	Retrospective WeeklyReport            `json:"retrospective"`
}

type LessonOutcomeCitation struct {
	Kind     string `json:"kind"`
	Number   int    `json:"number"`
	Position string `json:"position"`
	Note     string `json:"note"`
}

type LessonSourceCitation struct {
	Commit   string `json:"commit"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Position string `json:"position"`
	Note     string `json:"note"`
}

type lessonSourceExcerpt struct {
	LessonSourceCitation
	Excerpt string `json:"excerpt"`
}

// LessonReviewProposal binds the requested edit to exact Git and rule content.
type LessonReviewProposal struct {
	Request        LessonReviewRequest   `json:"request"`
	Path           string                `json:"path"`
	PolicyDigest   string                `json:"policy_digest"`
	BeforeDigest   string                `json:"before_sha256"`
	AfterDigest    string                `json:"after_sha256"`
	Status         string                `json:"status"`
	References     []WeeklyReference     `json:"cited_references"`
	SourceExcerpts []lessonSourceExcerpt `json:"source_excerpts"`
	Limitations    []string              `json:"limitations"`
	Patch          string                `json:"patch"`
}

func PreviewLessonReview(ctx context.Context, root string, request LessonReviewRequest) (*LessonReviewProposal, error) {
	return reviewLesson(ctx, root, request, nil)
}

func CheckLessonReview(ctx context.Context, root string, saved LessonReviewProposal) (*LessonReviewProposal, error) {
	return reviewLesson(ctx, root, saved.Request, &saved)
}

const maxReviewBlob = 1 << 20

func reviewLesson(ctx context.Context, root string, request LessonReviewRequest, saved *LessonReviewProposal) (*LessonReviewProposal, error) {
	ctx = gitcredential.WithLocalObservation(ctx)
	top, err := lessonGit(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	root = strings.TrimSuffix(string(top), "\n")
	if err := validateLessonRequest(request); err != nil {
		return nil, err
	}
	p := &LessonReviewProposal{Request: request, Path: LessonsRulePath}
	p.PolicyDigest, err = workspace.PolicyTreeDigest(ctx, root, request.Base)
	if err != nil {
		return nil, err
	}
	mode, before, err := committedLessonBlob(ctx, root, request.Base, LessonsRulePath)
	if err != nil {
		return nil, err
	}
	after, err := editLesson(before, request)
	if err != nil {
		return nil, err
	}
	if len(after) > maxReviewBlob {
		return nil, errors.New("reviewed lesson file exceeds the size limit")
	}
	p.BeforeDigest = fmt.Sprintf("%x", sha256.Sum256(before))
	p.AfterDigest = fmt.Sprintf("%x", sha256.Sum256(after))
	if saved != nil && (saved.Path != p.Path || saved.PolicyDigest != p.PolicyDigest ||
		saved.BeforeDigest != p.BeforeDigest || saved.AfterDigest != p.AfterDigest) {
		return nil, errors.New("stale lesson proposal bindings")
	}
	if err := collectLessonEvidence(ctx, root, p); err != nil {
		return nil, err
	}
	p.Status, err = lessonCheckoutStatus(ctx, root, p, mode, before, after)
	if err != nil {
		return nil, err
	}
	if p.Status == "pending" {
		p.Patch, err = lessonPatch(ctx, root, before, after)
		if err != nil {
			return nil, err
		}
	}
	return p, nil
}

func lessonReviewText(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

func validateLessonRequest(r LessonReviewRequest) error {
	if !lessonReviewText(r.Owner) || !lessonReviewText(r.Rationale) || !weeklyObject.MatchString(r.Base) ||
		r.Line < 1 || !lessonReviewText(strings.ReplaceAll(r.Text, "\t", " ")) {
		return errors.New("review requires an owner, rationale, full base commit, and exact lesson line")
	}
	switch r.Decision {
	case "keep", "retire":
		if r.Replacement != "" {
			return errors.New("keep and retire do not accept replacement text")
		}
	case "narrow", "replace":
		if len(r.Replacement) > 4096 || !lessonReviewText(r.Replacement) || strings.TrimSpace(r.Replacement) != r.Replacement ||
			strings.Contains(r.Replacement, "<!--") || strings.Contains(r.Replacement, "-->") {
			return errors.New("replacement must be a single plain lesson body")
		}
	default:
		return errors.New("decision must be keep, narrow, replace, or retire")
	}
	if r.Decision != "keep" && len(r.Sources) == 0 {
		return errors.New("a lesson change requires a committed source citation")
	}
	if (len(r.Outcomes) == 0 || r.EvidenceGap != "") && !lessonReviewText(r.EvidenceGap) {
		return errors.New("record a concrete evidence gap when outcome citations are unavailable")
	}
	if len(r.Sources) > 64 || len(r.Outcomes) > 64 {
		return errors.New("too many evidence citations")
	}
	start, end := r.Retrospective.Start, r.Retrospective.End
	_, startOffset := start.Zone()
	_, endOffset := end.Zone()
	if start.IsZero() || startOffset != 0 || endOffset != 0 || start.Weekday() != time.Monday ||
		!start.Equal(start.Truncate(24*time.Hour)) || !end.Equal(start.AddDate(0, 0, 7)) {
		return errors.New("retrospective must cover one UTC week beginning Monday at midnight")
	}
	return nil
}

func collectLessonEvidence(ctx context.Context, root string, p *LessonReviewProposal) error {
	r := p.Request
	report := r.Retrospective
	type outcomeID struct {
		kind   string
		number int
	}
	listed := make(map[outcomeID]WeeklyReference, len(report.References))
	for _, ref := range report.References {
		listed[outcomeID{ref.Kind, ref.Number}] = ref
	}
	support, challenge := false, false
	recordPosition := func(position, note string) bool {
		if !lessonReviewText(note) {
			return false
		}
		switch position {
		case "support":
			support = true
		case "challenge":
			challenge = true
		default:
			return false
		}
		return true
	}
	for _, cite := range r.Outcomes {
		ref, ok := listed[outcomeID{cite.Kind, cite.Number}]
		if !ok || cite.Number < 1 || (cite.Kind != "issue" && cite.Kind != "pr") || !recordPosition(cite.Position, cite.Note) {
			return errors.New("outcome citation must identify a listed issue or PR and explain its position")
		}
		p.References = append(p.References, ref)
	}
	for i, cite := range r.Sources {
		if !weeklyObject.MatchString(cite.Commit) || cite.Line < 1 || !validLessonSourcePath(cite.Path) || !recordPosition(cite.Position, cite.Note) {
			return fmt.Errorf("invalid source citation %d", i+1)
		}
		if err := requireLessonCommit(ctx, root, cite.Commit); err != nil {
			return err
		}
		_, blob, err := committedLessonBlob(ctx, root, cite.Commit, cite.Path)
		if err != nil {
			return fmt.Errorf("source citation %d: %w", i+1, err)
		}
		lines := bytes.SplitAfter(blob, []byte("\n"))
		if cite.Line > len(lines) || len(lines[cite.Line-1]) == 0 || len(lines[cite.Line-1]) > 4096 || !utf8.Valid(blob) || bytes.ContainsRune(blob, 0) {
			return fmt.Errorf("source citation %d has no text at the specified line", i+1)
		}
		excerpt := strings.TrimSuffix(strings.TrimSuffix(string(lines[cite.Line-1]), "\n"), "\r")
		p.SourceExcerpts = append(p.SourceExcerpts, lessonSourceExcerpt{cite, excerpt})
	}
	p.Limitations = []string{"Saved outcomes provide context. Attribution to a source change requires separate evidence."}
	if support && challenge {
		p.Limitations = append(p.Limitations, "The owner recorded supporting and challenging evidence.")
	}
	if len(r.Outcomes) == 0 {
		p.Limitations = append(p.Limitations, "No retained outcome was cited.")
	}
	if len(report.Metrics) == 0 {
		p.Limitations = append(p.Limitations, "The retrospective contains no outcome metrics.")
	}
	for _, metric := range report.Metrics {
		if metric.Count == nil || metric.Denominator == nil || metric.Unknown == nil || *metric.Unknown > 0 {
			p.Limitations = append(p.Limitations, "The retrospective has unknown counts or denominators.")
			break
		}
	}
	for _, group := range report.Groups {
		if group.SmallSample {
			p.Limitations = append(p.Limitations, "The retrospective flags a small sample.")
			break
		}
	}
	if len(report.Coverage) > 0 {
		p.Limitations = append(p.Limitations, "See the retrospective coverage notes.")
	}
	return nil
}

func validLessonSourcePath(name string) bool {
	return lessonReviewText(name) && name != "." && path.Clean(name) == name &&
		filepath.IsLocal(name) && !strings.ContainsRune(name, '\\')
}

func lessonGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd, _, err := gitcredential.Command(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

func requireLessonCommit(ctx context.Context, root, hash string) error {
	out, err := lessonGit(ctx, root, "cat-file", "-t", hash)
	if err != nil || string(out) != "commit\n" {
		return errors.New("review revision must identify a local commit")
	}
	return nil
}

func committedLessonBlob(ctx context.Context, root, commit, name string) (string, []byte, error) {
	entry, err := lessonGit(ctx, root, "ls-tree", "-z", commit, "--", ":(literal)"+name)
	if err != nil {
		return "", nil, err
	}
	mode, _, ok := strings.Cut(string(entry), " ")
	if !ok || (mode != "100644" && mode != "100755") {
		return "", nil, errors.New("committed path must be a regular file")
	}
	ref := commit + ":" + name
	rawSize, err := lessonGit(ctx, root, "cat-file", "-s", ref)
	if err != nil {
		return "", nil, err
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(rawSize)))
	if err != nil || size < 0 || size > maxReviewBlob {
		return "", nil, errors.New("committed file exceeds the lesson review size limit")
	}
	blob, err := gitcredential.ReadBaseFile(ctx, root, commit, name)
	return mode, blob, err
}

func editLesson(before []byte, r LessonReviewRequest) ([]byte, error) {
	start, fence := 0, ""
	comment := false
	for index, raw := range bytes.SplitAfter(before, []byte("\n")) {
		line := string(raw)
		text := strings.TrimSuffix(line, "\n")
		if text != line {
			text = strings.TrimSuffix(text, "\r")
		}
		marker, isBullet := lessonBullet(text)
		if index+1 == r.Line {
			if fence != "" || comment || !isBullet || strings.Contains(text, "<!--") || text != r.Text {
				break
			}
			switch r.Decision {
			case "keep":
				return before, nil
			case "retire":
				return bytes.Join([][]byte{before[:start], before[start+len(raw):]}, nil), nil
			default:
				replacement := marker + r.Replacement
				if _, ok := lessonBullet(replacement); !ok {
					return nil, errors.New("replacement must remain a lesson bullet")
				}
				if replacement == text {
					return nil, errors.New("replacement equals existing lesson")
				}
				return bytes.Join([][]byte{before[:start], []byte(replacement), before[start+len(text):]}, nil), nil
			}
		}
		fence, comment = lessonMarkup(text, fence, comment)
		start += len(raw)
	}
	return nil, errors.New("selected line is stale or is not a top-level lesson bullet")
}

func lessonBullet(text string) (string, bool) {
	for _, marker := range []string{"- ", "* ", "+ ", "-\t", "*\t", "+\t"} {
		if body, ok := strings.CutPrefix(text, marker); ok && strings.TrimSpace(body) != "" {
			compact := strings.ReplaceAll(strings.ReplaceAll(text, " ", ""), "\t", "")
			if marker[0] != '+' && len(compact) >= 3 && strings.Trim(compact, marker[:1]) == "" {
				return "", false
			}
			return marker, true
		}
	}
	return "", false
}

func lessonMarkup(text, fence string, comment bool) (string, bool) {
	trimmed := strings.TrimLeft(text, " ")
	if len(text)-len(trimmed) < 4 && len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
		end := 1
		for end < len(trimmed) && trimmed[end] == trimmed[0] {
			end++
		}
		if end >= 3 && !comment {
			run := trimmed[:end]
			if fence == "" && (run[0] == '~' || !strings.Contains(trimmed[end:], "`")) {
				return run, false
			}
			if strings.HasPrefix(run, fence) && strings.TrimSpace(trimmed[end:]) == "" {
				return "", false
			}
		}
	}
	if fence != "" {
		return fence, comment
	}
	for {
		delimiter := "<!--"
		if comment {
			delimiter = "-->"
		}
		_, rest, found := strings.Cut(text, delimiter)
		if !found {
			return fence, comment
		}
		comment = !comment
		text = rest
	}
}

func lessonCheckoutStatus(ctx context.Context, root string, p *LessonReviewProposal, mode string, before, after []byte) (string, error) {
	headRaw, err := lessonGit(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(string(headRaw))
	tree, err := workspace.PolicyTreeDigest(ctx, root, head)
	if err != nil {
		return "", err
	}
	committedChange := tree != p.PolicyDigest
	changed := !bytes.Equal(before, after)
	if committedChange {
		if !changed {
			return "", errors.New("stale committed policy")
		}
		ancestor, err := workspace.BaseIsAncestor(ctx, root, p.Request.Base, head)
		if err != nil {
			return "", err
		}
		paths, err := workspace.ChangedPolicyPaths(ctx, root, p.Request.Base, head)
		if err != nil {
			return "", err
		}
		currentMode, current, err := committedLessonBlob(ctx, root, head, LessonsRulePath)
		if err != nil {
			return "", err
		}
		if !ancestor || len(paths) != 1 || paths[0] != LessonsRulePath || mode != currentMode || !bytes.Equal(current, after) {
			return "", errors.New("stale committed policy or lesson")
		}
	}

	flags, err := lessonGit(ctx, root, "ls-files", "-v", "-z", "--", ".swarm")
	if err != nil {
		return "", err
	}
	for entry := range bytes.SplitSeq(flags, []byte{0}) {
		if len(entry) != 0 && (entry[0] == 'S' || (entry[0] >= 'a' && entry[0] <= 'z')) {
			return "", errors.New("policy index contains skip-worktree or assume-unchanged entries")
		}
	}
	status, err := lessonGit(ctx, root, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=none",
		"--", ".swarm", ":(exclude,literal)"+LessonsRulePath)
	if err != nil {
		return "", err
	}
	if len(status) != 0 {
		return "", errors.New("checkout has unrelated staged or unstaged policy changes")
	}
	index, err := lessonGit(ctx, root, "ls-files", "--stage", "-z", "--", LessonsRulePath)
	if err != nil {
		return "", err
	}
	meta, name, ok := strings.Cut(string(index), "\t")
	fields := strings.Fields(meta)
	if !ok || name != LessonsRulePath+"\x00" || len(fields) != 3 || fields[0] != mode || fields[2] != "0" {
		return "", errors.New("lesson index entry is missing, conflicted, or has a different mode")
	}
	indexRef := ":" + LessonsRulePath
	indexSize, err := lessonGit(ctx, root, "cat-file", "-s", indexRef)
	if err != nil {
		return "", err
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(indexSize)))
	if err != nil || (size != len(before) && size != len(after)) {
		return "", errors.New("lesson index content differs from the reviewed bytes")
	}
	indexBytes, err := lessonGit(ctx, root, "cat-file", "blob", indexRef)
	if err != nil {
		return "", err
	}

	// Compare the mode separately because exact byte reads preserve CRLF and
	// bypass Git's working tree conversions.
	diff, err := lessonGit(ctx, root, "diff", "--no-renames", "--summary", "--", LessonsRulePath)
	if err != nil {
		return "", err
	}
	if len(diff) != 0 {
		return "", errors.New("checkout lesson type or mode differs from the index")
	}
	checkout, err := safefs.ReadFile(root, LessonsRulePath, maxReviewBlob)
	if err != nil {
		return "", fmt.Errorf("read checkout lesson: %w", err)
	}
	indexBefore := bytes.Equal(indexBytes, before)
	indexAfter := bytes.Equal(indexBytes, after)
	if changed && bytes.Equal(checkout, after) && (indexAfter || (!committedChange && indexBefore)) {
		return "already present", nil
	}
	if !committedChange && indexBefore && bytes.Equal(checkout, before) {
		if changed {
			return "pending", nil
		}
		return "keep", nil
	}
	return "", errors.New("checkout or index lesson differs from the reviewed bytes")
}

func lessonPatch(ctx context.Context, root string, before, after []byte) (string, error) {
	tempRoot, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, tempRoot)
	if err != nil {
		return "", err
	}
	if filepath.IsLocal(relative) {
		return "", errors.New("lesson review needs a temporary directory outside the checkout")
	}
	dir, err := os.MkdirTemp(tempRoot, "swarm-lesson-review-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	for _, file := range []struct {
		name string
		data []byte
	}{{"before", before}, {"after", after}} {
		if err := os.WriteFile(filepath.Join(dir, file.name), file.data, 0o600); err != nil {
			return "", err
		}
	}
	cmd, _, err := gitcredential.Command(ctx, root, "diff", "--no-index", "--text", "--no-color", "--no-relative",
		"--no-prefix", "--unified=3", "--", filepath.Join(dir, "before"), filepath.Join(dir, "after"))
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return "", fmt.Errorf("generate lesson patch: expected a Git difference, got %v", err)
	}
	lines := strings.SplitN(string(out), "\n", 5)
	if len(lines) != 5 || !strings.HasPrefix(lines[4], "@@ ") || !utf8.ValidString(lines[4]) {
		return "", errors.New("could not read a unified UTF-8 lesson patch from Git")
	}
	return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n%[2]s", LessonsRulePath, lines[4]), nil
}
