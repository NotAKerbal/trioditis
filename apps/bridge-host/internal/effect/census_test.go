package effect

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect/census"
)

// The transport census (gap 20) over the fixture network's build: every way out of its
// connector, bridgev2's hooked package and the test module built like a fork has its gate,
// every call to a function that takes a site is listed with a declared site, the registry
// matches the declarations both ways, and every hook the bridge host links is set by Install.
// CENSUS_OBSERVED=<file> writes what the census saw, to classify a change from.
func TestCensus(t *testing.T) {
	cfg, err := census.Load("census.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Registry = map[string]string{}
	for name, class := range Registered() {
		cfg.Registry[name] = class.String()
	}
	cfg.TableSites = map[string]string{}
	for name, class := range TableSites() {
		cfg.TableSites[name] = class.String()
	}
	findings, observed, err := census.Run(filepath.Join("..", ".."), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("CENSUS_OBSERVED"); out != "" {
		data, _ := json.MarshalIndent(observed, "", "  ")
		_ = os.WriteFile(out, data, 0o644)
	}
	for _, f := range findings {
		t.Error(f)
	}
	if len(observed.Calls) == 0 || len(observed.Transports) == 0 {
		t.Fatal("the census saw nothing")
	}
}

// Each negative fixture (testdata/census/<name>, a module of its own) must fail the census with
// the finding its want file names; ok must pass.
func TestCensusNegativeFixtures(t *testing.T) {
	dirs, err := os.ReadDir(filepath.Join("testdata", "census"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		dir := filepath.Join("testdata", "census", d.Name())
		t.Run(d.Name(), func(t *testing.T) {
			cfg, err := census.Load(filepath.Join(dir, "census.json"))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Env = []string{"GOWORK=off", "GOFLAGS=-mod=mod"}
			want, _ := os.ReadFile(filepath.Join(dir, "want"))
			findings, _, err := census.Run(dir, cfg)
			if err != nil {
				t.Fatal(err)
			}
			w := strings.TrimSpace(string(want))
			if w == "" {
				for _, f := range findings {
					t.Error(f)
				}
				return
			}
			for _, f := range findings {
				if strings.Contains(f.String(), w) {
					return
				}
			}
			t.Fatalf("no finding %q among %v", w, findings)
		})
	}
}
