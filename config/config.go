// Package config has the pieces every filharmony config file shares: the
// strict TOML loader, path resolution, the [node], [wait] and [control]
// sections, and FIL limits. Each daemon defines its own top-level struct from
// these and validates it in its own loader.
package config

import (
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/network"

	"github.com/dire-states/filharmony-common/fil"
	"github.com/dire-states/filharmony-common/lotus"
)

// Decode reads the TOML file at path into v. Unknown keys are an error so
// that a misspelt limit cannot silently fall back to its default.
func Decode(path string, v any) error {
	md, err := toml.DecodeFile(path, v)
	if err != nil {
		return fmt.Errorf("reading config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	return nil
}

// Required reports the keys whose values are blank, as one error. Pass
// key/value pairs.
func Required(kv ...string) error {
	var missing []string
	for i := 0; i+1 < len(kv); i += 2 {
		if strings.TrimSpace(kv[i+1]) == "" {
			missing = append(missing, kv[i])
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required keys: %s", strings.Join(missing, ", "))
	}
	return nil
}

// Paths expands a leading "~/" and resolves relative paths against base (the
// config file's directory). Empty paths stay empty.
func Paths(base string, ps ...*string) error {
	for _, p := range ps {
		if *p == "" {
			continue
		}
		v, err := ExpandHome(*p)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(v) {
			v = filepath.Join(base, v)
		}
		*p = v
	}
	return nil
}

// ExpandHome replaces a leading "~/" with the user's home directory.
func ExpandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}

// Node selects the Lotus node a component works through.
type Node struct {
	APIURL    string `toml:"api_url"`
	TokenFile string `toml:"token_file"`
	// AllowLANHTTP permits plain http to a private (RFC 1918 / ULA) address,
	// for a node on a trusted LAN. The token then crosses that LAN in clear.
	AllowLANHTTP bool   `toml:"allow_lan_http"`
	Network      string `toml:"network"`
	// NetworkVersion is the version the actor params are built for. Writes
	// are refused on any other, so an upgrade can't make us send stale params.
	NetworkVersion network.Version `toml:"network_version"`
	// FollowSyncState makes "is the node synced" a question to the node (is
	// it still syncing) instead of a comparison of its head with the clock.
	// For a private network whose only block producers can pause: its chain
	// then lags the clock for hours while it catches up, and every write
	// would be refused meanwhile. Not for a public network, where a head
	// behind the clock means this node is behind.
	FollowSyncState bool `toml:"follow_sync_state"`
}

// Check validates the section and resolves its token path against base. It
// also sets address.CurrentNetwork from the network name, so addresses in the
// rest of the config parse and print with the right prefix.
func (n *Node) Check(base string) error {
	if err := Required("node.api_url", n.APIURL, "node.token_file", n.TokenFile, "node.network", n.Network); err != nil {
		return err
	}
	if n.NetworkVersion == 0 {
		return errors.New("missing required keys: node.network_version")
	}
	if err := CheckAPIURL(n.APIURL, n.AllowLANHTTP); err != nil {
		return fmt.Errorf("node.api_url: %w", err)
	}
	if n.Network == "mainnet" {
		address.CurrentNetwork = address.Mainnet
	} else {
		address.CurrentNetwork = address.Testnet
	}
	return Paths(base, &n.TokenFile)
}

// Client reads the token and returns a client for the node.
func (n *Node) Client() (*lotus.Client, error) {
	token, err := ReadToken(n.TokenFile)
	if err != nil {
		return nil, err
	}
	return lotus.NewClient(n.APIURL, token), nil
}

// Tasks is the optional [tasks] section of a daemon that runs fm-* binaries.
type Tasks struct {
	// Env is added to the environment of every task, over what the daemon
	// itself was started with: the place for the proofs library's settings
	// (CUDA_VISIBLE_DEVICES, FIL_PROOFS_USE_GPU_TREE_BUILDER, BELLMAN_NO_GPU,
	// TMPDIR, ...), so they don't depend on the shell that started the daemon.
	Env map[string]string `toml:"env"`
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Check validates the section. The parameter and parent cache are refused
// here: they are set from the storage section.
func (t *Tasks) Check() error {
	for k, v := range t.Env {
		switch {
		case !envName.MatchString(k):
			return fmt.Errorf("tasks.env: %q is not a variable name", k)
		case k == "FIL_PROOFS_PARAMETER_CACHE" || k == "FIL_PROOFS_PARENT_CACHE":
			return fmt.Errorf("tasks.env: %s is set from [storage] (params_dir, parents_dir)", k)
		case strings.ContainsRune(v, 0):
			return fmt.Errorf("tasks.env: the value of %s has a NUL byte", k)
		}
	}
	return nil
}

// EnvKeys lists the variables of Env, sorted: what a status shows of them.
func (t *Tasks) EnvKeys() []string {
	keys := make([]string, 0, len(t.Env))
	for k := range t.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Wait controls how long a write waits for its message to land.
type Wait struct {
	Confidence int64  `toml:"confidence"`
	Timeout    string `toml:"timeout"`
}

// Check fills in the defaults (confidence 1, timeout 10m) and returns the
// timeout.
func (w *Wait) Check() (time.Duration, error) {
	if w.Confidence == 0 {
		w.Confidence = 1
	}
	if w.Confidence < 0 {
		return 0, errors.New("wait.confidence: must be at least 1")
	}
	if w.Timeout == "" {
		w.Timeout = "10m"
	}
	d, err := time.ParseDuration(w.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("wait.timeout: %q is not a positive duration such as \"10m\"", w.Timeout)
	}
	return d, nil
}

// Control is where a daemon serves the control protocol: a TCP address such
// as "127.0.0.1:8701", or "unix:///path/to.sock". The protocol is plain HTTP:
// listen on another interface only on a network you trust with the token. Every request must carry the token in
// token_file.
type Control struct {
	Listen    string `toml:"listen"`
	TokenFile string `toml:"token_file"`
}

// Check validates the section and resolves its paths against base. listen
// defaults to def.
func (c *Control) Check(base, def string) error {
	if c.Listen == "" {
		c.Listen = def
	}
	if err := Required("control.token_file", c.TokenFile); err != nil {
		return err
	}
	if p, ok := strings.CutPrefix(c.Listen, "unix://"); ok {
		if err := Paths(base, &p); err != nil {
			return err
		}
		c.Listen = "unix://" + p
	} else if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("control.listen: %q is neither host:port nor unix:///path", c.Listen)
	}
	return Paths(base, &c.TokenFile)
}

// FIL parses the FIL amount in, or def when in is empty, as a positive amount.
func FIL(key, in, def string) (*big.Int, error) {
	if in == "" {
		in = def
	}
	v, err := fil.ParsePositive(in)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return v, nil
}

// GenesisMiner is the network's genesis miner, t01000. It is never ours: no
// config may name it and no message may be sent to it.
var GenesisMiner, _ = address.NewIDAddress(1000)

// Actor parses a miner actor address, which must be an ID address (t0…).
// Empty gives address.Undef.
func Actor(key, s string) (address.Address, error) {
	if s == "" {
		return address.Undef, nil
	}
	a, err := address.NewFromString(s)
	if err != nil {
		return address.Undef, fmt.Errorf("%s: %w", key, err)
	}
	if a.Protocol() != address.ID {
		return address.Undef, fmt.Errorf("%s: %s is not an ID address", key, s)
	}
	if a == GenesisMiner {
		return address.Undef, fmt.Errorf("%s: %s is the genesis miner, not ours", key, s)
	}
	return a, nil
}

// CheckAPIURL requires an http(s) URL, and https unless the host is loopback
// (or a private address with allowLAN), so a token is never sent across an
// untrusted network in cleartext.
func CheckAPIURL(s string, allowLAN bool) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if u.Host == "" {
		return fmt.Errorf("%q has no host", s)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopback(u.Hostname()) {
			return nil
		}
		if allowLAN {
			if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsPrivate() {
				return nil
			}
			return fmt.Errorf("%q: allow_lan_http only permits http to a private IP address", s)
		}
		return fmt.Errorf("%q uses http to a non-loopback host; use https so the token is not sent in cleartext (or allow_lan_http for a private address)", s)
	default:
		return fmt.Errorf("%q: scheme must be http or https", s)
	}
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ReadToken reads a token from path, which only its owner may be able to
// read. The token is never logged or returned.
func ReadToken(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("reading token: %w", err)
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("reading token: %s has mode %04o, which lets others read it; chmod 600 it", path, perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("reading token: %s is empty", path)
	}
	return token, nil
}

// DefaultPath finds the config file name for a daemon started without
// -config: next to the executable, in its parent dir (bin/x finds the repo's
// file), or in the parent's run/ dir. When none exists it returns the run/
// candidate, so the error names where it was expected.
func DefaultPath(name string) (string, error) {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return "", fmt.Errorf("locating default config: %w", err)
	}
	dir := filepath.Dir(exe)
	candidates := []string{filepath.Join(dir, name), filepath.Join(dir, "..", name), filepath.Join(dir, "..", "run", name)}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return filepath.Clean(p), nil
		}
	}
	return filepath.Clean(candidates[2]), nil
}
