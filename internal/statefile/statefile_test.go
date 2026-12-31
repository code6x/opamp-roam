package statefile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	var got map[string]int
	if found, err := Load(dir, "a.json", &got); found || err != nil {
		t.Fatalf("no file: found %v, error %v", found, err)
	}
	for _, n := range []int{1, 2} {
		if err := Save(dir, "a.json", map[string]int{"n": n}); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := Load(dir, "a.json", &got); !found || err != nil || got["n"] != 2 {
		t.Fatalf("found %v, error %v, value %v", found, err, got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("temporary files are left: %v", entries)
	}
}

func TestLoadBrokenFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(`{"n":`), 0o600); err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	if found, err := Load(dir, "a.json", &got); found || err == nil {
		t.Fatalf("found %v, error %v", found, err)
	}
}
