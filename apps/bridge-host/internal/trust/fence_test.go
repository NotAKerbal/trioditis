package trust

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustclient"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// The fence a bridge host's effect gate reads with every check and its watcher polls (3c).
func TestFenceRecord(t *testing.T) {
	f := newFixture(t, true)
	p := newPerson("person-a", "user-a")
	f.bind(p)
	hosts := httptest.NewServer(f.svc.HostRoutes())
	defer hosts.Close()
	client, err := trustclient.New(hosts.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	read := func(network string) bool {
		t.Helper()
		b, err := client.BindingFor(ctx, "user-a", network)
		if err != nil {
			t.Fatal(err)
		}
		fenced, err := client.Fenced(ctx, network)
		if err != nil || fenced != b.Fenced {
			t.Fatalf("the fence read %v (%v), the binding read %v", fenced, err, b.Fenced)
		}
		return b.Fenced
	}
	if read("fixture") || read("whatsapp") {
		t.Fatal("fenced before any fence")
	}
	if err = f.svc.Store.SetFence(ctx, "fixture", time.Now()); err != nil {
		t.Fatal(err)
	}
	if !read("fixture") || read("whatsapp") {
		t.Fatal("a network's fence")
	}
	if err = f.svc.Store.SetFence(ctx, AllNetworks, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !read("whatsapp") {
		t.Fatal("the fence of every network")
	}
	_ = f.svc.Store.LiftFence(ctx, AllNetworks)
	_ = f.svc.Store.LiftFence(ctx, "fixture")
	if read("fixture") {
		t.Fatal("lifted")
	}
	for _, bad := range []string{"", "Fixture", "a b", "../x"} {
		if err = f.svc.Store.SetFence(ctx, bad, time.Now()); err == nil && bad != "" {
			t.Errorf("a fence scope %q", bad)
		}
	}
	// A read naming no network says nothing of a fence; one naming a bad one is refused.
	res, _ := http.Get(hosts.URL + "/v1/bindings/user-a")
	var b trustproto.HostBinding
	_ = json.NewDecoder(res.Body).Decode(&b)
	res.Body.Close()
	if res.StatusCode != 200 || b.Fenced {
		t.Fatalf("a plain read: %d %+v", res.StatusCode, b)
	}
	for _, q := range []string{"/v1/bindings/user-a?network=*", "/v1/fence?network=*", "/v1/fence", "/v1/fence?network=A"} {
		res, _ = http.Get(hosts.URL + q)
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Errorf("%s: %d", q, res.StatusCode)
		}
	}
}
