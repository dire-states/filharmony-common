package actors

import (
	"bytes"
	"fmt"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-bitfield"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/batch"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/builtin/v19/power"
	"github.com/filecoin-project/go-state-types/proof"
	"github.com/ipfs/go-cid"
	cbg "github.com/whyrusleeping/cbor-gen"
)

// Actor method params for actors v19 (network version 29). The config pins the
// network version so these are never sent to a chain that expects others.

// Method numbers used by the miner.
var (
	MethodCreateMiner            = builtin.MethodsPower.CreateMiner
	MethodPreCommitSectorBatch2  = builtin.MethodsMiner.PreCommitSectorBatch2
	MethodProveCommitSectors3    = builtin.MethodsMiner.ProveCommitSectors3
	MethodProveCommitSectorsNI   = builtin.MethodsMiner.ProveCommitSectorsNI
	MethodProveReplicaUpdates3   = builtin.MethodsMiner.ProveReplicaUpdates3
	MethodSubmitWindowedPoSt     = builtin.MethodsMiner.SubmitWindowedPoSt
	MethodDeclareFaultsRecovered = builtin.MethodsMiner.DeclareFaultsRecovered
	MethodWithdrawBalance        = builtin.MethodsMiner.WithdrawBalance
)

func cborBytes(v cbg.CBORMarshaler) ([]byte, error) {
	var buf bytes.Buffer
	if err := v.MarshalCBOR(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// AddrEntropy is the CBOR encoding of a miner address, the entropy Lotus mixes
// into sealing, PoSt and election randomness.
func AddrEntropy(a address.Address) ([]byte, error) {
	return cborBytes(&a)
}

func CreateMinerParams(owner, worker address.Address, wpost abi.RegisteredPoStProof) ([]byte, error) {
	// No peer id or multiaddrs: the miner serves no deals or retrievals.
	return cborBytes(&power.CreateMinerParams{
		Owner:               owner,
		Worker:              worker,
		WindowPoStProofType: wpost,
	})
}

func DecodeCreateMinerReturn(b []byte) (*power.CreateMinerReturn, error) {
	var r power.CreateMinerReturn
	if err := r.UnmarshalCBOR(bytes.NewReader(b)); err != nil {
		return nil, fmt.Errorf("decoding CreateMiner return: %w", err)
	}
	return &r, nil
}

// PreCommitInfo describes a CC sector: no deals and no unsealed CID.
func PreCommitInfo(sp abi.RegisteredSealProof, n abi.SectorNumber, commR cid.Cid, ticketEpoch, expiration abi.ChainEpoch) miner.SectorPreCommitInfo {
	return miner.SectorPreCommitInfo{
		SealProof:     sp,
		SectorNumber:  n,
		SealedCID:     commR,
		SealRandEpoch: ticketEpoch,
		Expiration:    expiration,
	}
}

func PreCommitParams(infos ...miner.SectorPreCommitInfo) ([]byte, error) {
	return cborBytes(&miner.PreCommitSectorBatchParams2{Sectors: infos})
}

// ProveCommitParams activates CC sectors (no pieces) with one porep proof
// each, and fails the whole message if any sector doesn't activate.
func ProveCommitParams(numbers []abi.SectorNumber, proofs [][]byte) ([]byte, error) {
	if len(numbers) != len(proofs) {
		return nil, fmt.Errorf("%d sectors but %d proofs", len(numbers), len(proofs))
	}
	acts := make([]miner.SectorActivationManifest, len(numbers))
	for i, n := range numbers {
		acts[i] = miner.SectorActivationManifest{SectorNumber: n}
	}
	return cborBytes(&miner.ProveCommitSectors3Params{
		SectorActivations:        acts,
		SectorProofs:             proofs,
		RequireActivationSuccess: true,
	})
}

// NISector is one CC sector sealed with a non-interactive PoRep.
type NISector struct {
	Number      abi.SectorNumber
	SealedCID   cid.Cid
	TicketEpoch abi.ChainEpoch
	Expiration  abi.ChainEpoch
}

// ProveCommitNIParams activates sectors sealed by minerID with a
// non-interactive PoRep (ProveCommitSectorsNI): no pre-commit, one SnarkPack
// aggregate proof for all of them, and the Window PoSt deadline is ours to
// choose. The message fails if any sector doesn't activate. The actor wants
// the sealer to be the miner and the sealing number to be the sector number.
func ProveCommitNIParams(sp abi.RegisteredSealProof, minerID abi.ActorID, sectors []NISector, aggregateProof []byte, deadline uint64) ([]byte, error) {
	if !sp.IsNonInteractive() {
		return nil, fmt.Errorf("seal proof %d is not a non-interactive PoRep type", sp)
	}
	if len(sectors) == 0 {
		return nil, fmt.Errorf("no sectors")
	}
	infos := make([]miner.SectorNIActivationInfo, len(sectors))
	for i, s := range sectors {
		infos[i] = miner.SectorNIActivationInfo{
			SealingNumber: s.Number,
			SealerID:      minerID,
			SealedCID:     s.SealedCID,
			SectorNumber:  s.Number,
			SealRandEpoch: s.TicketEpoch,
			Expiration:    s.Expiration,
		}
	}
	return cborBytes(&miner.ProveCommitSectorsNIParams{
		Sectors:                  infos,
		AggregateProof:           aggregateProof,
		SealProofType:            sp,
		AggregateProofType:       abi.RegisteredAggregationProof_SnarkPackV2,
		ProvingDeadline:          deadline,
		RequireActivationSuccess: true,
	})
}

// ReplicaUpdate is one Snap Deals upgrade: a CC sector, where the chain keeps
// it, its new replica, the pieces now in it and the proof of the update.
type ReplicaUpdate struct {
	Sector       abi.SectorNumber
	Deadline     uint64
	Partition    uint64
	NewSealedCID cid.Cid
	Pieces       []miner.PieceActivationManifest
	Proof        []byte
}

// ReplicaUpdateParams upgrades one sector with data (ProveReplicaUpdates3),
// and fails the message if the sector isn't updated. The pieces are declared
// directly: no deal, no allocation, nobody to notify. Zero pieces filling the
// rest of the sector are implicit.
func ReplicaUpdateParams(sp abi.RegisteredSealProof, u ReplicaUpdate) ([]byte, error) {
	up, err := sp.RegisteredUpdateProof()
	if err != nil {
		return nil, err
	}
	if len(u.Pieces) == 0 {
		return nil, fmt.Errorf("sector %d: an update needs at least one piece", u.Sector)
	}
	return cborBytes(&miner.ProveReplicaUpdates3Params{
		SectorUpdates: []miner.SectorUpdateManifest{{
			Sector: u.Sector, Deadline: u.Deadline, Partition: u.Partition,
			NewSealedCID: u.NewSealedCID, Pieces: u.Pieces,
		}},
		SectorProofs:             [][]byte{u.Proof},
		UpdateProofsType:         up,
		RequireActivationSuccess: true,
	})
}

func DecodeBatchReturn(b []byte) (*batch.BatchReturn, error) {
	var r batch.BatchReturn
	if err := r.UnmarshalCBOR(bytes.NewReader(b)); err != nil {
		return nil, fmt.Errorf("decoding batch return: %w", err)
	}
	return &r, nil
}

func WindowPoStParams(dl uint64, parts []miner.PoStPartition, proofs []proof.PoStProof, commitEpoch abi.ChainEpoch, commitRand abi.Randomness) ([]byte, error) {
	return cborBytes(&miner.SubmitWindowedPoStParams{
		Deadline:         dl,
		Partitions:       parts,
		Proofs:           proofs,
		ChainCommitEpoch: commitEpoch,
		ChainCommitRand:  commitRand,
	})
}

func DeclareRecoveredParams(dl, part uint64, sectors bitfield.BitField) ([]byte, error) {
	return cborBytes(&miner.DeclareFaultsRecoveredParams{
		Recoveries: []miner.RecoveryDeclaration{{Deadline: dl, Partition: part, Sectors: sectors}},
	})
}

func WithdrawParams(amount abi.TokenAmount) ([]byte, error) {
	return cborBytes(&miner.WithdrawBalanceParams{AmountRequested: amount})
}
