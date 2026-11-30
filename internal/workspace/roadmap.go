package workspace

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/supernovae/swarmos/internal/gitcredential"
)

func gitRoadmap(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd, _, err := gitcredential.Command(gitcredential.WithLocalObservation(ctx), root, append([]string{"--no-replace-objects", "--literal-pathspecs"}, args...)...)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Env, "GIT_GRAFT_FILE="+os.DevNull)
	return cmd.Output()
}

// VerifyRoadmapCommit accepts only exact commits in the advertised upstream history.
func VerifyRoadmapCommit(ctx context.Context, root, remote, oid string) error {
	if !prCommitSHA.MatchString(oid) {
		return fmt.Errorf("expected a full roadmap commit object ID")
	}
	tip, err := ResolveTrustedDefaultContext(ctx, root, remote)
	if err != nil {
		return err
	}
	actual, err := gitRoadmap(ctx, root, "rev-parse", "--verify", oid+"^{commit}")
	if err != nil || !strings.EqualFold(strings.TrimSpace(string(actual)), oid) {
		return fmt.Errorf("roadmap commit %s is unavailable", oid)
	}
	if _, err := gitRoadmap(ctx, root, "merge-base", "--is-ancestor", oid, tip); err != nil {
		return fmt.Errorf("roadmap commit %s must be reachable from the advertised upstream default branch: %w", oid, err)
	}
	return nil
}

// ReadRoadmapBlob reads byte-exact content from a regular tracked file.
func ReadRoadmapBlob(ctx context.Context, root, oid, name string) ([]byte, error) {
	if !prCommitSHA.MatchString(oid) || !filepath.IsLocal(name) || path.Clean(name) != name || name == "." {
		return nil, fmt.Errorf("invalid roadmap commit or repository path %q", name)
	}
	row, err := gitRoadmap(ctx, root, "ls-tree", "-z", oid, "--", name)
	if err != nil {
		return nil, err
	}
	head, file, _ := strings.Cut(strings.TrimSuffix(string(row), "\x00"), "\t")
	fields := strings.Fields(head)
	if file != name || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
		return nil, fmt.Errorf("%s at %s must be a regular tracked file", name, oid)
	}
	return gitRoadmap(ctx, root, "cat-file", "blob", fields[2])
}

func RoadmapHistory(ctx context.Context, root, oid, name string) ([]string, error) {
	if !prCommitSHA.MatchString(oid) {
		return nil, fmt.Errorf("expected a full roadmap commit object ID")
	}
	out, err := gitRoadmap(ctx, root, "log", "--no-ext-diff", "--no-textconv", "--full-history", "-n", "256", "--format=%H", oid, "--", name, ".swarm/config.yaml", ".swarm/goals.md", ".swarm/rules")
	return strings.Fields(string(out)), err
}

func RoadmapConstraints(ctx context.Context, root, oid string) ([]string, error) {
	var constraints []string
	if data, err := ReadRoadmapBlob(ctx, root, oid, ".swarm/goals.md"); err == nil && strings.TrimSpace(string(data)) != "" {
		constraints = append(constraints, "Honor project mission and safety invariants in .swarm/goals.md")
	}
	rows, err := gitRoadmap(ctx, root, "ls-tree", "-z", oid, "--", ".swarm/rules/")
	if err != nil {
		return nil, err
	}
	for _, row := range strings.Split(string(rows), "\x00") {
		meta, file, _ := strings.Cut(row, "\t")
		if path.Dir(file) == ".swarm/rules" && strings.EqualFold(path.Ext(file), ".md") && !strings.HasPrefix(meta, "040000 ") {
			constraints = append(constraints, "Comply with repository rules in .swarm/rules/")
			break
		}
	}
	if len(constraints) == 0 {
		constraints = []string{"Follow repository conventions in .swarm/conventions.md", "Do not modify protected harness or CI files"}
	}
	return constraints, nil
}
