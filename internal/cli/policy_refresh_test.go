package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/supernovae/swarmos/internal/tracker"
)

func TestPolicyRefreshTrackerSelection(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, f *cliFixture, number int, factory func(string) (tracker.Tracker, error)) {
		t.Helper()
		subcommands := []struct {
			name string
			args []string
		}{
			{"inventory", []string{"repo", "policy-status", "--json"}},
			{"preview", []string{"issue", "refresh", strconv.Itoa(number), "--json"}},
		}
		for _, subcommand := range subcommands {
			t.Run(subcommand.name, func(t *testing.T) {
				cmd := f.command(&RootOptions{RepoRoot: f.root, githubTrackerFunc: factory})
				var out, diagnostics bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&diagnostics)
				cmd.SetArgs(subcommand.args)
				if err := cmd.Execute(); err != nil {
					t.Fatalf("swarm %v: %v\n%s\n%s", subcommand.args, err, &out, &diagnostics)
				}

				var rows []policyRefreshOutput
				var err error
				if subcommand.name == "inventory" {
					err = json.Unmarshal(out.Bytes(), &rows)
				} else {
					rows = make([]policyRefreshOutput, 1)
					err = json.Unmarshal(out.Bytes(), &rows[0])
				}
				if err != nil || len(rows) != 1 || rows[0].Issue != number {
					t.Fatalf("expected issue #%d, got %s (decode error: %v)", number, &out, err)
				}
			})
		}
	}

	t.Run("omitted", func(t *testing.T) {
		f := newCLIFixture(t)
		const configPath = ".swarm/config.yaml"
		path := filepath.Join(f.root, configPath)
		cfg, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, line := range strings.Split(string(cfg), "\n") {
			if !strings.HasPrefix(line, "tracker:") {
				lines = append(lines, line)
			}
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
			t.Fatal(err)
		}
		prGit(t, f.root, "add", configPath)
		prGit(t, f.root, "commit", "-m", "omit tracker from upstream config")
		origin := policyRefreshCLIOrigin(t, f.root)

		const slug = "octo/swarm"
		// Route reads of the GitHub-shaped remote to the local bare fixture.
		ssh := filepath.Join(t.TempDir(), "fixture-ssh")
		script := "#!/bin/sh\nfor arg do last=$arg; done\ncase \"$last\" in\n" +
			"  git-upload-pack\\ *) exec git upload-pack " + strconv.Quote(origin) + " ;;\n" +
			"  *) exit 1 ;;\nesac\n"
		if err := os.WriteFile(ssh, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		prGit(t, f.root, "config", "core.sshCommand", ssh)
		prGit(t, f.root, "config", "ssh.variant", "simple")
		prGit(t, f.root, "remote", "set-url", "origin", "git@github.com:"+slug+".git")

		const number = 631
		const repoPath = "/repos/" + slug
		issue := map[string]any{
			"number": number, "title": "Policy refresh fixture", "body": testPRRefreshWorkUnit, "state": "open",
		}
		client, err := api.NewRESTClient(api.ClientOptions{
			Host: "github.com", AuthToken: "test-token",
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				var payload any
				switch req.Method + " " + req.URL.Path {
				case "GET " + repoPath:
					payload = map[string]any{"full_name": slug, "fork": false}
				case "GET " + repoPath + "/issues":
					payload = []any{issue}
				case "GET " + repoPath + "/issues/" + strconv.Itoa(number):
					payload = issue
				default:
					t.Errorf("unexpected API request: %s %s", req.Method, req.URL)
					rec.WriteHeader(http.StatusNotFound)
				}
				if err := json.NewEncoder(rec).Encode(payload); err != nil {
					return nil, err
				}
				resp := rec.Result()
				resp.Request = req
				return resp, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		factory := func(detected string) (tracker.Tracker, error) {
			if detected != slug {
				t.Errorf("detected upstream %q, want %q", detected, slug)
			}
			return tracker.NewGitHubTrackerWithClient("octo", "swarm", client), nil
		}

		t.Run("clean", func(t *testing.T) { run(t, f, number, factory) })
		setFixtureTracker(t, f.root, "local")
		t.Run("checkout_local", func(t *testing.T) { run(t, f, number, factory) })
	})

	t.Run("committed_local", func(t *testing.T) {
		f := newCLIFixture(t)
		policyRefreshCLIOrigin(t, f.root)
		issue, err := f.tracker.CreateIssue(context.Background(), "Policy refresh fixture", testPRRefreshWorkUnit, nil)
		if err != nil {
			t.Fatal(err)
		}
		setFixtureTracker(t, f.root, "github")
		run(t, f, issue.Number, func(slug string) (tracker.Tracker, error) {
			t.Fatalf("unexpected GitHub tracker for %q", slug)
			return nil, nil
		})
	})
}
