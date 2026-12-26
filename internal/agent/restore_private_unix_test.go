//go:build unix

package agent

import (
	"os"
	"testing"
)

func setRestoreTestAccess(t *testing.T, path string, private bool) {
	t.Helper()
	if !private {
		if err := os.Chmod(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
}
