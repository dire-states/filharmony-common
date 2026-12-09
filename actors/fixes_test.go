package actors

import (
	"testing"

	"github.com/filecoin-project/go-bitfield"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/big"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/proof"
	"github.com/ipfs/go-cid"
)

func TestMoreMethodNumbers(t *testing.T) {
	for name, c := range map[string][2]abi.MethodNum{
		"WithdrawBalance":      {MethodWithdrawBalance, 16},
		"ProveReplicaUpdates3": {MethodProveReplicaUpdates3, 35},
		"ProveCommitSectorsNI": {MethodProveCommitSectorsNI, 36},
	} {
		if c[0] != c[1] {
			t.Errorf("%s = %d, want %d", name, c[0], c[1])
		}
	}
}

func testCID(t *testing.T, s string) cid.Cid {
	t.Helper()
	c, err := cid.Decode(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWindowPoStParams(t *testing.T) {
	skipped := bitfield.NewFromSet([]uint64{7})
	rand := abi.Randomness(make([]byte, 32))
	rand[0] = 9
	b, err := WindowPoStParams(3, []miner.PoStPartition{{Index: 0, Skipped: bitfield.New()}, {Index: 2, Skipped: skipped}},
		[]proof.PoStProof{{PoStProof: abi.RegisteredPoStProof_StackedDrgWindow512MiBV1_1, ProofBytes: []byte{1, 2, 3}}}, 1234, rand)
	if err != nil {
		t.Fatal(err)
	}
	var p miner.SubmitWindowedPoStParams
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	if p.Deadline != 3 || len(p.Partitions) != 2 || p.Partitions[1].Index != 2 || p.ChainCommitEpoch != 1234 || p.ChainCommitRand[0] != 9 ||
		len(p.Proofs) != 1 || p.Proofs[0].PoStProof != abi.RegisteredPoStProof_StackedDrgWindow512MiBV1_1 || string(p.Proofs[0].ProofBytes) != "\x01\x02\x03" {
		t.Fatalf("%+v", p)
	}
	if n, _ := p.Partitions[0].Skipped.Count(); n != 0 {
		t.Fatalf("partition 0 skips %d", n)
	}
	if set, _ := p.Partitions[1].Skipped.IsSet(7); !set {
		t.Fatal("the skipped sector is lost")
	}
}

func TestDeclareRecoveredParams(t *testing.T) {
	b, err := DeclareRecoveredParams(5, 1, bitfield.NewFromSet([]uint64{10, 11}))
	if err != nil {
		t.Fatal(err)
	}
	var p miner.DeclareFaultsRecoveredParams
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	if len(p.Recoveries) != 1 || p.Recoveries[0].Deadline != 5 || p.Recoveries[0].Partition != 1 {
		t.Fatalf("%+v", p)
	}
	if n, _ := p.Recoveries[0].Sectors.Count(); n != 2 {
		t.Fatalf("%d sectors", n)
	}
}

func TestWithdrawParams(t *testing.T) {
	b, err := WithdrawParams(big.NewInt(123456789))
	if err != nil {
		t.Fatal(err)
	}
	var p miner.WithdrawBalanceParams
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil || p.AmountRequested.Int64() != 123456789 {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestReplicaUpdateParams(t *testing.T) {
	sealed := testCID(t, "bagboea4b5abcatlxechwbp7kjpjguna6r6q7ejrhe6mdp3lf34pmswn27pkkiekz")
	piece := testCID(t, "baga6ea4seaqao7s73y24kcutaosvacpdjgfe5pw76ooefnyqw4ynr3d2y6x2mpq")
	u := ReplicaUpdate{Sector: 4, Deadline: 2, Partition: 1, NewSealedCID: sealed, Proof: []byte{9},
		Pieces: []miner.PieceActivationManifest{{CID: piece, Size: 1024}}}
	b, err := ReplicaUpdateParams(abi.RegisteredSealProof_StackedDrg512MiBV1_1, u)
	if err != nil {
		t.Fatal(err)
	}
	var p miner.ProveReplicaUpdates3Params
	if err := p.UnmarshalCBOR(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	if len(p.SectorUpdates) != 1 || len(p.SectorProofs) != 1 || !p.RequireActivationSuccess || p.RequireNotificationSuccess ||
		p.UpdateProofsType != abi.RegisteredUpdateProof_StackedDrg512MiBV1 || len(p.AggregateProof) != 0 {
		t.Fatalf("%+v", p)
	}
	m := p.SectorUpdates[0]
	if m.Sector != 4 || m.Deadline != 2 || m.Partition != 1 || m.NewSealedCID != sealed || len(m.Pieces) != 1 ||
		m.Pieces[0].CID != piece || m.Pieces[0].Size != 1024 || m.Pieces[0].VerifiedAllocationKey != nil || len(m.Pieces[0].Notify) != 0 {
		t.Fatalf("%+v", m)
	}
	u.Pieces = nil
	if _, err := ReplicaUpdateParams(abi.RegisteredSealProof_StackedDrg512MiBV1_1, u); err == nil {
		t.Fatal("an update without pieces accepted")
	}
	if _, err := ReplicaUpdateParams(abi.RegisteredSealProof(-1), u); err == nil {
		t.Fatal("an unknown seal proof accepted")
	}
}
