package harness

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDocumentationExamplesAndLinks(t *testing.T) {
	bash, _ := exec.LookPath("bash")
	root := filepath.Join("..", "..")
	files := []string{"README.md", "SECURITY.md"}
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && filepath.Ext(path) == ".md" {
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		prose := checkShellExamples(t, bash, file, string(raw))
		checkRelativeLinks(t, root, file, prose)
	}
}

var markdownLink = regexp.MustCompile(`\[[^\]\n]+\]\((?:<([^>\n]+)>|([^\s)]+))`)

func checkRelativeLinks(t *testing.T, root, file, source string) {
	t.Helper()
	for _, match := range markdownLink.FindAllStringSubmatch(source, -1) {
		destination := match[1] + match[2]
		u, err := url.Parse(destination)
		if err != nil || u.IsAbs() || u.Host != "" || u.Path == "" || strings.HasPrefix(u.Path, "/") {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.Dir(file), filepath.FromSlash(u.Path))); err != nil {
			t.Errorf("%s: unresolved local link %q: %v", file, destination, err)
		}
	}
}

func checkShellExamples(t *testing.T, bash, file, source string) string {
	t.Helper()
	lines := strings.Split(source, "\n")
	var prose strings.Builder
	var fence string
	var start int
	var shell bool
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				if shell && bash != "" {
					t.Run(fmt.Sprintf("%s:%d", file, start+1), func(t *testing.T) {
						cmd := exec.CommandContext(t.Context(), bash, "--noprofile", "--norc", "-n")
						cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
						cmd.Stdin = strings.NewReader(strings.Join(lines[start+1:i], "\n") + "\n")
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("invalid shell example: %v\n%s", err, strings.TrimSpace(string(out)))
						}
					})
				}
				fence = ""
			}
			continue
		}
		for _, marker := range []string{"`", "~"} {
			n := len(trimmed) - len(strings.TrimLeft(trimmed, marker))
			if n < 3 {
				continue
			}
			fence, start = trimmed[:n], i
			lang := strings.TrimSpace(trimmed[n:])
			shell = lang == "bash" || lang == "sh"
			break
		}
		if fence == "" {
			prose.WriteString(line)
			prose.WriteByte('\n')
		}
	}
	if fence != "" && shell {
		t.Errorf("%s:%d: unclosed shell example", file, start+1)
	}
	return prose.String()
}
