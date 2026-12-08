//go:build fixture

package networks

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
		// Every class of the fixture leaves through the effect gate (3c).
		Gated: true,
		New: func() (bridgev2.NetworkConnector, error) {
			n := testconnector.New()
			// The fake provider (cmd/fixture-provider), if the stack runs one: every class is
			// then written to it over a socket and HTTP. Stall switches live in the fixture's
			// folder (stall/<point>).
			if socket, web := os.Getenv("BRIDGE_FIXTURE_PROVIDER_SOCKET"), os.Getenv("BRIDGE_FIXTURE_PROVIDER_HTTP"); socket != "" && web != "" {
				n.Provider = &testconnector.ProviderConfig{Socket: socket, HTTP: web}
			}
			n.SetStallDir(fixtureDir())
			return n, nil
		},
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
						chat, sender := fixtureChatOf(text)
						for _, login := range logins {
							if err := n.Incoming(login.ID, chat, sender, networkid.MessageID(id), text, time.Now()); err != nil {
								return err
							}
						}
						return nil
					})
					// <dir>/delete-chat deletes the markers' chat for every login, as when the person
					// deletes it on their phone: its incarnation retires, and the next marker makes
					// it again under a new one (phase 3 slice 3b, gap 17).
					deleteChat := filepath.Join(queue.dir, "delete-chat")
					if _, statErr := os.Stat(deleteChat); statErr == nil {
						for _, login := range logins {
							if delErr := n.DeleteChat(login.ID, fixtureChat); delErr != nil {
								log.Warn().Err(delErr).Msg("Fixture: deleting the chat failed")
							}
						}
						_ = os.Remove(deleteChat)
					}
					// What reached the connector, by kind and count only (never content): a check
					// that nothing a refused command named was ever handed to the network (3b).
					writeCalls(queue.dir, n.Calls())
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

// fixtureChatOf is the chat a marker arrives in: "to:<name> …" is a direct chat with <name>
// (lowercase letters and digits), so a check can have several chats (3c's stack checks stall one
// command per chat at once); any other marker is the fixture contact's.
func fixtureChatOf(text string) (networkid.PortalID, networkid.UserID) {
	if rest, ok := strings.CutPrefix(text, "to:"); ok {
		if name, _, ok := strings.Cut(rest, " "); ok && fixtureContact.MatchString(name) {
			return networkid.PortalID("dm-" + name), networkid.UserID(name)
		}
	}
	return fixtureChat, fixtureSender
}

var fixtureContact = regexp.MustCompile(`^[a-z0-9]{1,32}$`)

// writeCalls replaces <dir>/connector-calls.json with the connector's call counts.
func writeCalls(dir string, calls map[string]int64) {
	data, err := json.Marshal(calls)
	if err != nil {
		return
	}
	tmp := filepath.Join(dir, ".connector-calls.json")
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, "connector-calls.json"))
	}
}
