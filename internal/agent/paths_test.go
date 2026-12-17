package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAllowedPathMissingTargetVsDanglingLink(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), link); err != nil {
		t.Skip(err)
	}
	for _, p := range []string{link, filepath.Join(link, "child")} {
		if _, err := ValidateAllowedPath(p, []string{root}); err == nil || CheckEmptyDir(p) == nil {
			t.Fatalf("accepted dangling link %s", p)
		}
	}
	newDir := filepath.Join(root, "missing", "child")
	if _, err := ValidateAllowedPath(newDir, []string{root}); err != nil || CheckEmptyDir(newDir) != nil {
		t.Fatalf("rejected missing target: %v", err)
	}
	if CheckNoOverlap([]string{newDir}, []string{link}) == nil {
		t.Fatal("ignored unresolvable protected path")
	}
}
