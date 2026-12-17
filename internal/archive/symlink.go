//go:build go1.25

package archive

import "os"

func createArchiveLink(root *os.Root, target, name string) error {
	return root.Symlink(target, name)
}
