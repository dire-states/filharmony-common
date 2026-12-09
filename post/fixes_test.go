package post

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
)

// A stale copy in an earlier dir, without the replica to prove, must not
// shadow the dir that has it.
func TestStaleCopyDoesNotShadow(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	touch := func(dir, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "5"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "5", name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	touch(a, "sealed") // the sector key only
	touch(b, "sealed")
	touch(b, "update")
	s := Sectors{Dirs: []string{a, b}}
	commR, _ := commcid.ReplicaCommitmentV1ToCID(make([]byte, 32))
	if r, _ := s.Req(5, commR, true); r.SealedPath != filepath.Join(b, "5", "update") || r.CacheDir != filepath.Join(b, "5", "update-cache") {
		t.Fatalf("upgraded: %+v", r)
	}
	if r, _ := s.Req(5, commR, false); r.SealedPath != filepath.Join(a, "5", "sealed") {
		t.Fatalf("not upgraded: %+v", r)
	}
	// The other way round: only the update in the first dir, the key in the second.
	c, d := t.TempDir(), t.TempDir()
	touch(c, "update")
	touch(d, "sealed")
	s = Sectors{Dirs: []string{c, d}}
	if r, _ := s.Req(5, commR, false); r.SealedPath != filepath.Join(d, "5", "sealed") {
		t.Fatalf("key in the second dir: %+v", r)
	}
	if got := s.Locate(5); got != filepath.Join(c, "5") {
		t.Fatalf("Locate: %s", got)
	}
	if got := (Sectors{}).Locate(5); got != "" {
		t.Fatalf("no dirs: %s", got)
	}
}

func TestDecodeProofs(t *testing.T) {
	ps, err := DecodeProofs(json.RawMessage(`{"ok":true,"proofs":[{"post_proof":13,"proof":"AQID"}]}`))
	if err != nil || len(ps) != 1 || ps[0].PoStProof != abi.RegisteredPoStProof(13) || string(ps[0].ProofBytes) != "\x01\x02\x03" {
		t.Fatalf("%+v %v", ps, err)
	}
	for _, raw := range []string{`{"ok":true,"proofs":[]}`, `{"ok":true}`, `{"proofs":[{"post_proof":13,"proof":"not base64!"}]}`, `nonsense`} {
		if _, err := DecodeProofs(json.RawMessage(raw)); err == nil {
			t.Errorf("%s accepted", raw)
		}
	}
}

func TestWatch(t *testing.T) {
	old := HeadPollInterval
	HeadPollInterval = 10 * time.Millisecond
	defer func() { HeadPollInterval = old }()
	f := testchain.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	heads := make(chan abi.ChainEpoch, 100)
	var ticks atomic.Int64
	done := make(chan struct{})
	go func() {
		Watch(ctx, f.Client(), func(ts *lotus.TipSet) { heads <- ts.Height }, func(*lotus.TipSet) { ticks.Add(1) })
		close(done)
	}()
	next := func() abi.ChainEpoch {
		select {
		case h := <-heads:
			return h
		case <-time.After(5 * time.Second):
			t.Fatal("no head")
			return 0
		}
	}
	if h := next(); h != 2000 {
		t.Fatalf("first head: %d", h)
	}
	f.SetHeight(2001)
	if h := next(); h != 2001 {
		t.Fatalf("second head: %d", h)
	}
	// The same head is reported once, but ticks go on (null rounds).
	before := ticks.Load()
	time.Sleep(100 * time.Millisecond)
	if len(heads) != 0 || ticks.Load() <= before {
		t.Fatalf("heads %d, ticks %d -> %d", len(heads), before, ticks.Load())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not stop")
	}
}

// A node that accepts the request and never answers costs the watcher one
// HeadTimeout per poll, not the client's default of minutes.
func TestWatchBoundsAHungNode(t *testing.T) {
	oldPoll, oldTimeout := HeadPollInterval, HeadTimeout
	HeadPollInterval, HeadTimeout = 10*time.Millisecond, 50*time.Millisecond
	defer func() { HeadPollInterval, HeadTimeout = oldPoll, oldTimeout }()
	var hits atomic.Int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	Watch(ctx, lotus.NewClient(srv.URL, "tok"), nil, nil)
	if hits.Load() < 3 {
		t.Fatalf("the watcher asked %d times in 500ms", hits.Load())
	}
}
