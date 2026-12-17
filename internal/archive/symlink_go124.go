//go:build !go1.25

package archive

import (
	"os"
	"path/filepath"
)

// Root.Symlink was added in Go 1.25. Recheck each parent on Go 1.24.
func createArchiveLink(root *os.Root, target, name string) error {
	if err := mkdirArchiveDir(root, filepath.Dir(name)); err != nil {
		return err
	}
	return os.Symlink(target, filepath.Join(root.Name(), name))
}
