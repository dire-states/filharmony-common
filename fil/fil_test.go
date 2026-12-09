package fil

import (
	"math/big"
	"testing"
)

func TestFormat(t *testing.T) {
	for atto, want := range map[string]string{
		"0":                    "0",
		"1":                    "0.000000000000000001",
		"500000000000000000":   "0.5",
		"1000000000000000000":  "1",
		"26097963911109744":    "0.026097963911109744",
		"-1":                   "-0.000000000000000001",
		"-500000000000000000":  "-0.5",
		"-2500000000000000000": "-2.5",
		"-3000000000000000000": "-3",
	} {
		v, _ := new(big.Int).SetString(atto, 10)
		if got := Format(v); got != want {
			t.Errorf("Format(%s) = %q, want %q", atto, got, want)
		}
	}
}

func TestParse(t *testing.T) {
	for _, s := range []string{"0", "1", "0.5", "0.026097963911109744", "49999.708162462376477393"} {
		v, err := Parse(s)
		if err != nil {
			t.Fatalf("Parse(%q): %v", s, err)
		}
		if got := Format(v); got != s {
			t.Errorf("Format(Parse(%q)) = %q", s, got)
		}
	}
	for _, s := range []string{"", "-1", "+1", "1e3", ".5", "1.", "0.0000000000000000001", "1 "} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) accepted", s)
		}
	}
	if _, err := ParsePositive("0"); err == nil {
		t.Error("ParsePositive(0) accepted")
	}
}
