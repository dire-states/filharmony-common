// Package chain is the write path every filharmony daemon shares: node
// checks, pushing a message and waiting for it, and the target allowlist.
package chain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"
	fbig "github.com/filecoin-project/go-state-types/big"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/filecoin-project/go-state-types/network"
	"github.com/ipfs/go-cid"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/fil"
	"github.com/dire-states/filharmony-common/lotus"
)

// MaxHeadAge is how far the node's chain head may lag the clock before writes
// are refused; an unsynced node gives stale randomness and wrong nonces.
const MaxHeadAge = 3 * time.Minute

// maxSyncLag is how far ahead of the head a running sync may reach while the
// node still counts as synced for Window PoSt: importing the next block shows
// up as a sync one epoch ahead.
const maxSyncLag = 1

// pushTimeout bounds a push. It runs detached from the caller's context, so
// a caller that goes away can't leave a message pushed but unrecorded.
const pushTimeout = 2 * time.Minute

// Chain is a node plus what a write needs to know about it: the network and
// version the params are built for, how long to wait, and our miner actor.
type Chain struct {
	Node        *lotus.Client
	Network     string
	Version     network.Version
	WaitTimeout time.Duration
	Confidence  int64
	Now         func() time.Time
	// Methods narrows the miner actor methods this daemon may send to the
	// ones it needs; nil allows every method the assembly uses (minerMethods).
	Methods []abi.MethodNum
	// FollowSyncState makes CheckNode ask the node whether it is syncing
	// instead of comparing its head with the clock (config.Node).
	FollowSyncState bool

	mu    sync.Mutex
	actor address.Address
	netp  *lotus.NetworkParams
}

// New builds a Chain from the shared config sections. actor may be Undef
// until the miner exists.
func New(n config.Node, w config.Wait, actor address.Address) (*Chain, error) {
	node, err := n.Client()
	if err != nil {
		return nil, err
	}
	timeout, err := w.Check()
	if err != nil {
		return nil, err
	}
	return &Chain{Node: node, Network: n.Network, Version: n.NetworkVersion, WaitTimeout: timeout, Confidence: w.Confidence, Now: time.Now, FollowSyncState: n.FollowSyncState, actor: actor}, nil
}

// SetActor records our miner actor once it exists (miner_create).
func (c *Chain) SetActor(a address.Address) {
	if a == config.GenesisMiner {
		return
	}
	c.mu.Lock()
	c.actor = a
	c.mu.Unlock()
}

// Actor returns our miner actor, or an error if there is none yet.
func (c *Chain) Actor() (address.Address, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actor == address.Undef {
		return address.Undef, errors.New("no miner actor configured; create one with miner_create on the admin sealer and set [miner] actor")
	}
	return c.actor, nil
}

// Statuses of a pushed message.
const (
	StatusIncluded = "included" // on chain, exit code 0
	StatusFailed   = "failed"   // on chain, non-zero exit code: gas was paid
	StatusPending  = "pending"  // pushed, but not seen on chain before the wait ended
	StatusDropped  = "dropped"  // pushed earlier, but neither on chain nor in the node's pool any more
)

// Result describes a pushed message. Once a message is pushed it is always
// returned, never an error, so its CID can't be lost.
type Result struct {
	Status      string `json:"status"`
	CID         string `json:"cid"`
	IncludedCID string `json:"included_cid,omitempty"`
	Height      int64  `json:"height,omitempty"`
	ExitCode    *int64 `json:"exit_code,omitempty"`
	GasUsed     int64  `json:"gas_used,omitempty"`
	WaitError   string `json:"wait_error,omitempty"`
	From        string `json:"from"`
	To          string `json:"to"`
	Method      uint64 `json:"method"`
	ValueFIL    string `json:"value_fil"`
	Nonce       uint64 `json:"nonce"`
}

// CheckNode verifies the node is on the configured network and version, and
// synced: its head is at most MaxHeadAge behind the clock, or with
// FollowSyncState, the node says it is not syncing (CheckNodeForPoSt).
func (c *Chain) CheckNode(ctx context.Context) (*lotus.TipSet, error) {
	if c.FollowSyncState {
		return c.CheckNodeForPoSt(ctx)
	}
	ts, err := c.CheckNetwork(ctx)
	if err != nil {
		return nil, err
	}
	if age := c.Now().Sub(time.Unix(int64(ts.Blocks[0].Timestamp), 0)); age > MaxHeadAge {
		return nil, fmt.Errorf("the node is not synced: its chain head (height %d) is %s old", ts.Height, age.Round(time.Second))
	}
	return ts, nil
}

// CheckNetwork verifies the node is on the configured network and version,
// and returns its head.
func (c *Chain) CheckNetwork(ctx context.Context) (*lotus.TipSet, error) {
	name, err := c.Node.StateNetworkName(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting network name: %w", err)
	}
	if name != c.Network {
		return nil, fmt.Errorf("the node is on network %q, not the configured %q", name, c.Network)
	}
	nv, err := c.Node.StateNetworkVersion(ctx, lotus.Head)
	if err != nil {
		return nil, fmt.Errorf("getting network version: %w", err)
	}
	if nv != c.Version {
		return nil, fmt.Errorf("the node is at network version %d, but the miner builds messages for %d; update the miner before writing", nv, c.Version)
	}
	ts, err := c.Node.ChainHead(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting chain head: %w", err)
	}
	if len(ts.Blocks) == 0 {
		return nil, errors.New("the node returned an empty chain head")
	}
	return ts, nil
}

// CheckNodeForPoSt is CheckNode for Window PoSt submissions. It asks the node
// whether it is still syncing instead of comparing the head with the clock.
// When every miner of the network was paused (machines asleep), the chain
// catches up afterwards with heads hours behind the clock, and our deadlines
// open and close during that. The node is at the network's tip then, so the
// proof is valid, and refusing it would miss every deadline of the catch-up.
//
// It can't tell a node that lost its peers from a network that is behind the
// clock, but the duty only runs on new heads, which such a node doesn't get.
func (c *Chain) CheckNodeForPoSt(ctx context.Context) (*lotus.TipSet, error) {
	ts, err := c.CheckNetwork(ctx)
	if err != nil {
		return nil, err
	}
	ss, err := c.Node.SyncState(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting sync state: %w", err)
	}
	for _, as := range ss.ActiveSyncs {
		// Errored syncs are left out: a peer's bad block must not stop proving.
		if as.Stage == lotus.SyncIdle || as.Stage == lotus.SyncComplete || as.Stage == lotus.SyncErrored || as.Target == nil {
			continue
		}
		if as.Target.Height > ts.Height+maxSyncLag {
			return nil, fmt.Errorf("the node is not synced: its chain head is at height %d and it is syncing to %d", ts.Height, as.Target.Height)
		}
	}
	return ts, nil
}

// NetworkParams caches the node's network parameters.
func (c *Chain) NetworkParams(ctx context.Context) (*lotus.NetworkParams, error) {
	c.mu.Lock()
	p := c.netp
	c.mu.Unlock()
	if p != nil {
		return p, nil
	}
	p, err := c.Node.StateGetNetworkParams(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.netp = p
	c.mu.Unlock()
	return p, nil
}

// Worker returns our miner's worker address as the chain has it.
func (c *Chain) Worker(ctx context.Context) (address.Address, error) {
	maddr, err := c.Actor()
	if err != nil {
		return address.Undef, err
	}
	mi, err := c.Node.StateMinerInfo(ctx, maddr)
	if err != nil {
		return address.Undef, fmt.Errorf("getting miner info: %w", err)
	}
	return mi.Worker, nil
}

// ErrOutcomeUnknown is what Push returns (wrapped) when the node's answer to
// a push was lost: the message may be in the pool with nobody knowing its CID.
var ErrOutcomeUnknown = errors.New("outcome unknown")

// PushReq is a message to push, with the caps that apply to it.
type PushReq struct {
	From   address.Address
	To     address.Address
	Method abi.MethodNum
	Params []byte
	Value  *big.Int
	MaxFee *big.Int
	// Record is called with the CID as soon as the message is pushed, before
	// waiting, so the caller can persist it.
	Record func(cid.Cid) error
	// Wait is how long to wait for the message to land; zero means the
	// configured wait timeout. A caller that must not be held up passes a
	// short one and looks again later with Poll.
	Wait time.Duration
}

// Push checks the target allowlist and the node's network, pushes the message
// for the node to sign and waits for it. The returned lookup is nil unless
// the message landed. Whether the node is synced is the caller's check
// (CheckNode or CheckNodeForPoSt): what counts as synced differs by duty.
func (c *Chain) Push(ctx context.Context, r PushReq) (*Result, *lotus.MsgLookup, error) {
	if err := c.CheckTarget(r.To, r.Method); err != nil {
		return nil, nil, err
	}
	if _, err := c.CheckNetwork(ctx); err != nil {
		return nil, nil, fmt.Errorf("nothing was sent: %w", err)
	}
	if r.MaxFee == nil || r.MaxFee.Sign() <= 0 {
		// A zero MaxFee would make the node use its own default.
		return nil, nil, errors.New("refusing to push a message without a fee cap")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	value := r.Value
	if value == nil {
		value = new(big.Int)
	}
	// From here to the recorded CID the caller's cancellation is ignored: a
	// request that ends mid-push would otherwise leave a message that may be
	// in the pool with nothing remembering it, and the retry would send it
	// twice.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushTimeout)
	defer cancel()
	sm, err := c.Node.MpoolPushMessage(pctx, lotus.Message{
		To:         r.To,
		From:       r.From,
		Value:      fbig.NewFromGo(value),
		Method:     r.Method,
		Params:     r.Params,
		GasFeeCap:  fbig.Zero(),
		GasPremium: fbig.Zero(),
	}, lotus.SendSpec{MaxFee: fbig.NewFromGo(r.MaxFee)})
	if err != nil {
		if _, ok := errors.AsType[*lotus.RPCError](err); ok {
			return nil, nil, fmt.Errorf("the node rejected the message, nothing was sent: %w", err)
		}
		return nil, nil, fmt.Errorf("%w, the message may or may not have reached the node: %w. Do not retry before checking the sender's pending messages", ErrOutcomeUnknown, err)
	}
	res := &Result{
		Status:   StatusPending,
		CID:      sm.CID.String(),
		From:     sm.Message.From.String(),
		To:       sm.Message.To.String(),
		Method:   uint64(sm.Message.Method),
		ValueFIL: fil.Format(value),
		Nonce:    sm.Message.Nonce,
	}
	if r.Record != nil {
		if err := r.Record(sm.CID); err != nil {
			res.WaitError = fmt.Sprintf("pushed, but recording the CID failed: %v", err)
			return res, nil, nil
		}
	}
	l := c.wait(ctx, sm.CID, res, r.Wait)
	return res, l, nil
}

// wait blocks until id has landed with the configured confidence, or the
// wait times out, and records the outcome in res.
func (c *Chain) wait(ctx context.Context, id cid.Cid, res *Result, timeout time.Duration) *lotus.MsgLookup {
	if timeout <= 0 {
		timeout = c.WaitTimeout
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	l, err := c.Node.StateWaitMsg(ctx, id, c.Confidence)
	if err == nil && !l.Message.Defined() {
		err = errors.New("the node returned no lookup")
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			// The caller's own deadline may have ended the wait first.
			res.WaitError = fmt.Sprintf("not on chain after %s; it may still land", time.Since(start).Round(time.Second))
		} else {
			res.WaitError = fmt.Sprintf("waiting for the message failed: %v", err)
		}
		return nil
	}
	applyLookup(res, id, l)
	return l
}

func applyLookup(res *Result, id cid.Cid, l *lotus.MsgLookup) {
	if res.CID == "" {
		res.CID = id.String()
	}
	if l.Message != id {
		res.IncludedCID = l.Message.String()
	}
	res.Height = int64(l.Height)
	res.ExitCode = &l.Receipt.ExitCode
	res.GasUsed = l.Receipt.GasUsed
	res.Status = StatusIncluded
	if l.Receipt.ExitCode != 0 {
		res.Status = StatusFailed
	}
}

// Resume waits for a message pushed earlier (by CID) instead of sending a new
// one. Used when a write is called again while its message is pending. If
// the message is gone (see dropped) the result is StatusDropped, and only
// then may the caller send it again.
func (c *Chain) Resume(ctx context.Context, id cid.Cid) (*Result, *lotus.MsgLookup) {
	return c.resume(ctx, id, true)
}

// Poll is Resume without the wait: it reports where the message is now.
func (c *Chain) Poll(ctx context.Context, id cid.Cid) (*Result, *lotus.MsgLookup) {
	return c.resume(ctx, id, false)
}

func (c *Chain) resume(ctx context.Context, id cid.Cid, wait bool) (*Result, *lotus.MsgLookup) {
	res := &Result{Status: StatusPending, CID: id.String()}
	msg, _ := c.Node.ChainGetMessage(ctx, id)
	if msg != nil {
		res.From, res.To = msg.From.String(), msg.To.String()
		res.Method, res.Nonce = uint64(msg.Method), msg.Nonce
		res.ValueFIL = fil.Format(ToGo(msg.Value))
	}
	if l, err := c.Node.StateSearchMsg(ctx, id); err == nil && l != nil && l.Message.Defined() {
		applyLookup(res, id, l)
		return res, l
	}
	if msg != nil && c.dropped(ctx, id, msg) {
		res.Status = StatusDropped
		res.WaitError = "the message is neither on chain nor in the node's message pool any more"
		return res, nil
	}
	if !wait {
		return res, nil
	}
	l := c.wait(ctx, id, res, 0)
	return res, l
}

// dropped reports whether a pushed message can no longer land: it is not on
// chain, no message with its sender and nonce (itself or a replacement) is in
// the pool, and none is in the head tipset, whose messages are out of the
// pool but have no receipt yet. All of it must hold under one head; any doubt
// or error counts as not dropped, because the caller sends again on true.
//
// One error is an answer, though: the node refuses the search when another
// call landed with the message's sender and nonce (nonceTaken). The message
// was lost from the pool and its nonce given away, so it can never land.
func (c *Chain) dropped(ctx context.Context, id cid.Cid, msg *lotus.Message) bool {
	same := func(m lotus.Message) bool { return m.From == msg.From && m.Nonce == msg.Nonce }
	head, err := c.Node.ChainHead(ctx)
	if err != nil {
		return false
	}
	pending, err := c.Node.MpoolPending(ctx)
	if err != nil {
		return false
	}
	for _, p := range pending {
		if same(p.Message) {
			return false
		}
	}
	inHead, err := c.Node.ChainGetMessagesInTipset(ctx, head.Cids)
	if err != nil {
		return false
	}
	for _, m := range inHead {
		if same(m.Message) {
			return false
		}
	}
	if l, err := c.Node.StateSearchMsg(ctx, id); l != nil || (err != nil && !nonceTaken(err)) {
		return false
	}
	now, err := c.Node.ChainHead(ctx)
	return err == nil && slices.Equal(now.Cids, head.Cids)
}

// nonceTaken reports whether err is the node's answer to searching for a
// message whose nonce another call used (Lotus stmgr, tipsetExecutedMessage).
func nonceTaken(err error) bool {
	rerr, ok := errors.AsType[*lotus.RPCError](err)
	return ok && strings.Contains(rerr.Message, "NOT a valid replacement message")
}

// minerMethods are the miner actor methods the assembly sends. Methods that
// hand the actor to someone else (ChangeWorkerAddress, ChangeOwnerAddress,
// ChangeBeneficiary) are not among them and can't be sent at all.
var minerMethods = []abi.MethodNum{
	actors.MethodPreCommitSectorBatch2, actors.MethodProveCommitSectors3, actors.MethodProveCommitSectorsNI,
	actors.MethodProveReplicaUpdates3, actors.MethodSubmitWindowedPoSt, actors.MethodDeclareFaultsRecovered,
	actors.MethodWithdrawBalance,
}

// CheckTarget is the allowlist for writes: only our own miner actor with a
// method this daemon may send, or the power actor to create it. Anything
// else, including the genesis miner, is refused before a message is built.
func (c *Chain) CheckTarget(to address.Address, method abi.MethodNum) error {
	if to == config.GenesisMiner {
		return fmt.Errorf("refusing to send to %s: it is the genesis miner", to)
	}
	if to == builtin.StoragePowerActorAddr && method == actors.MethodCreateMiner {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actor != address.Undef && to == c.actor {
		allowed := c.Methods
		if allowed == nil {
			allowed = minerMethods
		}
		if !slices.Contains(allowed, method) || !slices.Contains(minerMethods, method) {
			return fmt.Errorf("refusing to send method %d to %s: this daemon does not send it", method, to)
		}
		return nil
	}
	return fmt.Errorf("refusing to send to %s: the miner only sends to its own actor", to)
}

// CheckWallet verifies the node's wallet holds the key for addr, resolving an
// ID address to its account key first.
func (c *Chain) CheckWallet(ctx context.Context, addr address.Address) (address.Address, error) {
	key := addr
	if addr.Protocol() == address.ID {
		k, err := c.Node.StateAccountKey(ctx, addr)
		if err != nil {
			return address.Undef, fmt.Errorf("resolving %s to its account key: %w", addr, err)
		}
		key = k
	}
	has, err := c.Node.WalletHas(ctx, key)
	if err != nil {
		return address.Undef, fmt.Errorf("checking wallet: %w", err)
	}
	if !has {
		return address.Undef, fmt.Errorf("the node's wallet does not hold the key for %s", addr)
	}
	return key, nil
}

// CapFIL rejects amount above limit, naming what it is.
func CapFIL(what string, amount, limit *big.Int) error {
	if amount.Cmp(limit) > 0 {
		return fmt.Errorf("%s of %s FIL is above the limit of %s FIL", what, fil.Format(amount), fil.Format(limit))
	}
	return nil
}

// LimitFIL returns the caller's cap for an amount (in, FIL), bounded by the
// configured one; empty in gives the configured cap.
func LimitFIL(key, in string, cfgLimit *big.Int) (*big.Int, error) {
	if in == "" {
		return cfgLimit, nil
	}
	v, err := fil.ParsePositive(in)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return v, CapFIL(key, v, cfgLimit)
}

// ToGo converts a chain big int to math/big.
func ToGo(v fbig.Int) *big.Int {
	if v.Int == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(v.Int)
}
