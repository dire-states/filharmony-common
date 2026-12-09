package assembly

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/filecoin-project/go-address"

	"github.com/dire-states/filharmony-common/control"
)

type sectorIn struct {
	Sector uint64 `json:"sector"`
}

// startDaemon starts an in-process control server and returns its endpoint and a
// stop function.
func startDaemon(t *testing.T, s *control.Server, token string) (Endpoint, func()) {
	t.Helper()
	dir := t.TempDir()
	tf := filepath.Join(dir, "token")
	if err := os.WriteFile(tf, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { _ = s.Serve(ctx, l); close(served) }()
	// stop returns once the daemon no longer listens.
	stop := func() { cancel(); <-served }
	t.Cleanup(stop)
	return Endpoint{URL: "http://" + l.Addr().String(), TokenFile: tf}, stop
}

func sealerServer(name, rng string, admin bool) *control.Server {
	s := control.NewServer("sealer", name, "0.1.0", "tok-"+name)
	s.Health = func(context.Context) ([]string, any) {
		return nil, map[string]any{"sector_numbers": rng, "actor": "t01001"}
	}
	control.Add(s, "sector_list", "List sectors", "", control.Read, func(context.Context, control.NoInput) (any, error) {
		return []map[string]any{{"number": 1, "state": "packed"}}, nil
	})
	control.Add(s, "sector_status", "Sector status", "", control.Read, func(_ context.Context, in sectorIn) (any, error) {
		return map[string]any{"sealer": name, "sector": in.Sector}, nil
	})
	if admin {
		control.Add(s, "miner_create", "Create miner", "", control.Spends, func(context.Context, control.NoInput) (any, error) {
			return map[string]string{"by": name}, nil
		})
	}
	return s
}

type fixture struct {
	cfg      *Config
	stopB    func()
	stateDir string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	wd := control.NewServer("wdpost", "", "0.1.0", "tok-wd")
	wd.Health = func(context.Context) ([]string, any) { return nil, map[string]any{"actor": "t01001", "enabled": true} }
	control.Add(wd, "status", "Window PoSt status", "", control.Read, func(context.Context, control.NoInput) (any, error) {
		return map[string]bool{"enabled": true}, nil
	})
	wdE, _ := startDaemon(t, wd, "tok-wd")
	aE, _ := startDaemon(t, sealerServer("a", "0-99", true), "tok-a")
	bE, stopB := startDaemon(t, sealerServer("b", "100-199", false), "tok-b")
	aE.Name, bE.Name = "a", "b"
	cfg := &Config{Miner: MinerConfig{Actor: "t01001"}, WdPoSt: &wdE, Sealers: []Endpoint{aE, bE}}
	return &fixture{cfg: cfg, stopB: stopB, stateDir: t.TempDir()}
}

func toolNames(a *Assembly) []string {
	var out []string
	for _, t := range a.Tools() {
		out = append(out, t.Name)
	}
	return out
}

func TestRoutingAndNaming(t *testing.T) {
	f := newFixture(t)
	a, err := New(f.cfg, f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if !a.Refresh(ctx) {
		t.Fatal("first refresh reported no change")
	}
	names := toolNames(a)
	for _, want := range []string{"system_status", "node_status", "wdpost_status", "sector_list", "sector_status", "miner_create"} {
		if !slices.Contains(names, want) {
			t.Fatalf("tools %v lack %s", names, want)
		}
	}
	for _, tl := range a.Tools() {
		switch tl.Name {
		case "sector_status":
			if !slices.Contains(tl.InputSchema.Required, "sealer") || tl.InputSchema.Properties["sector"] == nil {
				t.Fatalf("sector_status schema: %+v", tl.InputSchema)
			}
		case "sector_list":
			if slices.Contains(tl.InputSchema.Required, "sealer") {
				t.Fatal("aggregating tool requires sealer")
			}
		case "miner_create":
			if len(tl.Sealers) != 1 || tl.Sealers[0] != "a" || slices.Contains(tl.InputSchema.Required, "sealer") {
				t.Fatalf("miner_create: %+v", tl)
			}
		}
	}

	out, err := a.Call(ctx, "wdpost_status", nil)
	if err != nil || string(out.(json.RawMessage)) != `{"enabled":true}` {
		t.Fatalf("wdpost_status: %v %v", out, err)
	}
	if _, err := a.Call(ctx, "winpost_status", nil); err == nil {
		t.Fatal("winpost call without winpost")
	} else if _, ok := errors.AsType[*control.NotConfiguredError](err); !ok {
		t.Fatalf("winpost: %v", err)
	}
	out, err = a.Call(ctx, "sector_status", json.RawMessage(`{"sealer":"b","sector":7}`))
	if err != nil || string(out.(json.RawMessage)) != `{"sealer":"b","sector":7}` {
		t.Fatalf("sector_status on b: %s %v", out, err)
	}
	if _, err := a.Call(ctx, "sector_status", json.RawMessage(`{"sector":7}`)); err == nil || !strings.Contains(err.Error(), "pass sealer") {
		t.Fatalf("ambiguous sector_status: %v", err)
	}
	if out, err := a.Call(ctx, "miner_create", nil); err != nil || string(out.(json.RawMessage)) != `{"by":"a"}` {
		t.Fatalf("miner_create routed to the admin sealer: %s %v", out, err)
	}
	if _, err := a.Call(ctx, "sector_status", json.RawMessage(`{"sealer":"zz"}`)); err == nil {
		t.Fatal("unknown sealer accepted")
	}

	agg, err := a.Call(ctx, "sector_list", nil)
	if err != nil {
		t.Fatal(err)
	}
	ag := agg.(*Aggregated)
	if len(ag.Rows) != 2 || len(ag.Missing) != 0 {
		t.Fatalf("aggregate: %+v", ag)
	}

	// Sealer b goes down: the list still works and names it missing.
	f.stopB()
	agg, err = a.Call(ctx, "sector_list", nil)
	if err != nil {
		t.Fatal(err)
	}
	ag = agg.(*Aggregated)
	if len(ag.Rows) != 1 || ag.Rows[0]["sealer"] != "a" || len(ag.Missing) != 1 || ag.Missing[0].Sealer != "b" {
		t.Fatalf("aggregate with b down: %+v", ag)
	}
	_, err = a.Call(ctx, "sector_status", json.RawMessage(`{"sealer":"b","sector":1}`))
	if !control.IsUnreachable(err) {
		t.Fatalf("call to a down sealer: %v", err)
	}

	// A new front end with the same state dir still lists b's tools from the cache.
	a2, err := New(f.cfg, f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	a2.Refresh(ctx)
	for _, tl := range a2.Tools() {
		if tl.Name == "sector_status" && !slices.Contains(tl.Sealers, "b") {
			t.Fatalf("cached tools of b lost: %+v", tl)
		}
	}
}

func TestSystemStatus(t *testing.T) {
	f := newFixture(t)
	f.cfg.Sealers[1].Name = "b"
	// Make b's range overlap a's.
	bE, _ := startDaemon(t, sealerServer("b", "50-150", false), "tok-b")
	bE.Name = "b"
	f.cfg.Sealers[1] = bE
	a, err := New(f.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	st := a.SystemStatus(context.Background())
	if st.Healthy || st.Actor != "t01001" {
		t.Fatalf("%+v", st)
	}
	var winpost ComponentStatus
	for _, c := range st.Components {
		if c.Component == "winpost" {
			winpost = c
		}
		if c.Component == "sealer" && (!c.Reachable || !c.Healthy) {
			t.Fatalf("sealer %s: %+v", c.Name, c)
		}
	}
	if winpost.Configured {
		t.Fatal("winpost configured")
	}
	joined := strings.Join(st.Problems, "|")
	// Not configuring a daemon is not a problem: every entry is optional.
	if strings.Contains(joined, "not configured") || !strings.Contains(joined, "overlap") {
		t.Fatalf("problems: %v", st.Problems)
	}

	f.stopB()
	f.cfg.Sealers[1] = Endpoint{Name: "b", URL: "http://127.0.0.1:1", TokenFile: f.cfg.Sealers[0].TokenFile}
	a, _ = New(f.cfg, "")
	st = a.SystemStatus(context.Background())
	if !strings.Contains(strings.Join(st.Problems, "|"), "sealer b is unreachable") {
		t.Fatalf("problems: %v", st.Problems)
	}
}

func TestConfigCheck(t *testing.T) {
	c := &Config{Sealers: []Endpoint{{Name: "a", URL: "http://127.0.0.1:8711", TokenFile: "t"}, {Name: "a", URL: "http://127.0.0.1:8712", TokenFile: "t"}}}
	if err := c.Check("/x"); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate sealer: %v", err)
	}
	c = &Config{WdPoSt: &Endpoint{URL: "http://8.8.8.8:8701", TokenFile: "t"}}
	if err := c.Check("/x"); err == nil {
		t.Fatal("public http accepted")
	}
	c = &Config{WdPoSt: &Endpoint{URL: "unix://run/wd.sock", TokenFile: "t"}}
	if err := c.Check("/x"); err != nil || c.WdPoSt.URL != "unix:///x/run/wd.sock" || c.WdPoSt.TokenFile != "/x/t" {
		t.Fatalf("%+v %v", c.WdPoSt, err)
	}
}

func TestMain(m *testing.M) {
	address.CurrentNetwork = address.Testnet
	os.Exit(m.Run())
}
