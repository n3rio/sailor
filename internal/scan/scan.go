// Package scan walks a Go module and hashes its source files, using the
// same directory rules as the go command's "./..." pattern so that what is
// scanned matches what is indexed.
package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Skipper decides which directories belong to a module.
type Skipper struct {
	// Exclude holds extra directory base names to skip (from config).
	Exclude map[string]bool
}

// NewSkipper returns a Skipper excluding the given base names.
func NewSkipper(exclude []string) Skipper {
	m := make(map[string]bool, len(exclude))
	for _, e := range exclude {
		m[e] = true
	}
	return Skipper{Exclude: m}
}

// SkipDir reports whether dir (absolute, below root) is outside the module
// as the go command sees it: names starting with "." or "_", "testdata",
// configured exclusions, and nested modules (directories with their own
// go.mod). The root itself is never skipped.
func (s Skipper) SkipDir(root, dir string) bool {
	if dir == root {
		return false
	}
	name := filepath.Base(dir)
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || s.Exclude[name] {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
		return true
	}
	return false
}

// Within reports whether dir is inside root's module: under root, and no
// directory on the way down is skipped.
func (s Skipper) Within(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	if rel == "." {
		return true
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		if s.SkipDir(root, cur) {
			return false
		}
	}
	return true
}

// IsGoFile reports whether name is a Go source file the go command would
// consider (it ignores files starting with "." or "_").
func IsGoFile(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
}

// Dir hashes the Go files directly in dir (not recursive). A missing
// directory yields an empty map and no error.
func Dir(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range entries {
		if !e.Type().IsRegular() || !IsGoFile(e.Name()) {
			continue
		}
		h, err := HashFile(filepath.Join(dir, e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed between listing and reading
		}
		if err != nil {
			return nil, err
		}
		out[e.Name()] = h
	}
	return out, nil
}

// Tree hashes every module directory under root that contains Go files.
// Symlinked directories are not followed, matching the go command.
func Tree(root string, s Skipper) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path != root && errors.Is(err, fs.ErrNotExist) {
				return nil // removed during the walk
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if s.SkipDir(root, path) {
			return filepath.SkipDir
		}
		files, err := Dir(path)
		if err != nil {
			return err
		}
		if len(files) > 0 {
			out[path] = files
		}
		return nil
	})
	return out, err
}

// Dirs lists every module directory under root (with or without Go
// files), for setting up watches.
func Dirs(root string, s Skipper) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path != root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if s.SkipDir(root, path) {
			return filepath.SkipDir
		}
		out = append(out, path)
		return nil
	})
	return out, err
}

// HashFile returns a short content hash of the file at path.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// Equal reports whether two file-hash maps are identical.
func Equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
