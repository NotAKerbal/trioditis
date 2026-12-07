package trustclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/keys"
)

func TestClient(t *testing.T) {
	for _, bad := range []string{"", "ftp://x:1", "http://", "http://x:1/path", "not a url"} {
		if _, err := New(bad); err == nil {
			t.Errorf("%q was taken as the trust service's address", bad)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/bindings/redirect":
			http.Redirect(w, r, "/v1/bindings/alice", http.StatusFound)
		case "/v1/bindings/alice":
			_, _ = w.Write([]byte(`{"userId":"alice","ik":"AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM"}`))
		case "/v1/bindings/other":
			_, _ = w.Write([]byte(`{"userId":"alice","ik":"AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM"}`))
		case "/v1/bindings/nobody":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if b, err := c.Binding(ctx, "alice"); err != nil || b.IK == "" {
		t.Fatalf("a binding: %v", err)
	}
	k, err := c.FetchKeys(ctx, "alice")
	if err != nil || k.Identity.PublicKey == "" || k.AgentAccess.PublicKey != "" || len(k.AgentGrantedPortals) != 0 {
		t.Fatalf("keys: %+v %v", k, err)
	}
	if _, err := c.FetchKeys(ctx, "nobody"); !errors.Is(err, keys.ErrNoIdentityKey) {
		t.Fatalf("an unbound person's keys: %v", err)
	}
	// A redirect isn't followed; a binding for someone else isn't one; anything else is down.
	for _, who := range []string{"redirect", "other", "broken", "bad id!"} {
		err := c.Check(ctx, who)
		if who == "bad id!" {
			if !errors.Is(err, ErrUnbound) {
				t.Errorf("%s: %v", who, err)
			}
		} else if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %v", who, err)
		}
	}
	srv.Close()
	if err := c.Check(ctx, "alice"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a stopped service: %v", err)
	}
}
