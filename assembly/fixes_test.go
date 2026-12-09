package assembly

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/filecoin-project/go-bitfield"
	"github.com/filecoin-project/go-state-types/dline"

	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
)

// A sealer on a unix socket is reached like one on TCP.
func TestUnixSocketSealer(t *testing.T) {
	dir := t.TempDir()
	tf := filepath.Join(dir, "token")
	if err := os.WriteFile(tf, []byte("tok-u"), 0o600); err != nil {
		t.Fatal(err)
	}
	sock := "unix://" + filepath.Join(dir, "sealer.sock")
	l, err := control.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = sealerServer("u", "0-9", false).Serve(ctx, l) }()

	a, err := New(&Config{Miner: MinerConfig{Actor: "t01001"}, Sealers: []Endpoint{{Name: "u", URL: sock, TokenFile: tf}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Refresh(ctx)
	raw, err := a.Call(ctx, "sector_status", json.RawMessage(`{"sector":4}`))
	if err != nil || !strings.Contains(string(raw.(json.RawMessage)), `"sealer":"u"`) {
		t.Fatalf("%s %v", raw, err)
	}
	if st := a.SystemStatus(ctx); !st.Healthy {
		t.Fatalf("%+v", st)
	}
}

// A wide range overlaps every range that starts inside it, not only the next.
func TestOverlapBeyondNeighbours(t *testing.T) {
	cfg := &Config{Miner: MinerConfig{Actor: "t01001"}}
	for name, rng := range map[string]string{"a": "0-100", "b": "10-20", "c": "50-60", "d": "101-200"} {
		e, _ := startDaemon(t, sealerServer(name, rng, false), "tok-"+name)
		e.Name = name
		cfg.Sealers = append(cfg.Sealers, e)
	}
	a, err := New(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(a.SystemStatus(context.Background()).Problems, "|")
	if !strings.Contains(joined, "a and b overlap") || !strings.Contains(joined, "a and c overlap") || strings.Contains(joined, "and d ") || strings.Count(joined, "overlap") != 2 {
		t.Fatalf("problems: %s", joined)
	}
}

// A call must not fall back to another sealer than the one meant.
func TestSealerArgument(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Sealer b has never answered and nothing is cached: whether it has a tool
	// is unknown, so even a tool only a is known to have needs its sealer.
	f.cfg.Sealers[1] = Endpoint{Name: "b", URL: "http://127.0.0.1:1", TokenFile: f.cfg.Sealers[0].TokenFile}
	a, err := New(f.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Refresh(ctx)
	if _, err := a.Call(ctx, "miner_create", nil); err == nil || !strings.Contains(err.Error(), "pass sealer") {
		t.Fatalf("routed without knowing b's tools: %v", err)
	}
	for _, tl := range a.Tools() {
		if tl.Name == "miner_create" && !slices.Contains(tl.InputSchema.Required, "sealer") {
			t.Fatalf("sealer is optional while b's tools are unknown: %+v", tl.InputSchema)
		}
	}
	if _, err := a.Call(ctx, "miner_create", json.RawMessage(`{"sealer":"a"}`)); err != nil {
		t.Fatal(err)
	}
	if agg, err := a.Call(ctx, "sector_list", nil); err != nil || len(agg.(*Aggregated).Missing) != 1 {
		t.Fatalf("aggregate: %+v %v", agg, err)
	}

	// With both known, a tool only one sealer has needs no sealer.
	f2 := newFixture(t)
	a, err = New(f2.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Refresh(ctx)
	if _, err := a.Call(ctx, "miner_create", nil); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"sealer":5,"sector":1}`, `{"sealer":"","sector":1}`, `{"sealer":null,"sector":1}`} {
		if _, err := a.Call(ctx, "sector_status", json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "sealer") {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}

func TestEndpointLANNeedsOptIn(t *testing.T) {
	c := &Config{WdPoSt: &Endpoint{URL: "http://192.168.1.5:8701", TokenFile: "t"}}
	if err := c.Check("/x"); err == nil {
		t.Fatal("http to a LAN address accepted without allow_lan_http")
	}
	c = &Config{WdPoSt: &Endpoint{URL: "http://192.168.1.5:8701", TokenFile: "t", AllowLANHTTP: true}}
	if err := c.Check("/x"); err != nil {
		t.Fatal(err)
	}
}

func TestDestructiveReachesFrontEnds(t *testing.T) {
	s := sealerServer("a", "0-9", false)
	control.Add(s, "sector_remove", "Remove", "", control.Local, func(context.Context, sectorIn) (any, error) { return nil, nil })
	s.MarkDestructive("sector_remove")
	e, _ := startDaemon(t, s, "tok-a")
	e.Name = "a"
	a, err := New(&Config{Sealers: []Endpoint{e}}, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Refresh(context.Background())
	for _, tl := range a.Tools() {
		if tl.Destructive != (tl.Name == "sector_remove") {
			t.Fatalf("%s: destructive = %v", tl.Name, tl.Destructive)
		}
	}
}

func TestMinerDeadlines(t *testing.T) {
	f := testchain.New(t)
	f.DI = &dline.Info{CurrentEpoch: 2000, PeriodStart: 1040, Index: 16, Open: 2000, Close: 2060,
		WPoStPeriodDeadlines: 48, WPoStProvingPeriod: 2880, WPoStChallengeWindow: 60}
	set := func(s ...uint64) bitfield.BitField { return bitfield.NewFromSet(s) }
	// 0: closed, proven the plain way. 1: closed, proven with sector 3 skipped
	// as faulty. 2: closed and missed. 3: closed, proven with a recovery (no
	// disputable proof is kept). 16: open, proven. 17: not open yet. 32: a new
	// sector awaiting its first proof.
	f.Partitions[0] = []lotus.Partition{testchain.LivePartition(0, 1)}
	f.Disputable[0] = 1
	f.Partitions[1] = []lotus.Partition{{AllSectors: set(2, 3), LiveSectors: set(2, 3), ActiveSectors: set(2), FaultySectors: set(3), RecoveringSectors: set()}}
	f.Disputable[1] = 1
	f.Partitions[2] = []lotus.Partition{{AllSectors: set(4), LiveSectors: set(4), ActiveSectors: set(), FaultySectors: set(4), RecoveringSectors: set()}}
	f.Partitions[3] = []lotus.Partition{testchain.LivePartition(5)}
	f.Partitions[16] = []lotus.Partition{testchain.LivePartition(6), testchain.LivePartition(7)}
	f.Posted[16] = true
	f.Partitions[17] = []lotus.Partition{testchain.LivePartition(8)}
	f.Disputable[17] = 1 // last period's
	f.Partitions[32] = []lotus.Partition{{AllSectors: set(9), LiveSectors: set(9), ActiveSectors: set(), FaultySectors: set(), RecoveringSectors: set()}}

	a, err := New(&Config{
		Node:  &config.Node{APIURL: f.URL, TokenFile: f.TokenFile(t.TempDir()), Network: testchain.Network, NetworkVersion: testchain.Version},
		Miner: MinerConfig{Actor: "t01001"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.minerDeadlines(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Height != 2000 || res.Current != 16 || len(res.Deadlines) != 7 {
		t.Fatalf("%+v", res)
	}
	want := map[uint64]bool{0: true, 1: true, 2: false, 3: true, 16: true, 17: false, 32: false}
	for _, row := range res.Deadlines {
		if row.Proven != want[row.Index] {
			t.Errorf("deadline %d: proven = %v: %+v", row.Index, row.Proven, row)
		}
		switch row.Index {
		case 1:
			if row.Live != 2 || row.Active != 1 || row.Faulty != 1 || row.Unproven != 0 {
				t.Errorf("deadline 1: %+v", row)
			}
		case 16:
			if row.Partitions != 2 || row.OpensIn != "open now" || row.Open != 2000 {
				t.Errorf("deadline 16: %+v", row)
			}
		case 32:
			if row.Unproven != 1 || row.Open != 1040+32*60 {
				t.Errorf("deadline 32: %+v", row)
			}
		}
	}
}

func TestNextOpen(t *testing.T) {
	di := &dline.Info{CurrentEpoch: 2000, PeriodStart: 1040, Index: 16, WPoStPeriodDeadlines: 48, WPoStProvingPeriod: 2880, WPoStChallengeWindow: 60}
	for _, c := range []struct {
		i    uint64
		open int64
		in   string
	}{
		{16, 2000, "open now"},        // opened this very epoch
		{15, 1940 + 2880, "23h30m0s"}, // closed at 2000: next period
		{17, 2060, "30m0s"},
		{0, 1040 + 2880, "16h0m0s"},
		{47, 1040 + 47*60, "15h30m0s"},
	} {
		if open, in := nextOpen(di, c.i, 30); int64(open) != c.open || in != c.in {
			t.Errorf("deadline %d: opens at %d (%s), want %d (%s)", c.i, open, in, c.open, c.in)
		}
	}
	// The last epoch of a window still counts as open.
	di.CurrentEpoch = 2059
	if open, in := nextOpen(di, 16, 30); open != 2000 || in != "open now" {
		t.Errorf("last epoch: %d %s", open, in)
	}
}

// A daemon from before the destructive flag is still asked about before its
// pause or remove runs.
func TestDestructiveByNameForOldDaemons(t *testing.T) {
	wd := control.NewServer("wdpost", "", "0.1.0", "tok-wd")
	control.Add(wd, "pause", "Pause", "", control.Local, func(context.Context, control.NoInput) (any, error) { return nil, nil })
	control.Add(wd, "resume", "Resume", "", control.Local, func(context.Context, control.NoInput) (any, error) { return nil, nil })
	wdE, _ := startDaemon(t, wd, "tok-wd")
	s := sealerServer("a", "0-9", false)
	control.Add(s, "sector_remove", "Remove", "", control.Local, func(context.Context, sectorIn) (any, error) { return nil, nil })
	e, _ := startDaemon(t, s, "tok-a")
	e.Name = "a"
	a, err := New(&Config{WdPoSt: &wdE, Sealers: []Endpoint{e}}, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Refresh(context.Background())
	for _, tl := range a.Tools() {
		if want := tl.Name == "wdpost_pause" || tl.Name == "sector_remove"; tl.Destructive != want {
			t.Errorf("%s: destructive = %v", tl.Name, tl.Destructive)
		}
	}
}
