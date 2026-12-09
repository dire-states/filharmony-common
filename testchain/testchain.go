// Package testchain is a stand-in Lotus node for tests, with just enough
// chain behaviour for the miner: a head that moves when told, a power actor
// that creates the miner actor (t01001), and a miner actor that records
// pre-commits, activations and PoSt submissions.
package testchain

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-bitfield"
	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/batch"
	fbig "github.com/filecoin-project/go-state-types/big"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/builtin/v19/power"
	"github.com/filecoin-project/go-state-types/crypto"
	"github.com/filecoin-project/go-state-types/dline"
	"github.com/filecoin-project/go-state-types/network"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/lotus"
)

// Token is the node API token the fake expects.
const Token = "test-token"

// Network and Version are what the fake reports by default.
const (
	Network = "testnet"
	Version = network.Version29
)

// Worker is a BLS key address used as owner and worker in tests.
const Worker = "t3vvmn62lofvhjd2ugzca6sof2j2ubwok6cj4xxbfzz4yuxfkgobpihhd2thlanmsh3w2ptld2gqkn2jvlss4a"

// Fake is the node. Lock it (it embeds a mutex) around changes to its fields
// while a client may be calling it.
type Fake struct {
	sync.Mutex
	t testing.TB

	URL string // the node's JSON-RPC endpoint

	Network string
	NV      network.Version
	Height  abi.ChainEpoch
	HeadAge time.Duration
	Syncs   []lotus.ActiveSync
	Miner   address.Address // the actor CreateMiner creates

	Pushed  []lotus.Message
	Lookups map[cid.Cid]*lotus.MsgLookup
	// Hold keeps pushed messages in the pool (Pending) instead of executing
	// them at once; Land executes one and Drop loses it.
	Hold     bool
	Pending  map[cid.Cid]lotus.Message
	Messages map[cid.Cid]lotus.Message // every message ever pushed
	// ExitCode is the exit code of every message executed while it is set;
	// such a message changes nothing.
	ExitCode int64
	// OnPush runs while the node handles a push, before it answers.
	OnPush func()
	Pre    map[abi.SectorNumber]*miner.SectorPreCommitOnChainInfo
	Active map[abi.SectorNumber]*miner.SectorOnChainInfo
	// NIDeadline is the deadline each ProveCommitSectorsNI sector asked for.
	NIDeadline map[abi.SectorNumber]uint64
	Blocks     []json.RawMessage
	DI         *dline.Info
	// Partitions per deadline index, served by StateMinerPartitions.
	Partitions map[uint64][]lotus.Partition
	// Posted marks deadlines with a PoSt submission in StateMinerDeadlines.
	Posted map[uint64]bool
	// PostedParts are the partitions proven per deadline, as the submissions
	// named them.
	PostedParts map[uint64][]uint64
	// Disputable is each deadline's DisputableProofCount.
	Disputable map[uint64]uint64

	nextCID int

	// Override replaces a method's handler.
	Override map[string]func(params []json.RawMessage) (any, *lotus.RPCError)
}

// New starts a fake node at height 2000 and stops it when the test ends.
func New(t testing.TB) *Fake {
	address.CurrentNetwork = address.Testnet
	f := &Fake{
		t: t, Network: Network, NV: Version, Height: 2000, Miner: MustAddr("t01001"),
		Lookups:     map[cid.Cid]*lotus.MsgLookup{},
		Pending:     map[cid.Cid]lotus.Message{},
		Messages:    map[cid.Cid]lotus.Message{},
		Pre:         map[abi.SectorNumber]*miner.SectorPreCommitOnChainInfo{},
		Active:      map[abi.SectorNumber]*miner.SectorOnChainInfo{},
		NIDeadline:  map[abi.SectorNumber]uint64{},
		Partitions:  map[uint64][]lotus.Partition{},
		Posted:      map[uint64]bool{},
		PostedParts: map[uint64][]uint64{},
		Disputable:  map[uint64]uint64{},
		Override:    map[string]func([]json.RawMessage) (any, *lotus.RPCError){},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

// Client returns a lotus client for the fake.
func (f *Fake) Client() *lotus.Client { return lotus.NewClient(f.URL, Token) }

// TokenFile writes the token to a file in dir and returns its path.
func (f *Fake) TokenFile(dir string) string {
	p := filepath.Join(dir, "node.token")
	if err := os.WriteFile(p, []byte(Token), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// CID returns a deterministic CID for seed.
func CID(seed string) cid.Cid {
	h, _ := multihash.Sum([]byte(seed), multihash.SHA2_256, -1)
	return cid.NewCidV1(cid.DagCBOR, h)
}

// CommR returns a deterministic replica commitment CID for seed.
func CommR(seed string) cid.Cid {
	c, err := commcid.ReplicaCommitmentV1ToCID(Rand32(seed))
	if err != nil {
		panic(err)
	}
	return c
}

// Rand32 returns 32 deterministic bytes for seed.
func Rand32(seed string) []byte {
	h := sha256.Sum256([]byte(seed))
	return h[:]
}

// MustAddr parses an address or panics.
func MustAddr(s string) address.Address {
	a, err := address.NewFromString(s)
	if err != nil {
		panic(err)
	}
	return a
}

// Head is the current head. Call it with the fake locked.
func (f *Fake) Head() lotus.TipSet {
	return lotus.TipSet{
		Cids:   lotus.TSK{CID("ts" + string(rune(f.Height)))},
		Height: f.Height,
		Blocks: []lotus.BlockHeader{{
			Miner:     MustAddr("t01000"),
			Ticket:    &lotus.Ticket{VRFProof: Rand32("ticket")},
			Timestamp: uint64(time.Now().Add(-f.HeadAge).Unix()),
			Height:    f.Height,
		}},
	}
}

// SetHeight moves the head.
func (f *Fake) SetHeight(h abi.ChainEpoch) {
	f.Lock()
	f.Height = h
	f.Unlock()
}

// LastPushed returns the last message pushed.
func (f *Fake) LastPushed() lotus.Message {
	f.Lock()
	defer f.Unlock()
	return f.Pushed[len(f.Pushed)-1]
}

// NumPushed returns how many messages were pushed.
func (f *Fake) NumPushed() int {
	f.Lock()
	defer f.Unlock()
	return len(f.Pushed)
}

// NumBlocks returns how many blocks were submitted.
func (f *Fake) NumBlocks() int {
	f.Lock()
	defer f.Unlock()
	return len(f.Blocks)
}

// LastCID returns the CID of the last message pushed.
func (f *Fake) LastCID() cid.Cid {
	f.Lock()
	defer f.Unlock()
	return CID("msg" + string(rune(f.nextCID)))
}

// Land executes a held message, as if a block included it.
func (f *Fake) Land(id cid.Cid) {
	f.Lock()
	defer f.Unlock()
	m, ok := f.Pending[id]
	if !ok {
		f.t.Errorf("Land: %s is not pending", id)
		return
	}
	delete(f.Pending, id)
	f.Lookups[id] = f.execute(m)
	f.Lookups[id].Message = id
}

// Drop loses a held message from the pool.
func (f *Fake) Drop(id cid.Cid) {
	f.Lock()
	delete(f.Pending, id)
	f.Unlock()
}

// LivePartition is a partition whose sectors are all live and not faulty.
func LivePartition(sectors ...uint64) lotus.Partition {
	live := bitfield.NewFromSet(sectors)
	return lotus.Partition{AllSectors: live, LiveSectors: live, ActiveSectors: live, FaultySectors: bitfield.New(), RecoveringSectors: bitfield.New()}
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if got := r.Header.Get("Authorization"); got != "Bearer "+Token {
		f.t.Errorf("Authorization = %q", got)
	}
	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Error(err)
		return
	}
	method := strings.TrimPrefix(req.Method, "Filecoin.")
	f.Lock()
	result, rerr := f.handle(method, req.Params)
	f.Unlock()
	resp := map[string]any{"jsonrpc": "2.0", "id": 1}
	if rerr != nil {
		resp["error"] = rerr
	} else {
		resp["result"] = result
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *Fake) handle(method string, p []json.RawMessage) (any, *lotus.RPCError) {
	if o := f.Override[method]; o != nil {
		return o(p)
	}
	switch method {
	case "Version":
		return map[string]any{"Version": "1.39.1+testchain", "APIVersion": 131840, "BlockDelay": 30}, nil
	case "StateNetworkName":
		return f.Network, nil
	case "StateNetworkVersion":
		return f.NV, nil
	case "ChainHead":
		return f.Head(), nil
	case "SyncState":
		return lotus.SyncState{ActiveSyncs: f.Syncs}, nil
	case "StateGetNetworkParams":
		return lotus.NetworkParams{NetworkName: f.Network, BlockDelaySecs: 30, PreCommitChallengeDelay: 150}, nil
	case "WalletHas":
		return true, nil
	case "WalletBalance":
		return "1000000000000000000", nil
	case "StateAccountKey":
		var a address.Address
		_ = json.Unmarshal(p[0], &a)
		return a, nil
	case "StateMinerInfo":
		return map[string]any{"Owner": Worker, "Worker": Worker, "Beneficiary": Worker, "SectorSize": 2048, "WindowPoStPartitionSectors": 2}, nil
	case "WalletSign":
		var data []byte
		_ = json.Unmarshal(p[1], &data)
		// A deterministic 96-byte stand-in for a BLS signature of data.
		sig := append(append(Rand32("a"+string(data)), Rand32("b"+string(data))...), Rand32("c"+string(data))...)
		return crypto.Signature{Type: crypto.SigTypeBLS, Data: sig}, nil
	case "StateMinerCreationDeposit":
		return "6250000000000000", nil
	case "StateMinerSectorAllocated":
		var n abi.SectorNumber
		_ = json.Unmarshal(p[1], &n)
		_, a := f.Pre[n]
		_, b := f.Active[n]
		return a || b, nil
	case "StateGetRandomnessFromTickets", "StateGetRandomnessFromBeacon":
		return Rand32(method + string(p[1])), nil
	case "StateMinerPreCommitDepositForPower":
		return "1000", nil
	case "StateMinerInitialPledgeForSector":
		return "5000", nil
	case "StateSectorPreCommitInfo":
		var n abi.SectorNumber
		_ = json.Unmarshal(p[1], &n)
		if pci, ok := f.Pre[n]; ok {
			return pci, nil
		}
		return nil, nil
	case "StateSectorGetInfo":
		var n abi.SectorNumber
		_ = json.Unmarshal(p[1], &n)
		if si, ok := f.Active[n]; ok {
			return si, nil
		}
		return nil, nil
	case "StateSectorPartition":
		var n abi.SectorNumber
		_ = json.Unmarshal(p[1], &n)
		if _, ok := f.Active[n]; !ok {
			return nil, &lotus.RPCError{Code: 1, Message: "sector not found"}
		}
		for dl, parts := range f.Partitions {
			for i, part := range parts {
				if in, _ := part.AllSectors.IsSet(uint64(n)); in {
					return lotus.SectorLocation{Deadline: dl, Partition: uint64(i)}, nil
				}
			}
		}
		return lotus.SectorLocation{}, nil
	case "MpoolPushMessage":
		var m lotus.Message
		if err := json.Unmarshal(p[0], &m); err != nil {
			f.t.Error(err)
			return nil, &lotus.RPCError{Code: 1, Message: err.Error()}
		}
		f.nextCID++
		id := CID("msg" + string(rune(f.nextCID)))
		m.Nonce = uint64(len(f.Pushed))
		if f.OnPush != nil {
			f.OnPush()
		}
		f.Pushed = append(f.Pushed, m)
		f.Messages[id] = m
		if f.Hold {
			f.Pending[id] = m
		} else {
			f.Lookups[id] = f.execute(m)
			f.Lookups[id].Message = id
		}
		return lotus.SignedMessage{Message: m, CID: id}, nil
	case "MpoolPending":
		out := []lotus.SignedMessage{}
		for id, m := range f.Pending {
			out = append(out, lotus.SignedMessage{Message: m, CID: id})
		}
		return out, nil
	case "ChainGetMessage":
		var id cid.Cid
		_ = json.Unmarshal(p[0], &id)
		if m, ok := f.Messages[id]; ok {
			return m, nil
		}
		return nil, &lotus.RPCError{Code: 1, Message: "blockstore: block not found"}
	case "ChainGetMessagesInTipset":
		return []lotus.TipSetMessage{}, nil
	case "StateWaitMsg", "StateSearchMsg":
		var id cid.Cid
		_ = json.Unmarshal(p[len(p)-4+boolToInt(method == "StateSearchMsg")], &id)
		if l, ok := f.Lookups[id]; ok {
			return l, nil
		}
		return nil, nil
	case "StateMinerProvingDeadline":
		return f.DI, nil
	case "StateMinerPartitions":
		var idx uint64
		_ = json.Unmarshal(p[1], &idx)
		if parts := f.Partitions[idx]; parts != nil {
			return parts, nil
		}
		return []lotus.Partition{}, nil
	case "StateMinerDeadlines":
		out := make([]lotus.Deadline, miner.WPoStPeriodDeadlines)
		for i := range out {
			out[i].PostSubmissions = bitfield.New()
			if parts := f.PostedParts[uint64(i)]; len(parts) > 0 {
				out[i].PostSubmissions = bitfield.NewFromSet(parts)
			} else if f.Posted[uint64(i)] {
				out[i].PostSubmissions = bitfield.NewFromSet([]uint64{0})
			}
			out[i].DisputableProofCount = f.Disputable[uint64(i)]
		}
		return out, nil
	case "StateMinerSectors":
		var out []*miner.SectorOnChainInfo
		for _, si := range f.Active {
			out = append(out, si)
		}
		return out, nil
	case "MinerGetBaseInfo":
		var sectors []map[string]any
		for _, si := range f.Active {
			sectors = append(sectors, map[string]any{"SealProof": si.SealProof, "SectorNumber": si.SectorNumber, "SealedCID": si.SealedCID, "SectorKey": si.SectorKeyCID})
		}
		return map[string]any{
			"MinerPower": "2048", "NetworkPower": "2048", "Sectors": sectors,
			"WorkerKey":  Worker,
			"SectorSize": 2048, "PrevBeaconEntry": map[string]any{"Round": 1, "Data": Rand32("beacon")},
			"BeaconEntries": []any{}, "EligibleForMining": true,
		}, nil
	case "MpoolSelect":
		return []any{}, nil
	case "MinerCreateBlock":
		var bt lotus.BlockTemplate
		_ = json.Unmarshal(p[0], &bt)
		return map[string]any{"Header": map[string]any{"Height": bt.Epoch, "Proofs": len(bt.WinningPoStProof)}}, nil
	case "SyncSubmitBlock":
		f.Blocks = append(f.Blocks, p[0])
		return nil, nil
	}
	return nil, &lotus.RPCError{Code: 1, Message: "method not found: " + method}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// execute applies a pushed message to the fake actors and returns its receipt.
func (f *Fake) execute(m lotus.Message) *lotus.MsgLookup {
	l := &lotus.MsgLookup{Height: f.Height + 1}
	if f.ExitCode != 0 {
		l.Receipt.ExitCode = f.ExitCode
		return l
	}
	switch {
	case m.To == builtin.StoragePowerActorAddr && m.Method == actors.MethodCreateMiner:
		var buf bytes.Buffer
		_ = (&power.CreateMinerReturn{IDAddress: f.Miner, RobustAddress: mustActor()}).MarshalCBOR(&buf)
		l.Receipt.Return = buf.Bytes()
	case m.Method == actors.MethodPreCommitSectorBatch2:
		var p miner.PreCommitSectorBatchParams2
		if err := p.UnmarshalCBOR(bytes.NewReader(m.Params)); err != nil {
			f.t.Error(err)
			return l
		}
		for _, s := range p.Sectors {
			f.Pre[s.SectorNumber] = &miner.SectorPreCommitOnChainInfo{Info: s, PreCommitDeposit: m.Value, PreCommitEpoch: f.Height + 1}
		}
	case m.Method == actors.MethodProveCommitSectors3:
		var p miner.ProveCommitSectors3Params
		if err := p.UnmarshalCBOR(bytes.NewReader(m.Params)); err != nil {
			f.t.Error(err)
			return l
		}
		for _, a := range p.SectorActivations {
			pci := f.Pre[a.SectorNumber]
			f.Active[a.SectorNumber] = &miner.SectorOnChainInfo{SectorNumber: a.SectorNumber, SealProof: pci.Info.SealProof,
				SealedCID: pci.Info.SealedCID, Activation: f.Height + 1, Expiration: pci.Info.Expiration, InitialPledge: fbig.NewInt(5000)}
			delete(f.Pre, a.SectorNumber)
		}
		var buf bytes.Buffer
		_ = (&batch.BatchReturn{SuccessCount: uint64(len(p.SectorActivations))}).MarshalCBOR(&buf)
		l.Receipt.Return = buf.Bytes()
	case m.Method == actors.MethodProveCommitSectorsNI:
		var p miner.ProveCommitSectorsNIParams
		if err := p.UnmarshalCBOR(bytes.NewReader(m.Params)); err != nil {
			f.t.Error(err)
			return l
		}
		for _, s := range p.Sectors {
			if _, taken := f.Active[s.SectorNumber]; taken || f.Pre[s.SectorNumber] != nil {
				l.Receipt.ExitCode = 16 // USR_ILLEGAL_ARGUMENT: the number is allocated
				return l
			}
		}
		for _, s := range p.Sectors {
			f.Active[s.SectorNumber] = &miner.SectorOnChainInfo{SectorNumber: s.SectorNumber, SealProof: p.SealProofType,
				SealedCID: s.SealedCID, Activation: f.Height + 1, Expiration: s.Expiration, InitialPledge: m.Value}
			f.NIDeadline[s.SectorNumber] = p.ProvingDeadline
		}
		var buf bytes.Buffer
		_ = (&batch.BatchReturn{SuccessCount: uint64(len(p.Sectors))}).MarshalCBOR(&buf)
		l.Receipt.Return = buf.Bytes()
	case m.Method == actors.MethodProveReplicaUpdates3:
		var p miner.ProveReplicaUpdates3Params
		if err := p.UnmarshalCBOR(bytes.NewReader(m.Params)); err != nil {
			f.t.Error(err)
			return l
		}
		var done uint64
		for _, u := range p.SectorUpdates {
			si := f.Active[u.Sector]
			if si == nil || si.SectorKeyCID != nil || len(u.Pieces) == 0 {
				continue
			}
			key := si.SealedCID
			si.SectorKeyCID, si.SealedCID = &key, u.NewSealedCID
			done++
		}
		if done != uint64(len(p.SectorUpdates)) && p.RequireActivationSuccess {
			l.Receipt.ExitCode = 16 // USR_ILLEGAL_ARGUMENT
			return l
		}
		var buf bytes.Buffer
		_ = (&batch.BatchReturn{SuccessCount: done}).MarshalCBOR(&buf)
		l.Receipt.Return = buf.Bytes()
	case m.Method == actors.MethodSubmitWindowedPoSt:
		var p miner.SubmitWindowedPoStParams
		if err := p.UnmarshalCBOR(bytes.NewReader(m.Params)); err == nil {
			if len(p.Partitions) > miner.PoStedPartitionsMax {
				l.Receipt.ExitCode = 16 // USR_ILLEGAL_ARGUMENT: too many partitions
				return l
			}
			f.Posted[p.Deadline] = true
			for _, part := range p.Partitions {
				f.PostedParts[p.Deadline] = append(f.PostedParts[p.Deadline], part.Index)
			}
		}
	case m.Method == actors.MethodWithdrawBalance:
		// The actor returns what it paid out: here, all that was asked for.
		var p miner.WithdrawBalanceParams
		if err := p.UnmarshalCBOR(bytes.NewReader(m.Params)); err != nil {
			f.t.Error(err)
			return l
		}
		var buf bytes.Buffer
		_ = p.AmountRequested.MarshalCBOR(&buf)
		l.Receipt.Return = buf.Bytes()
	}
	return l
}

func mustActor() address.Address {
	a, err := address.NewActorAddress([]byte("fil-miner-test"))
	if err != nil {
		panic(err)
	}
	return a
}
