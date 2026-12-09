package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type rec struct {
	A int `json:"a"`
}

func TestLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json.1.tmp"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lock")
	l, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(path); err == nil || !strings.Contains(err.Error(), "another daemon") {
		t.Fatalf("second lock: %v", err)
	}
	// Taking the lock clears what a crashed writer left behind.
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	l.Close()
	l, err = Lock(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	l.Close()
}

func TestWriteJSONIsAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := WriteJSON(path, rec{1}); err != nil {
		t.Fatal(err)
	}
	// A value that can't be encoded leaves the old content and no temp file.
	if err := WriteJSON(path, map[string]any{"f": func() {}}); err == nil {
		t.Fatal("encoded a func")
	}
	var got rec
	if err := ReadJSON(path, &got); err != nil || got.A != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if err := WriteJSON(path, rec{2}); err != nil {
		t.Fatal(err)
	}
	if err := ReadJSON(path, &got); err != nil || got.A != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if names, _ := os.ReadDir(dir); len(names) != 1 {
		t.Fatalf("files: %v", names)
	}
	if err := ReadJSON(filepath.Join(dir, "none.json"), &got); !os.IsNotExist(err) {
		t.Fatalf("missing file: %v", err)
	}
	// Into a directory that isn't there: an error, not a panic or a stray file.
	if err := WriteJSON(filepath.Join(dir, "no", "x.json"), rec{}); err == nil {
		t.Fatal("wrote into a missing directory")
	}
}

// A line cut short by a crash spoils only itself.
func TestJSONLSurvivesATornLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	if got, err := ReadJSONL[rec](path); err != nil || got != nil {
		t.Fatalf("missing file: %v %v", got, err)
	}
	if err := AppendJSONL(path, rec{1}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"a":`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, a := range []int{3, 4} {
		if err := AppendJSONL(path, rec{a}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadJSONL[rec](path)
	if err != nil || len(got) != 3 || got[0].A != 1 || got[1].A != 3 || got[2].A != 4 {
		t.Fatalf("%+v %v", got, err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "{\"a\":1}\n{\"a\":\n{\"a\":3}\n{\"a\":4}\n" {
		t.Fatalf("%q", data)
	}
}
