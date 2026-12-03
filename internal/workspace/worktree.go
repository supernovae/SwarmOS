package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/supernovae/swarmos/internal/contract"
	"github.com/supernovae/swarmos/internal/harness"
	"github.com/supernovae/swarmos/internal/safefs"
	"github.com/supernovae/swarmos/internal/sandbox"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/supernovae/swarmos/internal/gitcredential"
)

const (
	ActiveMarkerStart = "<!-- swarm:active:start -->"
	ActiveMarkerEnd   = "<!-- swarm:active:end -->"
)

var (
	activeBlockRegex = regexp.MustCompile(`(?s)<!-- swarm:active:start -->.*?<!-- swarm:active:end -->(?:\r?\n){0,2}`)
)

func Slugify(title string) string { return contract.Slugify(title) }

func WorktreePath(repoRoot string, issueNum int) string {
	return filepath.Join(repoRoot, ".swarm", "worktrees", fmt.Sprintf("issue-%d", issueNum))
}

func BranchName(issueNum int, titleOrSlug string) string {
	return fmt.Sprintf("swarm/issue-%d-%s", issueNum, Slugify(titleOrSlug))
}

func ForkBranchName(issueNum int, claimID string) string {
	return fmt.Sprintf("swarm/issue-%d-%s", issueNum, strings.TrimSpace(claimID))
}

// DefaultForkRemote names a contributor's personal fork remote.
const DefaultForkRemote = "fork"

// DefaultUpstreamRemote names the project remote when none is selected.
const DefaultUpstreamRemote = "origin"

var remoteNameRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidateRemoteName rejects names that Git could read as an option, a URL,
// or a path before one is used as a command argument or ref component.
func ValidateRemoteName(name string) error {
	if !remoteNameRegex.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") {
		return fmt.Errorf("invalid git remote name %q", name)
	}
	return nil
}

// UpstreamRemoteOrDefault returns name, or origin when it is empty.
func UpstreamRemoteOrDefault(name string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	return DefaultUpstreamRemote
}

// ClaimCheckpoint returns where a claim's work is checkpointed: the recorded
// branch on origin (or the issue branch), or in fork mode a claim-scoped branch
// on the contributor's fork remote.
func ClaimCheckpoint(forkMode bool, forkRemote string, issueNum int, title, claimID, recorded string) (remote, branch string) {
	return ClaimCheckpointFrom(DefaultUpstreamRemote, forkMode, forkRemote, issueNum, title, claimID, recorded)
}

// ClaimCheckpointFrom is ClaimCheckpoint with same-repository checkpoints on
// the named upstream remote.
func ClaimCheckpointFrom(upstreamRemote string, forkMode bool, forkRemote string, issueNum int, title, claimID, recorded string) (remote, branch string) {
	remote, branch = UpstreamRemoteOrDefault(upstreamRemote), recorded
	if forkMode {
		remote = forkRemote
		if branch == "" {
			branch = ForkBranchName(issueNum, claimID)
		}
	}
	if branch == "" {
		branch = BranchName(issueNum, title)
	}
	return remote, branch
}

func FetchCommit(repoRoot, remoteName, sha string) error {
	if strings.TrimSpace(remoteName) == "" {
		remoteName = "origin"
	}
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return fmt.Errorf("empty commit SHA")
	}
	if _, err := resolveCommit(repoRoot, sha); err == nil {
		return nil
	}
	if _, err := gitOutput(repoRoot, "remote", "get-url", remoteName); err != nil {
		return fmt.Errorf("remote %q is not configured: %w", remoteName, err)
	}
	if _, err := gitOutput(repoRoot, "fetch", "--no-write-fetch-head", remoteName, sha); err != nil {
		return fmt.Errorf("fetch commit %s from %s: %w", sha, remoteName, err)
	}
	return nil
}

// ResolveRemoteGitHubSlug resolves a git remote's owner/repo slug and rejects
// missing remotes or a fork remote that points to the same URL as origin.
func ResolveRemoteGitHubSlug(repoRoot, remoteName string) (string, error) {
	return ResolveForkRemoteSlug(repoRoot, DefaultUpstreamRemote, remoteName)
}

// ResolveForkRemoteSlug resolves a git remote's owner/repo slug. Any remote
// other than upstreamRemote must not point to the same URL as the upstream.
func ResolveForkRemoteSlug(repoRoot, upstreamRemote, remoteName string) (string, error) {
	remoteName = strings.TrimSpace(remoteName)
	upstreamRemote = UpstreamRemoteOrDefault(upstreamRemote)
	if remoteName == "" {
		return "", fmt.Errorf("remote name is required")
	}
	if err := ValidateRemoteName(remoteName); err != nil {
		return "", err
	}
	rawURL, err := gitOutput(repoRoot, "remote", "get-url", remoteName)
	if err != nil {
		return "", fmt.Errorf("git remote %q is not configured: %w", remoteName, err)
	}
	rawURL = strings.TrimSpace(rawURL)
	if remoteName != upstreamRemote {
		if upstreamURL, upErr := gitOutput(repoRoot, "remote", "get-url", upstreamRemote); upErr == nil {
			if strings.TrimSpace(upstreamURL) == rawURL {
				return "", fmt.Errorf("fork remote %q must not point to the same URL as upstream %s", remoteName, upstreamRemote)
			}
		}
	}
	if explicit, cfgErr := gitOutput(repoRoot, "config", "--get", "remote."+remoteName+".swarmSlug"); cfgErr == nil {
		if slug := strings.TrimSpace(explicit); strings.Count(slug, "/") == 1 {
			return slug, nil
		}
	}
	return parseGitRemoteSlug(rawURL)
}

func parseGitRemoteSlug(rawURL string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if u == "" {
		return "", fmt.Errorf("empty git remote URL")
	}
	if strings.Contains(u, "://") {
		parsed, err := url.Parse(u)
		if err != nil {
			return "", fmt.Errorf("parse remote URL %q: %w", rawURL, err)
		}
		path := strings.Trim(strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), ".git"), "/")
		parts := strings.Split(path, "/")
		if len(parts) >= 2 && parts[len(parts)-2] != "" && parts[len(parts)-1] != "" {
			return parts[len(parts)-2] + "/" + parts[len(parts)-1], nil
		}
		return "", fmt.Errorf("could not extract owner/repo from remote URL %q", rawURL)
	}
	if idx := strings.Index(u, ":"); idx > 0 && !strings.Contains(u[:idx], "/") && !strings.Contains(u[:idx], `\`) {
		path := strings.Trim(strings.TrimSuffix(u[idx+1:], ".git"), "/")
		parts := strings.Split(path, "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0] + "/" + parts[1], nil
		}
	}
	cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSuffix(u, ".git")))
	parts := strings.Split(strings.Trim(cleaned, "/"), "/")
	if len(parts) >= 2 && parts[len(parts)-2] != "" && parts[len(parts)-1] != "" {
		return parts[len(parts)-2] + "/" + parts[len(parts)-1], nil
	}
	return "", fmt.Errorf("could not extract GitHub owner/repo from remote URL %q", rawURL)
}

// PushForkCheckpoint pushes a local checkpoint commit to the verified fork
// remote using explicit --force-with-lease expectations (never to origin).
func PushForkCheckpoint(ctx context.Context, repoRoot, forkRemote, branch, headSHA string) error {
	return PushForkCheckpointFrom(ctx, repoRoot, DefaultUpstreamRemote, forkRemote, branch, headSHA)
}

// PushForkCheckpointFrom is PushForkCheckpoint that never pushes to the named
// upstream remote.
func PushForkCheckpointFrom(ctx context.Context, repoRoot, upstreamRemote, forkRemote, branch, headSHA string) error {
	forkRemote = strings.TrimSpace(forkRemote)
	upstreamRemote = UpstreamRemoteOrDefault(upstreamRemote)
	if forkRemote == "" || strings.EqualFold(forkRemote, upstreamRemote) {
		if upstreamRemote == DefaultUpstreamRemote {
			return fmt.Errorf("fork checkpoint push requires a non-origin fork remote (got %q)", forkRemote)
		}
		return fmt.Errorf("fork checkpoint push requires a fork remote other than upstream %s (got %q)", upstreamRemote, forkRemote)
	}
	if err := ValidateRemoteName(forkRemote); err != nil {
		return err
	}
	if !strings.HasPrefix(branch, "swarm/issue-") || strings.Contains(branch, "..") || strings.TrimSpace(headSHA) == "" {
		return fmt.Errorf("invalid fork checkpoint branch %q or head SHA %q", branch, headSHA)
	}
	if err := RejectRecoveryOutput(ctx, repoRoot, headSHA); err != nil {
		return err
	}
	branchRef := "refs/heads/" + branch
	lsOut, err := gitOutputContext(ctx, repoRoot, "ls-remote", "--refs", forkRemote, branchRef)
	if err != nil {
		return fmt.Errorf("query fork remote %q for %s: %w", forkRemote, branch, err)
	}
	observedSHA := ""
	if trimmed := strings.TrimSpace(lsOut); trimmed != "" {
		fields := strings.Fields(trimmed)
		if len(fields) != 2 || fields[1] != branchRef {
			return fmt.Errorf("invalid ls-remote output from fork remote %q for %s", forkRemote, branchRef)
		}
		observedSHA = fields[0]
	}
	leaseArg := branchRef + ":" + observedSHA
	if _, err := gitOutputContext(ctx, repoRoot, "push", forkRemote, "--force-with-lease="+leaseArg, headSHA+":"+branchRef); err != nil {
		return fmt.Errorf("push checkpoint to fork remote %q: %w", forkRemote, err)
	}
	return nil
}

// ResolveBase resolves the immutable commit used to create a worktree. When
// origin exists, its advertised default branch is authoritative; a local
// checkout branch must never become the base accidentally.
func ResolveBase(repoRoot string) (string, error) {
	return ResolveBaseFrom(repoRoot, DefaultUpstreamRemote)
}

// ResolveBaseFrom is ResolveBase with the named upstream remote's default
// branch as the authority. Only a missing origin falls back to local HEAD; a
// missing named upstream remote is an error.
func ResolveBaseFrom(repoRoot, upstreamRemote string) (string, error) {
	return ResolveBaseFromContext(context.Background(), repoRoot, upstreamRemote)
}

// ResolveBaseFromContext preserves caller cancellation during discovery.
func ResolveBaseFromContext(ctx context.Context, repoRoot, upstreamRemote string) (string, error) {
	upstreamRemote = UpstreamRemoteOrDefault(upstreamRemote)
	if err := ValidateRemoteName(upstreamRemote); err != nil {
		return "", err
	}
	if _, err := gitOutputContext(ctx, repoRoot, "rev-parse", "--show-toplevel"); err != nil {
		return "", fmt.Errorf("resolve repository root: %w", err)
	}
	if _, err := gitOutputContext(ctx, repoRoot, "remote", "get-url", upstreamRemote); err != nil {
		if !errors.Is(err, errGitFailed) {
			return "", err
		}
		if upstreamRemote != DefaultUpstreamRemote {
			return "", MissingUpstreamRemoteError(upstreamRemote)
		}
		out, err := gitOutputContext(ctx, repoRoot, "rev-parse", "--verify", "HEAD^{commit}")
		return strings.TrimSpace(out), err
	}
	return resolveAdvertisedDefault(ctx, repoRoot, upstreamRemote)
}

// ResolveTrustedDefault resolves the upstream remote's advertised default
// branch commit with no fallback: a missing remote, even origin, is an error.
func ResolveTrustedDefault(repoRoot, upstreamRemote string) (string, error) {
	return ResolveTrustedDefaultContext(context.Background(), repoRoot, upstreamRemote)
}

// ResolveTrustedDefaultContext preserves caller cancellation during discovery.
func ResolveTrustedDefaultContext(ctx context.Context, repoRoot, upstreamRemote string) (string, error) {
	upstreamRemote = UpstreamRemoteOrDefault(upstreamRemote)
	if err := ValidateRemoteName(upstreamRemote); err != nil {
		return "", err
	}
	if _, err := gitOutputContext(ctx, repoRoot, "rev-parse", "--show-toplevel"); err != nil {
		return "", fmt.Errorf("resolve repository root: %w", err)
	}
	if _, err := gitOutputContext(ctx, repoRoot, "remote", "get-url", upstreamRemote); err != nil {
		if !errors.Is(err, errGitFailed) {
			return "", err
		}
		return "", MissingUpstreamRemoteError(upstreamRemote)
	}
	_, tip, err := ResolveTrustedTargetBranch(ctx, repoRoot, upstreamRemote, "")
	return tip, err
}

func resolveAdvertisedDefault(ctx context.Context, repoRoot, upstreamRemote string) (string, error) {
	if _, err := gitOutputContext(ctx, repoRoot, "fetch", "--no-write-fetch-head", "--prune", upstreamRemote); err != nil {
		return "", fmt.Errorf("fetch %s before resolving base: %w", upstreamRemote, err)
	}
	if _, err := gitOutputContext(ctx, repoRoot, "remote", "set-head", upstreamRemote, "--auto"); err != nil {
		return "", fmt.Errorf("discover advertised %s default branch: %w", upstreamRemote, err)
	}
	out, err := gitOutputContext(ctx, repoRoot, "symbolic-ref", "--quiet", "refs/remotes/"+upstreamRemote+"/HEAD")
	if err != nil {
		return "", fmt.Errorf("%s has no advertised default branch: %w", upstreamRemote, err)
	}
	out, err = gitOutputContext(ctx, repoRoot, "rev-parse", "--verify", strings.TrimSpace(out)+"^{commit}")
	return strings.TrimSpace(out), err
}

// MissingUpstreamRemoteError names a selected upstream remote that is not
// configured and how to fix it.
func MissingUpstreamRemoteError(upstreamRemote string) error {
	return fmt.Errorf("upstream remote %q is not configured; add it with git remote add %s <project-url>, or pass --upstream-remote <project-remote>", upstreamRemote, upstreamRemote)
}

// ProvisionAt creates or reopens exactly the requested worktree branch.
// It never resets an existing branch and refuses an unrelated directory.
func ProvisionAt(repoRoot string, issueNum int, title, baseSHA, branch, headSHA string) (string, string, error) {
	return ProvisionFromRemoteAt(repoRoot, DefaultUpstreamRemote, issueNum, title, baseSHA, branch, headSHA)
}

// ProvisionFromRemoteAt creates or reopens the requested worktree branch,
// fetching baseSHA from origin if needed and restoring any pinned checkpoint
// headSHA from checkpointRemote ("origin" in same-repo mode, or the verified
// fork remote in --fork mode).
// Callers that know a previous approved base use ProvisionWithContext.
func ProvisionFromRemoteAt(repoRoot, checkpointRemote string, issueNum int, title, baseSHA, branch, headSHA string, recovery ...*DroppedCheckpoint) (string, string, error) {
	var dropped *DroppedCheckpoint
	if len(recovery) > 0 {
		dropped = recovery[0]
	}
	return provisionFromRemote(repoRoot, DefaultUpstreamRemote, checkpointRemote, issueNum, title, baseSHA, branch, headSHA, dropped)
}

// provisionFromRemote fetches the approved base from upstreamRemote; only a
// checkpoint on that same remote is a same-repository checkpoint.
func provisionFromRemote(repoRoot, upstreamRemote, checkpointRemote string, issueNum int, title, baseSHA, branch, headSHA string, dropped *DroppedCheckpoint) (string, string, error) {
	upstreamRemote = UpstreamRemoteOrDefault(upstreamRemote)
	if err := ValidateRemoteName(upstreamRemote); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(checkpointRemote) == "" {
		checkpointRemote = upstreamRemote
	}
	if err := ValidateRemoteName(checkpointRemote); err != nil {
		return "", "", err
	}
	if dropped != nil {
		if checkpointRemote != upstreamRemote || headSHA != "" {
			return "", "", fmt.Errorf("invalid checkpoint recovery context")
		}
		return provisionDroppedCheckpoint(repoRoot, upstreamRemote, issueNum, title, baseSHA, dropped)
	}
	if issueNum <= 0 || baseSHA == "" {
		return "", "", errors.New("issue number and approved base SHA are required")
	}
	if branch == "" {
		branch = BranchName(issueNum, title)
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", "", err
	}
	resolvedBase, err := resolveCommit(absRoot, baseSHA)
	if err != nil {
		if fetchErr := FetchCommit(absRoot, upstreamRemote, baseSHA); fetchErr == nil {
			resolvedBase, err = resolveCommit(absRoot, baseSHA)
		}
		if err != nil {
			return "", "", fmt.Errorf("resolve approved base %q: %w", baseSHA, err)
		}
	}
	baseSHA = resolvedBase
	if headSHA != "" {
		observation := InspectCheckpoint(context.Background(), absRoot, checkpointRemote, issueNum, branch, headSHA)
		remoteConfigured := false
		if _, err := gitOutput(absRoot, "remote", "get-url", checkpointRemote); err == nil {
			remoteConfigured = true
		}
		if (remoteConfigured && observation.RemoteBranch.SHA != headSHA) ||
			(!observation.LocalBranch.Missing && observation.LocalBranch.SHA != headSHA) ||
			(!observation.Worktree.Missing && (observation.Worktree.SHA != headSHA || observation.AttachedBranch != branch)) {
			return "", "", &CheckpointDivergenceError{Issue: issueNum, State: observation}
		}
		if _, err := gitOutput(absRoot, "remote", "get-url", checkpointRemote); err == nil {
			remote, err := gitOutput(absRoot, "ls-remote", "--refs", checkpointRemote, "refs/heads/"+branch)
			if err != nil {
				return "", "", err
			}
			fields := strings.Fields(remote)
			if len(fields) != 2 || fields[0] != headSHA {
				return "", "", fmt.Errorf("remote branch %q on %s does not match approved checkpoint %s", branch, checkpointRemote, headSHA)
			}
			if _, err := gitOutput(absRoot, "fetch", "--no-write-fetch-head", checkpointRemote, headSHA); err != nil {
				return "", "", fmt.Errorf("fetch pinned checkpoint from %s: %w", checkpointRemote, err)
			}
		}
	}
	checkpoint := headSHA
	if checkpoint == "" {
		checkpoint = baseSHA
	}
	if _, err := gitOutput(absRoot, "merge-base", "--is-ancestor", baseSHA, checkpoint); err != nil {
		if headSHA != "" && checkpointRemote == upstreamRemote {
			return "", "", fmt.Errorf("checkpoint %s does not descend from approved base %s; to continue it, reconcile the branch without resetting it; %s: %w", checkpoint, baseSHA, DiscardCheckpointHint(issueNum, headSHA), err)
		}
		return "", "", fmt.Errorf("checkpoint %s does not descend from approved base %s; reconcile the branch without resetting it: %w", checkpoint, baseSHA, err)
	}
	wtPath := WorktreePath(absRoot, issueNum)
	safe, err := safefs.Open(absRoot)
	if err != nil {
		return "", "", err
	}
	defer safe.Close()
	parents, err := safe.Sub(filepath.Join(".swarm", "worktrees"), true, 0755)
	if err != nil {
		return "", "", err
	}
	defer parents.Close()
	if info, err := os.Lstat(wtPath); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("worktree path %q must be a real directory", wtPath)
		}
		if err := verifyWorktree(wtPath, branch, checkpoint); err != nil {
			if headSHA == "" {
				return "", "", fmt.Errorf("%w; %s", err, RecoveryHint(issueNum, wtPath, branch))
			}
			return "", "", err
		}
		if headSHA == "" {
			if err := verifyUncheckpointedWorktree(wtPath, checkpoint); err != nil {
				return "", "", fmt.Errorf("%w; %s", err, RecoveryHint(issueNum, wtPath, branch))
			}
		}
		if err := configureWorktreeExclude(wtPath); err != nil {
			return "", "", err
		}
		return wtPath, branch, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	_, _ = gitOutput(absRoot, "worktree", "prune")

	if headSHA != "" {
		if existing, err := resolveCommit(absRoot, branch); err == nil && existing != headSHA {
			return "", "", fmt.Errorf("existing branch %q is %s, expected checkpoint %s", branch, existing, headSHA)
		}
		if _, err := gitOutput(absRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
			if _, err := gitOutput(absRoot, "branch", branch, headSHA); err != nil {
				return "", "", fmt.Errorf("create checkpoint branch: %w", err)
			}
		}
	} else if _, err := gitOutput(absRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		if _, err := gitOutput(absRoot, "branch", branch, baseSHA); err != nil {
			return "", "", fmt.Errorf("create worktree branch: %w", err)
		}
	}
	if existing, err := resolveCommit(absRoot, branch); err == nil && existing != checkpoint {
		return "", "", fmt.Errorf("existing branch %q is at %s, expected approved checkpoint %s; preserve it under another branch with git branch -m %s %s before retrying", branch, existing, checkpoint, shellQuote(branch), shellQuote(fmt.Sprintf("swarm-backup/issue-%d", issueNum)))
	}
	if _, err := gitOutput(absRoot, "worktree", "add", "--", wtPath, branch); err != nil {
		return "", "", fmt.Errorf("add worktree: %w", err)
	}
	if err := verifyWorktree(wtPath, branch, headSHA); err != nil {
		return "", "", err
	}
	if err := configureWorktreeExclude(wtPath); err != nil {
		return "", "", err
	}
	return wtPath, branch, nil
}

// CheckpointOptions describes the task and reason for a worktree checkpoint.
type CheckpointOptions struct {
	WorkUnit *contract.WorkUnit
	Purpose  string // implement, repair, or submit
	Detail   string // empty (concise), concise, or detailed
}

// Checkpoint commits the worktree's current changes without rewriting history.
// Publication belongs to the fenced coordination store, never this helper.
func Checkpoint(ctx context.Context, wtPath, branch string, opts CheckpointOptions) (string, error) {
	if branch == "" {
		return "", errors.New("checkpoint branch is required")
	}
	if opts.WorkUnit == nil || opts.WorkUnit.IssueNumber <= 0 || strings.TrimSpace(opts.WorkUnit.Title) == "" {
		return "", errors.New("checkpoint requires a work unit with issue number and title")
	}
	if err := contract.ValidateCommitMessageDetail(opts.Detail); err != nil {
		return "", err
	}
	var action string
	switch opts.Purpose {
	case "implement":
		action = ""
	case "repair":
		action = "Repair validation"
	case "submit":
		action = "Finalize"
	default:
		return "", fmt.Errorf("invalid checkpoint purpose %q", opts.Purpose)
	}
	if err := verifyWorktree(wtPath, branch, ""); err != nil {
		return "", err
	}
	if err := RejectRecoveryOutput(ctx, wtPath, "HEAD"); err != nil {
		return "", err
	}
	if err := CleanEphemeralHarnessMarkers(wtPath); err != nil {
		return "", err
	}
	status, err := gitOutputContext(ctx, wtPath, "status", "--porcelain=v1")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(status) != "" {
		if err := stageCheckpointFiles(ctx, wtPath); err != nil {
			return "", err
		}
		// Staged changes can cancel unstaged changes, leaving no commit to make.
		diff, err := gitOutputContext(ctx, wtPath, "diff", "--cached", "--name-status", "-z", "--no-renames", "HEAD")
		if err != nil {
			return "", err
		}
		if diff != "" {
			suffix := fmt.Sprintf(" (#%d)", opts.WorkUnit.IssueNumber)
			prefix := ""
			if action != "" {
				prefix = action + ": "
			}
			title := checkpointText(opts.WorkUnit.Title)
			title = truncateCheckpointText(title, 72-len(prefix)-len(suffix))
			subject := prefix + title + suffix
			args := []string{"commit", "-m", subject}
			if opts.Detail == "detailed" {
				args = append(args, "-m", checkpointBody(opts.WorkUnit.Objective, diff))
			}
			if _, err := gitOutputContext(ctx, wtPath, args...); err != nil {
				return "", fmt.Errorf("commit checkpoint: %w", err)
			}
		}
	}
	head, err := resolveCommit(wtPath, "HEAD")
	if err != nil {
		return "", err
	}
	return head, nil
}

// checkpointText keeps arbitrary task text on a single safe line.
func checkpointText(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == utf8.RuneError
	}), " ")
}

func truncateCheckpointText(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	// Keep rune boundaries and reserve space for the ellipsis.
	var end int
	for i, r := range s {
		if i+utf8.RuneLen(r) > maxBytes-3 {
			break
		}
		end = i + utf8.RuneLen(r)
	}
	if maxBytes < 3 {
		return s[:0]
	}
	return strings.TrimSpace(s[:end]) + "..."
}

func truncateCheckpointPath(path string) string {
	const maxBytes = 160
	if len(path) <= maxBytes {
		return path
	}
	end := 0
	for i := range path {
		if i > maxBytes-3 {
			break
		}
		end = i
	}
	return path[:end] + "..."
}

func checkpointBody(objective, diff string) string {
	var body strings.Builder
	if objective = truncateCheckpointText(checkpointText(objective), 500); objective != "" {
		body.WriteString("Objective: ")
		body.WriteString(objective)
		body.WriteString("\n\n")
	}
	// --name-status -z --no-renames emits status\0path\0 pairs, in Git's
	// stable pathname ordering. Only these staged paths inform the message.
	parts := strings.Split(diff, "\x00")
	count := (len(parts) - 1) / 2
	body.WriteString("Staged changes (")
	body.WriteString(strconv.Itoa(count))
	body.WriteString(" file")
	if count != 1 {
		body.WriteByte('s')
	}
	body.WriteString("):")
	const maxFiles = 20
	for i := 0; i < count && i < maxFiles; i++ {
		var kind string
		switch parts[2*i] {
		case "A":
			kind = "added"
		case "D":
			kind = "deleted"
		default:
			kind = "modified"
		}
		body.WriteString("\n- ")
		body.WriteString(kind)
		body.WriteByte(' ')
		body.WriteString(strconv.Quote(truncateCheckpointPath(parts[2*i+1])))
	}
	if count > maxFiles {
		body.WriteString("\n- ... and ")
		body.WriteString(strconv.Itoa(count - maxFiles))
		body.WriteString(" more files")
	}
	return body.String()
}

var errGitFailed = errors.New("git command failed")

func gitOutput(repoRoot string, args ...string) (string, error) {
	return gitOutputContext(context.Background(), repoRoot, args...)
}

// gitOutputError preserves both the workspace sentinel and typed Git cause while
// displaying only sanitized diagnostics.
type gitOutputError struct {
	message string
	cause   error
}

func (e *gitOutputError) Error() string   { return e.message }
func (e *gitOutputError) Unwrap() []error { return []error{errGitFailed, e.cause} }

func gitOutputContext(ctx context.Context, repoRoot string, args ...string) (string, error) {
	cmd, redact, err := gitcredential.Command(ctx, repoRoot, args...)
	if err != nil {
		return "", &gitOutputError{message: "git command failed: command setup failed", cause: err}
	}
	var out []byte
	if gitcredential.IsNetwork(args) {
		out, err = gitcredential.Network(ctx, repoRoot, true, args...)
	} else {
		out, err = cmd.CombinedOutput()
	}
	if err != nil {
		return "", &gitOutputError{message: fmt.Sprintf("%s: git %s: %s: %s", errGitFailed, redact(strings.Join(args, " ")), redact(strings.TrimSpace(normalizeGitOutput(string(out)))), redact(err.Error())), cause: err}
	}
	return redact(string(out)), nil
}

func resolveCommit(repoRoot, revision string) (string, error) {
	out, err := gitOutput(repoRoot, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func verifyWorktree(wtPath, branch, expectedHead string) error {
	gitEntry, err := os.Lstat(filepath.Join(wtPath, ".git"))
	if err != nil || !gitEntry.Mode().IsRegular() {
		return fmt.Errorf("existing path %q is not a registered linked worktree", wtPath)
	}
	top, err := gitOutput(wtPath, "rev-parse", "--show-toplevel")
	if err != nil || !samePath(strings.TrimSpace(top), wtPath) {
		return fmt.Errorf("existing worktree %q is not the requested git worktree", wtPath)
	}
	currentBranch, err := gitOutput(wtPath, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(currentBranch) != branch {
		return fmt.Errorf("worktree %q is on branch %q, expected %q", wtPath, strings.TrimSpace(currentBranch), branch)
	}
	if expectedHead != "" {
		head, err := resolveCommit(wtPath, "HEAD")
		if err != nil {
			return err
		}
		if head != expectedHead {
			return fmt.Errorf("worktree %q is at %s, expected checkpoint %s", wtPath, head, expectedHead)
		}
	}
	return nil
}

// verifyUncheckpointedWorktree permits only coordinator-generated instruction
// pointers before the first checkpoint. All ordinary candidate changes require
// an explicit checkpoint; a fresh claim cannot adopt a prior worker's files.
func verifyUncheckpointedWorktree(wtPath, base string) error {
	status, err := gitOutput(wtPath, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return err
	}
	pointerPaths := instructionPaths(wtPath)
	reject := func() error {
		return fmt.Errorf("worktree %q contains uncommitted changes without a recorded checkpoint; to keep them as this task's implementation, run swarm issue stage <issue> --phase implement while your claim is active, otherwise move them aside before retrying", wtPath)
	}
	for _, entry := range strings.Split(status, "\x00") {
		if entry == "" {
			continue
		}
		if len(entry) < 4 || entry[2] != ' ' {
			return reject()
		}
		name := entry[3:]
		if !pointerPaths[name] {
			return reject()
		}
		if strings.ContainsAny(entry[:2], "RCDU") {
			return reject()
		}
		current, err := safefs.ReadFile(wtPath, name, 16<<20)
		if err != nil {
			return reject()
		}
		listing, err := gitOutput(wtPath, "ls-tree", "-z", base, "--", name)
		if err != nil {
			return err
		}
		expected := ""
		expectedExecutable := false
		if listing != "" {
			fields := strings.Fields(strings.SplitN(listing, "\t", 2)[0])
			if len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") {
				return reject()
			}
			expectedExecutable = fields[0] == "100755"
			expected, err = gitOutput(wtPath, "show", base+":"+name)
			if err != nil {
				return err
			}
		}
		// Git may check out Markdown with CRLF on Windows while storing LF blobs.
		// Compare instruction content with consistent line endings; retain the
		// original bytes when removing or refreshing the generated pointer.
		cleaned := activeBlockRegex.ReplaceAllString(string(current), "")
		if strings.ReplaceAll(cleaned, "\r\n", "\n") != strings.ReplaceAll(expected, "\r\n", "\n") {
			return reject()
		}
		// Git ignores executable bits on Windows; on other platforms preserve them.
		if runtime.GOOS != "windows" {
			info, err := os.Lstat(filepath.Join(wtPath, name))
			if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm()&0111 != 0) != expectedExecutable {
				return reject()
			}
		}
	}
	return nil
}

func samePath(a, b string) bool {
	aAbs, errA := filepath.Abs(a)
	bAbs, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(aAbs); err == nil {
		aAbs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(bAbs); err == nil {
		bAbs = resolved
	}
	return filepath.Clean(aAbs) == filepath.Clean(bAbs)
}

func showHarnessFile(worktreePath, baseSHA, path string) (string, error) {
	return showHarnessFileContext(context.Background(), worktreePath, baseSHA, path)
}

func showHarnessFileContext(ctx context.Context, worktreePath, baseSHA, path string) (string, error) {
	out, err := gitcredential.ReadBaseFile(ctx, worktreePath, baseSHA, path)
	if err != nil {
		return "", fmt.Errorf("load approved harness file %q: %w", path, err)
	}
	return string(out), nil
}

// CompileHarnessBundleAt builds the active prompt only from base-pinned
// harness instructions so a candidate cannot alter its own execution policy.
func CompileHarnessBundleAt(worktreePath string, wu *contract.WorkUnit, wf *contract.WorkflowSpec, artifacts []contract.Artifact, role string, effectiveGate contract.GateMode, baseSHA string, prReview ...bool) error {
	return CompileHarnessBundleWithCapabilitiesAt(worktreePath, wu, wf, artifacts, role, effectiveGate, baseSHA, nil, prReview...)
}

// CompileHarnessBundleWithCapabilitiesAt accepts observations supplied by the
// coordinator. Missing observations remain not probed; Markdown grants nothing.
func CompileHarnessBundleWithCapabilitiesAt(worktreePath string, wu *contract.WorkUnit, wf *contract.WorkflowSpec, artifacts []contract.Artifact, role string, effectiveGate contract.GateMode, baseSHA string, report *sandbox.ToolCapabilityReport, prReview ...bool) error {
	return CompileHarnessBundleWithCapabilitiesAtContext(context.Background(), worktreePath, wu, wf, artifacts, role, effectiveGate, baseSHA, report, prReview...)
}

func CompileHarnessBundleWithCapabilitiesAtContext(ctx context.Context, worktreePath string, wu *contract.WorkUnit, wf *contract.WorkflowSpec, artifacts []contract.Artifact, role string, effectiveGate contract.GateMode, baseSHA string, report *sandbox.ToolCapabilityReport, prReview ...bool) error {

	if role == "" {
		role = "planner"
	}
	rolePrompt, err := harness.LoadRolePromptAtContext(ctx, worktreePath, role, baseSHA)
	if err != nil {
		return err
	}
	projectDoc, err := showHarnessFileContext(ctx, worktreePath, baseSHA, ".swarm/project.md")
	if err != nil {
		return err
	}
	archDoc, err := showHarnessFileContext(ctx, worktreePath, baseSHA, ".swarm/architecture.md")
	if err != nil {
		return err
	}
	convDoc, err := showHarnessFileContext(ctx, worktreePath, baseSHA, ".swarm/conventions.md")
	if err != nil {
		return err
	}
	validationDoc, err := showHarnessFileContext(ctx, worktreePath, baseSHA, ".swarm/validation/required-checks.yaml")
	if err != nil {
		return err
	}
	guidance := bundleGuidance{effectiveGate: effectiveGate}
	if report != nil {
		guidance.capabilities = sandbox.FormatToolCapabilities(*report)
	}
	if content, optErr := showHarnessFileContext(ctx, worktreePath, baseSHA, ".swarm/goals.md"); optErr == nil && strings.TrimSpace(content) != "" {
		guidance.policy = append(guidance.policy, strings.TrimSpace(content))
	}
	// SKILLS.md documents the swarm command lifecycle for interactive sessions
	// and maintainers. Headless roles never run swarm, so it is indexed with an
	// approved copy instead of being inlined into every role prompt.
	if content, optErr := showHarnessFileContext(ctx, worktreePath, baseSHA, ".swarm/SKILLS.md"); optErr == nil && strings.TrimSpace(content) != "" {
		manual, err := parseGuidanceSkill(".swarm/SKILLS.md", content)
		if err != nil {
			return err
		}
		if manual.description == "" {
			manual.description = "swarm command lifecycle for interactive sessions; read it when a step needs a swarm command"
		}
		guidance.skills = append(guidance.skills, manual)
	}
	rules, err := approvedMarkdownFiles(ctx, worktreePath, baseSHA, ".swarm/rules")
	if err != nil {
		return err
	}
	for _, f := range rules {
		content, err := showHarnessFileContext(ctx, worktreePath, baseSHA, f)
		if err != nil {
			return err
		}
		if strings.TrimSpace(content) != "" {
			guidance.policy = append(guidance.policy, strings.TrimSpace(content))
		}
	}
	skills, err := approvedMarkdownFiles(ctx, worktreePath, baseSHA, ".swarm/skills")
	if err != nil {
		return err
	}
	for _, f := range skills {
		content, err := showHarnessFileContext(ctx, worktreePath, baseSHA, f)
		if err != nil {
			return err
		}
		skill, err := parseGuidanceSkill(f, content)
		if err != nil {
			return err
		}
		guidance.skills = append(guidance.skills, skill)
	}
	var budgetDoc string
	cfg, cfgErr := harness.LoadConfigAtContext(ctx, worktreePath, baseSHA)
	if cfgErr != nil {
		// Only an absent config is compatible with legacy non-planner fixtures.
		files, listErr := gitOutput(worktreePath, "ls-tree", "--name-only", baseSHA, "--", ".swarm/config.yaml")
		if role == "planner" || listErr != nil || strings.TrimSpace(files) != "" {
			return fmt.Errorf("load approved policy: %w", cfgErr)
		}
	}
	if cfgErr == nil {
		if cfg.Execution.BrowserProfile && (role == "developer" || role == "tester") {
			guidance.policy = append(guidance.policy, "Browser profile enabled by approved-base policy. For delegated tools, run the preview server and Chromium in one swarm_shell command; each command has its own private loopback and a two-minute lifetime. Use the read-only Playwright Chromium headless shell with --no-sandbox and fresh task-local --user-data-dir paths. Write DOM, PNG and logs to task output files. Start python3 -m http.server --bind 127.0.0.1, wait for readiness, run Chromium --dump-dom and --screenshot, assert outputs and trap server cleanup in the same command. Codex agents run browser checks through Bubblewrap required-check validation; the Codex shell does not gain this profile.")
		}

		if profile := contract.SelectProfile(wu, cfg.Profiles); profile != nil {
			variant, err := harness.LoadPromptVariantAtContext(ctx, worktreePath, role, profile.PromptVariant, baseSHA)
			if err != nil {
				return err
			}
			profileDoc := "## Execution profile: " + profile.Name + "\n\n"
			if variant = strings.TrimSpace(variant); variant != "" {
				profileDoc += variant + "\n\n"
			}
			for _, evidence := range profile.Evidence {
				profileDoc += "- " + evidence + "\n"
			}
			guidance.profileName = profile.Name
			guidance.profileDoc = profileDoc
		}
	}
	if role == "planner" {
		if budgetDoc, err = claimBudgetDoc(cfg.Lease); err != nil {
			return err
		}
	}
	guidance.prReview = len(prReview) > 0 && prReview[0]
	return compileHarnessBundle(worktreePath, wu, wf, artifacts, role, rolePrompt, projectDoc, archDoc, convDoc, validationDoc, budgetDoc, guidance)
}

// approvedMarkdownFiles lists Markdown files under dir in the approved base,
// sorted by path. A directory missing from the base lists nothing.
func approvedMarkdownFiles(ctx context.Context, worktreePath, baseSHA, dir string) ([]string, error) {
	out, err := gitOutputContext(ctx, worktreePath, "ls-tree", "-r", "-z", baseSHA, "--", dir)
	if err != nil {
		return nil, fmt.Errorf("list approved guidance in %s: %w", dir, err)
	}
	var files []string
	for _, record := range strings.Split(out, "\x00") {
		metadata, name, ok := strings.Cut(record, "\t")
		if !ok || (name != dir && !strings.HasSuffix(strings.ToLower(name), ".md")) {
			continue
		}
		mode, _, _ := strings.Cut(metadata, " ")
		if mode != "100644" && mode != "100755" {
			return nil, fmt.Errorf("approved guidance %q must be a regular file", name)
		}
		files = append(files, name)
	}
	sort.Strings(files)
	return files, nil
}

// claimBudgetDoc states the approved total claim budget the planner sizes the
// work against. It is the policy total, not the time left on any claim.
func claimBudgetDoc(lc contract.LeaseConfig) (string, error) {
	per, total, err := lc.ClaimBudget()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("## Claim budget\n\nThe approved lease policy grants %s per lease and up to %d renewals, so the total claim budget is %s (lease.duration × (1 + max_renewals)). Planning, implementation, and validation of this WorkUnit must all finish within %s. If they cannot, recommend a split as your role instructions describe.", per, lc.MaxRenewals, total, total), nil
}

func compileHarnessBundle(worktreePath string, wu *contract.WorkUnit, wf *contract.WorkflowSpec, artifacts []contract.Artifact, role, rolePrompt, projectDoc, archDoc, convDoc, validationDoc, budgetDoc string, guidance bundleGuidance) error {
	if guidance.effectiveGate == "" {
		return fmt.Errorf("effective plan gate is missing; rerun swarm issue approve")
	}
	if err := contract.ValidateGate(guidance.effectiveGate); err != nil {
		return err
	}
	safe, err := safefs.Open(worktreePath)
	if err != nil {
		return err
	}
	defer safe.Close()
	active, err := safe.Sub(filepath.Join(".swarm", "active"), true, 0755)
	if err != nil {
		return err
	}
	defer active.Close()
	// Rebuild approved copies before any prompt is written, so a failed
	// cleanup never leaves a new prompt pointing at stale guidance.
	archText, archSnapshot := renderArchitecture(archDoc)
	if err := writeApprovedGuidance(active, guidance.skills, archDoc, archSnapshot); err != nil {
		return err
	}
	if role == "tester" {
		if err := active.WriteFile(guidanceDir+"/ACCEPTANCE_EVIDENCE.md", contract.AcceptanceEvidenceTemplate(wu.Acceptance), 0o644); err != nil {
			return fmt.Errorf("write tester acceptance template: %w", err)
		}
	}
	if rawJSON, err := json.MarshalIndent(wu, "", "  "); err == nil {
		if err := active.WriteFile("workunit.json", rawJSON, 0o644); err != nil {
			return err
		}
	}
	if role == "planner" && !guidance.prReview {
		artifacts = append([]contract.Artifact(nil), artifacts...)
		for i := range artifacts {
			if artifacts[i].Type == contract.ArtifactReview && artifacts[i].Metadata["review_source"] != "authenticated-human" {
				artifacts[i].Body = contract.PlannerReviewBody(artifacts[i].Body)
			}
		}
	}
	humanReviewCopy := false
	for _, a := range artifacts {
		if a.Type == contract.ArtifactReview {
			humanReviewCopy = a.Metadata["review_source"] == "authenticated-human"
		}
	}
	// Strip coordinator guidance from delivered report copies, preserving stored artifacts.
	for _, name := range []string{"PLAN.md", "TEST_PLAN.md", "REVIEW.md", "IMPLEMENTATION.md", "VALIDATION.md"} {
		body, readErr := active.ReadFile(name, 8<<20)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return readErr
		}
		delivered := contract.CanonicalArtifactBody(string(body))
		if role == "planner" && !guidance.prReview && !humanReviewCopy && name == "REVIEW.md" {
			delivered = contract.PlannerReviewBody(delivered)
		}
		if err := active.WriteFile(name, []byte(delivered), 0644); err != nil {
			return err
		}
	}
	// Complete evidence is a report attachment, never system-prompt guidance.
	var evidence strings.Builder
	for _, a := range artifacts {
		fmt.Fprintf(&evidence, "## %s (%s)\n\n%s\n\n", a.Type, a.Verdict, contract.CanonicalArtifactBody(a.Body))
	}
	if lessons, readErr := active.ReadFile("LESSONS.md", 1<<20); readErr == nil {
		evidence.WriteString("## Active lessons\n\n" + string(lessons))
	}
	if err := active.WriteFile("REVIEW_EVIDENCE.md", []byte(evidence.String()), 0644); err != nil {
		return err
	}
	workunitMD := renderWorkUnitMarkdown(wu, wf, artifacts, guidance.effectiveGate, role)
	if guidance.profileName != "" {
		workunitMD = strings.Replace(workunitMD, "## Objective", "- **Execution profile**: `"+guidance.profileName+"`\n\n## Objective", 1)
	}

	if err := active.WriteFile("WORKUNIT.md", []byte(workunitMD), 0o644); err != nil {
		return err
	}

	// Stable policy comes first and task-specific text last, so prompts for
	// the same base, role, and workflow share a prefix.
	var sys strings.Builder
	for _, doc := range append([]string{projectDoc, convDoc}, guidance.policy...) {
		if strings.TrimSpace(doc) != "" {
			sys.WriteString(strings.TrimSpace(doc) + "\n\n")
		}
	}
	sys.WriteString("## Approved validation policy\n\n")
	sys.WriteString(renderValidationPolicy(validationDoc, role))
	sys.WriteString("\nThe approved validation policy is a coordinator-owned reference, not a per-role execution list. After agent roles finish, the coordinator runs the complete trusted-base required policy once on the final candidate. Agent observations remain advisory and cannot satisfy claim-bound validation or publication. Roles follow their focused responsibilities in TEST_PLAN.md. Claim-bound validation and publication belong to the coordinator; agent subprocesses must not request coordinator credentials.\n\n")
	if guidance.capabilities == "" {
		guidance.capabilities = "Tool capabilities: not_probed. Runtime observations were not supplied by the coordinator. Launch checks the approved execution boundary. Node scheduling capabilities are separate declarations.\n"
	}
	sys.WriteString("## Tool capabilities\n\n" + guidance.capabilities + "\n")
	sys.WriteString(strings.TrimSpace(rolePrompt) + "\n\n")
	if guidance.profileDoc != "" {
		sys.WriteString(strings.TrimSpace(guidance.profileDoc) + "\n\n")
	}
	if budgetDoc != "" {
		sys.WriteString(strings.TrimSpace(budgetDoc) + "\n\n")
	}
	sys.WriteString(archText)
	workflow := wu.Workflow
	if wf != nil && wf.Name != "" {
		workflow = wf.Name
	}
	sys.WriteString(renderSkillGuidance(guidance.skills, role, workflow))
	if role == "planner" {
		for i := len(artifacts) - 1; i >= 0; i-- {
			a := artifacts[i]
			if a.Type == contract.ArtifactReview {
				if a.Verdict == "CHANGES_REQUESTED" {
					sys.WriteString("Address the previous CHANGES_REQUESTED findings by revising PLAN.md or TEST_PLAN.md before requesting review.\n\n")
				}
				break
			}
		}
	}
	sys.WriteString("---\n\n")
	fmt.Fprintf(&sys, "# Task\n\nYour task is Work Unit %s (#%d). Read `.swarm/active/WORKUNIT.md` for its objective, constraints, acceptance criteria, workflow steps, and prior artifacts.\n", wu.ID, wu.IssueNumber)

	if err := active.WriteFile("SYSTEM_PROMPT.md", []byte(sys.String()), 0o644); err != nil {
		return err
	}

	pointerBlock := fmt.Sprintf(`%s
## Active SwarmOS Work Unit: %s (#%d)

- **Active Role**: `+"`%s`"+`
- **Work Unit Contract**: `+"`.swarm/active/WORKUNIT.md`"+`
- **System & Role Instructions**: `+"`.swarm/active/SYSTEM_PROMPT.md`"+`
- **Plan Artifact Path**: `+"`.swarm/active/PLAN.md`"+`
- **Test Plan Artifact Path**: `+"`.swarm/active/TEST_PLAN.md`"+`
- **Review Artifact Path**: `+"`.swarm/active/REVIEW.md`"+`
- **Slash Commands**: `+"`/swarm-plan`"+`, `+"`/swarm-review`"+`, `+"`/swarm-implement`"+`, `+"`/swarm-validate`"+`, `+"`/swarm-project-plan`"+`
- **Interactive Staging CLI**: /swarm-plan -> `+"`swarm issue stage %d --phase plan`"+` -> `+"`swarm issue review-plan %d`"+` -> /swarm-implement -> `+"`swarm issue validate %[5]d`"+` -> `+"`swarm issue stage %[7]d --phase implement`"+` -> `+"`swarm issue renew %[5]d`"+` -> `+"`swarm issue submit %[8]d`"+`

Use review-plan only for the configured gate; a human gate requires an independent maintainer with --approve. Renew explicitly within the approved claim budget.

Always read `+"`.swarm/active/WORKUNIT.md`"+` and `+"`.swarm/active/SYSTEM_PROMPT.md`"+` before making changes.
%[9]s`, ActiveMarkerStart, wu.ID, wu.IssueNumber, role, wu.IssueNumber, wu.IssueNumber, wu.IssueNumber, wu.IssueNumber, ActiveMarkerEnd)

	if err := injectActivePointer(worktreePath, pointerBlock); err != nil {
		return err
	}
	return configureWorktreeExclude(worktreePath)
}

// injectActivePointer writes the ephemeral active-task block into the agent
// instruction files; CleanEphemeralHarnessMarkers removes it again. Names
// linked to one file get a single block.
func injectActivePointer(worktreePath, block string) error {
	safe, err := safefs.Open(worktreePath)
	if err != nil {
		return err
	}
	defer safe.Close()
	targets, err := instructionTargets(safe)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if err := injectInto(safe, target.path, block); err != nil {
			return err
		}
	}
	return nil
}

// instructionTarget is a regular file that AGENTS.md or CLAUDE.md resolves to.
type instructionTarget struct {
	path   string
	exists bool
	// linked targets are kept even when only a pointer remains, so the
	// repository's instruction link never dangles.
	linked bool
}

// instructionTargets resolves both instruction names inside safe, refusing any
// unsafe link before a caller changes either file, and merges shared targets.
func instructionTargets(safe *safefs.Root) ([]instructionTarget, error) {
	resolved, err := safe.ResolveInstructions()
	if err != nil {
		return nil, err
	}
	var targets []instructionTarget
	index := map[string]int{}
	for _, in := range resolved {
		path := filepath.ToSlash(in.Target)
		if i, ok := index[path]; ok {
			targets[i].linked = targets[i].linked || in.Link
			continue
		}
		index[path] = len(targets)
		targets = append(targets, instructionTarget{path: path, exists: in.Exists, linked: in.Link})
	}
	return targets, nil
}

// instructionPaths lists the paths that may carry a generated pointer: the
// instruction names and the files they safely resolve to. A refused link adds
// no target, which leaves the stricter name-only set.
func instructionPaths(root string) map[string]bool {
	paths := map[string]bool{"AGENTS.md": true, "CLAUDE.md": true}
	safe, err := safefs.Open(root)
	if err != nil {
		return paths
	}
	defer safe.Close()
	if targets, err := instructionTargets(safe); err == nil {
		for _, target := range targets {
			paths[target.path] = true
		}
	}
	return paths
}

// readInstruction reads a resolved instruction target and its permissions,
// refusing any link substituted after resolution.
func readInstruction(safe *safefs.Root, name string) ([]byte, os.FileMode, error) {
	f, err := safe.OpenRegular(name)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	f.Close()
	if err != nil {
		return nil, 0, err
	}
	data, err := safe.ReadFile(name, 16<<20)
	return data, info.Mode().Perm(), err
}

func LoadActiveWorkUnit(worktreePath string) (*contract.WorkUnit, error) {
	data, err := safefs.ReadFile(worktreePath, filepath.Join(".swarm", "active", "workunit.json"), 1<<20)
	if err != nil {
		return nil, err
	}
	var wu contract.WorkUnit
	if err := json.Unmarshal(data, &wu); err != nil {
		return nil, err
	}
	return &wu, nil
}

// CheckCommitIdentity confirms git can author checkpoint commits in repoRoot,
// using the same environment checkpoints use, before any agent work starts.
func CheckCommitIdentity(ctx context.Context, repoRoot string) error {
	if _, err := gitOutputContext(ctx, repoRoot, "var", "GIT_COMMITTER_IDENT"); err != nil {
		return fmt.Errorf("git has no commit identity for checkpoints; set it with git config user.name and git config user.email (globally or in this repository)")
	}
	return nil
}

// StripActivePointer removes SwarmOS's temporary task block from instruction
// file content, leaving the repository's own text.
func StripActivePointer(content string) string {
	return activeBlockRegex.ReplaceAllString(content, "")
}

// CleanEphemeralHarnessMarkers removes the managed <!-- swarm:active:start --> block from AGENTS.md and CLAUDE.md
// so worktree commits remain clean on `swarm issue submit`. Links stay as they
// are; the block is removed from the file they resolve to.
// PrepareValidationInstructions temporarily exposes checkpoint instruction content.
// The returned function restores managed blocks without discarding check-authored text.
func PrepareValidationInstructions(root string) (func() error, error) {
	safe, err := safefs.Open(root)
	if err != nil {
		return nil, err
	}
	defer safe.Close()
	resolved, err := safe.ResolveInstructions()
	if err != nil {
		return nil, err
	}
	targets, err := instructionTargets(safe)
	if err != nil {
		return nil, err
	}
	type saved struct {
		path            string
		original, clean []byte
		mode            os.FileMode
		removed         bool
	}
	var entries []saved
	restore := func() error {
		safe, err := safefs.Open(root)
		if err != nil {
			return err
		}
		defer safe.Close()
		current, err := safe.ResolveInstructions()
		if err != nil {
			return err
		}
		// Missing pointer-only files are expected, but link destinations must remain fixed.
		if len(current) != len(resolved) {
			return fmt.Errorf("instruction targets changed during validation")
		}
		for i := range current {
			if current[i].Target != resolved[i].Target || current[i].Link != resolved[i].Link {
				return fmt.Errorf("instruction targets changed during validation")
			}
		}
		var failures []error
		for _, entry := range entries {
			data, mode, err := readInstruction(safe, entry.path)
			if os.IsNotExist(err) && entry.removed {
				data, mode, err = nil, entry.mode, nil
			}
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if activeBlockRegex.Match(data) {
				failures = append(failures, fmt.Errorf("instruction marker changed during validation: %s", entry.path))
				continue
			}
			restored := entry.original
			if string(data) != string(entry.clean) {
				// Keep every new byte; restore only the managed blocks.
				blocks := activeBlockRegex.FindAll(entry.original, -1)
				restored = append([]byte{}, data...)
				for i := len(blocks) - 1; i >= 0; i-- {
					restored = append(append([]byte{}, blocks[i]...), restored...)
				}
			}
			if err := safe.WriteFile(entry.path, restored, mode); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	for _, target := range targets {
		if !target.exists {
			continue
		}
		data, mode, err := readInstruction(safe, target.path)
		if err != nil {
			return nil, errors.Join(err, restore())
		}
		if !activeBlockRegex.Match(data) {
			continue
		}
		clean := activeBlockRegex.ReplaceAll(data, nil)
		removed := false
		if len(clean) == 0 && !target.linked {
			tracked, err := gitOutput(root, "ls-files", "--", target.path)
			if err != nil {
				return nil, errors.Join(err, restore())
			}
			removed = strings.TrimSpace(tracked) == ""
		}
		if removed {
			err = safe.Remove(target.path)
		} else {
			err = safe.WriteFile(target.path, clean, mode)
		}
		if err != nil {
			return nil, errors.Join(err, restore())
		}
		entries = append(entries, saved{target.path, data, clean, mode, removed})
	}
	return restore, nil
}

func CleanEphemeralHarnessMarkers(worktreePath string) error {
	safe, err := safefs.Open(worktreePath)
	if err != nil {
		return err
	}
	defer safe.Close()
	targets, err := instructionTargets(safe)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if !target.exists {
			continue
		}
		data, perm, err := readInstruction(safe, target.path)
		if err != nil {
			return err
		}
		if !activeBlockRegex.Match(data) {
			continue
		}
		cleaned := activeBlockRegex.ReplaceAllString(string(data), "")
		if cleaned == "" && !target.linked {
			if _, err := gitOutput(worktreePath, "ls-files", "--error-unmatch", "--", target.path); err != nil {
				if err := safe.Remove(target.path); err != nil {
					return err
				}
				continue
			}
		}
		if err := safe.WriteFile(target.path, []byte(cleaned), perm); err != nil {
			return err
		}
	}

	return nil
}

func renderWorkUnitMarkdown(wu *contract.WorkUnit, wf *contract.WorkflowSpec, artifacts []contract.Artifact, effectiveGate contract.GateMode, roles ...string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Work Unit %s: %s\n\n", wu.ID, wu.Title))
	sb.WriteString(fmt.Sprintf("- **Issue Number**: #%d\n", wu.IssueNumber))
	sb.WriteString(fmt.Sprintf("- **Workflow**: `%s`\n", wu.Workflow))
	sb.WriteString(fmt.Sprintf("- **Plan Review Gate**: `%s`\n", effectiveGate))
	taskGate := wu.Gate
	if taskGate == "" {
		taskGate = contract.GateNone
	}
	sb.WriteString(fmt.Sprintf("- **Task Plan Gate**: `%s`\n", taskGate))
	sb.WriteString(fmt.Sprintf("- **Allow Harness Changes**: `%v`\n\n", wu.AllowHarnessChanges))

	if wu.Size != "" {
		fmt.Fprintf(&sb, "- **Size**: `%s`\n", wu.Size)
	}
	if wu.Uncertainty != "" {
		fmt.Fprintf(&sb, "- **Uncertainty**: `%s`\n", wu.Uncertainty)
	}
	if wu.Risk != "" {
		fmt.Fprintf(&sb, "- **Risk**: `%s`\n", wu.Risk)
	}
	if wu.Size != "" || wu.Uncertainty != "" || wu.Risk != "" {
		sb.WriteString("\n")
	}
	sb.WriteString("## Objective\n\n")
	sb.WriteString(strings.TrimSpace(wu.Objective) + "\n\n")

	if len(wu.ExpectedWrites) > 0 {
		sb.WriteString("## Expected Writes\n\n")
		for _, path := range wu.ExpectedWrites {
			sb.WriteString("- " + path + "\n")
		}
		sb.WriteString("\n")
	}
	sb.WriteString("## Constraints\n\n")
	for _, c := range wu.Constraints {
		sb.WriteString("- " + c + "\n")
	}
	sb.WriteString("\n")

	sb.WriteString("## Acceptance Criteria\n\n")
	for _, a := range wu.Acceptance {
		sb.WriteString("- [ ] " + a + "\n")
	}
	sb.WriteString("\n")

	if wf != nil && len(wf.Steps) > 0 {
		sb.WriteString("## Workflow Steps\n\n")
		for idx, st := range wf.Steps {
			artNote := ""
			if st.Artifact != "" {
				artNote = fmt.Sprintf(" -> produces `%s` artifact", st.Artifact)
			}
			sb.WriteString(fmt.Sprintf("%d. **%s** (role: `%s`)%s\n", idx+1, st.Name, st.Role, artNote))
		}
		sb.WriteString("\n")
	}

	if prior := promptArtifacts(artifacts); len(prior) > 0 {
		sb.WriteString("## Prior Artifacts\n\n")
		role := ""
		if len(roles) > 0 {
			role = roles[0]
		}
		sb.WriteString(renderArtifactContext(prior, role))
	}

	return sb.String()
}

func injectManagedBlock(filePath, block string) error {
	safe, err := safefs.Open(filepath.Dir(filePath))
	if err != nil {
		return err
	}
	defer safe.Close()
	in, err := safe.ResolveInstruction(filepath.Base(filePath))
	if err != nil {
		return err
	}
	return injectInto(safe, in.Target, block)
}

// injectInto adds or replaces the block in a resolved instruction target,
// creating the file when it is missing.
func injectInto(safe *safefs.Root, name, block string) error {
	existing, perm, err := readInstruction(safe, name)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		return safe.WriteFile(name, []byte(block+"\n\n"), 0o644)
	}
	content := string(existing)
	if activeBlockRegex.MatchString(content) {
		updated := activeBlockRegex.ReplaceAllStringFunc(content, func(string) string { return block + "\n\n" })
		return safe.WriteFile(name, []byte(updated), perm)
	}
	updated := block + "\n\n" + content
	return safe.WriteFile(name, []byte(updated), perm)
}

func configureWorktreeExclude(wtPath string) error {
	out, err := gitOutput(wtPath, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return nil
	}
	excludePath := strings.TrimSpace(string(out))
	if !filepath.IsAbs(excludePath) {
		excludePath = filepath.Join(wtPath, excludePath)
	}
	// Git owns the metadata directory; reject links below it before updating
	// its exclude file. Task workers in isolated mode never receive this root.
	if filepath.Base(excludePath) != "exclude" || filepath.Base(filepath.Dir(excludePath)) != "info" {
		return fmt.Errorf("unexpected Git exclude path %q", excludePath)
	}
	metadata, err := safefs.Open(filepath.Dir(filepath.Dir(excludePath)))
	if err != nil {
		return err
	}
	defer metadata.Close()
	existing, err := metadata.ReadFile(filepath.Join("info", "exclude"), 16<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := string(existing)
	entries := []string{".swarm/active-output/", ".swarm/active/", ".swarm/worktrees/", ".swarm/local-tracker/"}
	var sb strings.Builder
	sb.WriteString(content)
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		sb.WriteString("\n")
	}
	changed := false
	for _, e := range entries {
		if !strings.Contains(content, e) {
			sb.WriteString(e + "\n")
			changed = true
		}
	}
	if changed {
		return metadata.WriteFile(filepath.Join("info", "exclude"), []byte(sb.String()), 0o644)
	}
	return nil
}

// RebindBudgetCheckpoint reuses a clean managed worktree after the same fork
// contributor acquires a new claim. Both claim branches retain their history.
func RebindBudgetCheckpoint(ctx context.Context, root string, issue int, oldBranch, newBranch, head string) error {
	path := WorktreePath(root, issue)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("budget resume worktree must be a real directory")
	}
	onNew := verifyWorktree(path, newBranch, head) == nil
	if !onNew {
		if err := verifyWorktree(path, oldBranch, head); err != nil {
			return err
		}
	}
	if err := CleanEphemeralHarnessMarkers(path); err != nil {
		return err
	}
	dirty, err := gitOutputContext(ctx, path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	if strings.TrimSpace(dirty) != "" {
		return fmt.Errorf("budget resume requires a clean checkpoint worktree")
	}
	if onNew {
		return nil
	}
	if _, err := gitOutputContext(ctx, path, "switch", "--no-track", "-c", newBranch, head); err != nil {
		return fmt.Errorf("switch to new claim checkpoint: %w", err)
	}
	return verifyWorktree(path, newBranch, head)
}

// ResolveTrustedTargetBranch resolves the recorded target or advertised default
// using only the configured remote, even when matching local refs exist.
func ResolveTrustedTargetBranch(ctx context.Context, root, remote, branch string) (string, string, error) {
	remote = UpstreamRemoteOrDefault(remote)
	if err := ValidateRemoteName(remote); err != nil {
		return branch, "", err
	}
	if _, err := gitOutputContext(ctx, root, "remote", "get-url", remote); err != nil {
		return branch, "", err
	}
	if branch == "" {
		// Read the advertised name directly so a stale remote-tracking HEAD
		// or a narrow fetch refspec cannot determine the target.
		out, err := gitOutputContext(ctx, root, "ls-remote", "--symref", remote, "HEAD")
		if err != nil {
			return "", "", err
		}
		for line := range strings.Lines(out) {
			ref, ok := strings.CutSuffix(strings.TrimSpace(line), "\tHEAD")
			if name, found := strings.CutPrefix(ref, "ref: refs/heads/"); ok && found {
				branch = name
				break
			}
		}
		if branch == "" {
			return "", "", fmt.Errorf("%s has no advertised default branch", remote)
		}
	}
	if err := contract.ValidateBaseBranch(branch); err != nil {
		return branch, "", err
	}
	sha, err := fetchExactBranch(ctx, root, remote, branch)
	return branch, sha, err
}

// ResolveBranchFrom fetches only the exact heads ref. A failed fetch never uses cached refs.
func ResolveBranchFrom(root, remote, branch string) (string, error) {
	if branch == "" {
		return ResolveBaseFrom(root, remote)
	}
	if err := contract.ValidateBaseBranch(branch); err != nil {
		return "", err
	}
	remote = UpstreamRemoteOrDefault(remote)
	if err := ValidateRemoteName(remote); err != nil {
		return "", err
	}
	if _, err := gitOutput(root, "remote", "get-url", remote); err != nil {
		if !errors.Is(err, errGitFailed) {
			return "", err
		}
		if remote != DefaultUpstreamRemote {
			return "", MissingUpstreamRemoteError(remote)
		}
		sha, err := resolveCommit(root, "refs/heads/"+branch)
		if err != nil {
			return "", fmt.Errorf("resolve base branch %q: %w", branch, err)
		}
		return sha, nil
	}
	return fetchExactBranch(context.Background(), root, remote, branch)
}

func fetchExactBranch(ctx context.Context, root, remote, branch string) (string, error) {
	dest := "refs/remotes/" + remote + "/" + branch
	if _, err := gitOutputContext(ctx, root, "fetch", "--no-tags", "--no-write-fetch-head", remote, "+refs/heads/"+branch+":"+dest); err != nil {
		return "", fmt.Errorf("fetch base branch %q: %w", branch, err)
	}
	out, err := gitOutputContext(ctx, root, "rev-parse", "--verify", dest+"^{commit}")
	return strings.TrimSpace(out), err
}

// BaseBranchName resolves the recorded target or the trusted default name.
func BaseBranchName(root, remote, recorded string) (string, error) {
	if recorded != "" {
		if err := contract.ValidateBaseBranch(recorded); err != nil {
			return "", err
		}
		return recorded, nil
	}
	remote = UpstreamRemoteOrDefault(remote)
	if _, err := ResolveBaseFrom(root, remote); err != nil {
		return "", err
	}
	if _, err := gitOutput(root, "remote", "get-url", remote); err == nil {
		out, err := gitOutput(root, "symbolic-ref", "--quiet", "refs/remotes/"+remote+"/HEAD")
		if err != nil {
			return "", err
		}
		return strings.TrimPrefix(strings.TrimSpace(out), "refs/remotes/"+remote+"/"), nil
	}
	out, err := gitOutput(root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve local default branch: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// VerifyBaseBranch rejects PR retargets even when commit identities coincide.
func VerifyBaseBranch(root, remote, recorded, actual string) error {
	expected, err := BaseBranchName(root, remote, recorded)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("PR base branch %q differs from approved branch %q; restore the PR target or ask a maintainer to approve the new target", actual, expected)
	}
	return nil
}

// PlanReviewEvidence is coordinator-held context, separate from gate artifacts.
type PlanReviewEvidence struct {
	Source         string `json:"source,omitempty"`
	Round          int    `json:"round"`
	ReviewID       string `json:"review_id"`
	Version        int    `json:"version"`
	Verdict        string `json:"verdict"`
	Findings       string `json:"findings"`
	Digest         string `json:"digest"`
	TaskDigest     string `json:"task_digest"`
	PolicyDigest   string `json:"policy_digest"`
	BaseSHA        string `json:"base_sha"`
	PlanDigest     string `json:"plan_digest"`
	TestPlanDigest string `json:"test_plan_digest"`
}

const PlanReviewContinuity = "Assess each earlier finding as resolved or unresolved. Explicitly explain any reversal of earlier guidance. Independently audit the entire current plan against the WorkUnit; earlier findings are evidence and cannot approve the current reports."

// AppendPlanReviewEvidence runs only after rebuilding the direct reviewer bundle.
func AppendPlanReviewEvidence(path string, history []PlanReviewEvidence, artifacts []contract.Artifact) error {
	if len(history) == 0 {
		return nil
	}
	safe, err := safefs.Open(path)
	if err != nil {
		return err
	}
	defer safe.Close()
	active, err := safe.Sub(filepath.Join(".swarm", "active"), false, 0755)
	if err != nil {
		return err
	}
	defer active.Close()
	// Rebuild artifact context so the active review is represented by its history
	// entry exactly once, even when review IDs and versions are reused.
	var evidence strings.Builder
	for _, a := range artifacts {
		duplicate := false
		if a.Type == contract.ArtifactReview {
			last := history[len(history)-1]
			duplicate = a.ID == last.ReviewID && a.Version == last.Version && a.Metadata["content_sha256"] == last.Digest && a.Metadata["plan_digest"] == last.PlanDigest && a.Metadata["test_plan_digest"] == last.TestPlanDigest
		}
		if !duplicate {
			fmt.Fprintf(&evidence, "## %s (%s)\n\n%s\n\n", a.Type, a.Verdict, contract.CanonicalArtifactBody(a.Body))
		}
	}
	for _, h := range history {
		fmt.Fprintf(&evidence, "## Earlier-round evidence: round %d (%s)\n\nReview: %s v%d; SHA-256: %s\nTask: %s\nPolicy: %s\nBase: %s\nPlan: %s\nTest plan: %s\n\n%s\n\n", h.Round, h.Verdict, h.ReviewID, h.Version, h.Digest, h.TaskDigest, h.PolicyDigest, h.BaseSHA, h.PlanDigest, h.TestPlanDigest, contract.CanonicalArtifactBody(h.Findings))
	}
	if lessons, err := active.ReadFile("LESSONS.md", 1<<20); err == nil {
		evidence.WriteString("## Active lessons\n\n" + string(lessons))
	}
	if err := active.WriteFile("REVIEW_EVIDENCE.md", []byte(evidence.String()), 0644); err != nil {
		return err
	}
	prompt, err := active.ReadFile("SYSTEM_PROMPT.md", 8<<20)
	if err != nil {
		return err
	}
	return active.WriteFile("SYSTEM_PROMPT.md", append(prompt, []byte("\n"+PlanReviewContinuity+"\n")...), 0644)
}
