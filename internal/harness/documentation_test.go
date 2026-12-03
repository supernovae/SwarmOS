package harness

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDocumentationShellExamples(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is required to parse shell examples")
	}
	root := filepath.Join("..", "..")
	files := []string{"README.md", "SECURITY.md"}
	err = filepath.WalkDir(filepath.Join(root, "docs"), func(path string, entry fs.DirEntry, err error) error {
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
		checkShellExamples(t, bash, file, string(raw))
	}
}

func checkShellExamples(t *testing.T, bash, file, source string) {
	t.Helper()
	lines := strings.Split(source, "\n")
	var fence string
	var start int
	var shell bool
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				if shell {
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
	}
	if fence != "" && shell {
		t.Errorf("%s:%d: unclosed shell example", file, start+1)
	}
}
