package effect

import (
	"net/http"
	"strings"
)

// The site registry: every declared site, with its class, the writers and connection roles it
// may use, and the permit kinds that cover it. A site the registry lacks, or whose declared class
// differs from its entry, is refused; so is one passed to a writer or used on a connection its
// entry doesn't name, and an effect whose permit's kind isn't listed. The census checks both
// ways: every declared site has an entry with the same class, and every entry is declared.
//
// Kinds are the signed command's kinds (internal/command's Kind*). The fixture's sites are the
// test fixture network's (internal/testconnector, built into a binary only with -tags fixture);
// each real network's are added by its slice (3j–3o), with its forks' hooks.

// Entry is one site's registry entry.
type Entry struct {
	Class   Class
	Writers []string
	Roles   []string
	Kinds   []string
	// Changes marks a state-changing login step ("Login transactions at the pins"): one that
	// may leave something at the provider (a session, a device, a registered key or secret, a
	// spent PIN guess). Its ledger entry has this kind and cleanup policy. A login site without
	// it (a dial, an acknowledgment) leaves nothing the provider keeps.
	Changes *Change
}

// Change is a state-changing step's ledger entry: its kind and its cleanup policy (confirmed,
// best-effort, manual, or none for the person's own pasted session).
type Change struct {
	Kind   string
	Policy string
	// Row is the ledger row kind the step's entry belongs to: "" for the login's account row,
	// `device` for a registration after install (3c-2b), its own row and pointer.
	Row string
}

// Writers and roles the fixture uses.
const (
	WriterFixtureFrame = "fixture/frame"
	WriterFixtureQueue = "fixture/queue"
	WriterFixtureDial  = "fixture/dial"
	RoleAccount        = "account"
	RoleLogin          = "login"
	TableFixtureHTTP   = "fixture/http"
	TableHookedHTTP    = "hooked/http"
)

var (
	sendKinds  = []string{"send", "edit"}
	loginKinds = []string{"connect", "loginInput"}
)

var registry = map[string]Entry{
	// The fixture network (internal/testconnector).
	"fixture/dial":       {Class: ClassRead, Writers: []string{WriterFixtureDial}, Roles: []string{RoleAccount}},
	"fixture/login-dial": {Class: ClassLogin, Writers: []string{WriterFixtureDial}, Roles: []string{RoleLogin}, Kinds: []string{"connect"}},
	"fixture/send":       {Class: ClassAct, Writers: []string{WriterFixtureFrame}, Roles: []string{RoleAccount}, Kinds: []string{"send"}},
	"fixture/edit":       {Class: ClassAct, Writers: []string{WriterFixtureFrame}, Roles: []string{RoleAccount}, Kinds: []string{"edit"}},
	"fixture/react":      {Class: ClassAct, Writers: []string{WriterFixtureFrame}, Roles: []string{RoleAccount}, Kinds: []string{"react"}},
	"fixture/redact":     {Class: ClassAct, Writers: []string{WriterFixtureFrame}, Roles: []string{RoleAccount}, Kinds: []string{"redact", "unreact"}},
	"fixture/history":    {Class: ClassAct, Writers: []string{WriterFixtureFrame}, Roles: []string{RoleAccount}, Kinds: []string{"backfill"}},
	"fixture/contacts":   {Class: ClassAct, Writers: []string{WriterFixtureFrame}, Roles: []string{RoleAccount}, Kinds: []string{"contacts"}},
	"fixture/read":       {Class: ClassAmbient, Writers: []string{WriterFixtureQueue}, Roles: []string{RoleAccount}, Kinds: []string{"read"}},
	"fixture/typing":     {Class: ClassAmbient, Writers: []string{WriterFixtureQueue}, Roles: []string{RoleAccount}, Kinds: []string{"typing"}},
	"fixture/presence":   {Class: ClassAmbient, Writers: []string{WriterFixtureQueue}, Roles: []string{RoleAccount}, Kinds: []string{"typing"}},
	"fixture/ping":       {Class: ClassRead, Writers: []string{WriterFixtureQueue}, Roles: []string{RoleAccount}},
	"fixture/redeliver":  {Class: ClassRedelivery, Writers: []string{WriterFixtureFrame}, Roles: []string{RoleAccount}},
	"fixture/upload":     {Class: ClassAct, Writers: []string{TableFixtureHTTP}, Kinds: sendKinds},
	"fixture/login-step": {Class: ClassLogin, Writers: []string{TableFixtureHTTP}, Kinds: loginKinds,
		Changes: &Change{Kind: "fixture-session", Policy: "confirmed"}},
	// The fixture's other login styles (3c-2): pasted cookies whose check registers a client, a
	// key and then a secret registered, and a PIN guess.
	"fixture/login-cookies": {Class: ClassLogin, Writers: []string{TableFixtureHTTP}, Kinds: loginKinds,
		Changes: &Change{Kind: "fixture-client", Policy: "best-effort"}},
	"fixture/login-key": {Class: ClassLogin, Writers: []string{TableFixtureHTTP}, Kinds: loginKinds,
		Changes: &Change{Kind: "fixture-key", Policy: "confirmed"}},
	"fixture/login-secret": {Class: ClassLogin, Writers: []string{TableFixtureHTTP}, Kinds: loginKinds,
		Changes: &Change{Kind: "fixture-secret", Policy: "best-effort"}},
	// The fixture's remote logout (a disconnect's), under the disconnect command's permit (3c-2).
	"fixture/logout": {Class: ClassAct, Writers: []string{TableFixtureHTTP}, Kinds: []string{"disconnect"}},
	"fixture/login-pin": {Class: ClassLogin, Writers: []string{TableFixtureHTTP}, Kinds: loginKinds,
		Changes: &Change{Kind: "fixture-pin", Policy: "manual"}},
	// A registration after install that keeps an id (3c-2b; Meta's encrypted-chat device, 3l):
	// not idempotent, its own ledger row (kind device), under the login's permit only, so a
	// connect (which has none) never registers again.
	"fixture/device-register": {Class: ClassLogin, Writers: []string{TableFixtureHTTP}, Kinds: loginKinds,
		Changes: &Change{Kind: "fixture-device", Policy: "confirmed", Row: "device"}},
	// A granted cleanup's removal and its check (3c-2b), under a loginCleanup permit only.
	"fixture/cleanup": {Class: ClassCleanup, Writers: []string{TableFixtureHTTP}, Kinds: []string{"loginCleanup"}},
	"fixture/check":   {Class: ClassCleanup, Writers: []string{TableFixtureHTTP}, Kinds: []string{"loginCleanup"}},
	// bridgev2's own (third_party/mautrix): the account's install in User.NewLogin.
	"bridgev2/install": {Class: ClassInstall, Kinds: []string{"connect", "loginInput"}},
	// The test module built like a fork (testdata/hooked): its own hook, tested from this
	// package's tests only.
	"hooked/dial":   {Class: ClassRead, Writers: []string{"hooked/dial"}, Roles: []string{RoleAccount}},
	"hooked/stream": {Class: ClassRead, Writers: []string{TableHookedHTTP}},
	"hooked/send":   {Class: ClassAct, Writers: []string{"hooked/queue"}, Roles: []string{RoleAccount}, Kinds: []string{"send"}},
	"hooked/typing": {Class: ClassAmbient, Writers: []string{"hooked/queue"}, Roles: []string{RoleAccount}, Kinds: []string{"typing"}},
	"hooked/ping":   {Class: ClassRead, Writers: []string{"hooked/queue"}, Roles: []string{RoleAccount}},
	"hooked/upload": {Class: ClassAct, Writers: []string{TableHookedHTTP}, Kinds: []string{"send"}},
}

// Route is one line of an HTTP transport's table: a request is classed by its method, its host
// (empty: any, for a provider whose address is configured) and its path (exact, or a prefix
// ending in "/"). A request no line matches is refused.
type Route struct {
	Method string
	Host   string
	Path   string
	Site   string
}

var tables = map[string][]Route{
	TableFixtureHTTP: {
		{Method: http.MethodPost, Path: "/upload", Site: "fixture/upload"},
		{Method: http.MethodPost, Path: "/login/username", Site: "fixture/login-step"},
		{Method: http.MethodPost, Path: "/login/cookies", Site: "fixture/login-cookies"},
		{Method: http.MethodPost, Path: "/login/key", Site: "fixture/login-key"},
		{Method: http.MethodPost, Path: "/login/secret", Site: "fixture/login-secret"},
		{Method: http.MethodPost, Path: "/login/pin", Site: "fixture/login-pin"},
		{Method: http.MethodPost, Path: "/logout", Site: "fixture/logout"},
		{Method: http.MethodPost, Path: "/device", Site: "fixture/device-register"},
		{Method: http.MethodPost, Path: "/cleanup", Site: "fixture/cleanup"},
		{Method: http.MethodPost, Path: "/check", Site: "fixture/check"},
	},
	TableHookedHTTP: {
		{Method: http.MethodGet, Path: "/stream", Site: "hooked/stream"},
		{Method: http.MethodPost, Path: "/upload", Site: "hooked/upload"},
	},
}

// Lookup is a site's registry entry.
func Lookup(name string) (Entry, bool) {
	e, ok := registry[name]
	return e, ok
}

// Registered lists every registry entry's name (the census's other direction).
func Registered() map[string]Class {
	out := make(map[string]Class, len(registry))
	for name, e := range registry {
		out[name] = e.Class
	}
	return out
}

// TableSites is every site a transport's table names, with its class: a table's lines are where
// those sites are declared (the census's registry check).
func TableSites() map[string]Class {
	out := map[string]Class{}
	for _, routes := range tables {
		for _, r := range routes {
			out[r.Site] = registry[r.Site].Class
		}
	}
	return out
}

// classify finds a request's site in a transport's table.
func classify(table string, req *http.Request) (Site, bool) {
	for _, r := range tables[table] {
		if r.Method != req.Method || (r.Host != "" && r.Host != req.URL.Host) {
			continue
		}
		path := req.URL.Path
		if path == r.Path || (strings.HasSuffix(r.Path, "/") && strings.HasPrefix(path, r.Path)) {
			e, ok := registry[r.Site]
			if !ok {
				return Site{}, false
			}
			return Site{name: r.Site, class: e.Class}, true
		}
	}
	return Site{}, false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
