package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/supernovae/swarmos/internal/gitcredential"
	"github.com/supernovae/swarmos/internal/testutil"
	"github.com/supernovae/swarmos/internal/testutil/gitfixture"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/safefs"
	"gopkg.in/yaml.v3"
)

func TestConfigRejectsInvalidSecurityPolicy(t *testing.T) {
	valid, err := embeddedTemplates.ReadFile("templates/swarm/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"syntax":                     "security: [",
		"unknown field":              string(valid) + "require_reddy_label: false\n",
		"second document":            string(valid) + "---\nsecurity: {}\n",
		"readiness disabled":         strings.Replace(string(valid), "require_ready_label: true", "require_ready_label: false", 1),
		"unknown gate":               strings.Replace(string(valid), "default_gate: agent", "default_gate: typo", 1),
		"negative plan retry budget": strings.Replace(string(valid), "max_renewals: 3", "max_renewals: 3\n  plan_replan_limit: -1", 1),
		"negative repair budget":     strings.Replace(string(valid), "max_renewals: 3", "max_renewals: 3\n  rebase_repair_limit: -1", 1),
		"negative validation repair": strings.Replace(string(valid), "max_renewals: 3", "max_renewals: 3\n  validation_repair_limit: -1", 1),
		"nonpositive lease":          strings.Replace(string(valid), "duration: 4h", "duration: 0s", 1),
		"unapproved default":         strings.Replace(string(valid), "default_agent: codex", "default_agent: unapproved", 1),
		"unapproved reviewer agent":  strings.Replace(string(valid), `ready_label: "swarm:ready"`, "ready_label: \"swarm:ready\"\n  reviewer_agents: [unapproved]", 1),
		"reviewer agent without reviewer role": strings.Replace(strings.Replace(string(valid), `ready_label: "swarm:ready"`, "ready_label: \"swarm:ready\"\n  reviewer_agents: [codex]", 1),
			"    binary: codex", "    binary: codex\n    roles: [developer]", 1),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := decodeConfig([]byte(data))
			if err == nil || cfg != nil {
				t.Fatalf("invalid policy accepted: cfg=%v err=%v", cfg, err)
			}
		})
	}
	cfg, err := LoadConfig(t.TempDir())
	if err == nil || cfg != nil {
		t.Fatalf("missing config received defaults: cfg=%v err=%v", cfg, err)
	}
	pinned := strings.Replace(string(valid), `ready_label: "swarm:ready"`, "ready_label: \"swarm:ready\"\n  reviewer_agents: [claude]\n  independent_review: true", 1)
	cfg, err = decodeConfig([]byte(pinned))
	if err != nil || len(cfg.Security.ReviewerAgents) != 1 || !cfg.Security.IndependentReview {
		t.Fatalf("declared reviewer policy rejected: cfg=%+v err=%v", cfg, err)
	}
}

func TestDecodeConfigAgentEffort(t *testing.T) {
	valid, err := embeddedTemplates.ReadFile("templates/swarm/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	withEffort := func(agent, effort string) []byte {
		return []byte(strings.Replace(string(valid), "    binary: "+agent+"\n", "    binary: "+agent+"\n    effort: "+effort+"\n", 1))
	}
	for _, tc := range []struct {
		agent, effort, wantErr string
	}{
		{"claude", "max", ""},
		{"codex", "minimal", ""},
		{"claude", "minimal", `agent "claude": effort "minimal" must be one of low, medium, high, max`},
		{"codex", "turbo", `agent "codex": effort "turbo" must be one of minimal, low, medium, high`},
		{"omp", "high", `agent "omp": effort is supported only for claude and codex harnesses, not "omp"`},
		{"opencode", "high", `not "opencode"`},
	} {
		t.Run(tc.agent+"/"+tc.effort, func(t *testing.T) {
			cfg, err := decodeConfig(withEffort(tc.agent, tc.effort))
			if tc.wantErr == "" {
				if err != nil || cfg.Agents[tc.agent].Effort != tc.effort {
					t.Fatalf("valid effort rejected: cfg=%+v err=%v", cfg, err)
				}
				return
			}
			if cfg != nil || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("cfg=%v err=%v, want %q", cfg, err, tc.wantErr)
			}
		})
	}
}

func TestCommitMessageConfigModesAndLegacyPolicy(t *testing.T) {
	const legacy = `version: 1
default_agent: codex
default_gate: agent
execution:
  mode: isolated
  backend: native
lease:
  duration: 4h
  renewable: true
  max_renewals: 3
security:
  require_ready_label: true
  ready_label: swarm:ready
agents:
  codex:
    binary: codex
`
	legacyCfg, err := decodeConfig([]byte(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if legacyCfg.CommitMessage != nil || legacyCfg.CommitMessageDetail() != "concise" {
		t.Fatalf("legacy config must not materialize defaults: %+v", legacyCfg.CommitMessage)
	}
	b, err := json.Marshal(legacyCfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"commit_message"`) {
		t.Fatalf("legacy JSON acquired commit_message field: %s", b)
	}
	legacyDigest := contract.DigestApprovedPolicy("0123456789abcdef0123456789abcdef01234567", legacyCfg)

	for _, detail := range []string{"", "concise", "detailed"} {
		t.Run("accepted "+detail, func(t *testing.T) {
			cfg, err := decodeConfig([]byte(legacy + "commit_message:\n  detail: " + detail + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CommitMessage == nil || cfg.CommitMessage.Detail != detail {
				t.Fatalf("explicit detail not preserved: %+v", cfg.CommitMessage)
			}
			want := detail
			if want == "" {
				want = "concise"
			}
			if got := cfg.CommitMessageDetail(); got != want {
				t.Fatalf("effective detail = %q, want %q", got, want)
			}
			if contract.DigestApprovedPolicy("0123456789abcdef0123456789abcdef01234567", cfg) == legacyDigest {
				t.Fatal("explicit commit_message did not affect policy digest")
			}
		})
	}
	for _, detail := range []string{"verbose", "Concise", "super-detailed"} {
		t.Run("invalid "+detail, func(t *testing.T) {
			cfg, err := decodeConfig([]byte(legacy + "commit_message:\n  detail: " + detail + "\n"))
			if err == nil || cfg != nil || !strings.Contains(err.Error(), "commit_message.detail") {
				t.Fatalf("invalid detail accepted or unclear error: cfg=%+v err=%v", cfg, err)
			}
		})
	}
}

func TestValidationPolicyCannotSilentlyDisableChecks(t *testing.T) {
	for name, data := range map[string]string{
		"empty":           "required_checks: []\nprotected_paths: []\n",
		"empty command":   "required_checks: [{name: test, command: '', timeout: 1m}]\nprotected_paths: ['.swarm/**']\n",
		"zero timeout":    "required_checks: [{name: test, command: echo test, timeout: 0s}]\nprotected_paths: ['.swarm/**']\n",
		"duplicate":       "required_checks: [{name: test, command: echo test, timeout: 1m}, {name: test, command: echo duplicate, timeout: 1m}]\nprotected_paths: ['.swarm/**']\n",
		"unknown key":     "required_checks: [{name: test, command: echo test, timeout: 1m}]\nprotected_paths: ['.swarm/**']\nignore_errors: true\n",
		"invalid tier":    "required_checks: [{name: test, command: echo test, timeout: 1m, tier: never}]\nprotected_paths: ['.swarm/**']\n",
		"invalid scope":   "required_checks: [{name: test, command: echo test, timeout: 1m, scope: none}]\nprotected_paths: ['.swarm/**']\n",
		"paths empty":     "required_checks: [{name: test, command: echo test, timeout: 1m, scope: paths}]\nprotected_paths: ['.swarm/**']\n",
		"paths unscoped":  "required_checks: [{name: test, command: echo test, timeout: 1m, paths: ['**/*.go']}]\nprotected_paths: ['.swarm/**']\n",
		"paths traversal": "required_checks: [{name: test, command: echo test, timeout: 1m, scope: paths, paths: ['../outside']}]\nprotected_paths: ['.swarm/**']\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeValidationSpec([]byte(data)); err == nil {
				t.Fatal("unsafe validation policy accepted")
			}
		})
	}
}

func TestApprovedPolicyIgnoresCandidateChanges(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := gitfixture.Command(t, "", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	git("config", "user.name", "Harness Test")
	git("config", "user.email", "test@example.invalid")
	configPath := filepath.Join(root, ".swarm", "config.yaml")
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	detailed := strings.Replace(string(configData), "detail: concise", "detail: detailed", 1)
	detailed = strings.Replace(detailed, "tracker: github", "tracker: local", 1)
	if detailed == string(configData) {
		t.Fatal("generated config missing concise detail")
	}
	if err := os.WriteFile(configPath, []byte(detailed), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "approved policy")
	base := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(root, ".swarm", "config.yaml"), []byte("security: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(root); err == nil {
		t.Fatal("candidate malformed policy accepted")
	}
	cfg, err := LoadConfigAt(root, base)
	if err != nil {
		t.Fatal(err)
	}
	if configured, err := contract.ResolveTracker(cfg); err != nil || configured != "local" {
		t.Fatalf("approved tracker: %s %v", configured, err)
	}
	if !cfg.Security.RequireReadyLabel {
		t.Fatal("approved readiness policy weakened by candidate")
	}
	if cfg.CommitMessage == nil || cfg.CommitMessage.Detail != "detailed" || cfg.CommitMessageDetail() != "detailed" {
		t.Fatalf("approved detailed commit message policy lost: %+v", cfg.CommitMessage)
	}
	if _, err := LoadConfigAt(root, "HEAD"); err == nil {
		t.Fatal("mutable base accepted")
	}
}

func TestInitPreservesExistingPolicyAndRejectsMutablePins(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".swarm", "config.yaml")
	generated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	custom := []byte(strings.NewReplacer(
		"default_agent: codex", "# Maintainer policy\ndefault_agent: custom\nroles:\n  tester: custom",
		"duration: 4h", "duration: 7h",
		"\nagents:\n", "\nagents:\n  custom:\n    harness: codex\n    binary: codex\n    effort: medium\n",
	).Replace(string(generated)))
	if _, err := decodeConfig(custom); err != nil {
		t.Fatalf("customized fixture is invalid: %v", err)
	}
	if err := os.WriteFile(path, custom, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(custom) {
		t.Fatalf("init overwrote policy: %q, %v", got, err)
	}
	for _, version := range []string{"main", "latest", "v0.1.0", "v0.2.0", "v0.3.0", "v0.5.99", "v1.2.3;echo injected", "v0.6.0+dirty", "v0.6.0-", "v18446744073709551616.0.0", "v0.18446744073709551616.0", "v0.6.18446744073709551616", strings.Repeat("A", 40)} {
		root := t.TempDir()
		if _, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: version}); err == nil {
			t.Fatalf("unsafe/incompatible pin %q accepted", version)
		}
		if fileExists(filepath.Join(root, ".swarm", "config.yaml")) || fileExists(filepath.Join(root, ".github", "workflows", "swarm-validate.yml")) {
			t.Fatalf("invalid pin %q wrote scaffold files", version)
		}
	}
}

func TestValidateSwarmVersionPin(t *testing.T) {
	for _, version := range []string{"v0.6.0", "v0.6.0-rc.1", "v0.6.1", "v1.0.0", "v18446744073709551615.0.0", strings.Repeat("a", 40)} {
		if err := ValidateSwarmVersionPin(version); err != nil {
			t.Errorf("compatible pin %q rejected: %v", version, err)
		}
	}
	for _, version := range []string{"", "v0.5.999", "v0.5.9-rc.1", "v0.6", "v0.6.0+build", "v0.6.0-rc+build", strings.Repeat("A", 40), "v18446744073709551616.0.0", "v1.18446744073709551616.0", "v1.0.18446744073709551616"} {
		if err := ValidateSwarmVersionPin(version); err == nil || err.Error() != "swarm version must be a resource-CLI-compatible immutable release tag (v0.6.0 or newer) or full commit SHA" {
			t.Errorf("invalid pin %q: error = %v", version, err)
		}
	}
}

func TestInitCompatiblePins(t *testing.T) {
	for _, version := range []string{"v0.6.0", "v0.6.0-rc.1", "v1.0.0", strings.Repeat("a", 40)} {
		root := t.TempDir()
		if _, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: version}); err != nil {
			t.Fatalf("compatible pin %q rejected: %v", version, err)
		}
	}
}

func TestInitWorkflowUsesNewRepositoryCurrentBranch(t *testing.T) {
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		out, err := gitfixture.Command(t, "", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-b", "trunk")
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/consumer\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: "v0.6.0"}); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "swarm-validate.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			Push struct {
				Branches []string `yaml:"branches"`
			} `yaml:"push"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if got := workflow.On.Push.Branches; len(got) != 1 || got[0] != "trunk" {
		t.Fatalf("push branches = %q, want [trunk]", got)
	}
}

func TestWorkflowDefaultBranchPrefersOriginSymbolicRef(t *testing.T) {
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		out, err := gitfixture.Command(t, "", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-b", "fallback")
	runGit("remote", "add", "origin", "https://example.invalid/consumer.git")
	runGit("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")

	branch, warning := workflowDefaultBranch(root)
	if warning != "" {
		t.Fatalf("unexpected warning: %s", warning)
	}
	if branch != "trunk" {
		t.Fatalf("default branch = %q, want trunk", branch)
	}
}

func TestInitScaffoldsGoalsSkillsIssueFormsAndCustomTemplateDir(t *testing.T) {
	root := t.TempDir()
	customDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(customDir, "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "org-custom.yml"), []byte("name: Custom Org Form\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "rules", "security.md"), []byte("# Security Rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-populate a custom issue form to verify non-force InitRepository preserves it
	issueTmplDir := filepath.Join(root, ".github", "ISSUE_TEMPLATE")
	if err := os.MkdirAll(issueTmplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customFormPath := filepath.Join(issueTmplDir, "swarm-community.yml")
	if err := os.WriteFile(customFormPath, []byte("name: Custom Community Form\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := InitRepository(InitOptions{RepoRoot: root, TemplateDir: customDir}); err != nil {
		t.Fatal(err)
	}

	preserved, err := os.ReadFile(customFormPath)
	if err != nil || string(preserved) != "name: Custom Community Form\n" {
		t.Fatalf("expected existing custom form to be preserved without --force, got %q (%v)", string(preserved), err)
	}

	// Re-run with Force: true to write the built-in swarm-community.yml
	if _, err := InitRepository(InitOptions{RepoRoot: root, TemplateDir: customDir, Force: true}); err != nil {
		t.Fatal(err)
	}

	expectedFiles := []string{
		"AGENTS.md",
		".swarm/goals.md",
		".swarm/SKILLS.md",
		".swarm/rules/default.md",
		".swarm/rules/lessons.md",
		".swarm/rules/security.md",
		".swarm/skills/triage-and-plan.md",
		".github/ISSUE_TEMPLATE/swarm-workunit.yml",
		".github/ISSUE_TEMPLATE/swarm-community.yml",
		".github/ISSUE_TEMPLATE/swarm-feature.yml",
		".github/ISSUE_TEMPLATE/swarm-bugfix.yml",
		".github/ISSUE_TEMPLATE/swarm-refactor.yml",
		".github/ISSUE_TEMPLATE/org-custom.yml",
		".claude/commands/swarm-project-plan.md",
		".opencode/commands/swarm-project-plan.md",
		".claude/commands/swarm-onboard.md",
		".opencode/commands/swarm-onboard.md",
	}
	for _, rel := range expectedFiles {
		if !fileExists(filepath.Join(root, rel)) {
			t.Fatalf("expected %s to be created by InitRepository", rel)
		}
	}
	if fileExists(filepath.Join(root, ".github/ISSUE_TEMPLATE/config.yml")) {
		t.Fatal("init created the repository-wide issue chooser config")
	}

	commForm, err := os.ReadFile(filepath.Join(root, ".github/ISSUE_TEMPLATE/swarm-community.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(commForm), "name: Community report") || !strings.Contains(string(commForm), "swarm:community") || strings.Contains(string(commForm), "Acceptance Criteria") {
		t.Fatalf("unexpected swarm-community.yml content:\n%s", string(commForm))
	}

	wuForm, err := os.ReadFile(filepath.Join(root, ".github/ISSUE_TEMPLATE/swarm-workunit.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wuForm), "swarm:draft") || strings.Contains(string(wuForm), "swarm:ready") {
		t.Fatalf("expected swarm-workunit.yml to default to swarm:draft, got:\n%s", string(wuForm))
	}

}

func TestForkCoordinatorWorkflowScaffoldAndPolicyDigest(t *testing.T) {
	valid, err := embeddedTemplates.ReadFile("templates/swarm/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	baseCfg, err := decodeConfig(valid)
	if err != nil {
		t.Fatal(err)
	}
	if baseCfg.MaxActiveForkClaims() != 1 {
		t.Fatalf("MaxActiveForkClaims() default = %d, want 1", baseCfg.MaxActiveForkClaims())
	}
	// Omitting fork config keeps DigestApprovedPolicy unchanged.
	digestBefore := contract.DigestApprovedPolicy("0123456789abcdef0123456789abcdef01234567", baseCfg)
	if _, err := decodeConfig([]byte(string(valid) + "fork:\n  max_active_claims: 0\n")); err == nil {
		t.Fatal("expected non-positive fork.max_active_claims to fail decodeConfig")
	}
	withFork, err := decodeConfig([]byte(string(valid) + "fork:\n  max_active_claims: 2\n"))
	if err != nil || withFork.MaxActiveForkClaims() != 2 {
		t.Fatalf("decodeConfig with fork.max_active_claims=2 failed: %v (%+v)", err, withFork)
	}
	withNilFork := *withFork
	withNilFork.Fork = nil
	if got := contract.DigestApprovedPolicy("0123456789abcdef0123456789abcdef01234567", &withNilFork); got != digestBefore {
		t.Fatalf("DigestApprovedPolicy changed when Fork is nil: got %s, want %s", got, digestBefore)
	}

	// Default init does not create swarm-fork-coordinator.yml
	defaultRoot := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: defaultRoot}); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(defaultRoot, ".github", "workflows", "swarm-fork-coordinator.yml")) {
		t.Fatal("default InitRepository must not scaffold swarm-fork-coordinator.yml without --fork-coordinator")
	}

	// --fork-coordinator requires a resource-CLI-compatible --swarm-version pin.
	for _, badPin := range []string{"", "v0.2.0", "v0.3.0", "v0.5.0", "main"} {
		if _, err := InitRepository(InitOptions{RepoRoot: t.TempDir(), ForkCoordinator: true, SwarmVersion: badPin}); err == nil {
			t.Fatalf("expected ForkCoordinator with pin %q to fail", badPin)
		}
	}

	pin := "a1b2c3d4e5f60123456789abcdef0123456789ab"
	optInRoot := t.TempDir()
	if out, err := gitfixture.Command(t, "", "-C", optInRoot, "init", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: optInRoot, ForkCoordinator: true, SwarmVersion: pin}); err != nil {
		t.Fatalf("InitRepository(ForkCoordinator) error = %v", err)
	}
	coordPath := filepath.Join(optInRoot, ".github", "workflows", "swarm-fork-coordinator.yml")
	raw, err := os.ReadFile(coordPath)
	if err != nil {
		t.Fatalf("read generated swarm-fork-coordinator.yml: %v", err)
	}

	for name, load := range map[string]func() ([]byte, error){
		"generated": func() ([]byte, error) { return raw, nil },
		"template": func() ([]byte, error) {
			return embeddedTemplates.ReadFile("templates/github/workflows/swarm-fork-coordinator.yml")
		},
		"repository": func() ([]byte, error) { return os.ReadFile("../../.github/workflows/swarm-fork-coordinator.yml") },
	} {
		t.Run(name+" credential boundary", func(t *testing.T) {
			data, err := load()
			if err != nil {
				t.Fatal(err)
			}
			var workflow struct {
				Jobs map[string]struct {
					Env   map[string]string `yaml:"env"`
					Steps []struct {
						Run  string            `yaml:"run"`
						Env  map[string]string `yaml:"env"`
						With map[string]any    `yaml:"with"`
						Uses string            `yaml:"uses"`
					} `yaml:"steps"`
				} `yaml:"jobs"`
				Env map[string]string `yaml:"env"`
			}
			if err := yaml.Unmarshal(data, &workflow); err != nil {
				t.Fatal(err)
			}
			if workflow.Env["SWARM_GITHUB_FORK_READ_TOKEN"] != "" {
				t.Fatal("workflow credential exposure")
			}
			job := workflow.Jobs["coordinate"]
			if job.Env["SWARM_GITHUB_FORK_READ_TOKEN"] != "" {
				t.Fatal("job credential exposure")
			}
			count := 0
			for i, step := range job.Steps {
				if strings.Contains(step.Uses, "actions/checkout") && step.With["persist-credentials"] != false {
					t.Fatal("checkout persists credentials")
				}
				if step.Env["SWARM_GITHUB_FORK_READ_TOKEN"] != "" {
					count++
					if i == 0 || !strings.Contains(job.Steps[0].Run, "current_comment = fetch(") || !strings.Contains(job.Steps[0].Run, "current_issue = fetch(") || !strings.Contains(step.Run, "fork-coordinator --event") || step.Env["SWARM_GITHUB_TOKEN"] != "${{ secrets.GITHUB_TOKEN }}" {
						t.Fatal("read credential outside admitted execution")
					}
				}
			}
			if count != 1 {
				t.Fatalf("credential exposures=%d", count)
			}
		})
	}
	var parsed struct {
		On struct {
			IssueComment struct {
				Types []string `yaml:"types"`
			} `yaml:"issue_comment"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			If    string `yaml:"if"`
			Steps []struct {
				Uses string            `yaml:"uses"`
				With map[string]any    `yaml:"with"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal swarm-fork-coordinator.yml: %v", err)
	}
	if len(parsed.On.IssueComment.Types) != 1 || parsed.On.IssueComment.Types[0] != "created" {
		t.Fatalf("unexpected trigger types: %+v", parsed.On.IssueComment.Types)
	}
	if parsed.Permissions["contents"] != "write" || parsed.Permissions["issues"] != "write" {
		t.Fatalf("unexpected workflow permissions: %+v", parsed.Permissions)
	}
	job, ok := parsed.Jobs["coordinate"]
	if !ok || len(job.Steps) < 5 {
		t.Fatalf("missing coordinate job steps: %+v", parsed.Jobs)
	}
	if !strings.Contains(job.Steps[0].Run, "current_comment = fetch(") || !strings.Contains(job.Steps[0].Run, "current_issue = fetch(") {
		t.Fatal("API admission must run before checkout")
	}
	if job.Steps[1].With["persist-credentials"] != false {
		t.Fatalf("checkout step must set persist-credentials: false, got %+v", job.Steps[1].With)
	}
	for i, step := range job.Steps {
		value := step.Env["SWARM_GITHUB_FORK_READ_TOKEN"]
		if i == 4 {
			if value != "${{ secrets.SWARM_GITHUB_FORK_READ_TOKEN }}" {
				t.Fatal("missing execute-only read credential")
			}
		} else if value != "" {
			t.Fatal("read credential exposed before admission")
		}
	}
	if job.Steps[4].Env["SWARM_GITHUB_TOKEN"] != "${{ secrets.GITHUB_TOKEN }}" {
		t.Fatal("writer credential changed")
	}
	if job.Steps[3].Env["SWARM_VERSION"] != pin {
		t.Fatalf("install step SWARM_VERSION = %q, want %q", job.Steps[3].Env["SWARM_VERSION"], pin)
	}
	if !strings.Contains(job.Steps[4].Run, `fork-coordinator --event "$GITHUB_EVENT_PATH"`) {
		t.Fatalf("unexpected coordinator run command: %q", job.Steps[4].Run)
	}
}

func TestInitSharesRepositoryFilesWithoutTakingThemOver(t *testing.T) {
	root := t.TempDir()
	if out, err := gitfixture.Command(t, "", "-C", root, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	write := func(rel, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	ownAgents := "# Team agent guide\n\nRun make check before committing.\n"
	ownChooser := "blank_issues_enabled: false\n"
	ownWorkflow := "name: Team CI\non: [push]\njobs: {}\n"
	ownSwarmNamed := "name: Our own swarm-validate\non: [push]\njobs: {}\n"
	write("AGENTS.md", ownAgents)
	write(".github/ISSUE_TEMPLATE/config.yml", ownChooser)
	write(".github/workflows/ci.yml", ownWorkflow)
	write(".github/workflows/swarm-validate.yml", ownSwarmNamed)

	res, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: "v0.6.0"})
	if err != nil {
		t.Fatal(err)
	}
	agents := read("AGENTS.md")
	if !strings.HasPrefix(agents, ownAgents) || !strings.Contains(agents, harnessSectionStart) || !strings.Contains(agents, ".swarm/SKILLS.md") {
		t.Fatalf("AGENTS.md section not appended after the team's content:\n%s", agents)
	}
	if !slices.Contains(res.SectionFiles, "AGENTS.md") {
		t.Fatalf("section not reported: %+v", res)
	}
	if read(".github/ISSUE_TEMPLATE/config.yml") != ownChooser || read(".github/workflows/ci.yml") != ownWorkflow || read(".github/workflows/swarm-validate.yml") != ownSwarmNamed {
		t.Fatal("init changed repository-owned GitHub files")
	}
	if !slices.Contains(res.PreservedFiles, ".github/workflows/swarm-validate.yml") || slices.Contains(res.RemovedFiles, ".github/ISSUE_TEMPLATE/config.yml") {
		t.Fatalf("repository-owned files misreported: %+v", res)
	}

	// Rerunning is idempotent, and only the marked section is ever rewritten.
	if _, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: "v0.6.0"}); err != nil {
		t.Fatal(err)
	}
	if read("AGENTS.md") != agents {
		t.Fatal("rerun changed AGENTS.md")
	}
	stale := strings.Replace(agents, "for the issue and PR workflow", "for an outdated workflow", 1)
	write("AGENTS.md", stale+"\n## Added later by the team\n")
	if _, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: "v0.6.0"}); err != nil {
		t.Fatal(err)
	}
	if got := read("AGENTS.md"); got != agents+"\n## Added later by the team\n" {
		t.Fatalf("section refresh touched content outside the markers:\n%s", got)
	}
}

// snapshotTree maps every file under root, outside .git, to its content.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestInitDryRunReportsWithoutWriting(t *testing.T) {
	root := t.TempDir()
	if out, err := gitfixture.Command(t, "", "-C", root, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	write := func(rel, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ownAgents := "# Team agent guide\n\nRun make check before committing.\n"
	write("AGENTS.md", ownAgents)
	write(".github/ISSUE_TEMPLATE/swarm-bugfix.yml", "name: Our bug form\n")
	write(".github/ISSUE_TEMPLATE/config.yml", retiredFiles[".github/ISSUE_TEMPLATE/config.yml"][0])
	opts := InitOptions{RepoRoot: root, SwarmVersion: "v0.6.0"}

	assertDryRunMatches := func(step string) *InitResult {
		t.Helper()
		before := snapshotTree(t, root)
		dryOpts := opts
		dryOpts.DryRun = true
		preview, err := InitRepository(dryOpts)
		if err != nil {
			t.Fatal(err)
		}
		if after := snapshotTree(t, root); !maps.Equal(before, after) {
			t.Fatalf("%s: dry run changed the repository", step)
		}
		// The real run must do exactly what the preview reported.
		applied, err := InitRepository(opts)
		if err != nil {
			t.Fatal(err)
		}
		for name, pair := range map[string][2][]string{
			"created":    {preview.CreatedFiles, applied.CreatedFiles},
			"updated":    {preview.UpdatedFiles, applied.UpdatedFiles},
			"current":    {preview.CurrentFiles, applied.CurrentFiles},
			"customized": {preview.CustomizedFiles, applied.CustomizedFiles},
			"preserved":  {preview.PreservedFiles, applied.PreservedFiles},
			"sections":   {preview.SectionFiles, applied.SectionFiles},
			"removed":    {preview.RemovedFiles, applied.RemovedFiles},
		} {
			if !slices.Equal(pair[0], pair[1]) {
				t.Fatalf("%s: dry run %s %v, real run %v", step, name, pair[0], pair[1])
			}
		}
		if applied.Diffs != nil {
			t.Fatalf("%s: real run reported diffs", step)
		}
		return preview
	}

	// First onboarding: a section for the team's AGENTS.md, a kept form, a
	// retired file to remove, and diffs only for files that already exist.
	first := assertDryRunMatches("first run")
	if len(first.CreatedFiles) == 0 || !slices.Contains(first.SectionFiles, "AGENTS.md") || !slices.Contains(first.RemovedFiles, ".github/ISSUE_TEMPLATE/config.yml") {
		t.Fatalf("unexpected first preview: %+v", first)
	}
	agentsDiff := first.Diffs["AGENTS.md"]
	if !strings.Contains(agentsDiff, "+"+harnessSectionStart) || strings.Contains(agentsDiff, "\n-") {
		t.Fatalf("AGENTS.md diff should only add the SwarmOS section:\n%s", agentsDiff)
	}
	if !strings.Contains(first.Diffs[".github/ISSUE_TEMPLATE/swarm-bugfix.yml"], "-name: Our bug form") {
		t.Fatalf("preserved file diff missing: %q", first.Diffs[".github/ISSUE_TEMPLATE/swarm-bugfix.yml"])
	}
	for _, rel := range first.CreatedFiles {
		if _, ok := first.Diffs[rel]; ok {
			t.Fatalf("new file %s should not get a diff", rel)
		}
	}

	// Upgrade preview: a customized file is kept and its diff shows what this
	// version would bring.
	write(".swarm/goals.md", "# Our goals\n")
	upgrade := assertDryRunMatches("upgrade")
	if !slices.Equal(upgrade.CustomizedFiles, []string{".swarm/goals.md"}) {
		t.Fatalf("customized files: %v", upgrade.CustomizedFiles)
	}
	if diff := upgrade.Diffs[".swarm/goals.md"]; !strings.HasPrefix(diff, "--- a/.swarm/goals.md\n+++ b/.swarm/goals.md\n@@ ") || !strings.Contains(diff, "-# Our goals\n") {
		t.Fatalf("customized diff:\n%s", diff)
	}
}

func TestUnifiedDiff(t *testing.T) {
	before := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\n"
	after := "a\nB\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nm\n"
	want := "--- a/x\n+++ b/x\n" +
		"@@ -1,5 +1,5 @@\n a\n-b\n+B\n c\n d\n e\n" +
		"@@ -10,3 +10,4 @@\n j\n k\n l\n+m\n"
	if got := unifiedDiff("x", []byte(before), []byte(after)); got != want {
		t.Fatalf("diff mismatch:\n%s\nwant:\n%s", got, want)
	}
	if got := unifiedDiff("x", nil, []byte("one\n")); got != "--- a/x\n+++ b/x\n@@ -0,0 +1 @@\n+one\n" {
		t.Fatalf("diff from empty:\n%s", got)
	}
	big := func(prefix string) []byte {
		var b strings.Builder
		for i := range 2100 {
			fmt.Fprintf(&b, "%s%d\n", prefix, i)
		}
		return []byte(b.String())
	}
	if got := unifiedDiff("x", big("old"), big("new")); !strings.Contains(got, "too large to diff") {
		t.Fatalf("oversized diff should be summarized, got %d bytes", len(got))
	}
	if got := unifiedDiff("x", big("same"), append(big("same"), "tail\n"...)); !strings.HasSuffix(got, "+tail\n") {
		t.Fatalf("shared lines should be trimmed before the size check:\n%s", got)
	}
}

func TestOnboardingGuideIsAPlainPrompt(t *testing.T) {
	guide, err := OnboardingGuide()
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(guide, "---") || strings.Contains(guide, "description:") || !strings.Contains(guide, "swarm repo init --dry-run --json") {
		t.Fatalf("guide should be the command body without front matter:\n%s", guide)
	}
	if got := stripFrontMatter("---\r\ndescription: x\r\n---\r\n\r\nBody\r\n"); got != "Body\n" {
		t.Fatalf("CRLF front matter not stripped: %q", got)
	}
}

func TestInitRemovesRetiredFilesOnlyWhenUntouched(t *testing.T) {
	for name, edited := range map[string]bool{"untouched": false, "edited": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			chooser := filepath.Join(root, ".github", "ISSUE_TEMPLATE", "config.yml")
			if err := os.MkdirAll(filepath.Dir(chooser), 0o755); err != nil {
				t.Fatal(err)
			}
			body := retiredFiles[".github/ISSUE_TEMPLATE/config.yml"][0]
			if edited {
				body += "  - name: Team support\n    url: https://example.invalid\n    about: Ask us\n"
			}
			if err := os.WriteFile(chooser, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			res, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: "v0.6.0"})
			if err != nil {
				t.Fatal(err)
			}
			if fileExists(chooser) == !edited || slices.Contains(res.RemovedFiles, ".github/ISSUE_TEMPLATE/config.yml") == edited {
				t.Fatalf("retired config.yml handling (edited=%t): exists=%t removed=%v", edited, fileExists(chooser), res.RemovedFiles)
			}
		})
	}
}

func TestInitNamesProjectAfterOriginRepository(t *testing.T) {
	root := filepath.Join(t.TempDir(), "local-clone-name")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"remote", "add", "origin", "https://github.com/octo/widgets.git"}} {
		if out, err := gitfixture.Command(t, "", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	project, err := os.ReadFile(filepath.Join(root, ".swarm", "project.md"))
	if err != nil || !strings.HasPrefix(string(project), "# Project: widgets\n") {
		t.Fatalf("project.md = %q, %v", project, err)
	}
}

func TestValidateWorkflowUsesMergeParentAsPullRequestBase(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	raw, err := embeddedTemplates.ReadFile("templates/github/workflows/swarm-validate.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	script := ""
	for _, step := range workflow.Jobs["validate"].Steps {
		if step.Name == "Validate against trusted base" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("trusted-base step not found")
	}

	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := gitfixture.Command(t, "", append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "base when the PR opened")
	staleBase := git("rev-parse", "HEAD")
	git("checkout", "-q", "-b", "pr")
	git("commit", "-q", "--allow-empty", "-m", "PR change")
	git("checkout", "-q", "main")
	git("commit", "-q", "--allow-empty", "-m", "maintainer updates a protected workflow")
	currentTip := git("rev-parse", "HEAD")
	git("merge", "-q", "--no-ff", "-m", "GitHub merge commit", "pr")

	runnerTemp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(runnerTemp, "swarm-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\necho \"$@\" > \"$RUNNER_TEMP/args\"\n"
	if err := testutil.WriteExecutable(filepath.Join(runnerTemp, "swarm-bin", "swarm"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	merged := git("rev-parse", "HEAD")
	summary := filepath.Join(runnerTemp, "summary.md")
	for event, want := range map[string]string{"pull_request": currentTip, "push": merged} {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "RUNNER_TEMP="+runnerTemp, "BASE_SHA="+staleBase, "EVENT_NAME="+event, "GITHUB_STEP_SUMMARY="+summary)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s step failed: %v (%s)", event, err, out)
		}
		args, err := os.ReadFile(filepath.Join(runnerTemp, "args"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(args)); got != "repo validate --base "+want+" --protected-paths enforce" {
			t.Fatalf("%s validated against %q, want base %s", event, got, want)
		}
	}
	if data, err := os.ReadFile(summary); err != nil || !strings.Contains(string(data), "### SwarmOS validation") {
		t.Fatalf("job summary not written: %q %v", data, err)
	}

	// A grant recorded by the grant step is handed to the validator to re-check.
	grant := filepath.Join(runnerTemp, "swarm-harness-grant.json")
	if err := os.WriteFile(grant, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	granted := exec.Command("bash", "-e", "-c", script)
	granted.Dir = repo
	granted.Env = append(os.Environ(), "RUNNER_TEMP="+runnerTemp, "BASE_SHA="+staleBase, "EVENT_NAME=pull_request", "GITHUB_STEP_SUMMARY="+summary)
	if out, err := granted.CombinedOutput(); err != nil {
		t.Fatalf("granted step failed: %v (%s)", err, out)
	}
	if args, _ := os.ReadFile(filepath.Join(runnerTemp, "args")); strings.TrimSpace(string(args)) != "repo validate --base "+currentTip+" --protected-paths enforce --grant-file "+grant {
		t.Fatalf("grant file not passed: %q", args)
	}
	if err := os.Remove(grant); err != nil {
		t.Fatal(err)
	}

	// A failing validator fails the step, and the maintainer mode is passed through.
	failing := "#!/bin/sh\necho \"$@\" > \"$RUNNER_TEMP/args\"\necho 'FAIL ok'\nexit 3\n"
	if err := testutil.WriteExecutable(filepath.Join(runnerTemp, "swarm-bin", "swarm"), []byte(failing), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "RUNNER_TEMP="+runnerTemp, "BASE_SHA="+staleBase, "EVENT_NAME=pull_request", "PROTECTED_MODE=report", "GITHUB_STEP_SUMMARY="+summary)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "FAIL ok") {
		t.Fatalf("failing validation must fail the step and show its output: %v (%s)", err, out)
	}
	if args, _ := os.ReadFile(filepath.Join(runnerTemp, "args")); !strings.HasSuffix(strings.TrimSpace(string(args)), "--protected-paths report") {
		t.Fatalf("maintainer mode not passed: %q", args)
	}
}

func TestValidateWorkflowReportsProtectedChangesOnlyForMaintainerBranches(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	raw, err := embeddedTemplates.ReadFile("templates/github/workflows/swarm-validate.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	script := ""
	for _, step := range workflow.Jobs["validate"].Steps {
		if step.Name == "Decide protected-path handling" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("protected-path step not found")
	}
	bin := t.TempDir()
	// The fake gh answers with the permission named in FAKE_PERMISSION, or fails.
	gh := "#!/bin/sh\n[ -n \"$FAKE_PERMISSION\" ] || exit 1\necho \"$FAKE_PERMISSION\"\n"
	if err := testutil.WriteExecutable(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, ref, headRepo, permission, want, issue string
	}{
		{"maintainer branch", "docs/scope", "octo/widgets", "write", "report", ""},
		{"admin branch", "fix/thing", "octo/widgets", "admin", "report", ""},
		{"agent branch", "swarm/issue-7-x", "octo/widgets", "admin", "enforce", "7"},
		{"agent fork head", "swarm/issue-7-x", "someone/widgets", "admin", "enforce", ""},
		{"agent branch without issue", "swarm/issue-x", "octo/widgets", "admin", "enforce", ""},
		{"agent branch with malformed issue", "swarm/issue-7a-x", "octo/widgets", "admin", "enforce", ""},
		{"agent PR branch", "swarm/pr-12", "octo/widgets", "admin", "enforce", ""},
		{"read-only author", "docs/scope", "octo/widgets", "read", "enforce", ""},
		{"fork head", "docs/scope", "someone/widgets", "write", "enforce", ""},
		{"permission lookup fails", "docs/scope", "octo/widgets", "", "enforce", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			cmd := exec.Command("bash", "-e", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_OUTPUT="+output,
				"REPO=octo/widgets", "AUTHOR=maintainer", "HEAD_REF="+tc.ref, "HEAD_REPO="+tc.headRepo, "FAKE_PERMISSION="+tc.permission)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("step failed: %v (%s)", err, out)
			}
			if data, err := os.ReadFile(output); err != nil || strings.TrimSpace(string(data)) != "mode="+tc.want+"\nissue="+tc.issue {
				t.Fatalf("output = %q (%v), want mode=%s issue=%s", data, err, tc.want, tc.issue)
			}
		})
	}
}

type workflowStep struct {
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
}

// validateWorkflowCopies returns the policy steps of the shipped template and
// of this repository's own CI, which must apply the same protected-path rules.
func validateWorkflowCopies(t *testing.T) map[string][]workflowStep {
	t.Helper()
	template, err := embeddedTemplates.ReadFile("templates/github/workflows/swarm-validate.yml")
	if err != nil {
		t.Fatal(err)
	}
	own, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "swarm-validate.yml"))
	if err != nil {
		t.Fatal(err)
	}
	copies := map[string][]workflowStep{}
	for _, c := range []struct {
		name, job string
		raw       []byte
	}{{"template", "validate", template}, {"repository", "policy-shard", own}} {
		var workflow struct {
			Jobs map[string]struct {
				Steps []workflowStep `yaml:"steps"`
			} `yaml:"jobs"`
		}
		// Windows checkouts may convert workflow files to CRLF.
		if err := yaml.Unmarshal([]byte(strings.ReplaceAll(string(c.raw), "\r\n", "\n")), &workflow); err != nil {
			t.Fatal(err)
		}
		steps := workflow.Jobs[c.job].Steps
		if len(steps) == 0 {
			t.Fatalf("%s job %s has no steps", c.name, c.job)
		}
		copies[c.name] = steps
	}
	return copies
}

func findWorkflowStep(t *testing.T, steps []workflowStep, name string) workflowStep {
	t.Helper()
	for _, step := range steps {
		if step.Name == name {
			return step
		}
	}
	t.Fatalf("step %q not found", name)
	return workflowStep{}
}

const workflowGrantArgs = `set --
if [ -f "$RUNNER_TEMP/swarm-harness-grant.json" ]; then
  set -- --grant-file "$RUNNER_TEMP/swarm-harness-grant.json"
fi
`

func TestValidateWorkflowCopiesStayInSync(t *testing.T) {
	copies := validateWorkflowCopies(t)
	template, own := copies["template"], copies["repository"]
	for _, name := range []string{"Decide protected-path handling", "Verify approved harness grant"} {
		if a, b := findWorkflowStep(t, template, name), findWorkflowStep(t, own, name); !reflect.DeepEqual(a, b) {
			t.Fatalf("%q differs between the template and .github/workflows/swarm-validate.yml:\n%+v\n%+v", name, a, b)
		}
	}
	for name, steps := range copies {
		run := findWorkflowStep(t, steps, "Validate against trusted base").Run
		if !strings.Contains(run, workflowGrantArgs) || !strings.Contains(run, `--protected-paths "${PROTECTED_MODE:-enforce}" "$@"`) && !strings.Contains(run, `--protected-paths "$PROTECTED_MODE" "$@"`) {
			t.Fatalf("%s validate step does not pass the verified grant file:\n%s", name, run)
		}
		order := map[string]int{}
		for i, step := range steps {
			order[step.Name] = i
		}
		if !(order["Decide protected-path handling"] < order["Verify approved harness grant"] && order["Verify approved harness grant"] < order["Validate against trusted base"]) {
			t.Fatalf("%s policy steps out of order: %v", name, order)
		}
	}
}

// Candidate code runs only in the validate step (and runtime setup before it),
// so no token may reach those steps.
func TestValidateWorkflowGrantStepIsolation(t *testing.T) {
	for name, steps := range validateWorkflowCopies(t) {
		var holders []string
		validateIndex, grantIndex := -1, -1
		for i, step := range steps {
			for key, value := range step.Env {
				if strings.Contains(key, "TOKEN") || strings.Contains(value, "github.token") || strings.Contains(value, "secrets.") {
					holders = append(holders, step.Name)
					break
				}
			}
			switch step.Name {
			case "Validate against trusted base":
				validateIndex = i
			case "Verify approved harness grant":
				grantIndex = i
			}
		}
		if want := []string{"Decide protected-path handling", "Verify approved harness grant"}; !slices.Equal(holders, want) {
			t.Fatalf("%s token-holding steps = %q, want %q", name, holders, want)
		}
		// Only the trusted validator runs in the grant step.
		grant := steps[grantIndex]
		if grant.If != "steps.protected.outputs.issue != ''" || !strings.Contains(grant.Run, "--grant-only") {
			t.Fatalf("%s grant step is not gated on the linked issue or runs checks:\n%+v", name, grant)
		}
		for _, step := range steps[grantIndex+1 : validateIndex] {
			if step.Name == "Decide protected-path handling" {
				t.Fatalf("%s decides protected paths after candidate setup", name)
			}
		}
		for _, step := range steps[:grantIndex] {
			if strings.Contains(step.Run, "npm") || strings.Contains(step.Run, "pip install") {
				t.Fatalf("%s runs dependency installs before a token-holding step: %q", name, step.Name)
			}
		}
	}
	// Generated workflows place runtime setup, which may run candidate code,
	// after every token-holding step.
	raw, err := embeddedTemplates.ReadFile("templates/github/workflows/swarm-validate.yml")
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if setup, grant := strings.Index(body, "# PROJECT_RUNTIME_SETUP"), strings.Index(body, "name: Verify approved harness grant"); setup < grant || grant < 0 {
		t.Fatal("runtime setup placeholder precedes the token-holding grant step")
	}
}

func TestValidateWorkflowGrantStepRunsOnlyGrantVerification(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	script := findWorkflowStep(t, validateWorkflowCopies(t)["template"], "Verify approved harness grant").Run
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := gitfixture.Command(t, "", append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "base")
	git("checkout", "-q", "-b", "pr")
	git("commit", "-q", "--allow-empty", "-m", "PR change")
	git("checkout", "-q", "main")
	git("commit", "-q", "--allow-empty", "-m", "newer main")
	base := git("rev-parse", "HEAD")
	git("merge", "-q", "--no-ff", "-m", "GitHub merge commit", "pr")
	runnerTemp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(runnerTemp, "swarm-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(runnerTemp, "swarm-harness-grant.json")
	run := func(help string) string {
		t.Helper()
		stub := "#!/bin/sh\ncase \"$*\" in *--help*) echo '" + help + "'; exit 0 ;; esac\necho \"$@\" > \"$RUNNER_TEMP/args\"\n"
		if err := testutil.WriteExecutable(filepath.Join(runnerTemp, "swarm-bin", "swarm"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(runnerTemp, "args"))
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "RUNNER_TEMP="+runnerTemp, "LINKED_ISSUE=7", "PR_NUMBER=12")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("grant step failed: %v (%s)", err, out)
		}
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Fatal("grant step kept a stale grant file")
		}
		args, _ := os.ReadFile(filepath.Join(runnerTemp, "args"))
		return strings.TrimSpace(string(args))
	}
	if got := run("--protected-paths"); got != "" {
		t.Fatalf("old validator was asked for a grant: %q", got)
	}
	want := "repo validate --base " + base + " --issue 7 --pr 12 --grant-only --grant-file " + stale
	if got := run("--grant-only"); got != want {
		t.Fatalf("grant args = %q, want %q", got, want)
	}
}

func TestDoctorSandboxSelection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	marker := filepath.Join(dir, "executed")
	for _, bin := range []string{"bwrap", "sandbox-exec", "docker", "podman"} {
		if err := testutil.WriteExecutable(filepath.Join(dir, bin+suffix), []byte(fmt.Sprintf("#!/bin/sh\nprintf executed > %q\n", marker)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, mode, backend, cli, image, agentCLI, agentImage string
		reviewer                                              bool
		want                                                  string
	}{
		{"default OCI", "", "oci", "", "image", "", "", false, "docker"},
		{"podman OCI", "", "oci", "podman", "image", "", "", false, "podman"},
		{"reviewer override", "", "oci", "docker", "", "podman", "agent-image", true, "podman"},
		{"default agent override", "", "oci", "docker", "image", "podman", "", false, "podman"},
		{"trusted container", "trusted-local", "", "", "", "podman", "image", false, "podman"},
		{"missing image", "", "oci", "podman", "", "", "", false, "WARN"},
		{"missing selected CLI", "trusted-local", "", "", "", "absent", "image", false, "WARN"},
		{"native", "", "native", "", "", "codex-native", "", false, "native"},
		{"invalid execution", "", "invalid", "", "", "", "", false, "WARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &contract.SwarmConfig{DefaultAgent: "default"}
			cfg.Execution = contract.ExecutionConfig{Mode: tc.mode, Backend: tc.backend, ContainerRuntime: tc.cli, ContainerImage: tc.image}
			// Derive the agent map type from the existing config fixture.
			template, err := embeddedTemplates.ReadFile("templates/swarm/config.yaml")
			if err != nil {
				t.Fatal(err)
			}
			base, err := decodeConfig(template)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Agents = base.Agents
			ac := cfg.Agents["codex"]
			ac.Sandbox = "container"
			ac.ContainerRuntime = tc.agentCLI
			ac.ContainerImage = tc.agentImage
			cfg.Agents["default"] = ac
			if tc.reviewer {
				cfg.Roles = map[string]string{"reviewer": "review"}
				cfg.Agents["review"] = ac
				other := ac
				other.ContainerRuntime = "absent"
				cfg.Agents["default"] = other
			}
			check := doctorSandboxCheck(cfg)
			want := tc.want
			if want == "native" {
				switch runtime.GOOS {
				case "linux":
					want = "bwrap"
				case "darwin":
					want = "sandbox-exec"
				default:
					want = "WARN"
				}
			}
			if want == "WARN" {
				if check.Status != "WARN" || !strings.Contains(check.Detail, "configure") {
					t.Fatalf("%+v", check)
				}
			} else if check.Status != "OK" || !strings.Contains(check.Detail, filepath.Join(dir, want+suffix)) {
				t.Fatalf("%+v", check)
			}
		})
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("runtime fixture executed")
	}
}

func TestRunDoctorSandboxReadiness(t *testing.T) {
	t.Setenv("SWARM_GITHUB_TOKEN_COMMAND", "")
	t.Setenv("SWARM_GITHUB_TOKEN", "fixture")
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	native := "bwrap"
	guidance := "Bubblewrap"
	if runtime.GOOS == "darwin" {
		native = "sandbox-exec"
		guidance = "sandbox-exec"
	}
	for _, available := range []bool{false, true} {
		if available {
			if err := testutil.WriteExecutable(filepath.Join(dir, native), []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		for _, config := range []string{"absent", "invalid", "valid"} {
			t.Run(fmt.Sprintf("%s/%v", config, available), func(t *testing.T) {
				root := t.TempDir()
				if config != "absent" {
					if err := os.MkdirAll(filepath.Join(root, ".swarm"), 0700); err != nil {
						t.Fatal(err)
					}
					data := []byte("invalid: [")
					if config == "valid" {
						var err error
						data, err = embeddedTemplates.ReadFile("templates/swarm/config.yaml")
						if err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(root, ".swarm/config.yaml"), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				count := 0
				configFail := false
				for _, check := range RunDoctor(root, false) {
					if check.Name == ".swarm/config.yaml" {
						configFail = check.Status == "FAIL"
					}
					if check.Category != "sandbox" {
						continue
					}
					count++
					if check.Name != "reviewer-runtime" {
						t.Fatalf("%+v", check)
					}
					if available && (runtime.GOOS == "linux" || runtime.GOOS == "darwin") {
						if check.Status != "OK" || !strings.Contains(check.Detail, filepath.Join(dir, native)) {
							t.Fatalf("%+v", check)
						}
					} else if check.Status != "WARN" || (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && !strings.Contains(check.Detail, guidance) {
						t.Fatalf("%+v", check)
					}
				}
				if count != 1 || configFail != (config != "valid") {
					t.Fatalf("count=%d configFail=%v", count, configFail)
				}
			})
		}
	}
}

func TestAgentTimeoutConfigAndDoctor(t *testing.T) {
	valid, err := embeddedTemplates.ReadFile("templates/swarm/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"agent_timeout: 0s", "agent_timeout: ''", "agent_timeout: wat", "role_timeouts: {developer: -2h}", "role_timeouts: {unknown: 1m}", "agent_timeout: [1m]"} {
		data := strings.Replace(string(valid), "execution:", "execution:\n  "+setting, 1)
		if _, err := decodeConfig([]byte(data)); err == nil || !strings.Contains(err.Error(), "execution") && !strings.Contains(err.Error(), "unmarshal") {
			t.Fatalf("%s: %v", setting, err)
		}
	}
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	data := strings.Replace(string(valid), "execution:", "execution:\n  agent_timeout: 90m\n  role_timeouts: {developer: 2h}", 1)
	if err := os.WriteFile(filepath.Join(root, ".swarm", "config.yaml"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	checks := RunDoctor(root, false)
	for _, role := range []string{"planner", "reviewer", "developer", "tester"} {
		found := false
		for _, check := range checks {
			if check.Name == role+" timeout" {
				found = true
				want := "1h30m0s"
				if role == "developer" {
					want = "2h0m0s"
				}
				if !strings.Contains(check.Detail, want) || !strings.Contains(check.Detail, "4h0m0s") || !strings.Contains(check.Detail, "approved-base") {
					t.Fatal(check)
				}
			}
		}
		if !found {
			t.Fatalf("missing timeout for %s", role)
		}
	}
}

func TestDeveloperSnapshotInstructions(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, ".swarm/prompts/developer.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"no Git metadata by design", "temporary repositories", "empty `.git` is not a reason to stop"} {
		if !strings.Contains(string(data), text) {
			t.Fatalf("missing snapshot instruction %q", text)
		}
	}
}

func TestShippedPRRevisionPrompts(t *testing.T) {
	for role, terms := range map[string][]string{
		"planner":   {"revision plan", "acceptance criterion", "finding/comment/check", "Do not restate"},
		"reviewer":  {"original approved plan", "configured gate", "untrusted"},
		"developer": {"already holds", "Change only", "Run developer-owned focused test plan commands", "coordinator owns the required policy run"},
	} {
		data, err := embeddedTemplates.ReadFile("templates/swarm/prompts/" + role + ".md")
		if err != nil {
			t.Fatal(err)
		}
		for _, term := range terms {
			if !strings.Contains(string(data), term) {
				t.Fatalf("%s lacks %q", role, term)
			}
		}
	}
}

func TestDeveloperChangelogInstructions(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, ".swarm/prompts/developer.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, term := range []string{"If the repository uses `changes/unreleased/`", "unique issue-based filename", "one `- ` bullet", "Leave `CHANGELOG.md` for maintainer releases"} {
		if !strings.Contains(string(data), term) {
			t.Fatalf("missing guidance %q", term)
		}
	}
}

func TestInitGoScaffoldChecksFormatting(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/fmtcheck\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	spec, err := LoadValidationSpec(root)
	if err != nil {
		t.Fatal(err)
	}
	commands := map[string]string{}
	for _, check := range spec.RequiredChecks {
		commands[check.Name] = check.Command
	}
	want := map[string]string{"fmt": GoFmtCheckCommand, "build": "go build ./...", "test": "go test ./...", "lint": "go vet ./..."}
	if !maps.Equal(commands, want) {
		t.Fatalf("Go required checks = %v; want %v", commands, want)
	}
	if _, err := exec.LookPath("gofmt"); err != nil {
		t.Skip("gofmt not installed")
	}
	run := func(path string) (string, error) {
		cmd := exec.Command("sh", "-c", commands["fmt"])
		cmd.Dir = root
		if path != "" {
			cmd.Env = append(os.Environ(), "PATH="+path)
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := run(""); err != nil {
		t.Fatalf("formatted tree failed fmt check: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "bad.go"), []byte("package main\nfunc  bad( ) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := run(""); err == nil || !strings.Contains(out, "bad.go") {
		t.Fatalf("unformatted tree passed fmt check or did not list it: %v (%s)", err, out)
	}
	if runtime.GOOS != "windows" {
		bin := t.TempDir()
		if err := testutil.WriteExecutable(filepath.Join(bin, "gofmt"), []byte("#!/bin/sh\necho broken >&2\nexit 2\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(root, "bad.go")); err != nil {
			t.Fatal(err)
		}
		if out, err := run(bin + string(os.PathListSeparator) + os.Getenv("PATH")); err == nil {
			t.Fatalf("failing gofmt passed fmt check: %s", out)
		}
	}
}

func TestInitNonGoScaffoldHasNoGoChecks(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Cargo.toml"), []byte("[package]\nname = \"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	spec, err := LoadValidationSpec(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range spec.RequiredChecks {
		if check.Name == "fmt" || strings.Contains(check.Command, "gofmt") || strings.HasPrefix(check.Command, "go ") {
			t.Fatalf("non-Go scaffold has Go check %+v", check)
		}
	}
}

func TestInitPreservesCustomizedRequiredChecks(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".swarm", "validation", "required-checks.yaml")
	custom := []byte("required_checks:\n  - name: build\n    command: go build ./...\n    timeout: 5m\nprotected_paths:\n  - .swarm/validation/**\n")
	if err := os.WriteFile(path, custom, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(custom) {
		t.Fatalf("init replaced customized required checks: %q, %v", got, err)
	}
}

func TestDeveloperRequiredCheckInstructions(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, ".swarm/prompts/developer.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"Run only developer-owned focused checks in `.swarm/active/TEST_PLAN.md`",
		"necessary targeted diagnostics for changed packages",
		"coordinator runs the complete trusted-base required policy once after agent roles finish",
		"coordinator-owned reference, not a per-role execution list",
		"Agent observations remain advisory and cannot satisfy claim-bound validation or publication",
		"Repeat commands only for relevant source changes, observed failures or an unresolved coverage concern",
		"on changed files and packages (for Go: `gofmt`, `go vet`, and `go tool staticcheck`)",
		"Fix lint and format findings",
		"rather than leaving them for CI",
	} {
		if !strings.Contains(string(data), text) {
			t.Fatalf("generated developer prompt lacks %q", text)
		}
	}
}

func TestPlannerSplitRecommendationInstructions(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".swarm", "prompts", "planner.md"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	for _, want := range []string{
		"total claim budget (lease.duration × (1 + max_renewals))",
		"one plan, implement, and validate cycle can finish within it",
		"\n   Split recommendation: required\n",
		"Immediately after it, list the proposed child WorkUnits",
		"`### <title>`, an **Objective**, and **Acceptance Criteria**",
		"Omit the line entirely for a normal plan",
		"a maintainer decides whether to decompose",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("planner prompt missing %q", want)
		}
	}
}

func TestValidationRepairLimitConfig(t *testing.T) {
	valid, err := embeddedTemplates.ReadFile("templates/swarm/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, line string
		want       int
	}{
		{name: "omitted", want: 1},
		{name: "zero disables", line: "\n  validation_repair_limit: 0", want: 0},
		{name: "positive", line: "\n  validation_repair_limit: 3", want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := decodeConfig([]byte(strings.Replace(string(valid), "max_renewals: 3", "max_renewals: 3"+tc.line, 1)))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Lease.ValidationRepairAttempts(); got != tc.want {
				t.Fatalf("validation repair attempts = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestBrowserProfileApprovedBase(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			root := t.TempDir()
			if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
				t.Fatal(err)
			}
			git := func(args ...string) string {
				t.Helper()
				out, err := gitfixture.Command(t, root, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			git("init", "-b", "main")
			git("config", "user.name", "Test")
			git("config", "user.email", "test@example.invalid")
			path := filepath.Join(root, ".swarm/config.yaml")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			approved := strings.Replace(string(raw), "execution:", fmt.Sprintf("execution:\n  browser_profile: %v", enabled), 1)
			if approved == string(raw) {
				t.Fatal("missing execution section")
			}
			if err := os.WriteFile(path, []byte(approved), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("commit", "-m", "approved policy")
			base := git("rev-parse", "HEAD")
			candidate := strings.Replace(approved, fmt.Sprintf("browser_profile: %v", enabled), fmt.Sprintf("browser_profile: %v", !enabled), 1)
			if err := os.WriteFile(path, []byte(candidate), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfigAt(root, base)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Execution.BrowserProfile != enabled {
				t.Fatal("candidate changed approved browser policy")
			}
			local, err := LoadConfig(root)
			if err != nil {
				t.Fatal(err)
			}
			if local.Execution.BrowserProfile == enabled {
				t.Fatal("candidate mutation not exercised")
			}
		})
	}
}

func TestTrackerConfigTypes(t *testing.T) {
	for _, value := range []string{"github", "local", "other", "2", "true", "null", "[]", "{}", "''"} {
		t.Run(value, func(t *testing.T) {
			root := t.TempDir()
			if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, ".swarm", "config.yaml")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data = []byte(strings.Replace(string(data), "tracker: github", "tracker: "+value, 1))
			if err := os.WriteFile(path, data, 0644); err != nil {
				t.Fatal(err)
			}
			_, err = LoadConfig(root)
			valid := value == "github" || value == "local"
			if (err == nil) != valid {
				t.Fatalf("tracker %s: %v", value, err)
			}
		})
	}
}

func TestConfiguredTrackerMissingAndDanglingConfig(t *testing.T) {
	root := t.TempDir()
	if value, err := ConfiguredTracker(root); err != nil || value != "github" {
		t.Fatalf("bootstrap: %s %v", value, err)
	}
	if err := os.Mkdir(filepath.Join(root, ".swarm"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".swarm", "config.yaml")
	if err := os.Symlink(filepath.Join(root, "absent.yaml"), path); err != nil {
		t.Skip(err)
	}
	if _, err := ConfiguredTracker(root); err == nil || !strings.Contains(err.Error(), ".swarm/config.yaml") {
		t.Fatalf("dangling config: %v", err)
	}
}

func TestTrackerConfigMergedTypes(t *testing.T) {
	for _, value := range []string{"github", "local", "unknown", "null", "true", "2", "[]"} {
		data := []byte("defaults: &defaults\n  tracker: " + value + "\n<<: *defaults\n")
		err := validateTrackerYAML(data)
		if (err == nil) != (value == "github" || value == "local") {
			t.Fatalf("merged tracker %s: %v", value, err)
		}
	}
	if err := validateTrackerYAML([]byte("tracker: github\n---\ntracker: unknown\n")); err == nil {
		t.Fatal("accepted multiple configuration documents")
	}
}

func TestPlannerWorkUnitCorrectionInstructions(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".swarm", "prompts", "planner.md"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	for _, want := range []string{"WorkUnit correction: required", "initial plan", "conflicting criteria with path:line evidence", "Still write TEST_PLAN.md mapping every acceptance criterion, including blocked coverage", "open review finding cannot be closed without changing the WorkUnit", "never approves a plan, edits the WorkUnit, resets or spends plan-review retries, or satisfies any gate"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("planner prompt missing %q", want)
		}
	}
}

func TestArchiveWorkflowScaffoldAndManagedUpgrade(t *testing.T) {
	root := t.TempDir()
	init := func(pin string, archive, force, dry bool) *InitResult {
		t.Helper()
		r, err := InitRepository(InitOptions{RepoRoot: root, SwarmVersion: pin, Archive: archive, Force: force, DryRun: dry})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, ArchiveWorkflowPath))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	init("v0.6.0", false, false, false)
	if fileExists(filepath.Join(root, ArchiveWorkflowPath)) {
		t.Fatal("archive must be opt-in")
	}
	for _, pin := range []string{"", "main", "v0.5.0"} {
		if _, err := InitRepository(InitOptions{RepoRoot: t.TempDir(), Archive: true, SwarmVersion: pin}); err == nil {
			t.Fatalf("accepted pin %q", pin)
		}
	}
	init("v0.6.0", true, false, false)
	original := read()
	init("v0.6.0", true, false, false)
	if read() != original {
		t.Fatal("not idempotent")
	}
	init("v0.7.0", false, false, true)
	if read() != original {
		t.Fatal("dry run wrote file")
	}
	init("v0.7.0", false, false, false)
	if !strings.Contains(read(), "SWARM_VERSION: v0.7.0") {
		t.Fatal("existing workflow not upgraded")
	}
	custom := read() + "\n# custom\n"
	if err := os.WriteFile(filepath.Join(root, ArchiveWorkflowPath), []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}
	init("v0.8.0", false, false, false)
	if read() != custom {
		t.Fatal("customization lost")
	}
	init("v0.8.0", false, true, false)
	if read() == custom {
		t.Fatal("force did not replace")
	}
	// An archive-only install without a manifest retains pin discovery and upgrades.
	only := t.TempDir()
	if err := os.MkdirAll(filepath.Join(only, ".github/workflows"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(only, ArchiveWorkflowPath), []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if ExistingSwarmPin(only) != "v0.6.0" {
		t.Fatal("archive-only pin missing")
	}
	if _, err := InitRepository(InitOptions{RepoRoot: only, SwarmVersion: "v0.7.0"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(only, ArchiveWorkflowPath))
	if !strings.Contains(string(b), "SWARM_VERSION: v0.7.0") {
		t.Fatal("legacy upgrade failed")
	}
	unmanaged := t.TempDir()
	if err := os.MkdirAll(filepath.Join(unmanaged, ".github/workflows"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmanaged, ArchiveWorkflowPath), []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRepository(InitOptions{RepoRoot: unmanaged, SwarmVersion: "v0.9.0"}); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(unmanaged, ArchiveWorkflowPath))
	if string(b) != custom {
		t.Fatal("unmanaged edits lost")
	}
}

func TestArchiveWorkflowTemplateSecurityAndSummary(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatal("jq required for archive recovery tests")
	}
	raw, err := embeddedTemplates.ReadFile("templates/github/workflows/swarm-archive.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		On          map[string]any
		Permissions map[string]string
		Concurrency struct {
			Group  string
			Cancel bool `yaml:"cancel-in-progress"`
		}
		Jobs map[string]struct {
			Permissions map[string]string
			Timeout     int `yaml:"timeout-minutes"`
			Steps       []struct {
				Uses, Run string
				With      map[string]any
				Env       map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	job := w.Jobs["archive"]
	if len(w.Jobs) != 1 || len(job.Steps) != 4 {
		t.Fatal("unexpected jobs or steps")
	}
	if len(w.On) != 2 || !reflect.DeepEqual(w.On["schedule"], []any{map[string]any{"cron": "17 3 * * 0"}}) {
		t.Fatal("unexpected triggers")
	}
	if _, ok := w.On["workflow_dispatch"]; !ok {
		t.Fatal("missing dispatch")
	}
	if !reflect.DeepEqual(w.Permissions, map[string]string{"contents": "read"}) || len(job.Permissions) != 0 {
		t.Fatal("excess permissions")
	}
	if w.Concurrency.Group != "swarm-archive-${{ github.repository }}" || w.Concurrency.Cancel || job.Timeout != 30 {
		t.Fatal("concurrency/timeout")
	}
	if job.Steps[0].With["persist-credentials"] != false || job.Steps[0].With["ref"] != "${{ github.event.repository.default_branch }}" {
		t.Fatal("unsafe checkout")
	}
	for i, step := range job.Steps {
		if step.Uses != "" && !regexp.MustCompile(`@[0-9a-f]{40}$`).MatchString(strings.Fields(step.Uses)[0]) {
			t.Fatal("mutable action")
		}
		if strings.Contains(step.Run, "secrets.") || strings.Contains(fmt.Sprint(step.With), "secrets.") {
			t.Fatal("secret interpolation")
		}
		if i != 3 && strings.Contains(fmt.Sprint(step.Env), "SWARM_ARCHIVE_TOKEN") {
			t.Fatal("secret scope")
		}
		if step.Run != "" {
			cmd := exec.Command(bash, "-n")
			cmd.Stdin = strings.NewReader(step.Run)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("syntax: %v %s", err, out)
			}
		}
	}
	if job.Steps[2].Env["SWARM_VERSION"] != "SWARM_VERSION_PIN" || job.Steps[3].Env["SWARM_GITHUB_TOKEN"] != "${{ secrets.SWARM_ARCHIVE_TOKEN }}" {
		t.Fatal("pin/credential env")
	}
	keep := "archive disabled by strategy: keep; opt in with archive.strategy: repo on the upstream default branch"
	report := func(status, reason string) string {
		b, _ := json.Marshal(map[string]any{"kind": "archive", "status": status, "error": reason, "issues": []any{}, "archived": 0, "failed": 0})
		return string(b)
	}
	for _, tc := range []struct {
		name, apply, preview         string
		applyCode, previewCode, want int
		recover, noJQ                bool
	}{
		{"keep", report("failed", keep), report("preview", ""), 17, 0, 0, true, false},
		{"apply", report("archived", ""), "", 0, 0, 0, false, false},
		{"other", report("failed", "denied"), "", 17, 0, 17, false, false},
		{"substring", report("failed", "prefix "+keep), "", 17, 0, 17, false, false},
		{"preview-failed", report("failed", keep), report("failed", "preview denied"), 17, 23, 23, true, false},
		{"malformed", "{", "", 17, 0, 17, false, false},
		{"empty", "", "", 17, 0, 17, false, false},
		{"stderr-only", report("failed", ""), "", 17, 0, 17, false, false},
		{"no-jq", report("failed", keep), "", 17, 0, 17, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "swarm-bin")
			if err := os.Mkdir(bin, 0755); err != nil {
				t.Fatal(err)
			}
			stub := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$RUNNER_TEMP/calls\"\nprintf '%s\\n' \"$DIAGNOSTIC\" >&2\ncase \" $* \" in\n*' --apply '*) printf '%s\\n' \"$APPLY\"; exit \"$APPLY_CODE\";;\n*) printf '%s\\n' \"$PREVIEW\"; exit \"$PREVIEW_CODE\";;\nesac\n"
			if err := os.WriteFile(filepath.Join(bin, "swarm"), []byte(stub), 0755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bash, "--noprofile", "--norc", "-eo", "pipefail", "-c", job.Steps[3].Run)
			path := os.Getenv("PATH")
			if tc.noJQ {
				path = t.TempDir()
				cat, err := exec.LookPath("cat")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(cat, filepath.Join(path, "cat")); err != nil {
					t.Fatal(err)
				}
			}
			cmd.Env = append(os.Environ(), "PATH="+path, "RUNNER_TEMP="+dir, "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"), "SWARM_GITHUB_TOKEN=sentinel-secret", "APPLY="+tc.apply, "PREVIEW="+tc.preview, fmt.Sprintf("APPLY_CODE=%d", tc.applyCode), fmt.Sprintf("PREVIEW_CODE=%d", tc.previewCode), "DIAGNOSTIC="+keep)
			out, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				if e, ok := err.(*exec.ExitError); ok {
					code = e.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			if code != tc.want {
				t.Fatalf("exit %d want %d: %s", code, tc.want, out)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			wantCalls := "repo archive --all-eligible --apply --json\n"
			expected := tc.apply
			if tc.recover {
				wantCalls += "repo archive --all-eligible --json\n"
				expected = tc.preview
			}
			if string(calls) != wantCalls {
				t.Fatalf("calls %q", calls)
			}
			summary, _ := os.ReadFile(filepath.Join(dir, "summary"))
			if !strings.Contains(string(out), expected) || !strings.Contains(string(summary), expected) {
				t.Fatal("missing report")
			}
			if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() {
					b, _ := os.ReadFile(path)
					if strings.Contains(string(b), "sentinel-secret") {
						t.Errorf("credential persisted in %s", path)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(out), "sentinel-secret") {
				t.Fatal("credential logged")
			}
		})
	}
}

func TestLoadConfigAtCommandCache(t *testing.T) {
	root := t.TempDir()
	data, err := embeddedTemplates.ReadFile("templates/swarm/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(root, "fixture")
	count := filepath.Join(root, "count")
	if err := os.WriteFile(fixture, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "git"), []byte("#!/bin/sh\nprintf x >> '"+count+"'\ncat '"+fixture+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := gitcredential.WithCommandLookupSession(context.Background(), gitcredential.NewCommandLookupSession())
	sha := strings.Repeat("a", 40)
	first, err := LoadConfigAtContext(ctx, root, sha)
	if err != nil {
		t.Fatal(err)
	}
	pristine, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	first.Version = -1
	first.Agents["codex"] = contract.AgentConfig{Binary: "changed"}
	first.Profiles[0].Evidence[0] = "changed"
	second, err := LoadConfigAtContext(ctx, root, sha)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(second)
	if string(got) != string(pristine) {
		t.Fatal("decoded config aliases prior return")
	}
	if _, err := LoadConfigAtContext(ctx, root, strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(count)
	if err != nil || len(calls) != 2 {
		t.Fatalf("git calls=%d err=%v", len(calls), err)
	}
	for _, ref := range []string{"main", "abcdef1"} {
		if _, err := LoadConfigAtContext(ctx, root, ref); err == nil {
			t.Fatal("accepted mutable ref")
		}
	}
}

func TestRoleDefaultsScaffold(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".swarm", "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"planner: codex", "reviewer: codex", "developer: codex", "tester: codex", "inherit default_agent", "named entry under agents"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing scaffold guidance %q", want)
		}
	}
	for _, name := range []string{"codex", "claude"} {
		cfg, err := decodeConfig([]byte(strings.Replace(string(data), "default_agent: codex", "default_agent: "+name, 1)))
		if err != nil {
			t.Fatal(err)
		}
		ac := cfg.Agents[cfg.DefaultAgent]
		if cfg.DefaultAgent != name || len(cfg.Roles) != 0 || ac.Model != "" || ac.Effort != "" ||
			cfg.Execution.Mode != contract.ExecutionIsolated || cfg.Execution.Backend != contract.BackendNative {
			t.Fatalf("unexpected inherited defaults: %+v", cfg)
		}
	}
}

func TestOnboardingRoleExample(t *testing.T) {
	guide, err := OnboardingGuide()
	if err != nil {
		t.Fatal(err)
	}
	_, example, found := strings.Cut(guide, "```yaml\n")
	example, _, closed := strings.Cut(example, "\n```")
	if !found || !closed {
		t.Fatal("guide is missing the role configuration example")
	}
	var entries struct {
		Roles  map[string]string               `yaml:"roles"`
		Agents map[string]contract.AgentConfig `yaml:"agents"`
	}
	if err := decodeStrictYAML([]byte(example), &entries); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DefaultAgent = "omp"
	cfg.Lease.Duration = "7h"
	cfg.Roles = entries.Roles
	maps.Copy(cfg.Agents, entries.Agents)
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ role, entry, harness, model, effort string }{
		{"planner", "codex-plan", "codex", "gpt-6.2-sol", "medium"},
		{"reviewer", "claude-review", "claude", "claude-sonnet-4-6", ""},
		{"developer", "opencode-build", "opencode", "opencode-go/glm-5", ""},
		{"tester", "codex-test", "codex", "gpt-6.2-sol", "high"},
	} {
		ac := got.Agents[got.Roles[want.role]]
		if got.Roles[want.role] != want.entry || ac.Harness != want.harness || ac.Binary != want.harness ||
			ac.Model != want.model || ac.Effort != want.effort || (len(ac.Roles) != 0 && !slices.Contains(ac.Roles, want.role)) {
			t.Errorf("%s entry: %+v", want.role, ac)
		}
	}
	if got.DefaultAgent != "omp" || got.Lease.Duration != "7h" || got.Agents["codex"].Binary != "codex" ||
		!slices.Equal(got.Agents["claude-review"].Roles, []string{"reviewer"}) {
		t.Fatalf("merge lost policy: %+v", got)
	}
}

func TestInitPromptScaffoldRevision(t *testing.T) {
	root := t.TempDir()
	opts := InitOptions{RepoRoot: root, SwarmVersion: "v0.6.0"}
	if out, err := gitfixture.Command(t, "", "-C", root, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	init := func(opts InitOptions) *InitResult {
		t.Helper()
		result, err := InitRepository(opts)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	getManifest := func() manifest {
		t.Helper()
		var m manifest
		if err := json.Unmarshal(read(ManifestPath), &m); err != nil {
			t.Fatal(err)
		}
		if m.Version != 1 || m.ScaffoldRevision != promptScaffoldRevision || m.SwarmVersion != opts.SwarmVersion {
			t.Fatalf("manifest metadata: %+v", m)
		}
		return m
	}
	init(opts)
	m := getManifest()
	m.ScaffoldRevision = 0
	workflow := ".github/workflows/swarm-validate.yml"
	pinned := string(read(workflow))
	owned := []string{".swarm/prompts/planner.md", ".swarm/prompts/variants/planner.detailed.md"}
	current := map[string]string{}
	old := []byte("Earlier managed prompt")
	for _, path := range owned {
		current[path] = string(read(path))
		write(path, old)
		m.Files[path] = digest(old)
	}
	edited, unowned, missing := ".swarm/prompts/developer.md", ".swarm/prompts/reviewer.md", ".swarm/prompts/tester.md"
	delete(m.Files, unowned)
	write(edited, old)
	write(unowned, old)
	if err := os.Remove(filepath.Join(root, missing)); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	write(ManifestPath, data)
	configPath := ".swarm/config.yaml"
	config := append(read(configPath), []byte("\n# Maintainer config\n")...)
	write(configPath, config)
	before := snapshotTree(t, root)
	previewOpts := opts
	previewOpts.DryRun = true
	preview := init(previewOpts)
	if !maps.Equal(before, snapshotTree(t, root)) || !slices.Equal(preview.UpdatedFiles, owned) ||
		!slices.Contains(preview.CustomizedFiles, edited) || !slices.Contains(preview.PreservedFiles, unowned) ||
		!slices.Contains(preview.CreatedFiles, missing) {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	init(opts)
	got := getManifest()
	for _, path := range owned {
		if string(read(path)) != current[path] || got.Files[path] != digest([]byte(current[path])) {
			t.Errorf("managed prompt not updated: %s", path)
		}
	}
	if string(read(workflow)) != pinned || string(read(configPath)) != string(config) ||
		string(read(edited)) != string(old) || string(read(unowned)) != string(old) ||
		got.Files[edited] != m.Files[edited] || got.Files[unowned] != "" {
		t.Fatal("init changed the pin, custom files, or ownership")
	}
	if assessment := AssessPromptScaffold(root); assessment.Status != "manual-review" {
		t.Fatalf("refreshed manifest hid preserved prompts: %+v", assessment)
	}
	if err := os.Remove(filepath.Join(root, ManifestPath)); err != nil {
		t.Fatal(err)
	}
	init(opts)
	got = getManifest()
	if got.Files[edited] != "" || got.Files[unowned] != "" || string(read(edited)) != string(old) || string(read(unowned)) != string(old) {
		t.Fatal("init acquired ownership of retained prompts without a manifest")
	}
}

func TestPromptScaffoldAssessment(t *testing.T) {
	root := t.TempDir()
	if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
		t.Fatal(err)
	}
	commit := func(args ...string) string {
		t.Helper()
		out, err := gitfixture.Command(t, "", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit("init", "-q", "-b", "main")
	const changed = ".swarm/prompts/planner.md"
	const missing = ".swarm/prompts/variants/planner.urgent.md"
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	template, err := os.ReadFile(filepath.Join(root, changed))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, metadata, fileStatus, manifestStatus string
	}{
		{"legacy", `{"version":1,"files":{}}`, "current", "valid"},
		{"older", fmt.Sprintf(`{"version":1,"scaffold_revision":1,"files":{%q:%q}}`, changed, digest([]byte("old"))), "older-managed", "valid"},
		{"current customization", fmt.Sprintf(`{"version":1,"files":{%q:%q}}`, changed, digest(template)), "current", "valid"},
		{"mismatch", fmt.Sprintf(`{"version":1,"files":{%q:%q}}`, changed, digest([]byte("different"))), "customized-or-unowned", "valid"},
		{"invalid hash", `{"version":1,"files":{".swarm/prompts/planner.md":"x"}}`, "unverifiable", "valid"},
		{"unowned", `{"version":1,"files":{}}`, "customized-or-unowned", "valid"},
		{"invalid manifest", "{", "unverifiable", "invalid"},
		{"missing manifest", "", "unverifiable", "missing"},
		{"unreadable file", "", "unreadable", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.metadata != "" {
				write(ManifestPath, tc.metadata)
			} else if err := os.Remove(filepath.Join(root, ManifestPath)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if tc.name != "legacy" {
				write(changed, "old")
			}
			if tc.name == "older" {
				if err := os.Remove(filepath.Join(root, missing)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "unreadable file" {
				if err := os.Remove(filepath.Join(root, changed)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("reviewer.md", filepath.Join(root, changed)); err != nil {
					t.Fatal(err)
				}
			}
			commit("add", ".")
			commit("-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "--allow-empty", "-qm", tc.name)
			checkout := AssessPromptScaffold(root)
			approved := AssessPromptScaffoldAt(t.Context(), root, commit("rev-parse", "HEAD"))
			if checkout.ManifestStatus != tc.manifestStatus || approved.ManifestStatus != tc.manifestStatus || !reflect.DeepEqual(checkout.Files, approved.Files) {
				t.Fatalf("checkout %+v, approved %+v", checkout, approved)
			}
			statuses := map[string]string{}
			for _, file := range checkout.Files {
				statuses[file.Path] = file.Status
			}
			if statuses[changed] != tc.fileStatus || (tc.name == "older" && (statuses[missing] != "missing" || checkout.DeclaredRevision != 1)) {
				t.Fatalf("unexpected statuses: %v", statuses)
			}
		})
	}
}

func TestPromptScaffoldMerge(t *testing.T) {
	const role = ".swarm/prompts/planner.md"
	const variant = ".swarm/prompts/variants/planner.urgent.md"
	paths := []string{role, variant}
	for _, tc := range []struct {
		name, path, reason string
	}{
		{name: "disjoint"},
		{name: "overlap", path: role, reason: "overlap"},
		{name: "unknown base", path: role, reason: "no matching same-path blob"},
		{name: "invalid metadata", path: ManifestPath, reason: "invalid"},
		{name: "duplicate metadata", path: ManifestPath, reason: "invalid"},
		{name: "dirty manifest", path: ManifestPath, reason: "checkout metadata differs"},
		{name: "staged manifest", path: ManifestPath, reason: "index differs"},
		{name: "dirty prompt", path: role, reason: "checkout bytes differ"},
		{name: "staged prompt", path: role, reason: "index differs"},
		{name: "unmerged", path: role, reason: "unmerged"},
		{name: "symlink", path: role, reason: "regular file"},
		{name: "symlink parent", path: role, reason: "prompts"},
		{name: "retry one prompt"},
		{name: "retry all prompts"},
		{name: "changed after preflight", path: role, reason: "checkout bytes differ"},
		{name: "unexpected metadata after partial", path: ManifestPath, reason: "checkout metadata differs"},
		{name: "premature exact metadata", path: ManifestPath, reason: "complete calculated merge"},
		{name: "staged partial", path: role, reason: "index differs"},
		{name: "committed partial", path: role, reason: "possible partial commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				out, err := gitfixture.Command(t, "", append([]string{"-C", root}, args...)...).CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v (%s)", args, err, out)
				}
				return string(out)
			}
			write := func(path, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			read := func(path string) string {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(root, path))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			git("init", "-q", "-b", "main")
			if _, err := InitRepository(InitOptions{RepoRoot: root}); err != nil {
				t.Fatal(err)
			}
			var oldMeta, newMeta manifest
			if err := json.Unmarshal([]byte(read(ManifestPath)), &oldMeta); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(read(ManifestPath)), &newMeta); err != nil {
				t.Fatal(err)
			}
			oldMeta.ScaffoldRevision = 0
			merged, owners := map[string]string{}, map[string]string{}
			for _, path := range paths {
				upstream := read(path)
				rest := upstream[strings.IndexByte(upstream, '\n'):]
				prior := "Prior template heading" + rest
				oldMeta.Files[path] = digest([]byte(prior))
				write(path, prior)
				owners[path] = prior + "\nOwner-specific instructions.\n"
				merged[path] = upstream + "\nOwner-specific instructions.\n"
			}
			if tc.name == "unknown base" {
				oldMeta.Files[role] = digest([]byte("other template"))
				write("different-path.md", "other template")
			}
			data, err := oldMeta.encode()
			if err != nil {
				t.Fatal(err)
			}
			write(ManifestPath, string(data))
			write("unrelated.txt", "baseline")
			git("add", ".")
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "old managed prompts")
			for _, path := range paths {
				write(path, owners[path])
			}
			if tc.name == "overlap" {
				write(role, strings.Replace(owners[role], "Prior template heading", "Conflicting owner heading", 1))
			}
			switch tc.name {
			case "invalid metadata":
				write(ManifestPath, "{")
			case "duplicate metadata":
				write(ManifestPath, strings.Replace(string(data), `"version": 1`, `"version": 2, "version": 1`, 1))
			}
			if err := os.Chmod(filepath.Join(root, role), 0o775); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "owner changes")
			write("unrelated.txt", "staged")
			git("add", "unrelated.txt")
			write("unrelated.txt", "unstaged")
			switch tc.name {
			case "dirty manifest", "staged manifest":
				write(ManifestPath, "{}")
			case "dirty prompt", "staged prompt":
				write(role, "pending local prompt")
			case "unmerged":
				row := strings.Fields(git("ls-files", "--stage", "--", role))
				indexInfo := filepath.Join(root, "index-info")
				write("index-info", fmt.Sprintf("0 %s\t%s\n%s %s 2\t%s\n", strings.Repeat("0", len(row[1])), role, row[0], row[1], role))
				f, err := os.Open(indexInfo)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				cmd := gitfixture.Command(t, "", "-C", root, "update-index", "--index-info")
				cmd.Stdin = f
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("set unmerged index: %v (%s)", err, out)
				}
			case "symlink":
				if err := os.Remove(filepath.Join(root, role)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("tester.md", filepath.Join(root, role)); err != nil {
					t.Fatal(err)
				}
			case "symlink parent":
				if err := os.Rename(filepath.Join(root, ".swarm/prompts"), filepath.Join(root, "moved-prompts")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../moved-prompts", filepath.Join(root, ".swarm/prompts")); err != nil {
					t.Fatal(err)
				}
			case "retry one prompt", "retry all prompts", "staged partial", "committed partial", "unexpected metadata after partial":
				write(role, merged[role])
				if tc.name == "retry all prompts" {
					write(variant, merged[variant])
				}
				if tc.name == "unexpected metadata after partial" {
					write(ManifestPath, "{}")
				}
			case "premature exact metadata":
				data, err := newMeta.encode()
				if err != nil {
					t.Fatal(err)
				}
				write(ManifestPath, string(data))
			case "changed after preflight":
				// Simulate an edit between recording the snapshot and the next write.
				g, err := openPromptGit(t.Context(), root)
				if err != nil {
					t.Fatal(err)
				}
				index, err := g.index()
				if err != nil {
					t.Fatal(err)
				}
				safe, err := safefs.Open(root)
				if err != nil {
					t.Fatal(err)
				}
				defer safe.Close()
				s, err := g.snapshot(safe, index, role)
				if err != nil {
					t.Fatal(err)
				}
				write(role, merged[role]+"unexpected bytes")
				if err := g.recheck(safe, []promptSnapshot{s}); err == nil || !strings.Contains(err.Error(), "changed during prompt merge") {
					t.Fatalf("recheck returned %v", err)
				}
			}
			if tc.name == "committed partial" {
				git("add", "--", role)
				git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "commit", "-qm", "partial upgrade", "--", role)
			}
			if strings.HasPrefix(tc.name, "staged ") {
				git("add", "--", tc.path)
			}
			indexBefore := git("ls-files", "--stage")
			statusBefore := git("status", "--porcelain")
			fileDiff := git("diff", "--no-ext-diff", "--binary")
			opts := InitOptions{RepoRoot: root, MergePrompts: true, DryRun: true}
			preview, err := InitRepository(opts)
			if err != nil || git("status", "--porcelain") != statusBefore || git("diff", "--no-ext-diff", "--binary") != fileDiff || git("ls-files", "--stage") != indexBefore {
				t.Fatalf("preview changed fixture or failed: %v", err)
			}
			if tc.name == "disjoint" {
				for _, d := range preview.PromptMerges {
					if d.Path == role || d.Path == variant {
						if d.Status != "proposed" || !strings.Contains(d.Patch, "-Prior template heading") || strings.Contains(d.Patch, "+Owner-specific") ||
							!strings.Contains(d.Combined, "+Owner-specific") || !strings.Contains(d.Combined, "-Prior template heading") {
							t.Fatalf("incorrect diff: %+v", d)
						}
					}
				}
			}
			opts.DryRun = false
			res, err := InitRepository(opts)
			if err != nil {
				t.Fatal(err)
			}
			if git("ls-files", "--stage") != indexBefore || read("unrelated.txt") != "unstaged" {
				t.Fatal("changed the index or unrelated work")
			}
			if tc.reason != "" {
				var matched bool
				for _, d := range res.PromptMerges {
					if d.Path == tc.path && d.Status == "manual" && strings.Contains(d.Reason, tc.reason) && d.Patch == "" && d.Combined == "" {
						matched = true
					}
				}
				if !matched || len(res.UpdatedFiles) != 0 || git("status", "--porcelain") != statusBefore || git("diff", "--no-ext-diff", "--binary") != fileDiff {
					t.Fatalf("manual merge was unsafe: %+v", res)
				}
				return
			}
			for _, path := range paths {
				if got := read(path); got != merged[path] {
					t.Fatalf("%s: got %q, want %q", path, got, merged[path])
				}
			}
			if info, err := os.Stat(filepath.Join(root, role)); err != nil || info.Mode().Perm() != 0o775 {
				t.Fatalf("role mode changed: %v %v", info, err)
			}
			expectedMeta, err := newMeta.encode()
			if err != nil || read(ManifestPath) != string(expectedMeta) {
				t.Fatalf("unexpected manifest after merge: %v", err)
			}
			repeat, err := InitRepository(opts)
			if err != nil || len(repeat.UpdatedFiles) != 0 {
				t.Fatalf("repeat: %+v, %v", repeat, err)
			}
			for _, d := range repeat.PromptMerges {
				if d.Status == "manual" || d.Patch != "" || d.Combined != "" {
					t.Fatalf("repeat emitted %+v", d)
				}
			}
		})
	}
}
