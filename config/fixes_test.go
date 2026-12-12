package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A token others can read is refused, so a careless chmod is noticed at start.
func TestReadTokenChecksTheMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(" secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := ReadToken(path); err != nil || tok != "secret" {
		t.Fatalf("%q %v", tok, err)
	}
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		_, err := ReadToken(path)
		if err == nil || !strings.Contains(err.Error(), "chmod 600") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("mode %o: %v", mode, err)
		}
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(path); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(empty); err == nil {
		t.Fatal("empty token accepted")
	}
	if _, err := ReadToken(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Fatal("missing token accepted")
	}
}

func TestTasksEnv(t *testing.T) {
	ok := Tasks{Env: map[string]string{"CUDA_VISIBLE_DEVICES": "0", "BELLMAN_NO_GPU": "1"}}
	if err := ok.Check(); err != nil {
		t.Fatal(err)
	}
	if k := ok.EnvKeys(); len(k) != 2 || k[0] != "BELLMAN_NO_GPU" || k[1] != "CUDA_VISIBLE_DEVICES" {
		t.Fatalf("keys: %v", k)
	}
	if err := (&Tasks{}).Check(); err != nil {
		t.Fatalf("empty section: %v", err)
	}
	for _, env := range []map[string]string{
		{"A=B": "1"}, {"": "1"}, {"1X": "1"}, {"X": "a\x00b"},
		{"FIL_PROOFS_PARAMETER_CACHE": "/p"}, {"FIL_PROOFS_PARENT_CACHE": "/p"},
	} {
		if err := (&Tasks{Env: env}).Check(); err == nil {
			t.Fatalf("%v accepted", env)
		}
	}
}
