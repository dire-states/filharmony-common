package election

import (
	"bytes"
	"fmt"
	"math/big"
	"os"
	"testing"
)

// The golden files are Lotus's own (chain/types/testdata at 7b87bd61d), so a
// drift in the ported fixed-point math shows up here.

func TestExpnegMatchesLotus(t *testing.T) {
	const n = 256
	step := new(big.Int).Lsh(big.NewInt(5), 256)
	step = step.Div(step, big.NewInt(n-1))
	x := big.NewInt(0)
	b := &bytes.Buffer{}
	b.WriteString("x, y\n")
	for range n {
		fmt.Fprintf(b, "%s,%s\n", x, expneg(x))
		x = x.Add(x, step)
	}
	assertGolden(t, "testdata/TestExpFunction.golden", b.Bytes())
}

func TestPoissonMatchesLotus(t *testing.T) {
	for _, tc := range []struct {
		base  uint64
		shift uint
	}{{209714, 20}, {5, 0}} {
		t.Run(fmt.Sprintf("lam-%d-%d", tc.base, tc.shift), func(t *testing.T) {
			lam := new(big.Int).SetUint64(tc.base)
			lam = lam.Lsh(lam, precision-tc.shift)
			p, icdf := newPoiss(lam)
			b := &bytes.Buffer{}
			b.WriteString("icdf\n")
			b.WriteString(icdf.String() + "\n")
			for range 15 {
				b.WriteString(p.next().String() + "\n")
			}
			assertGolden(t, fmt.Sprintf("testdata/TestPoissonFunction_lam-%d-%d.golden", tc.base, tc.shift), b.Bytes())
		})
	}
}

func TestWinCountAverage(t *testing.T) {
	// With 1/5 of the power we expect one win per epoch on average (Lotus's TestWinCounts).
	power, total := big.NewInt(20), big.NewInt(100)
	const count = 200000
	var sum int64
	vrf := make([]byte, 5)
	for i := uint64(0); i < count; i++ {
		w := i + count
		for k := range vrf {
			vrf[k] = byte(w >> (8 * k))
		}
		sum += ComputeWinCount(vrf, power, total)
	}
	if avg := float64(sum) / count; avg < 0.98 || avg > 1.02 {
		t.Fatalf("average win count %f, want about 1", avg)
	}
}

func TestTicketQualityRange(t *testing.T) {
	q := TicketQuality([]byte("ticket"))
	if q <= 0 || q >= 1 {
		t.Fatalf("quality %f outside (0,1)", q)
	}
	if TicketLess([]byte("a"), []byte("a")) {
		t.Fatal("a ticket is not less than itself")
	}
}

func assertGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
		t.Fatalf("output differs from %s", path)
	}
}
