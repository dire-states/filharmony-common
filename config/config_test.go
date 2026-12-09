package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/filecoin-project/go-address"
)

func TestCheckAPIURL(t *testing.T) {
	for _, c := range []struct {
		url      string
		allowLAN bool
		ok       bool
	}{
		{"http://127.0.0.1:1234/rpc/v1", false, true},
		{"http://localhost:1234/rpc/v1", false, true},
		{"https://node.example:1234/rpc/v1", false, true},
		{"http://192.168.1.123:1233/rpc/v1", false, false},
		{"http://192.168.1.123:1233/rpc/v1", true, true},
		{"http://10.0.0.5:1234/rpc/v1", true, true},
		{"http://8.8.8.8:1234/rpc/v1", true, false},
		{"http://node.example:1234/rpc/v1", true, false},
		{"ws://127.0.0.1:1234/rpc/v1", false, false},
	} {
		err := CheckAPIURL(c.url, c.allowLAN)
		if (err == nil) != c.ok {
			t.Errorf("CheckAPIURL(%q, %v) = %v, want ok=%v", c.url, c.allowLAN, err, c.ok)
		}
	}
}

func TestDecodeRejectsUnknownKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(p, []byte("[node]\napi_url = \"http://127.0.0.1:1234/rpc/v1\"\nmax_fee = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var c struct {
		Node Node `toml:"node"`
	}
	if err := Decode(p, &c); err == nil || !strings.Contains(err.Error(), "node.max_fee") {
		t.Fatalf("Decode = %v", err)
	}
}

func TestControlCheck(t *testing.T) {
	c := Control{Listen: "unix://run/wdpost.sock", TokenFile: "tokens/wdpost"}
	if err := c.Check("/etc/fh", ":8701"); err != nil {
		t.Fatal(err)
	}
	if c.Listen != "unix:///etc/fh/run/wdpost.sock" || c.TokenFile != "/etc/fh/tokens/wdpost" {
		t.Fatalf("%+v", c)
	}
	c = Control{TokenFile: "t"}
	if err := c.Check("/x", ":8701"); err != nil || c.Listen != ":8701" {
		t.Fatalf("default listen: %+v %v", c, err)
	}
	if err := (&Control{Listen: "8701", TokenFile: "t"}).Check("/x", ""); err == nil {
		t.Fatal("bad listen accepted")
	}
	if err := (&Control{Listen: ":1"}).Check("/x", ""); err == nil {
		t.Fatal("missing token_file accepted")
	}
}

func TestActor(t *testing.T) {
	address.CurrentNetwork = address.Testnet
	if a, err := Actor("miner.actor", "t01234"); err != nil || a.String() != "t01234" {
		t.Fatalf("%v %v", a, err)
	}
	if _, err := Actor("miner.actor", "t3vvmn62lofvhjd2ugzca6sof2j2ubwok6cj4xxbfzz4yuxfkgobpihhd2thlanmsh3w2ptld2gqkn2jvlss4a"); err == nil {
		t.Fatal("key address accepted as actor")
	}
}

func TestActorRefusesGenesisMiner(t *testing.T) {
	if _, err := Actor("miner.actor", "t01000"); err == nil {
		t.Fatal("the genesis miner was accepted as our actor")
	}
}
