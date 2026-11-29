package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/supernovae/swarmos/internal/gitcredential"
	"github.com/supernovae/swarmos/internal/safefs"
)

// ManifestPath records the files repo init generated, so later runs can update
// files that are still exactly as generated and leave edited files alone.
const ManifestPath = ".swarm/managed.json"

type manifest struct {
	ScaffoldRevision int               `json:"scaffold_revision,omitempty"`
	Version          int               `json:"version"`
	SwarmVersion     string            `json:"swarm_version,omitempty"`
	Files            map[string]string `json:"files"`
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func loadManifest(safe *safefs.Root) (*manifest, error) {
	m := &manifest{Version: 1, Files: map[string]string{}}
	data, err := safe.ReadFile(ManifestPath, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ManifestPath, err)
	}
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	return m, nil
}

func (m *manifest) save(safe *safefs.Root) error {
	data, err := m.encode()
	if err != nil {
		return err
	}
	return safe.WriteFile(ManifestPath, data, 0o644)
}

func (m *manifest) encode() ([]byte, error) {
	data, err := json.MarshalIndent(m, "", "  ")
	return append(data, '\n'), err
}

// managedWriter writes generated files. A file is replaced only when it is
// missing, still matches what SwarmOS last generated, matches a legacy install
// of the same template, or --force is set; customized files are kept. In dry
// run it only reports what it would do, with a diff for each existing file it
// would change or keep.
type managedWriter struct {
	safe     *safefs.Root
	manifest *manifest
	force    bool
	dryRun   bool
	res      *InitResult
}

func (w *managedWriter) recordDiff(rel string, existing, proposed []byte) {
	if !w.dryRun {
		return
	}
	if w.res.Diffs == nil {
		w.res.Diffs = map[string]string{}
	}
	w.res.Diffs[rel] = unifiedDiff(rel, existing, proposed)
}

// write records data as the generated content of rel. legacy, when set,
// recognizes files from installs that predate the manifest.
func (w *managedWriter) write(rel string, data []byte, legacy func(existing []byte) bool) error {
	existing, err := w.safe.ReadFile(rel, 16<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	exists := err == nil
	switch {
	case exists && string(existing) == string(data):
		w.manifest.Files[rel] = digest(data)
		w.res.CurrentFiles = append(w.res.CurrentFiles, rel)
		return nil
	case exists && !w.force && !w.generatedBefore(rel, existing, legacy):
		if _, recorded := w.manifest.Files[rel]; recorded {
			w.res.CustomizedFiles = append(w.res.CustomizedFiles, rel)
			for _, name := range promptScaffoldInventory() {
				if rel == ".swarm/prompts/"+name && w.manifest.Files[rel] != digest(data) {
					w.res.PromptMergeSuggested = true
				}
			}
		} else {
			w.res.PreservedFiles = append(w.res.PreservedFiles, rel)
		}
		w.recordDiff(rel, existing, data)
		return nil
	}
	if !w.dryRun {
		if err := w.safe.WriteFile(rel, data, 0o644); err != nil {
			return err
		}
	}
	w.manifest.Files[rel] = digest(data)
	if exists {
		w.res.UpdatedFiles = append(w.res.UpdatedFiles, rel)
		w.recordDiff(rel, existing, data)
	} else {
		w.res.CreatedFiles = append(w.res.CreatedFiles, rel)
	}
	return nil
}

func (w *managedWriter) generatedBefore(rel string, existing []byte, legacy func([]byte) bool) bool {
	if recorded, ok := w.manifest.Files[rel]; ok {
		return recorded == digest(existing)
	}
	return legacy != nil && legacy(existing)
}

var workflowPin = regexp.MustCompile(`(?m)^\s*SWARM_VERSION:\s*(\S+)\s*$`)

// ExistingSwarmPin returns the SwarmOS version a repository's generated
// workflows already install, so re-running init from a development build keeps
// that pin instead of dropping CI.
func ExistingSwarmPin(repoRoot string) string {
	safe, err := safefs.Open(repoRoot)
	if err != nil {
		return ""
	}
	defer safe.Close()
	for _, rel := range []string{".github/workflows/swarm-validate.yml", ".github/workflows/swarm-fork-coordinator.yml", ArchiveWorkflowPath} {
		data, err := safe.ReadFile(rel, 1<<20)
		if err != nil {
			continue
		}
		if m := workflowPin.FindSubmatch(data); m != nil && ValidateSwarmVersionPin(string(m[1])) == nil {
			return string(m[1])
		}
	}
	return ""
}

// samePinnedTemplate recognizes a workflow generated from render with an older
// pin: re-rendering with the file's own pin must reproduce it exactly.
func samePinnedTemplate(render func(pin string) []byte) func([]byte) bool {
	return func(existing []byte) bool {
		m := workflowPin.FindSubmatch(existing)
		return m != nil && string(render(string(m[1]))) == string(existing)
	}
}

// Files SwarmOS used to generate but no longer owns. Each is removed only while
// it is still exactly as SwarmOS wrote it; otherwise it is left to the repository.
var retiredFiles = map[string][]string{
	// Repository-wide issue chooser settings belong to the repository owner.
	".github/ISSUE_TEMPLATE/config.yml": {"blank_issues_enabled: true\ncontact_links:\n  - name: SwarmOS Agent & Harness Skills Guide\n    url: https://github.com/supernovae/swarmos\n    about: Learn how SwarmOS turns structured WorkUnit issues into validated Draft PRs\n"},
}

func (w *managedWriter) retire() error {
	paths := make([]string, 0, len(retiredFiles))
	for rel := range retiredFiles {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	for _, rel := range paths {
		recorded, wasManaged := w.manifest.Files[rel]
		delete(w.manifest.Files, rel)
		existing, err := w.safe.ReadFile(rel, 1<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		untouched := wasManaged && recorded == digest(existing)
		for _, legacy := range retiredFiles[rel] {
			untouched = untouched || (!wasManaged && string(existing) == legacy)
		}
		if !untouched {
			continue
		}
		if !w.dryRun {
			if err := w.safe.Remove(rel); err != nil {
				return err
			}
		}
		w.res.RemovedFiles = append(w.res.RemovedFiles, rel)
	}
	return nil
}

const (
	harnessSectionStart = "<!-- swarm:harness:start -->"
	harnessSectionEnd   = "<!-- swarm:harness:end -->"
	// harnessSection points agents at SwarmOS from a repository's own AGENTS.md.
	harnessSection = harnessSectionStart + `
## SwarmOS

This repository uses SwarmOS for contract-driven work. Coding agents: read ` + "`.swarm/SKILLS.md`" + ` for the issue and PR workflow, ` + "`.swarm/goals.md`" + ` and ` + "`.swarm/rules/`" + ` for project rules, and ` + "`.swarm/validation/required-checks.yaml`" + ` for the checks to run. Inside a task worktree, read ` + "`.swarm/active/WORKUNIT.md`" + ` and ` + "`.swarm/active/SYSTEM_PROMPT.md`" + ` first.
` + harnessSectionEnd
)

var harnessSectionPattern = regexp.MustCompile(`(?s)` + regexp.QuoteMeta(harnessSectionStart) + `.*?` + regexp.QuoteMeta(harnessSectionEnd))

// writeAgentsFile creates AGENTS.md from the template, or adds a marked SwarmOS
// section to a repository's own AGENTS.md. Only text between the markers is
// ever rewritten; the rest of the file stays the repository's. rel is the file
// AGENTS.md resolves to, which a repository may link to CLAUDE.md or elsewhere.
func (w *managedWriter) writeAgentsFile(rel string, template []byte) error {
	existing, err := w.safe.ReadFile(rel, 16<<20)
	if errors.Is(err, os.ErrNotExist) {
		return w.write(rel, template, nil)
	}
	if err != nil {
		return err
	}
	if _, recorded := w.manifest.Files[rel]; recorded || string(existing) == string(template) {
		return w.write(rel, template, nil)
	}
	content := string(existing)
	var updated string
	switch {
	case harnessSectionPattern.MatchString(content):
		updated = harnessSectionPattern.ReplaceAllLiteralString(content, harnessSection)
	case strings.Contains(content, ".swarm/SKILLS.md"):
		// Already points agents at SwarmOS (for example, an older generated copy).
		w.res.PreservedFiles = append(w.res.PreservedFiles, rel)
		return nil
	default:
		updated = strings.TrimRight(content, "\n") + "\n\n" + harnessSection + "\n"
	}
	if updated == content {
		w.res.CurrentFiles = append(w.res.CurrentFiles, rel)
		return nil
	}
	w.recordDiff(rel, existing, []byte(updated))
	if !w.dryRun {
		if err := w.safe.WriteFile(rel, []byte(updated), 0o644); err != nil {
			return err
		}
	}
	w.res.SectionFiles = append(w.res.SectionFiles, rel)
	return nil
}

// Bump when the built-in role or variant prompt inventory changes.
const promptScaffoldRevision = 1

func promptScaffoldInventory() []string {
	names := []string{"planner.md", "reviewer.md", "developer.md", "tester.md"}
	for _, role := range []string{"planner", "reviewer"} {
		for _, variant := range []string{"compact", "sensitive", "detailed", "investigation", "urgent"} {
			names = append(names, "variants/"+role+"."+variant+".md")
		}
	}
	sort.Strings(names)
	return names
}

type PromptScaffoldFile struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

type PromptScaffoldAssessment struct {
	Status           string               `json:"status"`
	ManifestStatus   string               `json:"manifest_status"`
	DeclaredRevision int                  `json:"declared_revision"`
	ExpectedRevision int                  `json:"expected_revision"`
	Files            []PromptScaffoldFile `json:"files"`
}

func AssessPromptScaffold(root string) PromptScaffoldAssessment {
	safe, err := safefs.Open(root)
	if err != nil {
		return assessPromptScaffold(func(string) ([]byte, error) { return nil, err }, false)
	}
	defer safe.Close()
	return assessPromptScaffold(func(path string) ([]byte, error) {
		limit := int64(16 << 20)
		if path == ManifestPath {
			limit = 1 << 20
		}
		return safe.ReadFile(path, limit)
	}, false)
}

func AssessPromptScaffoldAt(ctx context.Context, root, sha string) PromptScaffoldAssessment {
	err := validCommitSHA(sha)
	modes := map[string]string{}
	if err == nil {
		var tree []byte
		args := []string{"ls-tree", "-r", "-t", "-z", sha, "--", ManifestPath}
		for _, name := range promptScaffoldInventory() {
			args = append(args, ".swarm/prompts/"+name)
		}
		tree, err = gitcredential.Output(ctx, root, args...)
		for _, entry := range strings.Split(string(tree), "\x00") {
			header, path, ok := strings.Cut(entry, "\t")
			if ok {
				mode, _, _ := strings.Cut(header, " ")
				modes[path] = mode
			}
		}
	}
	return assessPromptScaffold(func(path string) ([]byte, error) {
		if err != nil {
			return nil, err
		}
		switch modes[path] {
		case "":
			return nil, os.ErrNotExist
		case "100644", "100755":
			return readAtContext(ctx, root, sha, path)
		default:
			return nil, fmt.Errorf("not a regular file")
		}
	}, true)
}

func assessPromptScaffold(read func(string) ([]byte, error), approved bool) PromptScaffoldAssessment {
	result := PromptScaffoldAssessment{Status: "current", ExpectedRevision: promptScaffoldRevision, ManifestStatus: "valid"}
	var recorded manifest
	data, err := read(ManifestPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		result.ManifestStatus = "missing"
	case err != nil:
		result.ManifestStatus = "unreadable"
	case json.Unmarshal(data, &recorded) != nil || recorded.Version != 1 || recorded.Files == nil || recorded.ScaffoldRevision < 0:
		result.ManifestStatus = "invalid"
	default:
		result.DeclaredRevision = recorded.ScaffoldRevision
	}
	for _, name := range promptScaffoldInventory() {
		path := ".swarm/prompts/" + name
		expected, templateErr := embeddedTemplates.ReadFile("templates/swarm/prompts/" + name)
		actual, err := read(path)
		hash, owned := recorded.Files[path]
		decoded, hashErr := hex.DecodeString(hash)
		status := "current"
		switch {
		case errors.Is(err, os.ErrNotExist):
			status = "missing"
		case err != nil || templateErr != nil:
			status = "unreadable"
		case bytes.Equal(actual, expected):
		case result.ManifestStatus != "valid" || (owned && (hashErr != nil || len(decoded) != sha256.Size)):
			status = "unverifiable"
		case hash == digest(expected):
		case hash == digest(actual):
			status = "older-managed"
		default:
			status = "customized-or-unowned"
		}
		result.Files = append(result.Files, PromptScaffoldFile{Path: path, Status: status})
		switch {
		case status == "current":
		case status == "older-managed" || (!approved && status == "missing"):
			if result.Status != "unverifiable" {
				result.Status = "upgrade-needed"
			}
		case !approved && status == "customized-or-unowned":
			if result.Status == "current" {
				result.Status = "manual-review"
			}
		default:
			result.Status = "unverifiable"
		}
	}
	return result
}

func (a PromptScaffoldAssessment) Summary() string {
	details := []string{fmt.Sprintf("%s (declared revision %d, expected %d, manifest %s)", a.Status, a.DeclaredRevision, a.ExpectedRevision, a.ManifestStatus)}
	for _, file := range a.Files {
		if file.Status != "current" {
			details = append(details, fmt.Sprintf("%s (%s)", file.Path, file.Status))
		}
	}
	return strings.Join(details, ", ")
}

func (a PromptScaffoldAssessment) CheckoutActions() []string {
	var upgrade, inspect bool
	for _, file := range a.Files {
		switch file.Status {
		case "older-managed", "missing":
			upgrade = true
		case "customized-or-unowned", "unverifiable", "unreadable":
			inspect = true
		}
	}
	var actions []string
	if upgrade {
		actions = append(actions, "Run swarm repo init --dry-run, then apply, review and commit the upgrade.")
	}
	if inspect {
		actions = append(actions, "Inspect the flagged prompt files and their managed metadata. Merge prompt updates manually where needed.")
	}
	return actions
}

type PromptMergeDecision struct {
	Path     string `json:"path"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
	Patch    string `json:"patch,omitempty"`
	Combined string `json:"combined,omitempty"`
}

const promptMergeLimit = 1 << 20

type promptOutput struct {
	buf   bytes.Buffer
	limit int
}

func (b *promptOutput) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.buf.Len() {
		return 0, fmt.Errorf("local Git output exceeds the read limit")
	}
	return b.buf.Write(data)
}

func observePromptGit(ctx context.Context, root string, limit int, args ...string) ([]byte, error) {
	cmd, err := gitcredential.ObservationCommand(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	out := &promptOutput{limit: limit}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

type promptGit struct {
	ctx  context.Context
	root string
	head string
}

func openPromptGit(ctx context.Context, root string) (promptGit, error) {
	g := promptGit{ctx: ctx, root: root}
	top, err := g.read(4096, "rev-parse", "--show-toplevel")
	if err != nil {
		return g, fmt.Errorf("find local checkout: %w", err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return g, err
	}
	actual, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return g, err
	}
	if actual != strings.TrimSuffix(string(top), "\n") {
		return g, fmt.Errorf("prompt merge requires the checkout root")
	}
	g.head, err = g.readHead()
	return g, err
}

func (g promptGit) read(limit int, args ...string) ([]byte, error) {
	return observePromptGit(g.ctx, g.root, limit, args...)
}

func (g promptGit) readHead() (string, error) {
	head, err := g.read(128, "rev-parse", "--verify", "HEAD")
	return strings.TrimSpace(string(head)), err
}

type promptTreeFile struct {
	oid  string
	mode string
}

func (g promptGit) treeFile(commit, path string) (promptTreeFile, error) {
	raw, err := g.read(4096, "ls-tree", "-r", "-z", commit, "--", path)
	if err != nil {
		return promptTreeFile{}, err
	}
	if len(raw) == 0 {
		return promptTreeFile{}, fmt.Errorf("missing tracked file: %w", os.ErrNotExist)
	}
	header, name, _ := strings.Cut(string(raw), "\t")
	fields := strings.Fields(header)
	if len(fields) != 3 || name != path+"\x00" || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
		return promptTreeFile{}, fmt.Errorf("missing or non-regular tracked file")
	}
	return promptTreeFile{oid: fields[2], mode: fields[0]}, nil
}

func (g promptGit) index() (map[string]string, error) {
	raw, err := g.read(1<<20, "ls-files", "--stage", "-z", "--", ManifestPath, ".swarm/prompts")
	if err != nil {
		return nil, err
	}
	index := make(map[string]string)
	for _, row := range strings.Split(string(raw), "\x00") {
		header, path, ok := strings.Cut(row, "\t")
		if ok {
			if _, duplicate := index[path]; duplicate {
				index[path] = ""
			} else {
				index[path] = header
			}
		}
	}
	return index, nil
}

type promptSnapshot struct {
	path    string
	tracked promptTreeFile
	before  []byte
	local   []byte
	mode    os.FileMode
	merged  []byte
}

func (g promptGit) snapshot(safe *safefs.Root, index map[string]string, path string) (s promptSnapshot, err error) {
	s.path = path
	s.tracked, err = g.treeFile(g.head, path)
	if err != nil {
		return s, err
	}
	if !s.indexMatches(index) {
		return s, fmt.Errorf("index differs from HEAD (staged or unmerged)")
	}
	s.before, err = g.read(promptMergeLimit, "cat-file", "blob", s.tracked.oid)
	if err != nil {
		return s, fmt.Errorf("read tracked bytes: %w", err)
	}
	s.local, s.mode, err = readPromptCheckout(safe, path)
	if err != nil {
		return s, err
	}
	if (s.mode&0o100 != 0) != (s.tracked.mode == "100755") {
		return s, fmt.Errorf("checkout executable mode differs from HEAD")
	}
	s.merged = s.before
	return s, nil
}

func (s promptSnapshot) indexMatches(index map[string]string) bool {
	return index[s.path] == s.tracked.mode+" "+s.tracked.oid+" 0"
}

func readPromptCheckout(safe *safefs.Root, path string) ([]byte, os.FileMode, error) {
	file, err := safe.OpenRegular(path)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, 0, err
	}
	if info.Mode() != info.Mode().Perm() {
		return nil, 0, fmt.Errorf("checkout path does not have ordinary permissions")
	}
	content, err := io.ReadAll(io.LimitReader(file, promptMergeLimit+1))
	if len(content) > promptMergeLimit {
		return nil, 0, fmt.Errorf("checkout file exceeds local read limit")
	}
	return content, info.Mode(), err
}

func (g promptGit) priorTemplate(s promptSnapshot, hash string) ([]byte, error) {
	if digest(s.before) == hash {
		return s.before, nil
	}
	data, err := g.read(32<<10, "rev-list", "--full-history", "--max-count=256", g.head, "--", s.path)
	if err != nil {
		return nil, fmt.Errorf("read local template history: %w", err)
	}
	seen := map[string]bool{s.tracked.oid: true}
	for _, commit := range strings.Fields(string(data)) {
		file, err := g.treeFile(commit, s.path)
		if err != nil || seen[file.oid] {
			continue
		}
		seen[file.oid] = true
		content, err := g.read(promptMergeLimit, "cat-file", "blob", file.oid)
		if err == nil && digest(content) == hash {
			return content, nil
		}
	}
	return nil, fmt.Errorf("prior template digest has no matching same-path blob in the inspected local history")
}

func mergePromptBytes(ctx context.Context, owner, base, upstream []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "swarm-prompt-merge-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for _, input := range []struct {
		name string
		data []byte
	}{{"owner", owner}, {"base", base}, {"upstream", upstream}} {
		if err := os.WriteFile(filepath.Join(dir, input.name), input.data, 0o600); err != nil {
			return nil, err
		}
	}
	cmd, err := gitcredential.ObservationCommand(ctx, dir, "merge-file", "-p", "owner", "base", "upstream")
	if err != nil {
		return nil, err
	}
	out := &promptOutput{limit: promptMergeLimit}
	cmd.Stdout = out
	stderr := &promptOutput{limit: 4096}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() <= 127 && stderr.buf.Len() == 0 {
			return nil, fmt.Errorf("owner and upstream edits overlap")
		}
		return nil, fmt.Errorf("run git merge-file: %w", err)
	}
	return out.buf.Bytes(), nil
}

// manifestKeys rejects duplicate keys before decoding the version-1 manifest.
// JSON's default last-key-wins behavior would make the template identity unclear.
func manifestKeys(data []byte, visit func(string, json.RawMessage) bool) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || seen[key] || dec.Decode(&value) != nil || !visit(key, value) {
			return false
		}
		seen[key] = true
	}
	_, err = dec.Token()
	return err == nil
}

func parsePromptManifest(data []byte) (manifest, bool) {
	var m manifest
	if json.Unmarshal(data, &m) != nil || m.Version != 1 || m.Files == nil || m.ScaffoldRevision < 0 || m.ScaffoldRevision > promptScaffoldRevision {
		return m, false
	}
	valid := manifestKeys(data, func(key string, value json.RawMessage) bool {
		switch key {
		case "files":
			return manifestKeys(value, func(string, json.RawMessage) bool { return true })
		case "version", "swarm_version", "scaffold_revision":
			return true
		default:
			return false
		}
	})
	return m, valid
}

func (g promptGit) propose(s *promptSnapshot, name, hash string) (PromptMergeDecision, string, error) {
	decision := PromptMergeDecision{Path: s.path, Status: "current"}
	upstream, err := embeddedTemplates.ReadFile("templates/swarm/prompts/" + name)
	if err != nil {
		return decision, "", err
	}
	current := digest(upstream)
	decoded, err := hex.DecodeString(hash)
	if err != nil || len(decoded) != sha256.Size {
		return decision, "", fmt.Errorf("missing or invalid tracked template digest")
	}
	var base []byte
	if hash != current {
		base, err = g.priorTemplate(*s, hash)
		if err != nil {
			return decision, "", err
		}
		s.merged, err = mergePromptBytes(g.ctx, s.before, base, upstream)
		if err != nil {
			return decision, "", err
		}
		if bytes.Equal(s.before, s.merged) {
			return decision, "", fmt.Errorf("the committed prompt already contains the calculated merge with older metadata and needs review for a possible partial commit")
		}
	}
	switch {
	case bytes.Equal(s.local, s.before) && !bytes.Equal(s.before, s.merged):
		decision.Status = "proposed"
		decision.Patch = unifiedDiff(s.path, s.before, s.merged)
		decision.Combined = unifiedDiff(s.path, base, s.merged)
		if strings.HasSuffix(decision.Patch, "\n"+diffTooLarge) || strings.HasSuffix(decision.Combined, "\n"+diffTooLarge) {
			return decision, "", fmt.Errorf("prompt merge exceeds the reviewable diff limit")
		}
	case !bytes.Equal(s.local, s.merged):
		return decision, "", fmt.Errorf("checkout bytes differ from HEAD and the calculated merge")
	case !bytes.Equal(s.before, s.merged):
		decision.Status = "already-applied"
	}
	return decision, current, nil
}

func mergePromptScaffold(root string, dryRun bool) (*InitResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	g, err := openPromptGit(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("pin local HEAD: %w", err)
	}
	safe, err := safefs.Open(root)
	if err != nil {
		return nil, err
	}
	defer safe.Close()
	index, err := g.index()
	if err != nil {
		return nil, fmt.Errorf("read local index: %w", err)
	}
	result := &InitResult{}
	manual := func(path string, err error) {
		result.PromptMerges = append(result.PromptMerges, PromptMergeDecision{Path: path, Status: "manual", Reason: err.Error()})
	}
	meta, err := g.snapshot(safe, index, ManifestPath)
	if err != nil {
		manual(ManifestPath, err)
		return result, nil
	}
	m, valid := parsePromptManifest(meta.before)
	if !valid {
		manual(ManifestPath, fmt.Errorf("invalid or unsupported tracked managed manifest"))
		return result, nil
	}
	metadataChanged := m.ScaffoldRevision != promptScaffoldRevision
	var prompts []promptSnapshot
	for _, name := range promptScaffoldInventory() {
		path := ".swarm/prompts/" + name
		s, err := g.snapshot(safe, index, path)
		if err != nil {
			manual(path, err)
			continue
		}
		decision, current, err := g.propose(&s, name, m.Files[path])
		if err != nil {
			manual(path, err)
			continue
		}
		metadataChanged = metadataChanged || m.Files[path] != current
		m.Files[path] = current
		prompts = append(prompts, s)
		result.PromptMerges = append(result.PromptMerges, decision)
	}
	if len(prompts) != len(promptScaffoldInventory()) {
		if !bytes.Equal(meta.local, meta.before) {
			manual(ManifestPath, fmt.Errorf("checkout metadata differs from HEAD"))
		}
		return result, nil
	}
	m.ScaffoldRevision = promptScaffoldRevision
	if metadataChanged {
		meta.merged, err = m.encode()
		if err != nil {
			return nil, err
		}
	}
	if !bytes.Equal(meta.local, meta.before) {
		if !bytes.Equal(meta.local, meta.merged) || !promptSnapshotsApplied(prompts) {
			manual(ManifestPath, fmt.Errorf("checkout metadata differs from HEAD and the complete calculated merge"))
		}
		return result, nil
	}
	if !bytes.Equal(meta.local, meta.merged) {
		result.PromptMerges = append(result.PromptMerges, PromptMergeDecision{Path: ManifestPath, Status: "proposed", Reason: "record current generated template digests and scaffold revision"})
	}
	if dryRun {
		return result, nil
	}

	for i := range prompts {
		s := &prompts[i]
		if bytes.Equal(s.local, s.merged) {
			continue
		}
		if err := g.recheck(safe, append(prompts, meta)); err != nil {
			return result, err
		}
		if err := safe.ReplaceFileDurable(s.path, s.local, s.merged, s.mode); err != nil {
			return result, err
		}
		s.local = s.merged
		result.UpdatedFiles = append(result.UpdatedFiles, s.path)
	}
	if !bytes.Equal(meta.local, meta.merged) {
		if err := g.recheck(safe, append(prompts, meta)); err != nil {
			return result, err
		}
		if err := safe.ReplaceFileDurable(meta.path, meta.local, meta.merged, meta.mode); err != nil {
			return result, err
		}
		result.UpdatedFiles = append(result.UpdatedFiles, meta.path)
	}
	return result, nil
}

func promptSnapshotsApplied(prompts []promptSnapshot) bool {
	for _, s := range prompts {
		if !bytes.Equal(s.local, s.merged) {
			return false
		}
	}
	return true
}

func (g promptGit) recheck(safe *safefs.Root, snapshots []promptSnapshot) error {
	head, err := g.readHead()
	if err != nil || head != g.head {
		return fmt.Errorf("local HEAD changed or became unreadable during prompt merge. Review and retry")
	}
	index, err := g.index()
	if err != nil {
		return fmt.Errorf("recheck local index: %w", err)
	}
	for _, s := range snapshots {
		if !s.indexMatches(index) {
			return fmt.Errorf("%s: index changed during prompt merge. Review and retry", s.path)
		}
		data, mode, err := readPromptCheckout(safe, s.path)
		if err != nil || mode != s.mode || !bytes.Equal(data, s.local) {
			return fmt.Errorf("%s: checkout changed during prompt merge. Review and retry", s.path)
		}
	}
	return nil
}

func trackedPromptScaffoldDetail(root string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	g, err := openPromptGit(ctx, root)
	if err != nil {
		return "Tracked HEAD unavailable."
	}
	settled := true
	index, err := g.index()
	if err != nil {
		settled = false
	}
	safe, err := safefs.Open(root)
	if err != nil {
		settled = false
	} else {
		defer safe.Close()
	}
	tracked := assessPromptScaffold(func(path string) ([]byte, error) {
		entry, err := g.treeFile(g.head, path)
		if err != nil {
			if settled && errors.Is(err, os.ErrNotExist) {
				_, localErr := safe.Lstat(path)
				settled = errors.Is(localErr, os.ErrNotExist) && index[path] == ""
			} else {
				settled = false
			}
			return nil, err
		}
		data, err := g.read(promptMergeLimit, "cat-file", "blob", entry.oid)
		if err != nil {
			settled = false
			return nil, err
		}
		if settled {
			local, mode, err := readPromptCheckout(safe, path)
			settled = err == nil && bytes.Equal(local, data) && (mode&0o100 != 0) == (entry.mode == "100755") &&
				index[path] == entry.mode+" "+entry.oid+" 0"
		}
		return data, nil
	}, true)
	detail := fmt.Sprintf("Tracked HEAD %s (declared revision %d, manifest %s).", g.head, tracked.DeclaredRevision, tracked.ManifestStatus)
	if head, err := g.readHead(); err != nil || head != g.head {
		return detail + " HEAD changed or became unreadable during inspection. Run Doctor again."
	}
	if !settled {
		return detail + " Review and commit prompt and managed manifest changes before checking WorkUnit guidance."
	}
	if tracked.Status == "current" && tracked.ManifestStatus == "valid" && tracked.DeclaredRevision == promptScaffoldRevision {
		return detail + " For WorkUnits pinned to earlier guidance, check the approved base with swarm issue work <issue-number> --dry-run to see whether it needs a refresh."
	}
	return detail
}
