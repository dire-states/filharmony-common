package post

import (
	"os"
	"path/filepath"
	"testing"

	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"
)

func TestSectorsAcrossDirs(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, p := range []string{filepath.Join(b, "7")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "sealed"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := Sectors{Dirs: []string{a, b}}
	commR, _ := commcid.ReplicaCommitmentV1ToCID(make([]byte, 32))
	r, err := s.Req(7, commR, false)
	if err != nil || r.SealedPath != filepath.Join(b, "7", "sealed") || r.CacheDir != filepath.Join(b, "7", "cache") || r.SectorNumber != 7 {
		t.Fatalf("found: %+v %v", r, err)
	}
	if r, _ := s.Req(8, commR, false); r.SealedPath != filepath.Join(a, "8", "sealed") {
		t.Fatalf("missing: %+v", r)
	}
}

// A sector upgraded with data is proven from its update replica, and is found
// by it once the old sealed file is gone.
func TestUpgradedSectorPaths(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	dir := filepath.Join(b, "3")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "update"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := Sectors{Dirs: []string{a, b}}
	commR, _ := commcid.ReplicaCommitmentV1ToCID(make([]byte, 32))
	r, err := s.Req(3, commR, true)
	if err != nil || r.SealedPath != filepath.Join(dir, "update") || r.CacheDir != filepath.Join(dir, "update-cache") {
		t.Fatalf("upgraded: %+v %v", r, err)
	}
	// Until the update lands on chain the sector key is still what's proven.
	if r, _ := s.Req(3, commR, false); r.SealedPath != filepath.Join(dir, "sealed") || r.CacheDir != filepath.Join(dir, "cache") {
		t.Fatalf("not upgraded yet: %+v", r)
	}
}

func TestProofTypes(t *testing.T) {
	if WindowProof(abi.RegisteredSealProof_StackedDrg512MiBV1_1) != abi.RegisteredPoStProof_StackedDrgWindow512MiBV1_1 ||
		WinningProof(abi.RegisteredSealProof_StackedDrg512MiBV1_1) != abi.RegisteredPoStProof_StackedDrgWinning512MiBV1 ||
		WindowProof(abi.RegisteredSealProof_StackedDrg2KiBV1_1) != abi.RegisteredPoStProof_StackedDrgWindow2KiBV1_1 {
		t.Fatal("proof mapping")
	}
}
