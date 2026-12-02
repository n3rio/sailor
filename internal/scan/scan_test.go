package scan

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

// tree creates files (path -> content) under a temp root.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func layout(t *testing.T) string {
	return tree(t, map[string]string{
		"go.mod":               "module m\n",
		"main.go":              "package main",
		"a/a.go":               "package a",
		"a/a_test.go":          "package a",
		"a/README.md":          "not go",
		"a/_ignored.go":        "package a",
		"a/.hidden.go":         "package a",
		"a/deep/d.go":          "package deep",
		"empty/notes.txt":      "no go here",
		".git/x.go":            "package x",
		"_tools/t.go":          "package t",
		"testdata/td.go":       "package td",
		"vendor/v/v.go":        "package v",
		"nested/go.mod":        "module nested\n",
		"nested/n.go":          "package n",
		"node_modules/n.go":    "package n",
		"a/deep/testdata/x.go": "package x",
	})
}

func TestTree(t *testing.T) {
	root := layout(t)
	got, err := Tree(root, NewSkipper([]string{"vendor", "node_modules"}))
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for d := range got {
		rel, _ := filepath.Rel(root, d)
		dirs = append(dirs, rel)
	}
	sort.Strings(dirs)
	if want := []string{".", "a", "a/deep"}; !reflect.DeepEqual(dirs, want) {
		t.Errorf("dirs = %v, want %v", dirs, want)
	}
	a := got[filepath.Join(root, "a")]
	if len(a) != 2 || a["a.go"] == "" || a["a_test.go"] == "" {
		t.Errorf("a files = %v", a)
	}
}

func TestDirs(t *testing.T) {
	root := layout(t)
	got, err := Dirs(root, NewSkipper([]string{"vendor", "node_modules"}))
	if err != nil {
		t.Fatal(err)
	}
	var rels []string
	for _, d := range got {
		rel, _ := filepath.Rel(root, d)
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	// "empty" has no Go files but is still watched: files may appear.
	if want := []string{".", "a", "a/deep", "empty"}; !reflect.DeepEqual(rels, want) {
		t.Errorf("dirs = %v, want %v", rels, want)
	}
}

func TestWithin(t *testing.T) {
	root := layout(t)
	s := NewSkipper([]string{"vendor"})
	tests := map[string]bool{
		".":               true,
		"a":               true,
		"a/deep":          true,
		"a/deep/testdata": false,
		".git":            false,
		"vendor/v":        false,
		"nested":          false,
		"does/not/exist":  true, // nonexistent dirs are inside unless a component is skipped
		"../outside":      false,
	}
	for rel, want := range tests {
		if got := s.Within(root, filepath.Join(root, rel)); got != want {
			t.Errorf("Within(%s) = %v, want %v", rel, got, want)
		}
	}
}

func TestDirAndHash(t *testing.T) {
	root := tree(t, map[string]string{"x/a.go": "package x // v1", "x/b.go": "package x"})
	x := filepath.Join(root, "x")
	before, err := Dir(x)
	if err != nil || len(before) != 2 {
		t.Fatalf("Dir = %v, %v", before, err)
	}
	again, _ := Dir(x)
	if !Equal(before, again) {
		t.Error("hash not stable")
	}
	if err := os.WriteFile(filepath.Join(x, "a.go"), []byte("package x // v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	after, _ := Dir(x)
	if Equal(before, after) || after["b.go"] != before["b.go"] {
		t.Errorf("edit not detected precisely: before %v after %v", before, after)
	}
	// Touching without changing content is not a change.
	now := filepath.Join(x, "b.go")
	if err := os.Chtimes(now, timeNow(), timeNow()); err != nil {
		t.Fatal(err)
	}
	if touched, _ := Dir(x); !Equal(after, touched) {
		t.Error("mtime-only change detected as a content change")
	}
	if m, err := Dir(filepath.Join(root, "missing")); err != nil || len(m) != 0 {
		t.Errorf("missing dir: %v, %v", m, err)
	}
}

func TestEqual(t *testing.T) {
	a := map[string]string{"a.go": "1"}
	if !Equal(a, map[string]string{"a.go": "1"}) || Equal(a, map[string]string{"a.go": "2"}) ||
		Equal(a, map[string]string{"b.go": "1"}) || Equal(a, nil) || !Equal(nil, map[string]string{}) {
		t.Error("Equal wrong")
	}
}

func TestIsGoFile(t *testing.T) {
	for name, want := range map[string]bool{"a.go": true, "a_test.go": true, "_a.go": false, ".a.go": false, "a.go.txt": false, "go.mod": false} {
		if IsGoFile(name) != want {
			t.Errorf("IsGoFile(%q) != %v", name, want)
		}
	}
}

func timeNow() time.Time { return time.Now().Add(time.Hour) }
