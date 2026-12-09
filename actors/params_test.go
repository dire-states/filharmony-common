package actors

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/builtin/v19/power"
	"github.com/ipfs/go-cid"
)

func mustAddr(t *testing.T, s string) address.Address {
	t.Helper()
	a, err := address.NewFromString(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestMethodNumbers(t *testing.T) {
	for name, got := range map[string]abi.MethodNum{
		"CreateMiner":            MethodCreateMiner,
		"PreCommitSectorBatch2":  MethodPreCommitSectorBatch2,
		"ProveCommitSectors3":    MethodProveCommitSectors3,
		"SubmitWindowedPoSt":     MethodSubmitWindowedPoSt,
		"DeclareFaultsRecovered": MethodDeclareFaultsRecovered,
	} {
		want := map[string]abi.MethodNum{
			"CreateMiner": 2, "PreCommitSectorBatch2": 28, "ProveCommitSectors3": 34,
			"SubmitWindowedPoSt": 5, "DeclareFaultsRecovered": 11,
		}[name]
		if got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
}

func TestAddrEntropy(t *testing.T) {
	// CBOR byte string (0x42 = bytes, length 2) of the ID address payload 00 e9 07.
	b, err := AddrEntropy(mustAddr(t, "t01001"))
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(b); got != "4300e907" {
		t.Fatalf("entropy = %s, want 4300e907", got)
	}
}

func TestCreateMinerParamsRoundTrip(t *testing.T) {
	owner := mustAddr(t, "t01000")
	worker := mustAddr(t, "t01002")
	b, err := CreateMinerParams(owner, worker, abi.RegisteredPoStProof_StackedDrgWindow512MiBV1_1)
	if err != nil {
		t.Fatal(err)
	}
	var p power.CreateMinerParams
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	if p.Owner != owner || p.Worker != worker || p.WindowPoStProofType != 12 || len(p.Peer) != 0 || len(p.Multiaddrs) != 0 {
		t.Fatalf("round trip: %+v", p)
	}
}

func TestPreCommitParamsCC(t *testing.T) {
	commR, err := cid.Parse("bagboea4b5abcatlxechwbp7kjpjguna6r6q7ejrhe6mdp3lf34pmswn27pkkiekz")
	if err != nil {
		t.Fatal(err)
	}
	b, err := PreCommitParams(PreCommitInfo(7, 3, commR, 1000, 2_000_000))
	if err != nil {
		t.Fatal(err)
	}
	var p miner.PreCommitSectorBatchParams2
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	s := p.Sectors[0]
	if len(p.Sectors) != 1 || s.SectorNumber != 3 || s.SealProof != 7 || s.SealedCID != commR ||
		s.SealRandEpoch != 1000 || s.Expiration != 2_000_000 || s.UnsealedCid != nil || len(s.DealIDs) != 0 {
		t.Fatalf("round trip: %+v", p)
	}
}

func TestProveCommitParams(t *testing.T) {
	b, err := ProveCommitParams([]abi.SectorNumber{4}, [][]byte{{1, 2, 3}})
	if err != nil {
		t.Fatal(err)
	}
	var p miner.ProveCommitSectors3Params
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	if len(p.SectorActivations) != 1 || p.SectorActivations[0].SectorNumber != 4 || len(p.SectorActivations[0].Pieces) != 0 ||
		!p.RequireActivationSuccess || p.AggregateProof != nil || string(p.SectorProofs[0]) != "\x01\x02\x03" {
		t.Fatalf("round trip: %+v", p)
	}
	if _, err := ProveCommitParams([]abi.SectorNumber{1, 2}, [][]byte{{1}}); err == nil {
		t.Fatal("mismatched lengths accepted")
	}
}

func TestProveCommitNIParams(t *testing.T) {
	commR, err := cid.Parse("bagboea4b5abcatlxechwbp7kjpjguna6r6q7ejrhe6mdp3lf34pmswn27pkkiekz")
	if err != nil {
		t.Fatal(err)
	}
	if MethodProveCommitSectorsNI != 36 {
		t.Fatalf("ProveCommitSectorsNI = %d, want 36", MethodProveCommitSectorsNI)
	}
	b, err := ProveCommitNIParams(17, 1003, []NISector{{Number: 100000, SealedCID: commR, TicketEpoch: 1000, Expiration: 2_000_000}}, []byte{1, 2, 3}, 32)
	if err != nil {
		t.Fatal(err)
	}
	var p miner.ProveCommitSectorsNIParams
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	s := p.Sectors[0]
	// The actor refuses a sealer other than the miner and a sealing number
	// other than the sector number.
	if len(p.Sectors) != 1 || s.SectorNumber != 100000 || s.SealingNumber != 100000 || s.SealerID != 1003 || s.SealedCID != commR ||
		s.SealRandEpoch != 1000 || s.Expiration != 2_000_000 || p.SealProofType != 17 || p.ProvingDeadline != 32 ||
		p.AggregateProofType != abi.RegisteredAggregationProof_SnarkPackV2 || !p.RequireActivationSuccess || string(p.AggregateProof) != "\x01\x02\x03" {
		t.Fatalf("round trip: %+v", p)
	}
	if _, err := ProveCommitNIParams(7, 1003, []NISector{{Number: 1, SealedCID: commR}}, []byte{1}, 0); err == nil {
		t.Fatal("an interactive seal proof type was accepted")
	}
	if _, err := ProveCommitNIParams(17, 1003, nil, []byte{1}, 0); err == nil {
		t.Fatal("no sectors accepted")
	}
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }
