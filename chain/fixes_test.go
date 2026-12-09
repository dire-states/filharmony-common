package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/ipfs/go-cid"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
)

func postReq() PushReq {
	return PushReq{From: testchain.MustAddr(testchain.Worker), To: testchain.MustAddr("t01001"), Method: actors.MethodSubmitWindowedPoSt, MaxFee: big.NewInt(1)}
}

// Methods that hand the actor to someone else can't be sent at all, and a
// daemon can be held to the methods of its own duty.
func TestMethodAllowlist(t *testing.T) {
	f := testchain.New(t)
	maddr := testchain.MustAddr("t01001")
	c := newTestChain(f, maddr)
	for _, m := range []abi.MethodNum{builtin.MethodsMiner.ChangeWorkerAddress, builtin.MethodsMiner.ChangeOwnerAddress,
		builtin.MethodsMiner.ChangeBeneficiary, builtin.MethodsMiner.ConfirmChangeWorkerAddress, 0} {
		if err := c.CheckTarget(maddr, m); err == nil {
			t.Errorf("method %d allowed", m)
		}
	}
	for _, m := range minerMethods {
		if err := c.CheckTarget(maddr, m); err != nil {
			t.Errorf("method %d: %v", m, err)
		}
	}
	c.Methods = []abi.MethodNum{actors.MethodSubmitWindowedPoSt, actors.MethodDeclareFaultsRecovered, builtin.MethodsMiner.ChangeOwnerAddress}
	if err := c.CheckTarget(maddr, actors.MethodSubmitWindowedPoSt); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckTarget(maddr, actors.MethodWithdrawBalance); err == nil {
		t.Fatal("a withdrawal allowed for a daemon that only proves")
	}
	if err := c.CheckTarget(maddr, builtin.MethodsMiner.ChangeOwnerAddress); err == nil {
		t.Fatal("Methods widened the allowlist")
	}
	req := postReq()
	req.Method = actors.MethodWithdrawBalance
	if _, _, err := c.Push(context.Background(), req); err == nil || f.NumPushed() != 0 {
		t.Fatalf("pushed: %v", err)
	}
}

// Push itself refuses a node on another network or version, whatever the
// caller checked.
func TestPushChecksNetwork(t *testing.T) {
	for name, tweak := range map[string]func(*testchain.Fake){
		"network": func(f *testchain.Fake) { f.Network = "mainnet" },
		"version": func(f *testchain.Fake) { f.NV = 30 },
	} {
		t.Run(name, func(t *testing.T) {
			f := testchain.New(t)
			c := newTestChain(f, testchain.MustAddr("t01001"))
			f.Lock()
			tweak(f)
			f.Unlock()
			if _, _, err := c.Push(context.Background(), postReq()); err == nil || !strings.Contains(err.Error(), "nothing was sent") || f.NumPushed() != 0 {
				t.Fatalf("pushed: %v", err)
			}
		})
	}
	// A head behind the clock is the caller's to judge (Window PoSt proves
	// through a catch-up).
	f := testchain.New(t)
	f.HeadAge = time.Hour
	c := newTestChain(f, testchain.MustAddr("t01001"))
	if _, _, err := c.Push(context.Background(), postReq()); err != nil {
		t.Fatal(err)
	}
}

// brokenPush is a node whose answer to a push never arrives intact (status),
// while every other call reaches the fake.
func brokenPush(t *testing.T, f *testchain.Fake, status int) *lotus.Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("MpoolPushMessage")) {
			http.Error(w, "upstream trouble", status)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return lotus.NewClient(srv.URL, testchain.Token)
}

func TestPushOutcome(t *testing.T) {
	f := testchain.New(t)
	c := newTestChain(f, testchain.MustAddr("t01001"))
	ctx := context.Background()

	// A gateway error tells nothing about the push.
	c.Node = brokenPush(t, f, http.StatusBadGateway)
	res, _, err := c.Push(ctx, postReq())
	if res != nil || !errors.Is(err, ErrOutcomeUnknown) || !strings.Contains(err.Error(), "outcome unknown, the message may") {
		t.Fatalf("bad gateway: %+v %v", res, err)
	}
	// A refusal before the method ran (a bad token) does.
	c.Node = brokenPush(t, f, http.StatusUnauthorized)
	res, _, err = c.Push(ctx, postReq())
	if res != nil || err == nil || errors.Is(err, ErrOutcomeUnknown) || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("unauthorized: %+v %v", res, err)
	}
	// So does the node's own error.
	c.Node = f.Client()
	f.Lock()
	f.Override["MpoolPushMessage"] = func([]json.RawMessage) (any, *lotus.RPCError) {
		return nil, &lotus.RPCError{Code: 1, Message: "not enough funds"}
	}
	f.Unlock()
	if _, _, err = c.Push(ctx, postReq()); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("rpc error: %v", err)
	}
}

// A message whose CID could not be recorded is still returned, not an error:
// the caller must not send it again.
func TestRecordFailureKeepsTheResult(t *testing.T) {
	f := testchain.New(t)
	c := newTestChain(f, testchain.MustAddr("t01001"))
	req := postReq()
	req.Record = func(cid.Cid) error { return errors.New("disk full") }
	res, l, err := c.Push(context.Background(), req)
	if err != nil || l != nil || res == nil || res.CID == "" || res.Status != StatusPending || !strings.Contains(res.WaitError, "disk full") || f.NumPushed() != 1 {
		t.Fatalf("%+v %v %v", res, l, err)
	}
}

func heldMessage(t *testing.T) (*testchain.Fake, *Chain, cid.Cid) {
	f := testchain.New(t)
	c := newTestChain(f, testchain.MustAddr("t01001"))
	c.WaitTimeout = 200 * time.Millisecond
	f.Hold = true
	if res, _, err := c.Push(context.Background(), postReq()); err != nil || res.Status != StatusPending {
		t.Fatalf("push: %+v %v", res, err)
	}
	return f, c, f.LastCID()
}

// The node refuses to search for a message whose nonce another call used.
// That message can never land: it is dropped, not pending for ever.
func TestDroppedWhenNonceTaken(t *testing.T) {
	f, c, id := heldMessage(t)
	ctx := context.Background()
	f.Drop(id)
	f.Lock()
	f.Override["StateSearchMsg"] = func([]json.RawMessage) (any, *lotus.RPCError) {
		return nil, &lotus.RPCError{Code: 1, Message: "found message with equal nonce as the one we are looking for that is NOT a valid replacement message (F:bafy n 0, TS: bafy n0)"}
	}
	f.Unlock()
	if res, l := c.Poll(ctx, id); res.Status != StatusDropped || l != nil {
		t.Fatalf("nonce taken: %+v", res)
	}
	// Any other search error is a doubt, and a doubt is not dropped.
	f.Lock()
	f.Override["StateSearchMsg"] = func([]json.RawMessage) (any, *lotus.RPCError) {
		return nil, &lotus.RPCError{Code: 1, Message: "chain store busy"}
	}
	f.Unlock()
	if res, _ := c.Poll(ctx, id); res.Status != StatusPending {
		t.Fatalf("search error: %+v", res)
	}
}

func TestNotDroppedWhileItCanLand(t *testing.T) {
	ctx := context.Background()
	t.Run("in the head tipset", func(t *testing.T) {
		f, c, id := heldMessage(t)
		f.Lock()
		m := f.Pending[id]
		f.Override["ChainGetMessagesInTipset"] = func([]json.RawMessage) (any, *lotus.RPCError) {
			// A replacement with the same sender and nonce, out of the pool
			// and without a receipt yet.
			return []lotus.TipSetMessage{{Cid: testchain.CID("replacement"), Message: m}}, nil
		}
		f.Unlock()
		f.Drop(id)
		if res, _ := c.Poll(ctx, id); res.Status != StatusPending {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("the head moved during the check", func(t *testing.T) {
		f, c, id := heldMessage(t)
		f.Drop(id)
		f.Lock()
		f.Override["ChainGetMessagesInTipset"] = func([]json.RawMessage) (any, *lotus.RPCError) {
			f.Height++ // the fake is locked while it handles a call
			return []lotus.TipSetMessage{}, nil
		}
		f.Unlock()
		if res, _ := c.Poll(ctx, id); res.Status != StatusPending {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("the head request fails", func(t *testing.T) {
		f, c, id := heldMessage(t)
		f.Drop(id)
		f.Lock()
		f.Override["ChainHead"] = func([]json.RawMessage) (any, *lotus.RPCError) {
			return nil, &lotus.RPCError{Code: 1, Message: "busy"}
		}
		f.Unlock()
		if res, _ := c.Poll(ctx, id); res.Status != StatusPending {
			t.Fatalf("%+v", res)
		}
	})
}

// The wait reports how long it really waited, also when the caller's own
// deadline ended it before the configured timeout.
func TestWaitNamesTheTimeThatPassed(t *testing.T) {
	f, c, id := heldMessage(t)
	_ = f
	c.WaitTimeout = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	f.Lock()
	f.Override["StateWaitMsg"] = func([]json.RawMessage) (any, *lotus.RPCError) {
		f.Unlock()
		<-ctx.Done()
		f.Lock()
		return nil, nil
	}
	f.Unlock()
	res, _ := c.Resume(ctx, id)
	if res.Status != StatusPending || strings.Contains(res.WaitError, "1h") || !strings.Contains(res.WaitError, "not on chain after") {
		t.Fatalf("%+v", res)
	}
}
