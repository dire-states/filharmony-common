package assembly

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/filecoin-project/go-bitfield"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/big"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/dline"

	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
)

// miner_sectors shows the chain's sectors, also ones no sealer here knows:
// where each is, how it is doing, and when its deadline opens.
func TestMinerSectors(t *testing.T) {
	f := testchain.New(t)
	f.DI = &dline.Info{CurrentEpoch: 2000, PeriodStart: 1040, Index: 16, Open: 2000, Close: 2060,
		WPoStPeriodDeadlines: 48, WPoStProvingPeriod: 2880, WPoStChallengeWindow: 60}
	key := testchain.CommR("key")
	pledge := big.NewInt(5000)
	for n, si := range map[abi.SectorNumber]*miner.SectorOnChainInfo{
		0:      {SealProof: 7, SealedCID: testchain.CommR("0"), SectorKeyCID: &key},
		1:      {SealProof: 7, SealedCID: testchain.CommR("1")},
		2:      {SealProof: 7, SealedCID: testchain.CommR("2")},
		3:      {SealProof: 7, SealedCID: testchain.CommR("3")},
		9:      {SealProof: 7, SealedCID: testchain.CommR("9")},
		100000: {SealProof: 17, SealedCID: testchain.CommR("ni"), Activation: 1990, Expiration: 900000},
	} {
		si.SectorNumber, si.InitialPledge = n, pledge
		f.Active[n] = si
	}
	set := func(s ...uint64) bitfield.BitField { return bitfield.NewFromSet(s) }
	f.Partitions[0] = []lotus.Partition{testchain.LivePartition(0, 1)}
	// Deadline 1: sector 2 faulty, 3 faulty and declared recovered, 9 terminated.
	f.Partitions[1] = []lotus.Partition{{AllSectors: set(2, 3, 9), LiveSectors: set(2, 3), ActiveSectors: set(), FaultySectors: set(2, 3), RecoveringSectors: set(3)}}
	// Deadline 32, second partition: the new sector, not proven yet.
	f.Partitions[32] = []lotus.Partition{testchain.LivePartition(), {AllSectors: set(100000), LiveSectors: set(100000), ActiveSectors: set(), FaultySectors: set(), RecoveringSectors: set()}}

	a, err := New(&Config{
		Node:  &config.Node{APIURL: f.URL, TokenFile: f.TokenFile(t.TempDir()), Network: testchain.Network, NetworkVersion: testchain.Version},
		Miner: MinerConfig{Actor: "t01001"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := a.Call(context.Background(), "miner_sectors", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, ok := raw.(*sectorsResult)
	if !ok {
		b, _ := json.Marshal(raw)
		if err := json.Unmarshal(b, &res); err != nil {
			t.Fatal(err)
		}
	}
	if res.Height != 2000 || res.Current != 16 || len(res.Sectors) != 6 {
		t.Fatalf("%+v", res)
	}
	want := []struct {
		n     abi.SectorNumber
		state string
		dl    uint64
	}{{0, "active", 0}, {1, "active", 0}, {2, "faulty", 1}, {3, "recovering", 1}, {9, "terminated", 1}, {100000, "unproven", 32}}
	for i, w := range want {
		s := res.Sectors[i]
		if s.Number != w.n || s.State != w.state || s.Deadline == nil || *s.Deadline != w.dl || s.PledgeFIL != "0.000000000000005" {
			t.Fatalf("sector %d: %+v", w.n, s)
		}
	}
	if s := res.Sectors[0]; !s.HasData || s.PoRep != "interactive" || *s.Partition != 0 || s.NextOpen != 1040+2880 {
		t.Fatalf("sector 0: %+v", s) // deadline 0 has closed: it opens a period later
	}
	if s := res.Sectors[4]; s.NextOpen != 0 || s.OpensIn != "" {
		t.Fatalf("a terminated sector waits for no deadline: %+v", s)
	}
	ni := res.Sectors[5]
	if ni.PoRep != "non-interactive" || ni.HasData || *ni.Partition != 1 || ni.NextOpen != 1040+32*60 || ni.OpensIn != "8h0m0s" ||
		ni.Activation != 1990 || ni.Expiration != 900000 || ni.SealedCID != testchain.CommR("ni").String() {
		t.Fatalf("sector 100000: %+v", ni)
	}
}
