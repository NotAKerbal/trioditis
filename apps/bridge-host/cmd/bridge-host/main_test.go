package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/host"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/networks"
)

// TestMain lets a test run this binary's main in a child process: the test binary re-runs
// itself with TRIODITIS_TEST_RUN_MAIN set and the command's arguments.
func TestMain(m *testing.M) {
	if os.Getenv("TRIODITIS_TEST_RUN_MAIN") == "1" {
		os.Args = append([]string{"bridge-host"}, strings.Fields(os.Getenv("TRIODITIS_TEST_ARGS"))...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A prompt gives up when its context ends, even with its input still open and silent.
func TestPromptReturnsWhenCancelledWithInputOpen(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	lines := newLineReader(r)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := lines.next(ctx)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the prompt kept waiting for input after its context ended")
	}
}

// Ctrl+C or SIGTERM at a login prompt, with stdin open, ends the process promptly, and
// through the normal shutdown: the host is stopped, and a login that didn't finish fails
// the process.
func TestLoginPromptExitsOnSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			stdin, held, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			defer held.Close() // the write end stays open: stdin never reaches EOF
			var out bytes.Buffer
			cmd := exec.Command(os.Args[0])
			cmd.Env = childEnv(t)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &syncWriter{buf: &out}, &syncWriter{buf: &out}
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// However the test ends, the child is killed and reaped.
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			defer func() {
				_ = cmd.Process.Kill()
				<-exited
			}()
			deadline := time.Now().Add(20 * time.Second)
			for !strings.Contains(outString(&out), "Server: ") {
				if time.Now().After(deadline) {
					t.Fatalf("no prompt; output:\n%s", outString(&out))
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err = cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-exited:
				exited <- err // for the deferred reap
			case <-time.After(10 * time.Second):
				t.Fatalf("still running 10s after %s at the prompt", sig)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("expected exit status 1, got %v", err)
			}
			if text := outString(&out); !strings.Contains(text, "Bridge host stopped") {
				t.Fatalf("the host wasn't stopped; output:\n%s", text)
			}
		})
	}
}

// childEnv is the child's whole environment: nothing from the shell that could point it at
// a real bridge database, gateway or keys, only what a process needs plus this test's own
// throwaway settings.
func childEnv(t *testing.T) []string {
	env := []string{
		"TRIODITIS_TEST_RUN_MAIN=1",
		// Bluesky's login asks for its server first, before it contacts anything.
		"TRIODITIS_TEST_ARGS=--network bluesky --dev-keys --user isaac login",
		// The database defaults to a file in here.
		"BRIDGE_DATA_DIR=" + t.TempDir(),
		// Nothing listens here: the child can't reach a real gateway.
		"GATEWAY_URL=http://127.0.0.1:1",
		"BRIDGE_HOST_ADDR=127.0.0.1:0",
	}
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "GOCOVERDIR"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

var outLock = make(chan struct{}, 1)

// syncWriter lets the child's stdout and stderr share one buffer the test reads while
// they are written.
type syncWriter struct{ buf *bytes.Buffer }

func (w *syncWriter) Write(p []byte) (int, error) {
	outLock <- struct{}{}
	defer func() { <-outLock }()
	return w.buf.Write(p)
}

func outString(buf *bytes.Buffer) string {
	outLock <- struct{}{}
	defer func() { <-outLock }()
	return buf.String()
}

// A network's own backfill pacing replaces the host's, and only for that network.
func TestNetworkBackfillDelayReachesBridgev2(t *testing.T) {
	if adjust := adjustBridgeConfig(networks.Network{}); adjust != nil {
		t.Error("a network without its own pacing still changes bridgev2's settings")
	}
	cfg := host.BridgeConfig()
	adjustBridgeConfig(networks.Network{BackfillBatchDelay: 5})(cfg)
	if got := cfg.Backfill.Queue.BatchDelay; got != 5 {
		t.Errorf("batch delay: got %d, want 5", got)
	}
	if def := host.BridgeConfig().Backfill.Queue.BatchDelay; def == 5 {
		t.Errorf("the host default is already %d, so this test proves nothing", def)
	}
}

func TestCoreMode(t *testing.T) {
	for name, c := range map[string]struct {
		identity, url string
		devKeys, ok   bool
	}{
		"not core":                    {"", "", true, true},
		"core with a trust URL":       {"core", "http://bridge-trust-hosts:8621", false, true},
		"core with https":             {"core", "https://trust.internal:8621", false, true},
		"core without a trust URL":    {"core", "", false, false},
		"core with --dev-keys":        {"core", "http://bridge-trust-hosts:8621", true, false},
		"core, --dev-keys and no URL": {"core", "", true, false},
		"core with no scheme":         {"core", "bridge-trust-hosts:8621", false, false},
		"core with another scheme":    {"core", "ftp://bridge-trust-hosts:8621", false, false},
		"core with no host":           {"core", "http://", false, false},
		"core with a user":            {"core", "http://u:p@bridge-trust-hosts:8621", false, false},
	} {
		if err := coreMode(c.identity, c.url, c.devKeys); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A host in core mode verifies commands itself with the deployment's trust files (3b): it needs
// their folder, as an absolute path, and one outside core mode has none.
func TestCoreFiles(t *testing.T) {
	for name, c := range map[string]struct {
		url, dir string
		ok       bool
	}{
		"neither":             {"", "", true},
		"both":                {"http://bridge-trust-hosts:8621", "/trust", true},
		"a URL without files": {"http://bridge-trust-hosts:8621", "", false},
		"files without a URL": {"", "/trust", false},
		"a relative folder":   {"http://bridge-trust-hosts:8621", "trust", false},
	} {
		if err := coreFiles(c.url, c.dir); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A host told it's in core mode with --dev-keys refuses to start, even with a trust URL: it
// would seal to keys kept on this machine and check no command against a binding.
func TestCoreModeRefusesDevKeysAtStartup(t *testing.T) {
	for name, extra := range map[string][]string{
		"no trust URL":     {"TRIODITIS_IDENTITY=core"},
		"with a trust URL": {"TRIODITIS_IDENTITY=core", "TRIODITIS_TRUST_URL=http://127.0.0.1:1"},
	} {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(childEnv(t), extra...)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() == 0 {
			t.Errorf("%s: started (%v): %s", name, err, out)
			continue
		}
		if !strings.Contains(string(out), "--dev-keys can't be used") {
			t.Errorf("%s: refused for another reason: %s", name, out)
		}
	}
}
