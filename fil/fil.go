package fil

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

// filDecimals is the number of decimal places in one FIL (1 FIL = 10^18 attoFIL).
const filDecimals = 18

var attoPerFIL = new(big.Int).Exp(big.NewInt(10), big.NewInt(filDecimals), nil)

// filAmount matches a plain non-negative decimal with at most 18 decimals.
var filAmount = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]{1,18}))?$`)

// Parse converts a decimal FIL amount such as "0.5" to attoFIL. Signs,
// exponents and more than 18 decimals are rejected, so the result is exact.
func Parse(s string) (*big.Int, error) {
	m := filAmount.FindStringSubmatch(s)
	if m == nil {
		return nil, fmt.Errorf("invalid FIL amount %q: want a plain decimal such as \"0.5\" with at most %d decimals", s, filDecimals)
	}
	atto, _ := new(big.Int).SetString(m[1], 10)
	atto.Mul(atto, attoPerFIL)
	if m[2] != "" {
		frac, _ := new(big.Int).SetString(m[2]+strings.Repeat("0", filDecimals-len(m[2])), 10)
		atto.Add(atto, frac)
	}
	return atto, nil
}

// Format renders an attoFIL amount as a decimal FIL string without trailing
// zeros. A negative amount (a miner in fee debt has a negative available
// balance) gets a leading minus sign.
func Format(atto *big.Int) string {
	if atto.Sign() < 0 {
		return "-" + Format(new(big.Int).Neg(atto))
	}
	whole, frac := new(big.Int).QuoRem(atto, attoPerFIL, new(big.Int))
	if frac.Sign() == 0 {
		return whole.String()
	}
	digits := frac.String()
	digits = strings.Repeat("0", filDecimals-len(digits)) + digits
	return whole.String() + "." + strings.TrimRight(digits, "0")
}

// ParsePositive is Parse that also rejects zero.
func ParsePositive(s string) (*big.Int, error) {
	v, err := Parse(s)
	if err != nil {
		return nil, err
	}
	if v.Sign() == 0 {
		return nil, errors.New("must be above 0")
	}
	return v, nil
}
