package runner

import (
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
)

// TestNewManagerFromConfig pins the config-to-Manager mapping: the single
// constructor is the interface through which derived fields are set, so no
// caller has to remember to wire them.
func TestNewManagerFromConfig(t *testing.T) {
	t.Parallel()

	t.Run("nil config leaves derived fields at zero", func(t *testing.T) {
		t.Parallel()
		mgr := NewManagerFromConfig("pat", nil)
		if mgr == nil {
			t.Fatal("nil manager")
		}
		if mgr.NPMRegistry != "" {
			t.Errorf("nil config should leave NPMRegistry empty, got %q", mgr.NPMRegistry)
		}
	})

	t.Run("npm registry propagates", func(t *testing.T) {
		t.Parallel()
		mgr := NewManagerFromConfig("pat", &config.Config{NPMRegistry: "https://registry.npmmirror.com"})
		if mgr.NPMRegistry != "https://registry.npmmirror.com" {
			t.Errorf("NPMRegistry = %q, want the configured mirror", mgr.NPMRegistry)
		}
	})
}
