package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrPathNotAllowed = errors.New("path is outside allowed roots")
	ErrPathOverlap    = errors.New("path overlaps protected directory")
	ErrTargetNotEmpty = errors.New("restore target directory is not empty")
)

// CanonicalPath resolves absolute path and follows symlinks on the longest existing ancestor.
func CanonicalPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	// Resolve longest existing ancestor for not-yet-created targets.
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

// IsWithin checks whether child is equal to or nested inside parent.
func IsWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// ValidateAllowedPath checks that target resolves within at least one allowed root.
func ValidateAllowedPath(target string, allowedRoots []string) (string, error) {
	if len(allowedRoots) == 0 {
		return "", fmt.Errorf("%w: no allowed roots configured", ErrPathNotAllowed)
	}
	canonTarget, err := CanonicalPath(target)
	if err != nil {
		return "", err
	}
	for _, root := range allowedRoots {
		canonRoot, err := CanonicalPath(root)
		if err != nil {
			continue
		}
		if IsWithin(canonTarget, canonRoot) {
			return canonTarget, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrPathNotAllowed, target)
}

// CheckNoOverlap ensures none of sourcePaths contain or are contained by any protectedPath.
func CheckNoOverlap(sourcePaths []string, protectedPaths []string) error {
	canonProtected := make([]string, 0, len(protectedPaths))
	for _, p := range protectedPaths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if cp, err := CanonicalPath(p); err == nil {
			canonProtected = append(canonProtected, cp)
		}
	}
	for _, src := range sourcePaths {
		canonSrc, err := CanonicalPath(src)
		if err != nil {
			return err
		}
		for _, prot := range canonProtected {
			if IsWithin(canonSrc, prot) || IsWithin(prot, canonSrc) {
				return fmt.Errorf("%w: source %s overlaps protected path %s", ErrPathOverlap, src, prot)
			}
		}
	}
	return nil
}

// CheckEmptyDir verifies that target either does not exist yet or is an empty directory.
func CheckEmptyDir(target string) error {
	info, err := os.Stat(target)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is an existing file", ErrTargetNotEmpty, target)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%w: %s contains %d item(s)", ErrTargetNotEmpty, target, len(entries))
	}
	return nil
}
