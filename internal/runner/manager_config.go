package runner

import "github.com/an-lee/gh-sr/internal/config"

// NewManagerFromConfig builds a Manager fully wired from cfg: the GitHub
// client from pat plus the host-level npm registry override. This is the
// single place the config-to-Manager mapping lives, so no call site has to
// remember to populate fields.
//
// cfg may be nil, in which case all derived fields take their zero values
// (unit-test contexts).
func NewManagerFromConfig(pat string, cfg *config.Config) *Manager {
	m := newManager(pat)
	if m == nil || cfg == nil {
		return m
	}
	m.NPMRegistry = cfg.NPMRegistry
	return m
}
