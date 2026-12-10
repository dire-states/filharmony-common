package assembly

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/dire-states/filharmony-common/control"
)

func niSealerServer(name string) *control.Server {
	s := control.NewServer("nisealer", name, "0.1.0", "tok-"+name)
	s.Health = func(context.Context) ([]string, any) {
		return nil, map[string]any{"sector_numbers": "100000-199999", "actor": "t01001"}
	}
	control.Add(s, "ni_sector_list", "List NI sectors", "", control.Read, func(context.Context, control.NoInput) (any, error) {
		return []map[string]any{{"number": 100000, "state": "ready"}}, nil
	})
	control.Add(s, "ni_sector_status", "NI sector status", "", control.Read, func(_ context.Context, in sectorIn) (any, error) {
		return map[string]any{"ni": name, "sector": in.Sector}, nil
	})
	control.Add(s, "ni_job_list", "List NI jobs", "", control.Read, func(context.Context, control.NoInput) (any, error) {
		return []map[string]any{{"id": "j1", "state": "running"}}, nil
	})
	return s
}

// A NI sealer's ni_ list and status tools answer under the plain names, next
// to a normal sealer and on its own.
func TestNISealerAliases(t *testing.T) {
	ctx := context.Background()
	aE, _ := startDaemon(t, sealerServer("a", "0-99", true), "tok-a")
	niE, _ := startDaemon(t, niSealerServer("ni"), "tok-ni")
	aE.Name, niE.Name = "a", "ni"

	a, err := New(&Config{Miner: MinerConfig{Actor: "t01001"}, Sealers: []Endpoint{aE, niE}}, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Refresh(ctx)
	for _, tl := range a.Tools() {
		switch tl.Name {
		case "sector_list", "sector_status":
			if !slices.Equal(tl.Sealers, []string{"a", "ni"}) {
				t.Fatalf("%s sealers: %v", tl.Name, tl.Sealers)
			}
		case "job_list":
			if !slices.Equal(tl.Sealers, []string{"ni"}) {
				t.Fatalf("job_list sealers: %v", tl.Sealers)
			}
		}
	}
	agg, err := a.Call(ctx, "sector_list", nil)
	if err != nil {
		t.Fatal(err)
	}
	ag := agg.(*Aggregated)
	if len(ag.Rows) != 2 || len(ag.Missing) != 0 {
		t.Fatalf("aggregate: %+v", ag)
	}
	for _, r := range ag.Rows {
		if (r["sealer"] == "ni") != (r["ni"] == true) {
			t.Fatalf("ni tag: %+v", r)
		}
	}
	out, err := a.Call(ctx, "sector_status", json.RawMessage(`{"sealer":"ni","sector":100000}`))
	if err != nil || string(out.(json.RawMessage)) != `{"ni":"ni","sector":100000}` {
		t.Fatalf("sector_status on ni: %s %v", out, err)
	}
	out, err = a.Call(ctx, "sector_status", json.RawMessage(`{"sealer":"a","sector":1}`))
	if err != nil || string(out.(json.RawMessage)) != `{"sealer":"a","sector":1}` {
		t.Fatalf("sector_status on a: %s %v", out, err)
	}

	// The NI sealer alone: the plain tools exist and need no sealer argument.
	a, err = New(&Config{Miner: MinerConfig{Actor: "t01001"}, Sealers: []Endpoint{niE}}, "")
	if err != nil {
		t.Fatal(err)
	}
	a.Refresh(ctx)
	names := toolNames(a)
	for _, want := range []string{"sector_list", "sector_status", "job_list", "ni_sector_list"} {
		if !slices.Contains(names, want) {
			t.Fatalf("tools %v lack %s", names, want)
		}
	}
	if slices.Contains(names, "job_status") {
		t.Fatal("job_status listed although the NI sealer has no ni_job_status")
	}
	out, err = a.Call(ctx, "sector_status", json.RawMessage(`{"sector":100000}`))
	if err != nil || string(out.(json.RawMessage)) != `{"ni":"ni","sector":100000}` {
		t.Fatalf("sector_status, one NI sealer: %s %v", out, err)
	}
	agg, err = a.Call(ctx, "job_list", nil)
	if err != nil || len(agg.(*Aggregated).Rows) != 1 || agg.(*Aggregated).Rows[0]["ni"] != true {
		t.Fatalf("job_list: %+v %v", agg, err)
	}
}
