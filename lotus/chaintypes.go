package lotus

import (
	"encoding/json"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-bitfield"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/big"
	"github.com/filecoin-project/go-state-types/proof"
	"github.com/ipfs/go-cid"

	"github.com/dire-states/filharmony-common/election"
)

// The JSON forms of the Lotus API types the miner uses, reduced to the fields
// it reads. Types from go-state-types are used directly where Lotus returns
// them (dline.Info, miner.SectorOnChainInfo, ...).

// Message is the JSON form of a Lotus types.Message. Token amounts are
// attoFIL decimal strings.
type Message struct {
	Version    uint64
	To         address.Address
	From       address.Address
	Nonce      uint64
	Value      big.Int
	GasLimit   int64
	GasFeeCap  big.Int
	GasPremium big.Int
	Method     abi.MethodNum
	Params     []byte
}

// SendSpec is the JSON form of api.MessageSendSpec. A zero MaxFee makes the
// node use its configured DefaultMaxFee.
type SendSpec struct {
	MaxFee big.Int
}

// SignedMessage is the JSON form of types.SignedMessage. CID is the on-chain
// Message CID for both BLS and secp256k1 senders.
type SignedMessage struct {
	Message Message
	CID     cid.Cid
}

// TipSetMessage is the JSON form of api.Message.
type TipSetMessage struct {
	Cid     cid.Cid
	Message Message
}

// MsgLookup holds the parts of api.MsgLookup the miner uses. Message is the
// CID that landed, which differs from the one waited on if the message was
// replaced in the pool.
type MsgLookup struct {
	Message cid.Cid
	Receipt struct {
		ExitCode int64
		Return   []byte
		GasUsed  int64
	}
	TipSet TSK
	Height abi.ChainEpoch
}

type Ticket struct {
	VRFProof []byte
}

type ElectionProof struct {
	WinCount int64
	VRFProof []byte
}

type BeaconEntry struct {
	Round uint64
	Data  []byte
}

type BlockHeader struct {
	Miner         address.Address
	Ticket        *Ticket
	ElectionProof *ElectionProof
	BeaconEntries []BeaconEntry
	Height        abi.ChainEpoch
	Timestamp     uint64
}

type TipSet struct {
	Cids   TSK
	Blocks []BlockHeader
	Height abi.ChainEpoch
}

// MinTicketBlock is the block with the smallest ticket, whose ticket seeds
// the next round's tickets (TipSet.MinTicketBlock in Lotus).
func (ts *TipSet) MinTicketBlock() *BlockHeader {
	var min *BlockHeader
	for i := range ts.Blocks {
		b := &ts.Blocks[i]
		if b.Ticket == nil {
			continue
		}
		if min == nil || election.TicketLess(b.Ticket.VRFProof, min.Ticket.VRFProof) {
			min = b
		}
	}
	return min
}

type MinerInfo struct {
	Owner                      address.Address
	Worker                     address.Address
	ControlAddresses           []address.Address
	PeerId                     *string
	WindowPoStProofType        abi.RegisteredPoStProof
	SectorSize                 abi.SectorSize
	WindowPoStPartitionSectors uint64
	ConsensusFaultElapsed      abi.ChainEpoch
	Beneficiary                address.Address
}

type PowerClaim struct {
	RawBytePower    big.Int
	QualityAdjPower big.Int
}

type MinerPower struct {
	MinerPower  PowerClaim
	TotalPower  PowerClaim
	HasMinPower bool
}

type Deadline struct {
	PostSubmissions      bitfield.BitField
	DisputableProofCount uint64
}

type Partition struct {
	AllSectors        bitfield.BitField
	FaultySectors     bitfield.BitField
	RecoveringSectors bitfield.BitField
	LiveSectors       bitfield.BitField
	ActiveSectors     bitfield.BitField
}

// SectorLocation is the deadline and partition holding a sector.
type SectorLocation struct {
	Deadline  uint64
	Partition uint64
}

type MiningBaseInfo struct {
	MinerPower        big.Int
	NetworkPower      big.Int
	Sectors           []proof.ExtendedSectorInfo
	WorkerKey         address.Address
	SectorSize        abi.SectorSize
	PrevBeaconEntry   BeaconEntry
	BeaconEntries     []BeaconEntry
	EligibleForMining bool
}

type BlockTemplate struct {
	Miner            address.Address
	Parents          TSK
	Ticket           *Ticket
	Eproof           *ElectionProof
	BeaconValues     []BeaconEntry
	Messages         []json.RawMessage
	Epoch            abi.ChainEpoch
	Timestamp        uint64
	WinningPoStProof []proof.PoStProof
}
