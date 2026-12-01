package networks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The test fixture's marker queue (fixture.go, built in with -tags fixture; this part is plain
// Go, so its tests run in every build). A test appends marker lines to <dir>/queue, and the
// fixture delivers each one, as a message from the fixture's contact, to every login, through
// the normal path: bridgev2, the sealed journal, the gateway and Convex. <dir>/off stops it
// delivering. <dir> is BRIDGE_FIXTURE_DIR (in the bundle, deploy/runtime/fixture mounted at
// /fixture, outside every volume, so a backup or restore neither loses a queued marker nor brings
// one back), else fixture/ in the bridge host's data directory.
//
// A round takes the queue by renaming it to queue.taking, so a line appended meanwhile goes to
// a new queue for the next round, and removes queue.taking once every line is delivered to every
// login. A round cut off delivers the same lines again with the same message IDs (from each
// line's text), which bridgev2 already has. With no login yet, the queue waits.
type fixtureQueue struct{ dir string }

func fixtureDir() string {
	if dir := os.Getenv("BRIDGE_FIXTURE_DIR"); dir != "" {
		return dir
	}
	data := os.Getenv("BRIDGE_DATA_DIR")
	if data == "" {
		data = ".data/bridge-host"
	}
	return filepath.Join(data, "fixture")
}

// fixtureMessageID is a marker's message ID: the same for the same text.
func fixtureMessageID(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "fixture-" + hex.EncodeToString(sum[:12])
}

// take delivers what's queued, through deliver (each marker's message ID and text), unless
// delivery is off or there are no logins. It returns how many markers were delivered.
func (q fixtureQueue) take(logins int, deliver func(id, text string) error) (int, error) {
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		return 0, err
	}
	if _, err := os.Stat(filepath.Join(q.dir, "off")); err == nil || logins == 0 {
		return 0, nil
	}
	taking := filepath.Join(q.dir, "queue.taking")
	if _, err := os.Stat(taking); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(filepath.Join(q.dir, "queue"), taking); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return 0, nil
			}
			return 0, err
		}
	}
	data, err := os.ReadFile(taking)
	if err != nil {
		return 0, err
	}
	delivered := 0
	for _, line := range strings.Split(string(data), "\n") {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		// Switched off partway: what's left stays for when it's on again.
		if _, err := os.Stat(filepath.Join(q.dir, "off")); err == nil {
			return delivered, nil
		}
		if err := deliver(fixtureMessageID(text), text); err != nil {
			return delivered, err
		}
		delivered++
	}
	return delivered, os.Remove(taking)
}
