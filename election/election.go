package election

// Block election and ticket math, ported from Lotus 7b87bd61d:
// chain/types/electionproof.go (ComputeWinCount and its Poisson CDF),
// chain/types/blockheader.go (Ticket.Quality), chain/types/tipset.go
// (Ticket.Less) and chain/rand/rand.go (DrawRandomnessFromBase).
// Lotus is dual-licensed MIT/Apache-2.0.

import (
	"bytes"
	"encoding/binary"
	"math/big"

	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/crypto"
	"golang.org/x/crypto/blake2b"
)

// blocksPerEpoch is the expected number of leaders per epoch
// (builtin.ExpectedLeadersPerEpoch), the same on every network.
const blocksPerEpoch = 5

// maxWinCount caps the win count of a single election proof.
const maxWinCount = 3 * blocksPerEpoch

// DrawRandomness derives randomness from a beacon entry, as
// rand.DrawRandomnessFromBase: blake2b-256 over the tag, the digest of the
// beacon data, the round and the entropy.
func DrawRandomness(rbase []byte, tag crypto.DomainSeparationTag, round abi.ChainEpoch, entropy []byte) []byte {
	digest := blake2b.Sum256(rbase)
	h, _ := blake2b.New256(nil)
	_ = binary.Write(h, binary.BigEndian, int64(tag))
	h.Write(digest[:])
	_ = binary.Write(h, binary.BigEndian, int64(round))
	h.Write(entropy)
	return h.Sum(nil)
}

// TicketLess orders tickets by the blake2b-256 digest of their VRF proofs.
func TicketLess(a, b []byte) bool {
	da, db := blake2b.Sum256(a), blake2b.Sum256(b)
	return bytes.Compare(da[:], db[:]) < 0
}

// TicketQuality is 1 - digest/2^256, which MpoolSelect uses to size the block.
func TicketQuality(vrf []byte) float64 {
	h := blake2b.Sum256(vrf)
	num := new(big.Int).SetBytes(h[:])
	den := new(big.Int).Lsh(big.NewInt(1), 256)
	tv, _ := new(big.Rat).SetFrac(num, den).Float64()
	return 1 - tv
}

const precision = 256

var expNumCoef, expDenoCoef []*big.Int

func init() {
	parse := func(coefs []string) []*big.Int {
		out := make([]*big.Int, len(coefs))
		for i, coef := range coefs {
			c, ok := new(big.Int).SetString(coef, 10)
			if !ok {
				panic("could not parse exp parameter")
			}
			out[i] = c.Lsh(c, precision-128)
		}
		return out
	}
	expNumCoef = parse([]string{
		"-648770010757830093818553637600",
		"67469480939593786226847644286976",
		"-3197587544499098424029388939001856",
		"89244641121992890118377641805348864",
		"-1579656163641440567800982336819953664",
		"17685496037279256458459817590917169152",
		"-115682590513835356866803355398940131328",
		"340282366920938463463374607431768211456",
	})
	expDenoCoef = parse([]string{
		"1225524182432722209606361",
		"114095592300906098243859450",
		"5665570424063336070530214243",
		"194450132448609991765137938448",
		"5068267641632683791026134915072",
		"104716890604972796896895427629056",
		"1748338658439454459487681798864896",
		"23704654329841312470660182937960448",
		"259380097567996910282699886670381056",
		"2250336698853390384720606936038375424",
		"14978272436876548034486263159246028800",
		"72144088983913131323343765784380833792",
		"224599776407103106596571252037123047424",
		"340282366920938463463374607431768211456",
	})
}

// expneg computes e^-x in Q.256 fixed point.
func expneg(x *big.Int) *big.Int {
	num := polyval(expNumCoef, x)   // Q.256
	deno := polyval(expDenoCoef, x) // Q.256
	num = num.Lsh(num, precision)   // Q.512
	return num.Div(num, deno)       // Q.256
}

func polyval(p []*big.Int, x *big.Int) *big.Int {
	res := new(big.Int).Set(p[0])
	tmp := new(big.Int)
	for _, c := range p[1:] {
		tmp = tmp.Mul(res, x)
		res = res.Rsh(tmp, precision)
		res = res.Add(res, c)
	}
	return res
}

// lambda is the expected number of wins, power*blocksPerEpoch/total, in Q.256.
func lambda(power, total *big.Int) *big.Int {
	lam := new(big.Int).Mul(power, big.NewInt(blocksPerEpoch))
	lam = lam.Lsh(lam, precision)
	return lam.Div(lam, total)
}

type poiss struct {
	lam, pmf, icdf, tmp *big.Int
	k                   uint64
}

func newPoiss(lam *big.Int) (*poiss, *big.Int) {
	elam := expneg(lam)
	pmf := new(big.Int).Set(elam)
	icdf := new(big.Int).Lsh(big.NewInt(1), precision)
	icdf = icdf.Sub(icdf, pmf)
	return &poiss{lam: lam, pmf: pmf, tmp: elam, icdf: icdf}, icdf
}

func (p *poiss) next() *big.Int {
	p.k++
	p.tmp.SetUint64(p.k)
	p.pmf = p.pmf.Div(p.pmf, p.tmp)
	p.tmp = p.tmp.Mul(p.pmf, p.lam)
	p.pmf = p.pmf.Rsh(p.tmp, precision)
	p.icdf = p.icdf.Sub(p.icdf, p.pmf)
	return p.icdf
}

// ComputeWinCount is ElectionProof.ComputeWinCount: how many blocks an
// election VRF wins for a miner with power out of total.
func ComputeWinCount(vrf []byte, power, total *big.Int) int64 {
	h := blake2b.Sum256(vrf)
	lhs := new(big.Int).SetBytes(h[:])
	p, rhs := newPoiss(lambda(power, total))
	var j int64
	for lhs.Cmp(rhs) < 0 && j < maxWinCount {
		rhs = p.next()
		j++
	}
	return j
}
