package connector

import (
	"context"
	"testing"

	"maunium.net/go/mautrix/bridgev2"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
)

type silentClient struct {
	bridgev2.NetworkAPI
	loggedOut bool
}

func (c *silentClient) LogoutRemote(context.Context) { c.loggedOut = true }

type reportingClient struct {
	bridgev2.NetworkAPI
	outcome effect.Outcome
}

func (c *reportingClient) LogoutRemoteOutcome(context.Context) effect.Outcome { return c.outcome }

// A connector that doesn't report what its remote logout came to (upstream's LogoutRemote returns
// nothing) is unknown, never removed; one that reports is taken at its word (review repair, P1).
func TestARemoteLogoutWithNoReportIsUnknown(t *testing.T) {
	silent := &silentClient{}
	if got := remoteLogout(context.Background(), silent); got != effect.OutcomeUnknown || !silent.loggedOut {
		t.Fatalf("a connector that reports nothing: %s (logged out %v)", got, silent.loggedOut)
	}
	for _, o := range []effect.Outcome{effect.OutcomeRemoved, effect.OutcomeAbsent, effect.OutcomeFailed} {
		if got := remoteLogout(context.Background(), &reportingClient{outcome: o}); got != o {
			t.Fatalf("a reporting connector: %s, want %s", got, o)
		}
	}
}
