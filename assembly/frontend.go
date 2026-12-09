package assembly

import (
	"fmt"
	"path/filepath"

	"github.com/dire-states/filharmony-common/config"
)

// FrontendConfig is a front end's config file (mcp.toml, web.toml,
// ctl.toml). Relative paths resolve against the file's directory.
type FrontendConfig struct {
	// Listen is where an HTTP front end serves (web, mcp over HTTP).
	Listen string `toml:"listen"`
	// TokenFile, if set, is a bearer token HTTP clients must send (mcp, web).
	TokenFile string `toml:"token_file"`
	// Hosts are the host names the web page may be opened under, besides
	// localhost and IP addresses.
	Hosts []string `toml:"hosts"`
	// StateDir keeps the tool cache, so tools of a daemon that is down stay
	// listed. Optional.
	StateDir string `toml:"state_dir"`
	Assembly Config `toml:"assembly"`
}

// LoadFrontend reads a front end's config; listen defaults to defListen.
func LoadFrontend(path, defListen string) (*FrontendConfig, error) {
	var c FrontendConfig
	if err := config.Decode(path, &c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	base := filepath.Dir(path)
	if c.Listen == "" {
		c.Listen = defListen
	}
	if err := config.Paths(base, &c.StateDir, &c.TokenFile); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if err := c.Assembly.Check(base); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &c, nil
}
