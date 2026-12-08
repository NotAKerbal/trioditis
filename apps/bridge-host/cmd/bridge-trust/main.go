// Command bridge-trust is the bridge trust service (ADR 0016 of the v2 repository, phase 3 slice
// 3a; apps/bridge-host/internal/trust).
//
//	bridge-trust run                          serve both listeners (default)
//	bridge-trust init <marker id> <generation> make a new install's store, with its marker
//	bridge-trust fence set|lift <network|*>   fence a network's bridge host (its effect gate
//	                                          refuses everything) or lift it (3c; 3d's runner)
//	bridge-trust ledger rows <network> [state...]
//	bridge-trust ledger pointer <network> <login id>
//	                                          the provider-state ledger's rows, or an account's
//	                                          pointer, as JSON (read-only; 3c-2)
//	bridge-trust ledger pending               every pending row: person, network, state, step,
//	                                          age, policies, tries left (read-only; 3c-2b,
//	                                          project.sh bridge-ledger)
//	bridge-trust ledger status                the count of pending rows, the oldest's age, those
//	                                          pending over 15 minutes and stuck installs, as JSON
//	                                          (read-only; project.sh status's bridgeLedger)
//	bridge-trust ledger cleanup <user id> <row>
//	                                          the operator's cleanup of a person's row (project.sh
//	                                          bridge-cleanup): the targeting rule checked with the
//	                                          person named, audited, then run by the row's host
//
// Settings, from the environment:
//
//	TRUST_DATA_DIR    the trust storage (the binding store), default /data
//	TRUST_FILES_DIR   the deployment's trust files (trust.json, marker.json), default /trust
//	TRUST_BIND_ADDR   the bind listener, on the network only the edge and this service join
//	                  (a name resolves to this container's address on that network; it must be
//	                  one unicast address, on an interface TRUST_HOSTS_ADDR isn't on)
//	TRUST_HOSTS_ADDR  the host-read listener, on the network only this service and the bridge
//	                  hosts join
//	BRIDGE_SIGNING_PRIVATE_KEY / BRIDGE_SIGNING_PUBLIC_KEY
//	                  BSK, which signs receipts (Ed25519 seed and public key, base64url)
//	TRUST_LIMIT_ADDR / TRUST_LIMIT_TOTAL
//	                  unauthenticated requests allowed, "<burst>/<per second>" (defaults 30/0.5
//	                  per address, 300/20 in all)
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// fixtureCommand is set only in a -tags fixture build (fixture.go).
var fixtureCommand func(ctx context.Context, store *trust.Store, args []string) error

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func rate(name, fallback string) (trust.Rate, error) {
	value := env(name, fallback)
	burst, perSecond, ok := strings.Cut(value, "/")
	b, err1 := strconv.ParseFloat(burst, 64)
	p, err2 := strconv.ParseFloat(perSecond, 64)
	if !ok || err1 != nil || err2 != nil || b < 1 || p <= 0 {
		return trust.Rate{}, fmt.Errorf("%s is <burst>/<per second>", name)
	}
	return trust.Rate{Burst: b, PerSecond: p}, nil
}

func main() {
	log := zerolog.New(os.Stderr).With().Timestamp().Str("component", "bridge-trust").Logger()
	if err := run(log, os.Args[1:]); err != nil {
		log.Error().Msg(err.Error())
		os.Exit(1)
	}
}

func run(log zerolog.Logger, args []string) error {
	dataDir := env("TRUST_DATA_DIR", "/data")
	command := "run"
	if len(args) > 0 {
		command = args[0]
	}
	switch command {
	case "init":
		if len(args) != 3 {
			return errors.New("usage: bridge-trust init <marker id> <generation>")
		}
		generation, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return errors.New("the generation is a number")
		}
		if err = trust.Init(dataDir, trust.Marker{ID: args[1], Generation: generation}, log); err != nil {
			return fmt.Errorf("init: %w", err)
		}
		log.Info().Msg("Made the binding store")
		return nil
	case "fence":
		if len(args) != 3 || (args[1] != "set" && args[1] != "lift") {
			return errors.New("usage: bridge-trust fence set|lift <network|*>")
		}
		store, err := trust.Open(dataDir, log.With().Str("db_section", "trust").Logger())
		if err != nil {
			return fmt.Errorf("opening the binding store: %w", err)
		}
		defer store.Close()
		if args[1] == "set" {
			err = store.SetFence(context.Background(), args[2], time.Now())
		} else {
			err = store.LiftFence(context.Background(), args[2])
		}
		if err != nil {
			return err
		}
		log.Info().Str("scope", args[2]).Str("fence", args[1]).Msg("Fence changed")
		return nil
	case "ledger":
		// Read-only: the provider-state ledger's rows on a network (3c-2), or an account's
		// pointer, as JSON on stdout. Rows hold IDs, states and fingerprint digests, never a
		// credential.
		switch {
		case len(args) == 2 && (args[1] == "pending" || args[1] == "status"):
			return ledgerReport(dataDir, log, args[1], time.Now())
		case len(args) == 4 && args[1] == "cleanup":
			return ledgerCleanup(dataDir, log, args[2], args[3])
		}
		if len(args) < 3 || (args[1] != "rows" && args[1] != "pointer") || (args[1] == "pointer" && len(args) != 4) {
			return errors.New("usage: bridge-trust ledger rows <network> [state...] | ledger pointer <network> <login id> | ledger pending | ledger status | ledger cleanup <user id> <row>")
		}
		store, err := trust.OpenReadOnly(dataDir, log.With().Str("db_section", "trust").Logger())
		if err != nil {
			return fmt.Errorf("opening the binding store: %w", err)
		}
		defer store.Close()
		var out any
		if args[1] == "rows" {
			rows, err := store.LedgerRows(context.Background(), args[2], args[3:]...)
			if err != nil {
				return err
			}
			if rows == nil {
				rows = []*trust.LedgerRow{}
			}
			out = rows
		} else {
			p, installing, err := store.AccountPointer(context.Background(), args[2], args[3])
			if err != nil {
				return err
			}
			out = map[string]any{"row": p.Row, "revision": p.Revision, "installing": installing}
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	case "fixture":
		if fixtureCommand == nil {
			return errors.New("this build has no fixture commands")
		}
		store, err := trust.Open(dataDir, log.With().Str("db_section", "trust").Logger())
		if err != nil {
			return fmt.Errorf("opening the binding store: %w", err)
		}
		defer store.Close()
		return fixtureCommand(context.Background(), store, args[1:])
	case "run":
	default:
		return fmt.Errorf("unknown command %q", command)
	}

	bsk, err := trustproto.ParseSigningKey(os.Getenv("BRIDGE_SIGNING_PRIVATE_KEY"), os.Getenv("BRIDGE_SIGNING_PUBLIC_KEY"))
	if err != nil {
		return errors.New("BRIDGE_SIGNING_PRIVATE_KEY and BRIDGE_SIGNING_PUBLIC_KEY must be BSK's halves")
	}
	perAddr, err := rate("TRUST_LIMIT_ADDR", "30/0.5")
	if err != nil {
		return err
	}
	total, err := rate("TRUST_LIMIT_TOTAL", "300/20")
	if err != nil {
		return err
	}
	bindAddr, hostsAddr := os.Getenv("TRUST_BIND_ADDR"), os.Getenv("TRUST_HOSTS_ADDR")
	if bindAddr == "" || hostsAddr == "" {
		return errors.New("TRUST_BIND_ADDR and TRUST_HOSTS_ADDR are required, each on its own network")
	}
	bindAddr, hostsAddr, err = trust.ListenAddrs(bindAddr, hostsAddr, net.LookupIP, trust.InterfaceOf)
	if err != nil {
		return err
	}
	store, err := trust.Open(dataDir, log.With().Str("db_section", "trust").Logger())
	if err != nil {
		return fmt.Errorf("opening the binding store: %w", err)
	}
	defer store.Close()
	svc := &trust.Service{
		Files: env("TRUST_FILES_DIR", "/trust"), Store: store, BSK: bsk,
		Kid:    trustproto.KeyID(bsk.Public().(ed25519.PublicKey)),
		Limits: &trust.Limits{PerAddr: perAddr, Total: total}, Log: log,
	}
	if _, err = trust.Read(svc.Files); err != nil {
		// Not fatal: every request is refused until the files are there and right.
		log.Warn().Msg("The trust files aren't readable yet; refusing everything until they are")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Each pending ledger row, by ID and state, at start and every hour (3c-2b).
	go svc.LogPending(ctx, time.Hour)
	bound, waitBind, err := trust.Serve(ctx, bindAddr, svc.BindRoutes(), log)
	if err != nil {
		return fmt.Errorf("the bind listener: %w", err)
	}
	hosts, waitHosts, err := trust.Serve(ctx, hostsAddr, svc.HostRoutes(), log)
	if err != nil {
		stop()
		_ = waitBind()
		return fmt.Errorf("the host-read listener: %w", err)
	}
	log.Info().Str("bind", bound).Str("hosts", hosts).Msg("Bridge trust service running")
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := store.Prune(ctx, now); err != nil && ctx.Err() == nil {
					log.Warn().Msg("Pruning redeemed grants failed")
				}
			}
		}
	}()
	errBind, errHosts := waitBind(), waitHosts()
	return errors.Join(errBind, errHosts)
}
