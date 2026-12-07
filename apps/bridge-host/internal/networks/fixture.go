//go:build fixture

package networks

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/testconnector"
)

// fixtureBuiltIn says this binary has the test fixture's network: only with -tags fixture,
// which test installs build (install.sh --networks ...,fixture; deploy/docker/bridge-host.Dockerfile
// WITH_FIXTURE=1). A server's bridge host never has it.
const fixtureBuiltIn = true

// fixtureChat is the one chat markers arrive in: a direct chat with fixtureSender, as the test
// connector names a "dm-" chat after its other member.
const (
	fixtureChat   = networkid.PortalID("dm-fixture")
	fixtureSender = networkid.UserID("fixture")
)

func init() {
	register("fixture", Network{
		// <dir>/hold-commands holds the host's stored commands (admitted, not yet run): the
		// check stack's way to change what a command's last check finds after its admission
		// (ADR 0016 of the v2 repository, phase 3 slice 3a, the trust outage).
		HoldCommands: func() bool {
			_, err := os.Stat(filepath.Join(fixtureDir(), "hold-commands"))
			return err == nil
		},
		New: func() (bridgev2.NetworkConnector, error) { return testconnector.New(), nil },
		Background: func(ctx context.Context, conn bridgev2.NetworkConnector, log zerolog.Logger) func() {
			n, ok := conn.(*testconnector.Network)
			if !ok {
				log.Error().Msg("The fixture network's connector isn't the test connector; no markers will be delivered")
				return func() {}
			}
			ctx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			queue := fixtureQueue{dir: fixtureDir()}
			go func() {
				defer close(done)
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
					}
					logins := n.Bridge.GetAllCachedUserLogins()
					delivered, err := queue.take(len(logins), func(id, text string) error {
						for _, login := range logins {
							if err := n.Incoming(login.ID, fixtureChat, fixtureSender, networkid.MessageID(id), text, time.Now()); err != nil {
								return err
							}
						}
						return nil
					})
					// Counts only: a marker is message text, which is never logged.
					if err != nil {
						log.Warn().Err(err).Int("delivered", delivered).Msg("Fixture: delivering markers failed; trying again")
					} else if delivered > 0 {
						log.Info().Int("delivered", delivered).Int("logins", len(logins)).Msg("Fixture: delivered markers")
					}
				}
			}()
			return func() {
				cancel()
				<-done
			}
		},
	})
}
