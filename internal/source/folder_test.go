package source

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFolder(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFolder(t *testing.T) {
	dir := t.TempDir()
	writeFolder(t, dir, map[string]string{"p/base/a": "1", "README.md": "x"})
	f := &Folder{dir: dir}
	snap, err := f.Fetch(t.Context(), "")
	if err != nil || len(snap.Files) != 2 || string(snap.Files["p/base/a"]) != "1" || len(snap.Revision) != 64 {
		t.Fatalf("snapshot %+v, error %v", snap, err)
	}
	if again, err := f.Fetch(t.Context(), snap.Revision); again != nil || err != nil {
		t.Errorf("the same content: %+v, error %v", again, err)
	}
	writeFolder(t, dir, map[string]string{"p/base/a": "2"})
	next, err := f.Fetch(t.Context(), snap.Revision)
	if err != nil || next.Revision == snap.Revision {
		t.Errorf("new content: %+v, error %v", next, err)
	}
}

func TestFolderThatChanges(t *testing.T) {
	dir := t.TempDir()
	writeFolder(t, dir, map[string]string{"a": "1"})
	f := &Folder{dir: dir, pause: 300 * time.Millisecond}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(dir, "a"), []byte("2"), 0o644)
	}()
	if snap, err := f.Fetch(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "changing") {
		t.Errorf("snapshot %+v, error %v", snap, err)
	}
}

func TestFolderRefuses(t *testing.T) {
	for want, spoil := range map[string]func(dir string) error{
		"is a symlink": func(dir string) error { return os.Symlink("a", filepath.Join(dir, "link")) },
		"over the limit": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "big"), make([]byte, maxFile+1), 0o644)
		},
		"a name may have only": func(dir string) error { return os.WriteFile(filepath.Join(dir, "a b"), nil, 0o644) },
	} {
		dir := t.TempDir()
		writeFolder(t, dir, map[string]string{"a": "1"})
		if err := spoil(dir); err != nil {
			t.Fatal(err)
		}
		_, err := (&Folder{dir: dir}).Fetch(t.Context(), "")
		var bad *BadRevisionError
		if !errors.As(err, &bad) || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want a bad revision with %q", err, want)
		}
	}
	if _, err := ReadFolder(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing folder must be an error")
	}
}

func TestBudget(t *testing.T) {
	b := budget{files: maxFiles}
	if err := b.add("a", 0, 1); err == nil {
		t.Error("too many files must be an error")
	}
	// The limits are part of the design: the memory that a commit can use follows from them.
	b = budget{bytes: 4<<20 - 1}
	if err := b.add("a", 0, 1); err != nil {
		t.Error(err)
	}
	if err := b.add("a", 0, 1); err == nil {
		t.Error("too many bytes must be an error")
	}
	if err := new(budget).add("a", 0, 256<<10); err != nil {
		t.Error(err)
	}
	if err := new(budget).add("a", 0, 256<<10+1); err == nil {
		t.Error("a file that is too big must be an error")
	}
	for _, path := range []string{"", "/a", "a/", "a//b", "../a", "a/../b", "a/./b", "-a", "a/-b", ".git/x", "a\\b", "a\x00", strings.Repeat("a", 501)} {
		if err := new(budget).add(path, 0, 0); err == nil {
			t.Errorf("the path %q must be an error", path)
		}
	}
}
