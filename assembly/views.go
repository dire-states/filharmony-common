package assembly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/filecoin-project/go-bitfield"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/dline"

	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/fil"
	"github.com/dire-states/filharmony-common/lotus"
)

func (a *Assembly) addLocalTools() {
	s := a.local
	control.Add(s, "system_status", "System status",
		"Every daemon of the assembly: configured or not, reachable, version and protocol, healthy, its problems and detail; plus overlapping sealer ranges. Start here.",
		control.Read, func(ctx context.Context, _ control.NoInput) (any, error) { return a.SystemStatus(ctx), nil })
	control.Add(s, "node_status", "Node status",
		"The Lotus node as the front end sees it: network and version against the expected ones, height, head age, sync, and the worker's balance.",
		control.Read, func(ctx context.Context, _ control.NoInput) (any, error) { return a.nodeStatus(ctx) })
	control.Add(s, "miner_info", "Miner info",
		"The miner actor's on-chain state: owner, worker, power (raw and quality-adjusted) against the network, whether it meets the minimum power, available balance, faults and the current proving deadline.",
		control.Read, func(ctx context.Context, _ control.NoInput) (any, error) { return a.minerInfo(ctx) })
	control.Add(s, "miner_deadlines", "Proving deadlines",
		"The miner's Window PoSt deadlines that hold sectors: partitions, live/active/faulty/recovering/unproven counts, whether each was proven this period, and when it next opens.",
		control.Read, func(ctx context.Context, _ control.NoInput) (any, error) { return a.minerDeadlines(ctx) })
	control.Add(s, "miner_sectors", "Sectors on chain",
		"Every sector the miner actor has on chain, whoever sealed it: its seal proof (interactive or non-interactive PoRep), whether it holds data, its state (active, unproven, faulty, recovering or terminated), its Window PoSt deadline and partition and when that next opens, activation, expiration and pledge. "+
			"sector_list, by contrast, shows what each sealer keeps locally.",
		control.Read, func(ctx context.Context, _ control.NoInput) (any, error) { return a.minerSectors(ctx) })
}

// ComponentStatus is one daemon in system_status.
type ComponentStatus struct {
	Component  string   `json:"component"`
	Name       string   `json:"name,omitempty"`
	URL        string   `json:"url,omitempty"`
	Configured bool     `json:"configured"`
	Reachable  bool     `json:"reachable"`
	Healthy    bool     `json:"healthy"`
	Version    string   `json:"version,omitempty"`
	Protocol   int      `json:"protocol,omitempty"`
	Listen     string   `json:"listen,omitempty"`
	Uptime     string   `json:"uptime,omitempty"`
	Problems   []string `json:"problems,omitempty"`
	Detail     any      `json:"detail,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// SystemStatus is the system_status result.
type SystemStatus struct {
	Healthy    bool              `json:"healthy"`
	Actor      string            `json:"actor,omitempty"`
	Components []ComponentStatus `json:"components"`
	Problems   []string          `json:"problems,omitempty"`
}

// SystemStatus asks every daemon for its status, in parallel.
func (a *Assembly) SystemStatus(ctx context.Context) *SystemStatus {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	type slot struct {
		cs ComponentStatus
		c  *control.Client
	}
	slots := []*slot{
		{cs: ComponentStatus{Component: "wdpost"}, c: a.wd},
		{cs: ComponentStatus{Component: "winpost"}, c: a.win},
	}
	if a.cfg.WdPoSt != nil {
		slots[0].cs.URL = a.cfg.WdPoSt.URL
	}
	if a.cfg.WinPoSt != nil {
		slots[1].cs.URL = a.cfg.WinPoSt.URL
	}
	if len(a.names) == 0 {
		slots = append(slots, &slot{cs: ComponentStatus{Component: "sealer"}})
	}
	for _, e := range a.cfg.Sealers {
		slots = append(slots, &slot{cs: ComponentStatus{Component: "sealer", Name: e.Name, URL: e.URL}, c: a.sealers[e.Name]})
	}
	done := make(chan struct{}, len(slots))
	for _, sl := range slots {
		go func() {
			defer func() { done <- struct{}{} }()
			if sl.c == nil {
				return
			}
			sl.cs.Configured = true
			st, err := sl.c.Status(ctx)
			if st != nil {
				sl.cs.Reachable = true
				sl.cs.Healthy, sl.cs.Version, sl.cs.Protocol, sl.cs.Uptime, sl.cs.Listen = st.Healthy, st.Version, st.Protocol, st.Uptime, st.Listen
				sl.cs.Problems, sl.cs.Detail = st.Problems, st.Detail
			}
			if err != nil {
				sl.cs.Healthy = false
				sl.cs.Error = err.Error()
			}
		}()
	}
	node := a.nodeComponent(ctx)
	for range slots {
		<-done
	}
	out := &SystemStatus{Healthy: true}
	switch {
	case !node.Configured:
	case !node.Reachable:
		out.Problems = append(out.Problems, "the Lotus node is unreachable: "+node.Error)
	case !node.Healthy:
		out.Problems = append(out.Problems, "node: "+node.Error)
	}
	out.Components = append(out.Components, node)
	if act, err := a.actor(ctx); err == nil {
		out.Actor = act.String()
	} else {
		out.Problems = append(out.Problems, err.Error())
	}
	type rng struct {
		name   string
		lo, hi uint64
	}
	var ranges []rng
	for _, sl := range slots {
		cs := sl.cs
		out.Components = append(out.Components, cs)
		switch {
		case !cs.Configured:
			// Every entry is optional; the component list shows it.
		case !cs.Reachable:
			out.Problems = append(out.Problems, label(cs)+" is unreachable")
		case !cs.Healthy:
			why := slices.Clone(cs.Problems)
			if cs.Error != "" {
				why = append(why, cs.Error)
			}
			out.Problems = append(out.Problems, label(cs)+": "+strings.Join(why, "; "))
		}
		if cs.Component == "sealer" && cs.Reachable {
			var d struct {
				Range string `json:"sector_numbers"`
				Actor string `json:"actor"`
			}
			if remarshal(cs.Detail, &d) == nil {
				if lo, hi, ok := parseRange(d.Range); ok {
					ranges = append(ranges, rng{cs.Name, lo, hi})
				}
			}
		}
		if cs.Reachable && out.Actor != "" {
			var d struct {
				Actor string `json:"actor"`
			}
			if remarshal(cs.Detail, &d) == nil && d.Actor != "" && d.Actor != out.Actor {
				out.Problems = append(out.Problems, fmt.Sprintf("%s works for miner %s, not %s", label(cs), d.Actor, out.Actor))
			}
		}
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].lo < ranges[j].lo })
	// Each range against the one reaching furthest so far, not just its
	// neighbour: a wide range overlaps everything that starts inside it.
	for i, top := 1, 0; i < len(ranges); i++ {
		if ranges[i].lo <= ranges[top].hi {
			out.Problems = append(out.Problems, fmt.Sprintf("sector ranges of sealers %s and %s overlap", ranges[top].name, ranges[i].name))
		}
		if ranges[i].hi > ranges[top].hi {
			top = i
		}
	}
	out.Healthy = len(out.Problems) == 0
	return out
}

func label(cs ComponentStatus) string {
	if cs.Name != "" {
		return cs.Component + " " + cs.Name
	}
	return cs.Component
}

func parseRange(s string) (uint64, uint64, bool) {
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, false
	}
	lo, err1 := strconv.ParseUint(strings.TrimSpace(a), 10, 64)
	hi, err2 := strconv.ParseUint(strings.TrimSpace(b), 10, 64)
	return lo, hi, err1 == nil && err2 == nil
}

func remarshal(in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// nodeComponent is the Lotus node as system_status shows it.
func (a *Assembly) nodeComponent(ctx context.Context) ComponentStatus {
	cs := ComponentStatus{Component: "node"}
	if a.ch == nil {
		return cs
	}
	cs.Configured, cs.URL = true, a.cfg.Node.APIURL
	v, err := a.ch.Node.Version(ctx)
	if err != nil {
		cs.Error = err.Error()
		return cs
	}
	cs.Reachable, cs.Version = true, v.Version
	detail := map[string]any{"network": a.ch.Network, "network_version": int(a.ch.Version)}
	ts, err := a.ch.CheckNode(ctx)
	if err != nil {
		cs.Error = err.Error()
	} else {
		cs.Healthy = true
		detail["height"] = ts.Height
	}
	cs.Detail = detail
	return cs
}

var errNoNode = errors.New("no Lotus node configured for this front end ([assembly.node])")

type nodeStatus struct {
	Network        string         `json:"network"`
	NetworkVersion int            `json:"network_version"`
	Expected       string         `json:"expected"`
	Height         abi.ChainEpoch `json:"height"`
	HeadAge        string         `json:"head_age"`
	Synced         bool           `json:"synced"`
	Problems       []string       `json:"problems,omitempty"`
	Actor          string         `json:"actor,omitempty"`
	Worker         string         `json:"worker,omitempty"`
	WorkerBalance  string         `json:"worker_balance_fil,omitempty"`
}

func (a *Assembly) nodeStatus(ctx context.Context) (*nodeStatus, error) {
	if a.ch == nil {
		return nil, errNoNode
	}
	out := &nodeStatus{Expected: fmt.Sprintf("%s at network version %d", a.ch.Network, a.ch.Version)}
	name, err := a.ch.Node.StateNetworkName(ctx)
	if err != nil {
		return nil, fmt.Errorf("the node is unreachable: %w", err)
	}
	out.Network = name
	nv, err := a.ch.Node.StateNetworkVersion(ctx, lotus.Head)
	if err != nil {
		return nil, err
	}
	out.NetworkVersion = int(nv)
	ts, err := a.ch.Node.ChainHead(ctx)
	if err != nil {
		return nil, err
	}
	out.Height = ts.Height
	if len(ts.Blocks) > 0 {
		age := time.Since(time.Unix(int64(ts.Blocks[0].Timestamp), 0))
		out.HeadAge = age.Round(time.Second).String()
		out.Synced = age <= 3*time.Minute
	}
	if _, err := a.ch.CheckNode(ctx); err != nil {
		out.Problems = append(out.Problems, err.Error())
	}
	if maddr, err := a.actor(ctx); err == nil {
		out.Actor = maddr.String()
		if mi, err := a.ch.Node.StateMinerInfo(ctx, maddr); err == nil {
			out.Worker = mi.Worker.String()
			if b, err := a.ch.Node.WalletBalance(ctx, mi.Worker); err == nil {
				out.WorkerBalance = fil.Format(chain.ToGo(b))
			}
		}
	}
	return out, nil
}

type minerInfoResult struct {
	Actor            string         `json:"actor"`
	Owner            string         `json:"owner"`
	Worker           string         `json:"worker"`
	SectorSize       uint64         `json:"sector_size"`
	PartitionSectors uint64         `json:"partition_sectors"`
	RawPower         string         `json:"raw_power"`
	QAPower          string         `json:"qa_power"`
	NetworkRawPower  string         `json:"network_raw_power"`
	NetworkQAPower   string         `json:"network_qa_power"`
	HasMinPower      bool           `json:"has_min_power"`
	AvailableFIL     string         `json:"available_balance_fil"`
	WorkerFIL        string         `json:"worker_balance_fil"`
	Faults           uint64         `json:"faulty_sectors"`
	Height           abi.ChainEpoch `json:"height"`
	CurrentDeadline  uint64         `json:"current_deadline"`
	DeadlineOpen     abi.ChainEpoch `json:"current_deadline_open"`
	DeadlineClose    abi.ChainEpoch `json:"current_deadline_close"`
	ProvingPeriod    abi.ChainEpoch `json:"proving_period_start"`
}

func (a *Assembly) minerInfo(ctx context.Context) (*minerInfoResult, error) {
	if a.ch == nil {
		return nil, errNoNode
	}
	maddr, err := a.actor(ctx)
	if err != nil {
		return nil, err
	}
	n := a.ch.Node
	mi, err := n.StateMinerInfo(ctx, maddr)
	if err != nil {
		return nil, err
	}
	pw, err := n.StateMinerPower(ctx, maddr)
	if err != nil {
		return nil, err
	}
	avail, err := n.StateMinerAvailableBalance(ctx, maddr)
	if err != nil {
		return nil, err
	}
	wb, err := n.WalletBalance(ctx, mi.Worker)
	if err != nil {
		return nil, err
	}
	faults, err := n.StateMinerFaults(ctx, maddr)
	if err != nil {
		return nil, err
	}
	nf, _ := faults.Count()
	di, err := n.StateMinerProvingDeadline(ctx, maddr, lotus.Head)
	if err != nil {
		return nil, err
	}
	return &minerInfoResult{
		Actor: maddr.String(), Owner: mi.Owner.String(), Worker: mi.Worker.String(),
		SectorSize: uint64(mi.SectorSize), PartitionSectors: mi.WindowPoStPartitionSectors,
		RawPower: pw.MinerPower.RawBytePower.String(), QAPower: pw.MinerPower.QualityAdjPower.String(),
		NetworkRawPower: pw.TotalPower.RawBytePower.String(), NetworkQAPower: pw.TotalPower.QualityAdjPower.String(),
		HasMinPower: pw.HasMinPower, AvailableFIL: fil.Format(chain.ToGo(avail)), WorkerFIL: fil.Format(chain.ToGo(wb)),
		Faults: nf, Height: di.CurrentEpoch, CurrentDeadline: di.Index, DeadlineOpen: di.Open, DeadlineClose: di.Close,
		ProvingPeriod: di.PeriodStart,
	}, nil
}

type deadlineRow struct {
	Index      uint64         `json:"index"`
	Open       abi.ChainEpoch `json:"next_open"`
	OpensIn    string         `json:"opens_in"`
	Partitions int            `json:"partitions"`
	Live       uint64         `json:"live"`
	Active     uint64         `json:"active"`
	Faulty     uint64         `json:"faulty"`
	Recovering uint64         `json:"recovering"`
	Unproven   uint64         `json:"unproven"`
	Proven     bool           `json:"proven_this_period"`
}

type deadlinesResult struct {
	Height    abi.ChainEpoch `json:"height"`
	Current   uint64         `json:"current"`
	Deadlines []deadlineRow  `json:"deadlines" jsonschema:"only deadlines with sectors"`
}

func (a *Assembly) minerDeadlines(ctx context.Context) (*deadlinesResult, error) {
	if a.ch == nil {
		return nil, errNoNode
	}
	maddr, err := a.actor(ctx)
	if err != nil {
		return nil, err
	}
	n := a.ch.Node
	// Every call below reads the same tipset: a head change in between would
	// mix two states.
	head, err := n.ChainHead(ctx)
	if err != nil {
		return nil, err
	}
	di, err := n.StateMinerProvingDeadline(ctx, maddr, head.Cids)
	if err != nil {
		return nil, err
	}
	dls, err := n.StateMinerDeadlines(ctx, maddr, head.Cids)
	if err != nil {
		return nil, err
	}
	p, err := a.ch.NetworkParams(ctx)
	if err != nil {
		return nil, err
	}
	out := &deadlinesResult{Height: di.CurrentEpoch, Current: di.Index, Deadlines: []deadlineRow{}}
	for i := range dls {
		parts, err := n.StateMinerPartitions(ctx, maddr, uint64(i), head.Cids)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			continue
		}
		row := deadlineRow{Index: uint64(i), Partitions: len(parts)}
		for _, pt := range parts {
			live, _ := pt.LiveSectors.Count()
			act, _ := pt.ActiveSectors.Count()
			f, _ := pt.FaultySectors.Count()
			r, _ := pt.RecoveringSectors.Count()
			row.Live += live
			row.Active += act
			row.Faulty += f
			row.Recovering += r
		}
		row.Unproven = row.Live - row.Active - row.Faulty
		if row.Live < row.Active+row.Faulty {
			row.Unproven = 0
		}
		// The chain keeps a deadline's submissions only while it is open. When
		// it closes they become the proofs that can be disputed until it
		// closes again, so one that closed this period was proven if it has
		// any. A proof with recoveries is verified at once and not kept; such
		// a deadline shows by its sectors: active and without faults.
		switch {
		case uint64(i) == di.Index:
			cnt, _ := dls[i].PostSubmissions.Count()
			row.Proven = cnt > 0
		case uint64(i) < di.Index:
			row.Proven = dls[i].DisputableProofCount > 0 || (row.Active > 0 && row.Faulty == 0)
		}
		row.Open, row.OpensIn = nextOpen(di, uint64(i), p.BlockDelaySecs)
		out.Deadlines = append(out.Deadlines, row)
	}
	return out, nil
}

// nextOpen is the epoch at which deadline i opens next, and how long until
// then.
func nextOpen(di *dline.Info, i, blockDelaySecs uint64) (abi.ChainEpoch, string) {
	open := di.PeriodStart + abi.ChainEpoch(i)*di.WPoStChallengeWindow
	if open+di.WPoStChallengeWindow <= di.CurrentEpoch {
		open += di.WPoStProvingPeriod
	}
	if open > di.CurrentEpoch {
		return open, (time.Duration(open-di.CurrentEpoch) * time.Duration(blockDelaySecs) * time.Second).String()
	}
	return open, "open now"
}

// chainSector is one sector as the miner actor has it.
type chainSector struct {
	Number    abi.SectorNumber `json:"number"`
	SealProof int64            `json:"seal_proof"`
	// PoRep: interactive, non-interactive or synthetic.
	PoRep string `json:"porep"`
	// HasData: upgraded with data (Snap Deals); else an empty (CC) sector.
	HasData bool `json:"has_data"`
	// State: active (proven and counted), unproven (awaits its first Window
	// PoSt), faulty, recovering (faulty, declared recovered), or terminated.
	State      string         `json:"state"`
	Deadline   *uint64        `json:"deadline,omitempty"`
	Partition  *uint64        `json:"partition,omitempty"`
	NextOpen   abi.ChainEpoch `json:"next_open,omitempty"`
	OpensIn    string         `json:"opens_in,omitempty"`
	Activation abi.ChainEpoch `json:"activation"`
	Expiration abi.ChainEpoch `json:"expiration"`
	PledgeFIL  string         `json:"initial_pledge_fil"`
	SealedCID  string         `json:"sealed_cid"`
}

type sectorsResult struct {
	Height  abi.ChainEpoch `json:"height"`
	Current uint64         `json:"current_deadline"`
	Sectors []chainSector  `json:"sectors"`
}

// minerSectors lists the miner's sectors from the chain alone: the sectors
// table, and the partitions for where each sector is and how it is doing.
func (a *Assembly) minerSectors(ctx context.Context) (*sectorsResult, error) {
	if a.ch == nil {
		return nil, errNoNode
	}
	maddr, err := a.actor(ctx)
	if err != nil {
		return nil, err
	}
	n := a.ch.Node
	head, err := n.ChainHead(ctx) // one tipset for every call, as in minerDeadlines
	if err != nil {
		return nil, err
	}
	di, err := n.StateMinerProvingDeadline(ctx, maddr, head.Cids)
	if err != nil {
		return nil, err
	}
	p, err := a.ch.NetworkParams(ctx)
	if err != nil {
		return nil, err
	}
	infos, err := n.StateMinerSectors(ctx, maddr, nil, head.Cids)
	if err != nil {
		return nil, err
	}
	type place struct {
		dl, part uint64
		state    string
	}
	where := map[uint64]place{}
	for dl := uint64(0); dl < di.WPoStPeriodDeadlines; dl++ {
		parts, err := n.StateMinerPartitions(ctx, maddr, dl, head.Cids)
		if err != nil {
			return nil, err
		}
		for pi, pt := range parts {
			// Later sets win: a sector is in several of them.
			for _, set := range []struct {
				bf    bitfield.BitField
				state string
			}{{pt.AllSectors, "terminated"}, {pt.LiveSectors, "unproven"}, {pt.ActiveSectors, "active"}, {pt.FaultySectors, "faulty"}, {pt.RecoveringSectors, "recovering"}} {
				if err := set.bf.ForEach(func(s uint64) error {
					where[s] = place{dl, uint64(pi), set.state}
					return nil
				}); err != nil {
					return nil, fmt.Errorf("deadline %d partition %d: %w", dl, pi, err)
				}
			}
		}
	}
	out := &sectorsResult{Height: di.CurrentEpoch, Current: di.Index, Sectors: []chainSector{}}
	for _, si := range infos {
		row := chainSector{Number: si.SectorNumber, SealProof: int64(si.SealProof), PoRep: "interactive", HasData: si.SectorKeyCID != nil,
			State: "terminated", Activation: si.Activation, Expiration: si.Expiration,
			PledgeFIL: fil.Format(chain.ToGo(si.InitialPledge)), SealedCID: si.SealedCID.String()}
		switch {
		case si.SealProof.IsNonInteractive():
			row.PoRep = "non-interactive"
		case si.SealProof.IsSynthetic():
			row.PoRep = "synthetic"
		}
		if w, ok := where[uint64(si.SectorNumber)]; ok {
			row.State, row.Deadline, row.Partition = w.state, &w.dl, &w.part
			if w.state != "terminated" {
				row.NextOpen, row.OpensIn = nextOpen(di, w.dl, p.BlockDelaySecs)
			}
		}
		out.Sectors = append(out.Sectors, row)
	}
	sort.Slice(out.Sectors, func(i, j int) bool { return out.Sectors[i].Number < out.Sectors[j].Number })
	return out, nil
}
