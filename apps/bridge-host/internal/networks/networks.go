// Package networks is the list of networks the bridge host can run: one file per network,
// each registering how to make its connector and any work it needs alongside the host.
// A new network is a new file here plus its entries in packages/core, compose and the
// installer; see docs/networks/README.md.
package networks

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/rs/zerolog"
	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/bridgev2"
)

// Network is one network the bridge host can run.
type Network struct {
	// New makes the network's connector, configured. A network this binary was built
	// without returns an error saying how to build it in.
	New func() (bridgev2.NetworkConnector, error)
	// Background, if set, starts work the network needs while the host runs (after it has
	// started) and returns a function that stops that work and waits for it. It is called
	// before the host and its database stop.
	Background func(ctx context.Context, conn bridgev2.NetworkConnector, log zerolog.Logger) (stop func())
	// LogFilter, if set, wraps the process's log output, to drop what the connector logs
	// that must not be written out.
	LogFilter func(io.Writer) io.Writer
	// ProxyEnv names the environment variable holding the proxy the connector goes out
	// through, if it has one; the sign-in browser goes out through it too.
	ProxyEnv string
	// BackfillBatchDelay, if set, is how many seconds the backfill queue waits between
	// batches of older history, in place of the host's default.
	BackfillBatchDelay int
	// HoldCommands, if set, holds the host's stored commands while it says so: the fixture
	// network's test seam only (connector.Options.Hold).
	HoldCommands func() bool
	// Gated says every submission point of the network's connector passes the effect gate
	// (ADR 0016 of the v2 repository, phase 3 slice 3c; connector.Options.Gated). Only the
	// fixture's is in 3c; each real network's becomes so with its forks' hooks (3j–3o).
	Gated bool
}

var registry = map[string]Network{}

func register(name string, network Network) {
	if _, ok := registry[name]; ok {
		panic(fmt.Sprintf("network %q registered twice", name))
	}
	registry[name] = network
}

// Lookup returns the network called name.
func Lookup(name string) (Network, bool) {
	network, ok := registry[name]
	return network, ok
}

// Names lists every network, sorted.
func Names() []string {
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// withDefaults loads a connector's documented defaults, as its example config gives them,
// the way the mautrix bridges do when no config file overrides them.
func withDefaults(name string, conn bridgev2.NetworkConnector) (bridgev2.NetworkConnector, error) {
	example, data, _ := conn.GetConfig()
	if data == nil {
		return conn, nil
	}
	if err := yaml.Unmarshal([]byte(example), data); err != nil {
		return nil, fmt.Errorf("failed to load %s defaults: %w", name, err)
	}
	return conn, nil
}
