package chain

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/ipfs/go-cid"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
)

func newTestChain(f *testchain.Fake, actor address.Address) *Chain {
	return &Chain{Node: f.Client(), Network: testchain.Network, Version: testchain.Version, WaitTimeout: 10 * time.Second, Confidence: 1, Now: time.Now, actor: actor}
}

func TestWritesRefusedOnWrongNode(t *testing.T) {
	ctx := context.Background()
	for name, tweak := range map[string]func(*testchain.Fake){
		"network": func(f *testchain.Fake) { f.Network = "mainnet" },
		"version": func(f *testchain.Fake) { f.NV = 30 },
		"stale":   func(f *testchain.Fake) { f.HeadAge = 10 * time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			f := testchain.New(t)
			c := newTestChain(f, address.Undef)
			if _, err := c.CheckNode(ctx); err != nil {
				t.Fatalf("before: %v", err)
			}
			f.Lock()
			tweak(f)
			f.Unlock()
			if _, err := c.CheckNode(ctx); err == nil {
				t.Fatal("node accepted")
			}
		})
	}
}

func TestPoStNodeCheck(t *testing.T) {
	ctx := context.Background()
	sync := func(stage lotus.SyncStage, target abi.ChainEpoch) lotus.ActiveSync {
		return lotus.ActiveSync{Stage: stage, Target: &lotus.TipSet{Height: target}}
	}
	for name, c := range map[string]struct {
		tweak func(*testchain.Fake)
		ok    bool
	}{
		"fresh":      {func(f *testchain.Fake) {}, true},
		"catch-up":   {func(f *testchain.Fake) { f.HeadAge = 10 * time.Hour }, true},
		"next block": {func(f *testchain.Fake) { f.Syncs = []lotus.ActiveSync{sync(lotus.SyncMessages, f.Height+1)} }, true},
		"behind":     {func(f *testchain.Fake) { f.Syncs = []lotus.ActiveSync{sync(lotus.SyncHeaders, f.Height+50)} }, false},
		"behind, catch-up": {func(f *testchain.Fake) {
			f.HeadAge = 10 * time.Hour
			f.Syncs = []lotus.ActiveSync{sync(lotus.SyncMessages, f.Height+50)}
		}, false},
		"errored sync":  {func(f *testchain.Fake) { f.Syncs = []lotus.ActiveSync{sync(lotus.SyncErrored, f.Height+50)} }, true},
		"idle worker":   {func(f *testchain.Fake) { f.Syncs = []lotus.ActiveSync{{Stage: lotus.SyncIdle}} }, true},
		"wrong network": {func(f *testchain.Fake) { f.Network = "mainnet" }, false},
		"wrong version": {func(f *testchain.Fake) { f.NV = 30 }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := testchain.New(t)
			ch := newTestChain(f, address.Undef)
			f.Lock()
			c.tweak(f)
			f.Unlock()
			if _, err := ch.CheckNodeForPoSt(ctx); (err == nil) != c.ok {
				t.Fatalf("ok = %v, want %v (%v)", err == nil, c.ok, err)
			}
		})
	}
}

func TestTargetAllowlist(t *testing.T) {
	f := testchain.New(t)
	c := newTestChain(f, address.Undef)
	if err := c.CheckTarget(builtin.StoragePowerActorAddr, actors.MethodCreateMiner); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckTarget(testchain.MustAddr("t01001"), actors.MethodSubmitWindowedPoSt); err == nil {
		t.Fatal("message allowed before the actor is known")
	}
	c.SetActor(testchain.MustAddr("t01001"))
	if err := c.CheckTarget(testchain.MustAddr("t01000"), actors.MethodSubmitWindowedPoSt); err == nil {
		t.Fatal("message to the genesis miner allowed")
	}
	if err := c.CheckTarget(builtin.StoragePowerActorAddr, actors.MethodSubmitWindowedPoSt); err == nil {
		t.Fatal("non-CreateMiner message to the power actor allowed")
	}
	if err := c.CheckTarget(testchain.MustAddr("t01001"), actors.MethodSubmitWindowedPoSt); err != nil {
		t.Fatal(err)
	}
}

func TestPushRecordsAndResumes(t *testing.T) {
	f := testchain.New(t)
	maddr := testchain.MustAddr("t01001")
	c := newTestChain(f, maddr)
	ctx := context.Background()
	if _, _, err := c.Push(ctx, PushReq{From: testchain.MustAddr(testchain.Worker), To: testchain.MustAddr("t01000"), Method: 5, MaxFee: big.NewInt(1)}); err == nil || f.NumPushed() != 0 {
		t.Fatal("push to the genesis miner")
	}
	var recorded cid.Cid
	res, l, err := c.Push(ctx, PushReq{From: testchain.MustAddr(testchain.Worker), To: maddr, Method: actors.MethodSubmitWindowedPoSt, MaxFee: big.NewInt(1),
		Record: func(id cid.Cid) error { recorded = id; return nil }})
	if err != nil || l == nil || res.Status != StatusIncluded || res.CID != recorded.String() {
		t.Fatalf("push: %+v %v %v", res, l, err)
	}
	again, l := c.Resume(ctx, recorded)
	if again.Status != StatusIncluded || l == nil || f.NumPushed() != 1 {
		t.Fatalf("resume: %+v", again)
	}
	if w, err := c.Worker(ctx); err != nil || w.String() != testchain.Worker {
		t.Fatalf("worker: %v %v", w, err)
	}
}

func TestLimitFIL(t *testing.T) {
	one := big.NewInt(1e18)
	if v, err := LimitFIL("max_fee_fil", "", one); err != nil || v != one {
		t.Fatal("default")
	}
	if _, err := LimitFIL("max_fee_fil", "2", one); err == nil {
		t.Fatal("above the config cap accepted")
	}
	if v, err := LimitFIL("max_fee_fil", "0.5", one); err != nil || v.Cmp(big.NewInt(5e17)) != 0 {
		t.Fatalf("%v %v", v, err)
	}
}

func TestResumeFillsMessageFields(t *testing.T) {
	f := testchain.New(t)
	maddr := testchain.MustAddr("t01001")
	c := newTestChain(f, maddr)
	ctx := context.Background()
	pushed, _, err := c.Push(ctx, PushReq{From: testchain.MustAddr(testchain.Worker), To: maddr, Method: actors.MethodSubmitWindowedPoSt,
		Value: big.NewInt(5e17), MaxFee: big.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	again, _ := c.Resume(ctx, f.LastCID())
	if again.From != testchain.Worker || again.To != "t01001" || again.Method != uint64(actors.MethodSubmitWindowedPoSt) ||
		again.ValueFIL != "0.5" || again.Nonce != pushed.Nonce || again.Status != StatusIncluded {
		t.Fatalf("resume: %+v", again)
	}
}

func TestResumeDetectsDroppedMessage(t *testing.T) {
	f := testchain.New(t)
	maddr := testchain.MustAddr("t01001")
	c := newTestChain(f, maddr)
	c.WaitTimeout = time.Second
	ctx := context.Background()
	f.Hold = true
	res, l, err := c.Push(ctx, PushReq{From: testchain.MustAddr(testchain.Worker), To: maddr, Method: actors.MethodSubmitWindowedPoSt, MaxFee: big.NewInt(1)})
	if err != nil || l != nil || res.Status != StatusPending {
		t.Fatalf("push: %+v %v %v", res, l, err)
	}
	id := f.LastCID()
	if res, _ := c.Resume(ctx, id); res.Status != StatusPending {
		t.Fatalf("in the pool: %+v", res)
	}
	// A failing pool query must never read as dropped.
	f.Lock()
	f.Override["MpoolPending"] = func([]json.RawMessage) (any, *lotus.RPCError) { return nil, &lotus.RPCError{Code: 1, Message: "busy"} }
	f.Unlock()
	f.Drop(id)
	if res, _ := c.Poll(ctx, id); res.Status != StatusPending {
		t.Fatalf("pool error: %+v", res)
	}
	f.Lock()
	delete(f.Override, "MpoolPending")
	f.Unlock()
	if res, l := c.Resume(ctx, id); res.Status != StatusDropped || l != nil {
		t.Fatalf("dropped: %+v", res)
	}
}

func TestPushSurvivesCancelledCaller(t *testing.T) {
	f := testchain.New(t)
	maddr := testchain.MustAddr("t01001")
	c := newTestChain(f, maddr)
	ctx, cancel := context.WithCancel(context.Background())
	// The caller goes away while the node handles the push.
	var recorded cid.Cid
	f.Lock()
	f.OnPush = cancel
	f.Unlock()
	res, _, err := c.Push(ctx, PushReq{From: testchain.MustAddr(testchain.Worker), To: maddr, Method: actors.MethodSubmitWindowedPoSt, MaxFee: big.NewInt(1),
		Record: func(id cid.Cid) error { recorded = id; return nil }})
	if err != nil || res == nil || !recorded.Defined() || f.NumPushed() != 1 {
		t.Fatalf("push: %+v %v recorded=%v", res, err, recorded)
	}
	// Already cancelled before the push: nothing is sent.
	if _, _, err := c.Push(ctx, PushReq{From: testchain.MustAddr(testchain.Worker), To: maddr, Method: actors.MethodSubmitWindowedPoSt, MaxFee: big.NewInt(1)}); err == nil || f.NumPushed() != 1 {
		t.Fatalf("pushed with a cancelled context: %v", err)
	}
}

func TestPushNeedsFeeCap(t *testing.T) {
	f := testchain.New(t)
	maddr := testchain.MustAddr("t01001")
	c := newTestChain(f, maddr)
	if _, _, err := c.Push(context.Background(), PushReq{From: testchain.MustAddr(testchain.Worker), To: maddr, Method: actors.MethodSubmitWindowedPoSt}); err == nil || f.NumPushed() != 0 {
		t.Fatalf("pushed without a fee cap: %v", err)
	}
}

// With FollowSyncState a chain that lags the clock is fine as long as the
// node isn't syncing, and a syncing node is still refused.
func TestCheckNodeFollowingSyncState(t *testing.T) {
	ctx := context.Background()
	f := testchain.New(t)
	ch := newTestChain(f, address.Undef)
	ch.FollowSyncState = true
	f.Lock()
	f.HeadAge = 10 * time.Hour
	f.Unlock()
	if _, err := ch.CheckNode(ctx); err != nil {
		t.Fatalf("catch-up refused: %v", err)
	}
	f.Lock()
	f.Syncs = []lotus.ActiveSync{{Stage: lotus.SyncMessages, Target: &lotus.TipSet{Height: f.Height + 50}}}
	f.Unlock()
	if _, err := ch.CheckNode(ctx); err == nil {
		t.Fatal("syncing node accepted")
	}
}
