// Package assembly is the core of the front ends (mcp, web, fhctl): it knows
// the daemons of one miner, discovers their tools, routes calls to them, and
// serves the chain views and the system status itself.
//
// Naming: wdpost tools are exposed as wdpost_<tool>, winpost tools as
// winpost_<tool>. Sealer tools keep their names and gain a "sealer" argument,
// optional when only one sealer has the tool; sector_list and job_list
// without it aggregate across sealers. A NI sealer (nisealer) is listed as a
// sealer too: its ni_sector_list, ni_sector_status and ni_job_* tools also
// answer as sector_list, sector_status and job_*, and its aggregated rows
// carry "ni": true.
package assembly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/google/jsonschema-go/jsonschema"

	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/store"
)

// Config is the [assembly] section of a front end's config. Every entry is
// optional: absent means "not configured", which is reported differently from
// "unreachable".
type Config struct {
	Node    *config.Node `toml:"node"`
	Miner   MinerConfig  `toml:"miner"`
	WdPoSt  *Endpoint    `toml:"wdpost"`
	WinPoSt *Endpoint    `toml:"winpost"`
	Sealers []Endpoint   `toml:"sealer"`
}

type MinerConfig struct {
	Actor string `toml:"actor"` // t0…; empty until the admin sealer created it
}

// Endpoint is one daemon.
type Endpoint struct {
	Name      string `toml:"name"` // sealers only
	URL       string `toml:"url"`
	TokenFile string `toml:"token_file"`
	// AllowLANHTTP permits plain http to a private address, as [node] does.
	// The daemon's token then crosses that LAN in clear.
	AllowLANHTTP bool `toml:"allow_lan_http"`
}

// Check validates the section and resolves its paths against base.
func (c *Config) Check(base string) error {
	if c.Node != nil {
		if err := c.Node.Check(base); err != nil {
			return fmt.Errorf("assembly.%w", err)
		}
	}
	if _, err := config.Actor("assembly.miner.actor", c.Miner.Actor); err != nil {
		return err
	}
	check := func(key string, e *Endpoint) error {
		if err := config.Required(key+".url", e.URL, key+".token_file", e.TokenFile); err != nil {
			return err
		}
		if p, ok := strings.CutPrefix(e.URL, "unix://"); ok {
			if err := config.Paths(base, &p); err != nil {
				return err
			}
			e.URL = "unix://" + p
		} else if err := config.CheckAPIURL(e.URL, e.AllowLANHTTP); err != nil {
			return fmt.Errorf("%s.url: %w", key, err)
		}
		return config.Paths(base, &e.TokenFile)
	}
	if c.WdPoSt != nil {
		if err := check("assembly.wdpost", c.WdPoSt); err != nil {
			return err
		}
	}
	if c.WinPoSt != nil {
		if err := check("assembly.winpost", c.WinPoSt); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for i := range c.Sealers {
		e := &c.Sealers[i]
		if e.Name == "" {
			return fmt.Errorf("assembly.sealer[%d]: missing name", i)
		}
		if seen[e.Name] {
			return fmt.Errorf("assembly.sealer: duplicate name %q", e.Name)
		}
		seen[e.Name] = true
		if err := check(fmt.Sprintf("assembly.sealer[%s]", e.Name), e); err != nil {
			return err
		}
	}
	return nil
}

// Tool is a tool as a front end exposes it.
type Tool struct {
	Name        string             `json:"name"`
	Title       string             `json:"title"`
	Desc        string             `json:"desc"`
	Kind        control.Kind       `json:"kind"`
	Destructive bool               `json:"destructive,omitempty"`
	InputSchema *jsonschema.Schema `json:"input_schema"`
	// Component serves it: local (the front end), wdpost, winpost or sealer.
	Component string `json:"component"`
	// Sealers that have it, for sealer tools.
	Sealers []string `json:"sealers,omitempty"`
}

// Assembly is one miner's daemons, as seen from a front end.
type Assembly struct {
	cfg      *Config
	ch       *chain.Chain // nil without [assembly.node]
	stateDir string
	local    *control.Server
	wd, win  *control.Client
	sealers  map[string]*control.Client
	names    []string // sealer names, in config order

	mu     sync.Mutex
	remote map[string][]control.Tool // by daemon key: wdpost, winpost, sealer:<name>
}

// New builds the assembly from cfg; stateDir holds the tool cache (may be
// empty for no cache).
func New(cfg *Config, stateDir string) (*Assembly, error) {
	a := &Assembly{cfg: cfg, stateDir: stateDir, sealers: map[string]*control.Client{}, remote: map[string][]control.Tool{}}
	client := func(component string, e *Endpoint) (*control.Client, error) {
		token, err := config.ReadToken(e.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("%s token: %w", component, err)
		}
		return control.NewClient(component, e.URL, token), nil
	}
	var err error
	if cfg.WdPoSt != nil {
		if a.wd, err = client("wdpost", cfg.WdPoSt); err != nil {
			return nil, err
		}
	}
	if cfg.WinPoSt != nil {
		if a.win, err = client("winpost", cfg.WinPoSt); err != nil {
			return nil, err
		}
	}
	for i := range cfg.Sealers {
		e := &cfg.Sealers[i]
		c, err := client("sealer "+e.Name, e)
		if err != nil {
			return nil, err
		}
		a.sealers[e.Name] = c
		a.names = append(a.names, e.Name)
	}
	if cfg.Node != nil {
		actor, _ := config.Actor("", cfg.Miner.Actor)
		if a.ch, err = chain.New(*cfg.Node, config.Wait{}, actor); err != nil {
			return nil, err
		}
	}
	if stateDir != "" {
		if err := os.MkdirAll(filepath.Join(stateDir, "tools"), 0o755); err != nil {
			return nil, err
		}
	}
	a.local = control.NewServer("assembly", "", "", "")
	a.addLocalTools()
	a.loadCache()
	return a, nil
}

// Sealers returns the configured sealer names.
func (a *Assembly) Sealers() []string { return slices.Clone(a.names) }

// Network is the configured network name, if the node is configured.
func (a *Assembly) Network() string {
	if a.cfg.Node == nil {
		return ""
	}
	return a.cfg.Node.Network
}

type daemon struct {
	key string
	c   *control.Client
}

func (a *Assembly) daemons() []daemon {
	var out []daemon
	if a.wd != nil {
		out = append(out, daemon{"wdpost", a.wd})
	}
	if a.win != nil {
		out = append(out, daemon{"winpost", a.win})
	}
	for _, n := range a.names {
		out = append(out, daemon{"sealer:" + n, a.sealers[n]})
	}
	return out
}

func (a *Assembly) cachePath(key string) string {
	return filepath.Join(a.stateDir, "tools", strings.ReplaceAll(key, ":", "-")+".json")
}

func (a *Assembly) loadCache() {
	if a.stateDir == "" {
		return
	}
	for _, d := range a.daemons() {
		var ts []control.Tool
		if store.ReadJSON(a.cachePath(d.key), &ts) == nil {
			a.remote[d.key] = ts
		}
	}
}

// Refresh asks every daemon for its tools. A daemon that is down keeps the
// tools last seen (from the cache), so they stay listed and fail with a clear
// error. It reports whether the tool list changed.
func (a *Assembly) Refresh(ctx context.Context) bool {
	type got struct {
		key string
		ts  []control.Tool
		err error
	}
	ds := a.daemons()
	ch := make(chan got, len(ds))
	for _, d := range ds {
		go func() {
			ts, err := d.c.Tools(ctx)
			ch <- got{d.key, ts, err}
		}()
	}
	changed := false
	for range ds {
		g := <-ch
		if g.err != nil {
			continue
		}
		a.mu.Lock()
		old := a.remote[g.key]
		a.remote[g.key] = g.ts
		a.mu.Unlock()
		if !sameTools(old, g.ts) {
			changed = true
			if a.stateDir != "" {
				_ = store.WriteJSON(a.cachePath(g.key), g.ts)
			}
		}
	}
	return changed
}

func sameTools(x, y []control.Tool) bool {
	bx, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return string(bx) == string(by)
}

// Tools lists the assembly's tools: the local ones, then the daemons'.
func (a *Assembly) Tools() []Tool {
	var out []Tool
	for _, t := range a.local.Tools() {
		out = append(out, Tool{Name: t.Name, Title: t.Title, Desc: t.Desc, Kind: t.Kind, Destructive: t.Destructive, InputSchema: t.InputSchema, Component: "local"})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range []string{"wdpost", "winpost"} {
		for _, t := range a.remote[p] {
			out = append(out, Tool{Name: p + "_" + t.Name, Title: t.Title, Desc: t.Desc, Kind: t.Kind, Destructive: destructive(t), InputSchema: t.InputSchema, Component: p})
		}
	}
	// Sealer tools, merged across sealers.
	byName := map[string]*Tool{}
	var order []string
	for _, n := range a.names {
		for _, t := range a.remote["sealer:"+n] {
			if st, ok := byName[t.Name]; ok {
				st.Sealers = append(st.Sealers, n)
				continue
			}
			byName[t.Name] = &Tool{Name: t.Name, Title: t.Title, Desc: t.Desc, Kind: t.Kind, Destructive: destructive(t), InputSchema: t.InputSchema, Component: "sealer", Sealers: []string{n}}
			order = append(order, t.Name)
		}
	}
	// A NI sealer serves the aliased tools under their ni_ names: it is listed
	// as one more sealer of the plain tool (created from the ni_ tool when no
	// other sealer has it).
	for _, n := range a.names {
		ts := a.remote["sealer:"+n]
		for _, base := range niAliasOrder {
			if hasTool(ts, base) {
				continue
			}
			i := slices.IndexFunc(ts, func(t control.Tool) bool { return t.Name == niAliases[base] })
			if i < 0 {
				continue
			}
			if st, ok := byName[base]; ok {
				st.Sealers = append(st.Sealers, n)
				continue
			}
			t := ts[i]
			byName[base] = &Tool{Name: base, Title: t.Title, Desc: t.Desc, Kind: t.Kind, Destructive: destructive(t), InputSchema: t.InputSchema, Component: "sealer", Sealers: []string{n}}
			order = append(order, base)
		}
	}
	unknown := a.unknownSealersLocked()
	for _, name := range order {
		t := byName[name]
		t.InputSchema = withSealerArg(t.InputSchema, t.Sealers, aggregates[name], unknown)
		out = append(out, *t)
	}
	return out
}

// destructiveNames are the daemon tools that delete files or stop a duty. A
// daemon says so itself (Tool.Destructive); one too old to say it is still
// asked about before these run.
var destructiveNames = map[string]bool{
	"pause": true, "sector_remove": true, "sector_snap_abort": true, "job_cancel": true,
	"ni_sector_remove": true, "ni_job_cancel": true,
}

func destructive(t control.Tool) bool {
	return t.Destructive || (t.Kind != control.Read && destructiveNames[t.Name])
}

// niAliases are sealer tools that a NI sealer (nisealer) serves under another
// name. A call for the plain name that goes to a sealer without it, but with
// the ni_ tool, is sent to the ni_ tool; aggregated rows from it carry
// "ni": true. Creating and removing sectors are not aliased: they mean
// different things there.
var niAliases = map[string]string{
	"sector_list": "ni_sector_list", "sector_status": "ni_sector_status",
	"job_list": "ni_job_list", "job_status": "ni_job_status", "job_wait": "ni_job_wait", "job_cancel": "ni_job_cancel",
}

var niAliasOrder = []string{"sector_list", "sector_status", "job_list", "job_status", "job_wait", "job_cancel"}

func hasTool(ts []control.Tool, name string) bool {
	return slices.ContainsFunc(ts, func(t control.Tool) bool { return t.Name == name })
}

// toolFor is the name sealer n serves tool name under: its ni_ alias when n
// has only that, else name. Call it with a.mu held.
func (a *Assembly) toolForLocked(n, name string) string {
	ts := a.remote["sealer:"+n]
	if alias, ok := niAliases[name]; ok && !hasTool(ts, name) && hasTool(ts, alias) {
		return alias
	}
	return name
}

func (a *Assembly) toolFor(n, name string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.toolForLocked(n, name)
}

// aggregateTimeout bounds an aggregated call; both aggregates only list.
const aggregateTimeout = 30 * time.Second

// aggregates are the sealer tools that, without a sealer argument, run on
// every sealer and merge the results.
var aggregates = map[string]bool{"sector_list": true, "job_list": true}

// unknownSealersLocked reports whether some configured sealer's tools were
// never seen (it has not answered yet and nothing is cached). Until they are,
// "only one sealer has this tool" can't be told, and a call must name its
// sealer. Call it with a.mu held.
func (a *Assembly) unknownSealersLocked() bool {
	for _, n := range a.names {
		if _, ok := a.remote["sealer:"+n]; !ok {
			return true
		}
	}
	return false
}

// withSealerArg adds the sealer argument to a sealer tool's schema. It is
// required when the tool doesn't aggregate and several sealers have it, or
// may have it (unknown: a configured sealer's tools were never seen).
func withSealerArg(s *jsonschema.Schema, sealers []string, aggregate, unknown bool) *jsonschema.Schema {
	var cp jsonschema.Schema
	if s != nil {
		b, _ := json.Marshal(s)
		_ = json.Unmarshal(b, &cp)
	}
	if cp.Type == "" {
		cp.Type = "object"
	}
	if cp.Properties == nil {
		cp.Properties = map[string]*jsonschema.Schema{}
	}
	desc := "which sealer: " + strings.Join(sealers, ", ")
	if aggregate {
		desc += "; omit for all"
	} else if len(sealers) == 1 && !unknown {
		desc += " (the only one; may be omitted)"
	}
	enum := make([]any, len(sealers))
	for i, n := range sealers {
		enum[i] = n
	}
	cp.Properties["sealer"] = &jsonschema.Schema{Type: "string", Description: desc, Enum: enum}
	if (len(sealers) > 1 || unknown) && !aggregate && !slices.Contains(cp.Required, "sealer") {
		cp.Required = append(cp.Required, "sealer")
	}
	return &cp
}

// Call runs a tool with raw JSON arguments.
func (a *Assembly) Call(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	for _, t := range a.local.Tools() {
		if t.Name == name {
			return a.local.Call(ctx, name, raw)
		}
	}
	for _, p := range []struct {
		prefix string
		c      *control.Client
	}{{"wdpost_", a.wd}, {"winpost_", a.win}} {
		if rest, ok := strings.CutPrefix(name, p.prefix); ok {
			if p.c == nil {
				return nil, &control.NotConfiguredError{Component: strings.TrimSuffix(p.prefix, "_")}
			}
			return p.c.Call(ctx, rest, control.RawArgs(raw))
		}
	}
	return a.callSealer(ctx, name, raw)
}

func (a *Assembly) callSealer(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	var args map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // large integers must reach the sealer unchanged
	if err := dec.Decode(&args); err != nil {
		return nil, fmt.Errorf("arguments: %w", err)
	}
	if args == nil {
		args = map[string]any{}
	}
	pick := ""
	if v, ok := args["sealer"]; ok {
		// A sealer that is named wrongly must not fall back to another one.
		if pick, _ = v.(string); pick == "" {
			return nil, errors.New("sealer: must be a sealer's name")
		}
	}
	delete(args, "sealer")

	var have []string
	a.mu.Lock()
	unknown := a.unknownSealersLocked()
	for _, n := range a.names {
		if hasTool(a.remote["sealer:"+n], a.toolForLocked(n, name)) {
			have = append(have, n)
		}
	}
	a.mu.Unlock()

	if pick != "" {
		c, ok := a.sealers[pick]
		if !ok {
			return nil, &control.NotConfiguredError{Component: "sealer " + pick}
		}
		return c.Call(ctx, a.toolFor(pick, name), args)
	}
	switch {
	case len(a.names) == 0:
		return nil, fmt.Errorf("unknown tool %s (and no sealers are configured)", name)
	case aggregates[name]:
		return a.aggregate(ctx, name, args)
	case len(a.names) == 1:
		return a.sealers[a.names[0]].Call(ctx, a.toolFor(a.names[0], name), args)
	case unknown:
		return nil, fmt.Errorf("pass sealer (%s): not every sealer's tools are known yet", strings.Join(a.names, ", "))
	case len(have) == 1:
		return a.sealers[have[0]].Call(ctx, a.toolFor(have[0], name), args)
	case len(have) == 0:
		return nil, fmt.Errorf("unknown tool %s (no reachable or cached sealer has it)", name)
	}
	return nil, fmt.Errorf("sealers %s all have %s; pass sealer", strings.Join(have, ", "), name)
}

// Missing is a sealer an aggregated call could not include.
type Missing struct {
	Sealer string `json:"sealer"`
	Error  string `json:"error"`
}

// Aggregated is the result of sector_list or job_list over every sealer:
// the rows, each tagged with its sealer.
type Aggregated struct {
	Rows    []map[string]any `json:"rows"`
	Missing []Missing        `json:"missing,omitempty"`
}

func (a *Assembly) aggregate(ctx context.Context, name string, args map[string]any) (*Aggregated, error) {
	type got struct {
		sealer string
		ni     bool
		rows   []map[string]any
		err    error
	}
	// One sealer that doesn't answer must not hold up the others' rows.
	ctx, cancel := context.WithTimeout(ctx, aggregateTimeout)
	defer cancel()
	ch := make(chan got, len(a.names))
	for _, n := range a.names {
		tool := a.toolFor(n, name)
		go func() {
			raw, err := a.sealers[n].Call(ctx, tool, args)
			var rows []map[string]any
			if err == nil {
				err = json.Unmarshal(raw, &rows)
			}
			ch <- got{n, tool != name, rows, err}
		}()
	}
	out := &Aggregated{Rows: []map[string]any{}}
	for range a.names {
		g := <-ch
		if g.err != nil {
			out.Missing = append(out.Missing, Missing{Sealer: g.sealer, Error: g.err.Error()})
			continue
		}
		for _, r := range g.rows {
			r["sealer"] = g.sealer
			if g.ni {
				r["ni"] = true
			}
			out.Rows = append(out.Rows, r)
		}
	}
	sort.Slice(out.Missing, func(i, j int) bool { return out.Missing[i].Sealer < out.Missing[j].Sealer })
	return out, nil
}

// actor is our miner: the configured one, else what a sealer reports.
func (a *Assembly) actor(ctx context.Context) (address.Address, error) {
	if act, err := config.Actor("", a.cfg.Miner.Actor); err == nil && act != address.Undef {
		return act, nil
	}
	for _, n := range a.names {
		st, err := a.sealers[n].Status(ctx)
		if err != nil {
			continue
		}
		var d struct {
			Actor string `json:"actor"`
		}
		if b, err := json.Marshal(st.Detail); err == nil && json.Unmarshal(b, &d) == nil && d.Actor != "" {
			if act, err := config.Actor("", d.Actor); err == nil {
				return act, nil
			}
		}
	}
	return address.Undef, errors.New("no miner actor: set [assembly.miner] actor, or create the miner with miner_create on the admin sealer")
}
