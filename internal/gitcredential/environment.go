// Package gitcredential confines explicit GitHub credentials to the coordinator's
// Git child environment. Workers must separately be isolated from that process.
package gitcredential

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Configure avoids exposing credentials in process arguments or Git config files.
// The returned function redacts the credential from subprocess diagnostics.
func Configure(cmd *exec.Cmd) (func(string) string, error) {
	token, _, err := GitHubToken()
	if err != nil {
		return nil, err
	}
	return configureToken(cmd, token), nil
}

func configureToken(cmd *exec.Cmd, token string) func(string) string {
	var env []string
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "GIT_CONFIG_") || strings.HasPrefix(upper, "GIT_TRACE") || upper == "GIT_CURL_VERBOSE" || upper == "GIT_EXTERNAL_DIFF" || upper == "GIT_DIFF_OPTS" || upper == "GIT_REPLACE_REF_BASE" || upper == "GIT_NO_REPLACE_OBJECTS" ||
			(upper == "SWARM_GITHUB_TOKEN" || upper == "GH_TOKEN" || upper == "GITHUB_TOKEN") || upper == TokenCommandEnv || upper == "SWARM_GITHUB_FORK_READ_TOKEN" {
			continue
		}
		env = append(env, item)
	}
	config := [][2]string{
		{"core.hooksPath", os.DevNull}, {"core.fsmonitor", "false"},
		{"commit.gpgsign", "false"}, {"tag.gpgsign", "false"},
		{"gc.auto", "0"}, {"maintenance.auto", "false"},
	}
	if token != "" {
		basic := basicAuth(token)
		config = append(config, [2]string{"credential.helper", ""}, [2]string{"http.https://github.com/.extraheader", "AUTHORIZATION: basic " + basic})
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(config)))
	for i, entry := range config {
		env = append(env, "GIT_CONFIG_KEY_"+strconv.Itoa(i)+"="+entry[0], "GIT_CONFIG_VALUE_"+strconv.Itoa(i)+"="+entry[1])
	}
	cmd.Env = append(env, "GIT_NO_REPLACE_OBJECTS=1")
	return redactionFor(token).Redact
}

// Command constructs a coordinator Git command. Working-tree operations disable
// every configured filter so candidate attributes cannot invoke host programs.
func Command(ctx context.Context, root string, args ...string) (*exec.Cmd, func(string) string, error) {
	args = append([]string(nil), args...)
	if len(args) > 0 && (args[0] == "diff" || args[0] == "show" || args[0] == "log") {
		args = append([]string{args[0], "--no-ext-diff", "--no-textconv"}, args[1:]...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = root
	var redact func(string) string
	var err error
	if localObservation(ctx) {
		if IsNetwork(args) {
			return nil, nil, errors.New(RemoteVerificationDeferred)
		}
		redact = configureToken(cmd, "")
		cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1")
	} else {
		redact, err = Configure(cmd)
	}
	if err != nil {
		return nil, nil, err
	}
	if len(args) == 0 {
		return cmd, redact, nil
	}
	if args[0] == "merge-tree" {
		probe := exec.CommandContext(ctx, "git", "config", "--null", "--name-only", "--get-regexp", `^merge\..*\.driver$`)
		probe.Dir, probe.Env = root, cmd.Env
		var keys bytes.Buffer
		probe.Stdout = &limitedWriter{dst: &keys, remaining: 1 << 20}
		if err := probe.Run(); err != nil {
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				return nil, nil, fmt.Errorf("inspect Git merge drivers: %w", err)
			}
		}
		for _, key := range strings.Split(keys.String(), "\x00") {
			if key == "" {
				continue
			}
			appendConfig(cmd, key, "false")
			appendConfig(cmd, strings.TrimSuffix(key, ".driver")+".recursive", "binary")
		}
	}
	switch args[0] {
	case "add", "commit", "status", "worktree", "checkout", "reset", "diff", "merge-tree":
		probe := exec.CommandContext(ctx, "git", "config", "--null", "--name-only", "--get-regexp", `^filter\..*\.(clean|smudge|process|required)$`)
		probe.Dir = root
		probe.Env = cmd.Env
		var keys bytes.Buffer
		probe.Stdout = &limitedWriter{dst: &keys, remaining: 1 << 20}
		err := probe.Run()
		if err != nil {
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				return nil, nil, fmt.Errorf("inspect Git filters: %w", err)
			}
		}
		seen := map[string]bool{}
		for _, key := range strings.Split(keys.String(), "\x00") {
			if key == "" {
				continue
			}
			dot := strings.LastIndexByte(key, '.')
			if dot < len("filter.") {
				return nil, nil, fmt.Errorf("invalid Git filter key")
			}
			name := key[:dot]
			if seen[name] {
				continue
			}
			seen[name] = true
			for _, attr := range []string{"clean", "smudge", "process", "required"} {
				value := ""
				if attr == "required" {
					value = "false"
				}
				appendConfig(cmd, name+"."+attr, value)
			}
		}
	}
	return cmd, redact, nil
}

func appendConfig(cmd *exec.Cmd, key, value string) {
	for i, entry := range cmd.Env {
		if strings.HasPrefix(entry, "GIT_CONFIG_COUNT=") {
			count, _ := strconv.Atoi(strings.TrimPrefix(entry, "GIT_CONFIG_COUNT="))
			cmd.Env[i] = "GIT_CONFIG_COUNT=" + strconv.Itoa(count+1)
			cmd.Env = append(cmd.Env, "GIT_CONFIG_KEY_"+strconv.Itoa(count)+"="+key, "GIT_CONFIG_VALUE_"+strconv.Itoa(count)+"="+value)
			return
		}
	}
}

type limitedWriter struct {
	dst       *bytes.Buffer
	remaining int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, fmt.Errorf("git filter configuration exceeds byte budget")
	}
	w.remaining -= len(p)
	return w.dst.Write(p)
}

// Output runs a coordinator command and sanitizes failure diagnostics. Successful
// object contents are returned byte-for-byte so policy digests remain stable.
func Output(ctx context.Context, root string, args ...string) ([]byte, error) {
	if IsNetwork(args) {
		out, err := Network(ctx, root, false, args...)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	cmd, redact, err := Command(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", redact(strings.Join(args, " ")), err)
	}
	return out, nil
}

// ObservationCommand constructs a credential-free local metadata observation.
// The exact command forms are intentionally restricted: callers cannot fetch,
// refresh an index or execute configured filters through this entry point.
func ObservationCommand(ctx context.Context, root string, args ...string) (*exec.Cmd, error) {
	valid := false
	if len(args) == 2 && args[0] == "rev-parse" && args[1] == "--show-toplevel" {
		valid = true
	}
	if len(args) == 3 && args[0] == "rev-parse" && args[1] == "--path-format=absolute" && args[2] == "--git-common-dir" {
		valid = true
	}
	if len(args) == 4 && args[0] == "worktree" && args[1] == "list" && args[2] == "--porcelain" && args[3] == "-z" {
		valid = true
	}
	if len(args) == 3 && args[0] == "for-each-ref" && args[1] == "--format=%(refname)" && args[2] == "refs/heads/swarm/" {
		valid = true
	}
	object := ""
	if len(args) == 2 && args[0] == "show" {
		object, _ = strings.CutSuffix(args[1], ":state.json")
		if object == args[1] {
			object = ""
		}
	}
	if len(args) == 3 && args[0] == "cat-file" && args[1] == "commit" {
		object = args[2]
	}
	if len(object) == 40 || len(object) == 64 {
		valid = true
		for _, c := range object {
			if c < '0' || c > '9' {
				if c < 'a' || c > 'f' {
					valid = false
				}
			}
		}
	}
	if len(args) == 4 && args[0] == "rev-parse" && args[1] == "--verify" && args[2] == "--end-of-options" {
		oid, commit := strings.CutSuffix(args[3], "^{commit}")
		valid = commit && observationOID(oid)
	}
	if len(args) == 10 && args[0] == "diff" && args[1] == "--no-ext-diff" &&
		args[2] == "--no-textconv" && args[3] == "--no-renames" && args[4] == "--ignore-submodules=none" &&
		args[5] == "--name-only" && args[6] == "-z" && observationOID(args[7]) && observationOID(args[8]) && args[9] == "--" {
		valid = true
	}
	if len(args) == 3 && args[0] == "rev-parse" && args[1] == "--verify" && args[2] == "HEAD" {
		valid = true
	}
	if len(args) == 3 && args[0] == "symbolic-ref" && args[1] == "-q" && args[2] == "HEAD" {
		valid = true
	}
	if len(args) == 3 && args[0] == "ls-files" && args[1] == "--stage" && args[2] == "-z" {
		valid = true
	}
	if len(args) == 4 && args[0] == "ls-tree" && args[1] == "-r" && args[2] == "-z" && args[3] == "HEAD" {
		valid = true
	}
	if len(args) == 6 && args[0] == "ls-tree" && args[1] == "-r" && args[2] == "-z" && observationOID(args[3]) && args[4] == "--" && observationPromptPath(args[5]) {
		valid = true
	}
	if len(args) == 3 && args[0] == "cat-file" && args[1] == "blob" && observationOID(args[2]) {
		valid = true
	}
	if len(args) == 6 && args[0] == "rev-list" && args[1] == "--full-history" && args[2] == "--max-count=256" && observationOID(args[3]) && args[4] == "--" && observationPromptPath(args[5]) {
		valid = true
	}
	if len(args) == 6 && args[0] == "ls-files" && args[1] == "--stage" && args[2] == "-z" && args[3] == "--" && args[4] == ".swarm/managed.json" && args[5] == ".swarm/prompts" {
		valid = true
	}
	if len(args) == 5 && args[0] == "merge-file" && args[1] == "-p" && args[2] == "owner" && args[3] == "base" && args[4] == "upstream" {
		valid = true
	}

	if !valid {
		return nil, fmt.Errorf("unsupported local Git observation")
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_CONFIG_COUNT=4", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=" + os.DevNull, "GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=false", "GIT_CONFIG_KEY_2=gc.auto", "GIT_CONFIG_VALUE_2=0", "GIT_CONFIG_KEY_3=maintenance.auto", "GIT_CONFIG_VALUE_3=false"}
	return cmd, nil
}

func observationOID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	return strings.Trim(value, "0123456789abcdef") == ""
}

func observationPromptPath(path string) bool {
	if path == ".swarm/managed.json" {
		return true
	}
	name, ok := strings.CutPrefix(path, ".swarm/prompts/")
	name, markdown := strings.CutSuffix(name, ".md")
	name = strings.TrimPrefix(name, "variants/")
	return ok && markdown && name != "" && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz.-") == ""
}

// RemoteVerificationDeferred is the reason a local-only inspection gives for
// anything it could not confirm without contacting the remote.
const RemoteVerificationDeferred = "remote Git verification requires explicit apply"

// WithLocalObservation confines an advisory coordinator inspection to local Git
// metadata without consulting publishing credentials or token commands. Normal
// command hardening still applies; network commands fail closed.
func WithLocalObservation(ctx context.Context) context.Context {
	return context.WithValue(ctx, localObservationKey{}, true)
}

type localObservationKey struct{}

func localObservation(ctx context.Context) bool {
	v, _ := ctx.Value(localObservationKey{}).(bool)
	return v
}

// CommandLookupSession owns immutable observations for one command only.
type CommandLookupSession struct {
	mu      sync.Mutex
	entries map[commandLookupKey]*commandLookupEntry
	run     func(context.Context, string, ...string) ([]byte, error)
}
type commandLookupKey struct{ root, sha, path string }
type commandLookupEntry struct {
	done chan struct{}
	data []byte
	err  error
}
type commandLookupSessionKey struct{}

// NewCommandLookupSession starts an empty session using hardened Git commands.
func NewCommandLookupSession() *CommandLookupSession {
	return &CommandLookupSession{entries: make(map[commandLookupKey]*commandLookupEntry), run: Output}
}

// WithCommandLookupSession attaches an explicitly owned session.
func WithCommandLookupSession(ctx context.Context, session *CommandLookupSession) context.Context {
	return context.WithValue(ctx, commandLookupSessionKey{}, session)
}
func (s *CommandLookupSession) lookup(ctx context.Context, key commandLookupKey, args ...string) ([]byte, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		entry, found := s.entries[key]
		if !found {
			entry = &commandLookupEntry{done: make(chan struct{})}
			s.entries[key] = entry
		}
		s.mu.Unlock()
		if found {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-entry.done:
			}
			if entry.err != nil {
				continue
			}
			return bytes.Clone(entry.data), nil
		}
		data, err := runLookup(ctx, s.run, key.root, args...)
		if err == nil {
			err = ctx.Err()
		}
		entry.data, entry.err = bytes.Clone(data), err
		s.mu.Lock()
		if err != nil {
			delete(s.entries, key)
		}
		close(entry.done)
		s.mu.Unlock()
		return bytes.Clone(entry.data), err
	}
}

// ReadBaseFile reads exact object bytes. Only full SHA-1 commits are reusable.
func ReadBaseFile(ctx context.Context, root, sha, path string) ([]byte, error) {
	eligible := len(sha) == 40
	for _, c := range sha {
		if !strings.ContainsRune("0123456789abcdef", c) {
			eligible = false
		}
	}
	return commandLookup(ctx, root, sha, path, eligible, "show", sha+":"+path)
}

// CommonDirectory returns the Git common-directory observation for this root.
func CommonDirectory(ctx context.Context, root string) ([]byte, error) {
	return commandLookup(ctx, root, "", "", true, "rev-parse", "--path-format=absolute", "--git-common-dir")
}
func commandLookup(ctx context.Context, root, sha, path string, eligible bool, args ...string) ([]byte, error) {
	s := CommandLookupSessionFrom(ctx)
	if s == nil || !eligible {
		return runLookup(ctx, Output, root, args...)
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return s.lookup(ctx, commandLookupKey{filepath.Clean(absolute), sha, path}, args...)
}

// CommandLookupSessionFrom returns the explicitly attached owner, or nil.
func CommandLookupSessionFrom(ctx context.Context) *CommandLookupSession {
	if ctx == nil {
		return nil
	}
	session, _ := ctx.Value(commandLookupSessionKey{}).(*CommandLookupSession)
	return session
}

// Resolve identity before retaining a common-directory result. Invalid output
// remains retryable, and scopes still own their accounting independently.
func runLookup(ctx context.Context, run func(context.Context, string, ...string) ([]byte, error), root string, args ...string) ([]byte, error) {
	data, err := run(ctx, root, args...)
	if err != nil || len(args) != 3 || args[0] != "rev-parse" || args[2] != "--git-common-dir" {
		return data, err
	}
	common := strings.TrimSpace(string(data))
	if !filepath.IsAbs(common) {
		return nil, fmt.Errorf("git common directory is not absolute")
	}
	if resolved, err := filepath.EvalSymlinks(common); err == nil {
		common = resolved
	}
	return []byte(filepath.Clean(common)), nil
}

// ForkRead permits only exact repository branch lookup and commit fetch. It uses
// the same bounded engine as coordinator writes, with independent credentials.
func ForkRead(ctx context.Context, root, host, slug, token, operation, value string) ([]byte, error) {
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`).MatchString(host) || !regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+$`).MatchString(slug) || strings.Contains(slug, "..") {
		return nil, fmt.Errorf("invalid fork read destination")
	}
	destination := (&url.URL{Scheme: "https", Host: host, Path: "/" + slug + ".git"}).String()
	return forkRead(ctx, root, destination, token, operation, value)
}

func forkRead(ctx context.Context, root, destination, token, operation, value string) ([]byte, error) {
	if localObservation(ctx) {
		return nil, errors.New(RemoteVerificationDeferred)
	}
	var args []string
	switch operation {
	case "ls-remote":
		if value == "" || strings.HasPrefix(value, "-") || strings.ContainsAny(value, " ~^:?*[\\\\") || strings.Contains(value, "..") || strings.Contains(value, "@{") || strings.HasSuffix(value, "/") || strings.HasSuffix(value, ".") || strings.Contains(value, "//") || value == "@" {
			return nil, fmt.Errorf("invalid fork branch")
		}
		for _, part := range strings.Split(value, "/") {
			if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
				return nil, fmt.Errorf("invalid fork branch")
			}
		}
		for _, r := range value {
			if r < 33 || r == 127 {
				return nil, fmt.Errorf("invalid fork branch")
			}
		}
		args = []string{"ls-remote", "--refs", destination, "refs/heads/" + value}
	case "fetch":
		if !regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`).MatchString(value) {
			return nil, fmt.Errorf("invalid fork commit")
		}
		args = []string{"fetch", "--no-write-fetch-head", destination, value}
	default:
		return nil, fmt.Errorf("unsupported fork read operation")
	}
	// The zero output cap preserves existing selected-read behavior intentionally.
	out, err := runNetworkCommand(ctx, root, false, 0, args, func(ctx context.Context) (*exec.Cmd, func(string) string, error) {
		// Do not resolve the normal writer credential, even for configuration probes.
		var env []string
		for _, item := range os.Environ() {
			key, _, _ := strings.Cut(item, "=")
			key = strings.ToUpper(key)
			if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "SWARM_GITHUB_") || key == "GH_TOKEN" || key == "GITHUB_TOKEN" || key == "SSH_AUTH_SOCK" {
				continue
			}
			env = append(env, item)
		}
		env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS="+os.DevNull, "GIT_NO_REPLACE_OBJECTS=1")
		probe := exec.CommandContext(ctx, "git", "config", "--null", "--name-only", "--get-regexp", `^(url\..*|credential\..*|http\..*|core\.(gitproxy|sshcommand|askpass|alternaterefscommand)|fetch\..*|submodule\..*|extensions\.partialclone|remote\..*://.*|remote\..*\.(vcs|uploadpack|receivepack|proxy|promisor|partialclonefilter)|include.*)$`)
		probe.Dir, probe.Env = root, env
		var keys bytes.Buffer
		probe.Stdout = &limitedWriter{dst: &keys, remaining: 1 << 20}
		err := probe.Run()
		if err != nil {
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				return nil, nil, fmt.Errorf("cannot inspect fork read configuration")
			}
		}
		if keys.Len() != 0 {
			return nil, nil, fmt.Errorf("fork read rejects repository transport configuration")
		}
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		cmd.Env = append(env, "GIT_CONFIG_COUNT=0")
		for _, pair := range [][2]string{{"core.hooksPath", os.DevNull}, {"core.fsmonitor", "false"}, {"credential.helper", ""}, {"http.followRedirects", "false"}, {"http.extraHeader", ""}, {"http." + destination + ".extraHeader", "AUTHORIZATION: basic " + basicAuth(token)}, {"protocol.allow", "never"}, {"protocol.https.allow", "always"}, {"protocol.http.allow", "always"}, {"gc.auto", "0"}, {"maintenance.auto", "false"}, {"fetch.recurseSubmodules", "false"}, {"submodule.recurse", "false"}, {"fetch.prune", "false"}, {"fetch.pruneTags", "false"}, {"fetch.writeCommitGraph", "false"}} {
			appendConfig(cmd, pair[0], pair[1])
		}
		return cmd, redactionFor(token).Redact, nil
	})
	redact := redactionFor(token).Redact
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		exit.Stderr = []byte(redact(string(exit.Stderr)))
	}
	return []byte(redact(string(out))), err
}
