package testchain

import (
	"os"
	"path/filepath"
	"testing"
)

// RepoRoot is the directory holding the calling test's go.mod.
func RepoRoot(t testing.TB) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = up
	}
}

// TaskBinDir holds the fm-* binaries: $FM_BIN_DIR, or the filosophy repo's
// bin/ (filharmony/<repo> -> ../../filosophy/bin).
func TaskBinDir(t testing.TB) string {
	t.Helper()
	if d := os.Getenv("FM_BIN_DIR"); d != "" {
		return d
	}
	return filepath.Join(RepoRoot(t), "..", "..", "filosophy", "bin")
}

// ParamsDir holds the proof params: $FIL_PROOFS_PARAMETER_CACHE, or the
// shared filharmony/run/params next to the repos.
func ParamsDir(t testing.TB) string {
	t.Helper()
	if d := os.Getenv("FIL_PROOFS_PARAMETER_CACHE"); d != "" {
		return d
	}
	return filepath.Join(RepoRoot(t), "..", "run", "params")
}

// NeedProofs skips the test unless the fm-* binaries and the params are there.
func NeedProofs(t testing.TB) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(TaskBinDir(t), "fm-pc1")); err != nil {
		t.Skip("fm-pc1 missing: run make in ../../filosophy (or set FM_BIN_DIR)")
	}
	if _, err := os.Stat(ParamsDir(t)); err != nil {
		t.Skip("proof params missing: fetch them into filharmony/run/params")
	}
}
