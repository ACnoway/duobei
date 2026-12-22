package api

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
)

func TestBrowseLocalScope(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"网站/备份 1", "网站/private/secret", "state", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(root, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "not-a-directory"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		for name, dest := range map[string]string{"alias": "网站", "outside": t.TempDir()} {
			if err := os.Symlink(dest, filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	protected := []string{filepath.Join(root, "state"), filepath.Join(root, "网站", "private")}
	for path, want := range map[string][]string{"": {"网站"}, "网站": {"备份 1"}, "网站/备份 1": {}} {
		var got []string
		free, total, err := browseLocal(t.Context(), root, path, protected, func(name string) { got = append(got, name) })
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("list %q: %v %v", path, got, err)
		}
		if runtime.GOOS == "linux" && (free == nil || total == nil || *free > *total || *total == 0) {
			t.Fatalf("expected local filesystem capacity")
		}
	}
	for _, path := range []string{"../", "..", "网站/../state", "网站//private", "网站/private/secret", "state", "not-a-directory", ".hidden", "outside", "alias", "alias/private", "/", `C:\folder`} {
		_, _, err := browseLocal(t.Context(), root, path, protected, func(string) { t.Fatal("unexpected entry") })
		if !errors.Is(err, agent.ErrPathNotAllowed) {
			t.Fatalf("%q: expected denied, got %v", path, err)
		}
	}
}
