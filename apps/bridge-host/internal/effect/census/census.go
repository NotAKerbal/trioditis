// Package census is the transport census (ADR 0016 of the v2 repository, phase 3 slice 3c;
// gap 20): it walks the non-test sources of the packages a network's build links and finds each
// way bytes can leave (an http.Client made, http.DefaultClient or DefaultTransport used, a Do on
// a client, a dial, a write on a connection), and fails unless each is in the census with its
// gate (the gate call that function makes, or the function that builds its client) or a reason
// it never acts for the person. It checks callers, not only writers: every call to a function
// that takes a site (a gate entry point, a shared writer, a library entry point that passes a
// site down) is resolved with go/types and must be listed with the site it passes, and that
// site must be a reference to a package-level site declared with constant arguments, or the
// function's own site parameter passed down, or, in a listed queued writer, the site its queued
// item carries. It checks the site registry both ways, and that every package declaring
// SetEffectGate in the linked modules has its hook set by the gate's package, never with nil.
package census

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Config is a module's census.
type Config struct {
	// Targets are the packages a network's build starts from (go list patterns). Their ways out
	// and site calls are checked, and so are those of every package in their dependency closure
	// that belongs to one of Modules (a helper package imported from a target, a fork's other
	// packages): a way out moved into an imported package is still found.
	Targets []string `json:"targets"`
	// Modules are the module paths analyzed in full where the targets reach them: this module,
	// the vendored forks, the test module.
	Modules []string `json:"modules"`
	// Dependencies are the closure's other modules, each with the reason it needn't be analyzed
	// here. Every non-standard module the targets reach must be in Modules or here (a module
	// neither lists fails), and an entry the closure doesn't reach fails as stale.
	Dependencies []Dependency `json:"dependencies,omitempty"`
	// LinkRoots are the binaries (go list patterns) whose linked packages must have every hook
	// set.
	LinkRoots []string `json:"linkRoots"`
	// Tags are the build tags of the build checked.
	Tags []string `json:"tags,omitempty"`
	// EffectPkg is the gate's package (its Declare, Site and the calls that set every hook).
	EffectPkg string `json:"effectPkg"`
	// Transports are the ways out, each with its gate or a reason.
	Transports []Transport `json:"transports"`
	// Calls are the calls to functions that take a site, with the site each passes.
	Calls []Call `json:"calls"`
	// Carriers are queued writers, which pass the site their queued item carries.
	Carriers []string `json:"carriers,omitempty"`
	// Registry is the site registry: each site's name and class.
	Registry map[string]string `json:"registry,omitempty"`
	// TableSites are the sites transport tables name (declared there, not by a call).
	TableSites map[string]string `json:"-"`
	// Env is added to go list's environment.
	Env []string `json:"-"`
}

// Dependency is a module of the closure the census doesn't analyze, and why.
type Dependency struct {
	Module string `json:"module"`
	Reason string `json:"reason"`
}

// Transport is one way out: the function it is in, its kind (http-client, default-client,
// default-transport, client-do, dial, conn-write), and either the gate the function Via (itself
// by default) calls, or a reason it never acts for the person.
type Transport struct {
	Func   string `json:"func"`
	Kind   string `json:"kind"`
	Gate   string `json:"gate,omitempty"`
	Via    string `json:"via,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Call is one call to a function that takes a site, and the site it passes.
type Call struct {
	Caller string `json:"caller"`
	Callee string `json:"callee"`
	Site   string `json:"site"`
}

// Finding is one thing the census fails on.
type Finding struct {
	Rule  string `json:"rule"`
	Where string `json:"where"`
	What  string `json:"what"`
}

func (f Finding) String() string { return f.Rule + " at " + f.Where + ": " + f.What }

// Observed is what the census saw, to write a new census from (classifying each by hand).
type Observed struct {
	Transports []Transport       `json:"transports"`
	Calls      []Call            `json:"calls"`
	Sites      map[string]string `json:"sites"`
}

type listed struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	Export     string
	Standard   bool
	DepOnly    bool
	Module     *struct{ Path string }
	Error      *struct{ Err string }
}

func goList(dir string, env, tags []string, patterns ...string) ([]*listed, error) {
	args := []string{"list", "-e", "-export", "-deps", "-json"}
	if len(tags) > 0 {
		args = append(args, "-tags", strings.Join(tags, ","))
	}
	cmd := exec.Command("go", append(args, patterns...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, stderr.String())
	}
	var pkgs []*listed
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listed
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		if p.Error != nil {
			return nil, fmt.Errorf("go list: %s: %s", p.ImportPath, p.Error.Err)
		}
		pkgs = append(pkgs, &p)
	}
	return pkgs, nil
}

type analysis struct {
	cfg      Config
	fset     *token.FileSet
	pkgs     map[string]*listed
	typed    map[string]*typedPkg
	imp      types.Importer
	findings []Finding
	observed Observed
	// sites is every package-level site variable, by its object.
	sites map[types.Object]string
	// classes is each declared site's class.
	classes map[string]string
}

type typedPkg struct {
	pkg   *types.Package
	info  *types.Info
	files []*ast.File
}

var classByValue = map[int64]string{1: "read", 2: "ambient", 3: "act", 4: "login", 5: "install", 6: "cleanup", 7: "redelivery"}

// Run takes the census of the module in dir.
func Run(dir string, cfg Config) ([]Finding, *Observed, error) {
	targets, err := goList(dir, cfg.Env, cfg.Tags, cfg.Targets...)
	if err != nil {
		return nil, nil, err
	}
	a := &analysis{cfg: cfg, fset: token.NewFileSet(), pkgs: map[string]*listed{}, typed: map[string]*typedPkg{},
		sites: map[types.Object]string{}, classes: map[string]string{}, observed: Observed{Sites: map[string]string{}}}
	// The packages analyzed: the targets, and every package of the closure in Modules. Every
	// other non-standard module of the closure must be listed as a Dependency.
	var targetPaths []string
	reached := map[string]bool{}
	for _, p := range targets {
		a.pkgs[p.ImportPath] = p
		module := ""
		if p.Module != nil {
			module = p.Module.Path
		}
		switch {
		case !p.DepOnly:
			targetPaths = append(targetPaths, p.ImportPath)
		case p.Standard || p.ImportPath == cfg.EffectPkg:
		case contains(cfg.Modules, module):
			targetPaths = append(targetPaths, p.ImportPath)
		default:
			reached[module] = true
		}
	}
	listedDeps := map[string]bool{}
	for _, d := range cfg.Dependencies {
		listedDeps[d.Module] = true
		if d.Reason == "" {
			a.find("dependency", d.Module, "listed with no reason")
		}
		if !reached[d.Module] {
			a.find("stale", d.Module, "the census lists a dependency the targets don't reach")
		}
	}
	var unlisted []string
	for module := range reached {
		if !listedDeps[module] {
			unlisted = append(unlisted, module)
		}
	}
	sort.Strings(unlisted)
	for _, module := range unlisted {
		a.find("dependency", module, "a module the targets reach that the census neither analyzes nor lists")
	}
	effects, err := goList(dir, cfg.Env, cfg.Tags, cfg.EffectPkg)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range effects {
		if _, ok := a.pkgs[p.ImportPath]; !ok {
			a.pkgs[p.ImportPath] = p
		}
	}
	a.imp = importer.ForCompiler(a.fset, "gc", func(path string) (io.ReadCloser, error) {
		p := a.pkgs[path]
		if p == nil || p.Export == "" {
			return nil, fmt.Errorf("census: no export data for %s", path)
		}
		return os.Open(p.Export)
	})
	sort.Strings(targetPaths)
	analyzed := append([]string{}, targetPaths...)
	if !contains(analyzed, cfg.EffectPkg) {
		analyzed = append(analyzed, cfg.EffectPkg)
	}
	for _, path := range analyzed {
		if err := a.check(path); err != nil {
			return nil, nil, err
		}
	}
	// Sites first (every package), then the rules.
	for _, path := range analyzed {
		a.collectSites(path)
	}
	for _, path := range targetPaths {
		if path == cfg.EffectPkg {
			continue
		}
		a.transports(path)
		a.calls(path)
	}
	a.registry()
	if len(cfg.LinkRoots) > 0 {
		if err := a.hooks(dir); err != nil {
			return nil, nil, err
		}
	}
	a.stale()
	sort.Slice(a.findings, func(i, j int) bool { return a.findings[i].String() < a.findings[j].String() })
	return a.findings, &a.observed, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (a *analysis) find(rule, where, format string, args ...any) {
	a.findings = append(a.findings, Finding{Rule: rule, Where: where, What: fmt.Sprintf(format, args...)})
}

func (a *analysis) check(path string) error {
	p := a.pkgs[path]
	if p == nil {
		return fmt.Errorf("census: %s isn't listed", path)
	}
	var files []*ast.File
	for _, name := range p.GoFiles {
		f, err := parser.ParseFile(a.fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files = append(files, f)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: a.imp, Error: func(error) {}}
	pkg, err := conf.Check(path, a.fset, files, info)
	if err != nil {
		return fmt.Errorf("census: type-checking %s: %w", path, err)
	}
	a.typed[path] = &typedPkg{pkg: pkg, info: info, files: files}
	return nil
}

// calleeOf resolves a call's function, if it is a named function or method.
func calleeOf(info *types.Info, call *ast.CallExpr) *types.Func {
	switch fn := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		f, _ := info.Uses[fn].(*types.Func)
		return f
	case *ast.SelectorExpr:
		if sel := info.Selections[fn]; sel != nil {
			f, _ := sel.Obj().(*types.Func)
			return f
		}
		f, _ := info.Uses[fn.Sel].(*types.Func)
		return f
	case *ast.IndexExpr:
		if id, ok := fn.X.(*ast.Ident); ok {
			f, _ := info.Uses[id].(*types.Func)
			return f
		}
	}
	return nil
}

// isDeclare is a call of the gate's Declare or a fork's DeclareEffectSite.
func (a *analysis) isDeclare(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	return (fn.Name() == "Declare" && fn.Pkg().Path() == a.cfg.EffectPkg) || fn.Name() == "DeclareEffectSite"
}

// isSiteType is the gate's Site or a fork's EffectSite.
func (a *analysis) isSiteType(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	name := named.Obj().Name()
	return (name == "Site" && named.Obj().Pkg().Path() == a.cfg.EffectPkg) || name == "EffectSite"
}

func funcName(info *types.Info, decl *ast.FuncDecl) string {
	if obj, ok := info.Defs[decl.Name].(*types.Func); ok {
		return obj.FullName()
	}
	return decl.Name.Name
}

// collectSites finds every site declaration: package-level, with constant arguments, or a
// finding.
func (a *analysis) collectSites(path string) {
	tp := a.typed[path]
	atTop := map[*ast.CallExpr]bool{}
	for _, f := range tp.files {
		for _, d := range f.Decls {
			gen, ok := d.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, v := range vs.Values {
					call, ok := ast.Unparen(v).(*ast.CallExpr)
					if !ok || !a.isDeclare(calleeOf(tp.info, call)) || i >= len(vs.Names) {
						continue
					}
					atTop[call] = true
					name, class, ok := a.declared(tp.info, call)
					if !ok {
						a.find("site", path, "a site declared with arguments that aren't constants (%s)", vs.Names[i].Name)
						continue
					}
					a.sites[tp.info.Defs[vs.Names[i]]] = name
					if prev, dup := a.classes[name]; dup && prev != class {
						a.find("site", path, "%s declared twice with different classes", name)
					}
					a.classes[name] = class
					a.observed.Sites[name] = class
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if ok && a.isDeclare(calleeOf(tp.info, call)) && !atTop[call] {
				fn := calleeOf(tp.info, call)
				// The gate's own Declare and the forks' DeclareEffectSite are where sites are made.
				if fn.Pkg() != tp.pkg {
					a.find("site", path, "a site declared at run time, not at package level (%s)", a.fset.Position(call.Pos()))
				}
			}
			return true
		})
	}
}

func (a *analysis) declared(info *types.Info, call *ast.CallExpr) (string, string, bool) {
	if len(call.Args) != 2 {
		return "", "", false
	}
	nameTV, classTV := info.Types[call.Args[0]], info.Types[call.Args[1]]
	if nameTV.Value == nil || classTV.Value == nil || nameTV.Value.Kind() != constant.String {
		return "", "", false
	}
	value, ok := constant.Int64Val(classTV.Value)
	if !ok {
		return "", "", false
	}
	return constant.StringVal(nameTV.Value), classByValue[value], true
}

// enclosing visits each function declaration with the calls in it (function literals count as
// their declaring function's).
func eachFunc(files []*ast.File, visit func(decl *ast.FuncDecl)) {
	for _, f := range files {
		for _, d := range f.Decls {
			if decl, ok := d.(*ast.FuncDecl); ok && decl.Body != nil {
				visit(decl)
			}
		}
	}
}

func (a *analysis) transports(path string) {
	tp := a.typed[path]
	connType := a.netConn()
	eachFunc(tp.files, func(decl *ast.FuncDecl) {
		where := funcName(tp.info, decl)
		seen := map[string]bool{}
		report := func(kind string, node ast.Node, lit *ast.CompositeLit) {
			key := where + " " + kind
			if seen[key] {
				return
			}
			seen[key] = true
			a.observed.Transports = append(a.observed.Transports, Transport{Func: where, Kind: kind})
			entry := a.transportEntry(where, kind)
			if entry == nil {
				a.find("transport", where, "a %s the census doesn't list (%s)", kind, a.fset.Position(node.Pos()))
				return
			}
			if entry.Reason != "" {
				// A package with its own hook leaves only through it.
				if tp.pkg.Scope().Lookup("SetEffectGate") != nil {
					a.find("transport", where, "a hooked package's %s listed with a reason, not its hook", kind)
				}
				return
			}
			via := entry.Via
			if via == "" {
				via = where
			}
			if !a.funcCalls(via, entry.Gate) {
				a.find("transport", where, "a %s whose gate %s isn't called in %s", kind, entry.Gate, via)
			}
			if lit != nil && !a.transportFieldIsGate(tp.info, lit, entry.Gate) {
				a.find("transport", where, "an http.Client whose Transport isn't %s", entry.Gate)
			}
		}
		ast.Inspect(decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if isNamed(tp.info.Types[x].Type, "net/http", "Client") {
					report("http-client", x, x)
				}
			case *ast.SelectorExpr:
				if obj, ok := tp.info.Uses[x.Sel].(*types.Var); ok && obj.Pkg() != nil && obj.Pkg().Path() == "net/http" {
					switch obj.Name() {
					case "DefaultClient":
						report("default-client", x, nil)
					case "DefaultTransport":
						report("default-transport", x, nil)
					}
				}
			case *ast.CallExpr:
				fn := calleeOf(tp.info, x)
				if fn == nil || fn.Pkg() == nil {
					break
				}
				pkg, name := fn.Pkg().Path(), fn.Name()
				recv := ""
				if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
					recv = typeName(sig.Recv().Type())
				}
				switch {
				case pkg == "net/http" && recv == "" && (name == "Get" || name == "Post" || name == "Head" || name == "PostForm"):
					report("default-client", x, nil)
				case pkg == "net/http" && recv == "Client" && (name == "Do" || name == "Get" || name == "Post" || name == "Head" || name == "PostForm"):
					report("client-do", x, nil)
				case pkg == "net/http" && name == "New":
					if isNamed(fn.Type().(*types.Signature).Results().At(0).Type(), "net/http", "Client") {
						report("http-client", x, nil)
					}
				case pkg == "net" && (name == "Dial" || name == "DialTimeout" || name == "DialTCP" || name == "DialUDP" || name == "DialUnix" || name == "DialIP"):
					report("dial", x, nil)
				case pkg == "net" && recv == "Dialer" && (name == "Dial" || name == "DialContext"):
					report("dial", x, nil)
				case pkg == "crypto/tls" && (name == "Dial" || name == "DialWithDialer" || (recv == "Dialer" && (name == "Dial" || name == "DialContext"))):
					report("dial", x, nil)
				case strings.Contains(pkg, "websocket") && name == "Dial":
					report("dial", x, nil)
				case pkg == "google.golang.org/grpc" && (name == "Dial" || name == "DialContext" || name == "NewClient"):
					report("dial", x, nil)
				case (name == "Write" || name == "WriteString" || name == "WriteTo") && recv != "" && connType != nil && implementsConn(fn, connType):
					report("conn-write", x, nil)
				case pkg == "io" && (name == "WriteString" || name == "Copy" || name == "CopyN" || name == "CopyBuffer") && len(x.Args) > 0 &&
					connType != nil && types.Implements(tp.info.Types[x.Args[0]].Type, connType):
					report("conn-write", x, nil)
				}
			}
			return true
		})
	})
}

func typeName(t types.Type) string {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if named, ok := types.Unalias(t).(*types.Named); ok {
		return named.Obj().Name()
	}
	return ""
}

func isNamed(t types.Type, pkg, name string) bool {
	if t == nil {
		return false
	}
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}

// netConn is the net.Conn interface, if net is among the packages.
func (a *analysis) netConn() *types.Interface {
	for _, tp := range a.typed {
		for _, imp := range tp.pkg.Imports() {
			if imp.Path() == "net" {
				if obj := imp.Scope().Lookup("Conn"); obj != nil {
					if iface, ok := obj.Type().Underlying().(*types.Interface); ok {
						return iface
					}
				}
			}
		}
	}
	return nil
}

func implementsConn(fn *types.Func, conn *types.Interface) bool {
	sig := fn.Type().(*types.Signature)
	if sig.Recv() == nil {
		return false
	}
	t := sig.Recv().Type()
	return types.Implements(t, conn) || types.Implements(types.NewPointer(t), conn)
}

func (a *analysis) transportEntry(where, kind string) *Transport {
	for i := range a.cfg.Transports {
		t := &a.cfg.Transports[i]
		if t.Func == where && t.Kind == kind {
			return t
		}
	}
	return nil
}

// funcCalls says whether the function named fullName (in an analyzed package) calls gate.
func (a *analysis) funcCalls(fullName, gate string) bool {
	if gate == "" {
		return false
	}
	found := false
	for _, tp := range a.typed {
		eachFunc(tp.files, func(decl *ast.FuncDecl) {
			if found || funcName(tp.info, decl) != fullName {
				return
			}
			ast.Inspect(decl.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if fn := calleeOf(tp.info, call); fn != nil && fn.FullName() == gate {
						found = true
					}
				}
				return !found
			})
		})
	}
	return found
}

func (a *analysis) transportFieldIsGate(info *types.Info, lit *ast.CompositeLit, gate string) bool {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Transport" {
			call, ok := ast.Unparen(kv.Value).(*ast.CallExpr)
			fn := calleeOf(info, call)
			return ok && fn != nil && fn.FullName() == gate
		}
	}
	return false
}

// calls checks every call to a function that takes a site.
func (a *analysis) calls(path string) {
	tp := a.typed[path]
	eachFunc(tp.files, func(decl *ast.FuncDecl) {
		caller := funcName(tp.info, decl)
		params := map[types.Object]bool{}
		if obj, ok := tp.info.Defs[decl.Name].(*types.Func); ok {
			sig := obj.Type().(*types.Signature)
			for i := 0; i < sig.Params().Len(); i++ {
				if a.isSiteType(sig.Params().At(i).Type()) {
					params[sig.Params().At(i)] = true
				}
			}
		}
		ast.Inspect(decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := calleeOf(tp.info, call)
			if fn == nil || a.isDeclare(fn) {
				return true
			}
			sig, ok := fn.Type().(*types.Signature)
			if !ok {
				return true
			}
			for i := 0; i < sig.Params().Len() && i < len(call.Args); i++ {
				if !a.isSiteType(sig.Params().At(i).Type()) {
					continue
				}
				arg := ast.Unparen(call.Args[i])
				where := fmt.Sprintf("%s (%s)", caller, a.fset.Position(call.Pos()))
				var obj types.Object
				switch x := arg.(type) {
				case *ast.Ident:
					obj = tp.info.Uses[x]
				case *ast.SelectorExpr:
					if sel := tp.info.Selections[x]; sel != nil && sel.Kind() == types.FieldVal {
						if contains(a.cfg.Carriers, caller) {
							continue
						}
						a.find("site", where, "a site from a field outside a listed queued writer")
						continue
					}
					obj = tp.info.Uses[x.Sel]
				}
				if obj == nil {
					a.find("site", where, "a site built at run time passed to %s", fn.FullName())
					continue
				}
				if params[obj] {
					continue // passed down: the callers of this function are checked
				}
				name, declared := a.sites[obj]
				if !declared {
					a.find("site", where, "a site that isn't a package-level declared site passed to %s", fn.FullName())
					continue
				}
				c := Call{Caller: caller, Callee: fn.FullName(), Site: name}
				a.observed.Calls = append(a.observed.Calls, c)
				if !a.callListed(c) {
					a.find("call", where, "%s passes %s to %s, which the census doesn't list", caller, name, fn.FullName())
				}
			}
			return true
		})
	})
}

func (a *analysis) callListed(c Call) bool {
	for _, l := range a.cfg.Calls {
		if l == c {
			return true
		}
	}
	return false
}

// registry checks the registry both ways.
func (a *analysis) registry() {
	if a.cfg.Registry == nil {
		return
	}
	for name, class := range a.classes {
		reg, ok := a.cfg.Registry[name]
		switch {
		case !ok:
			a.find("registry", name, "declared (%s) with no registry entry", class)
		case reg != class:
			a.find("registry", name, "declared %s, registered %s", class, reg)
		}
	}
	for name, class := range a.cfg.TableSites {
		if reg, ok := a.cfg.Registry[name]; !ok || reg != class {
			a.find("registry", name, "a transport table's site (%s) the registry has as %q", class, reg)
		}
	}
	for name := range a.cfg.Registry {
		_, table := a.cfg.TableSites[name]
		if _, ok := a.classes[name]; !ok && !table {
			a.find("registry", name, "registered but declared nowhere")
		}
	}
}

// hooks checks every package of the linked modules that declares SetEffectGate is set by the
// gate's package with something other than nil.
func (a *analysis) hooks(dir string) error {
	linked, err := goList(dir, a.cfg.Env, a.cfg.Tags, a.cfg.LinkRoots...)
	if err != nil {
		return err
	}
	var hooked []string
	for _, p := range linked {
		if p.Standard {
			continue
		}
		for _, name := range p.GoFiles {
			f, err := parser.ParseFile(a.fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "SetEffectGate" {
					hooked = append(hooked, p.ImportPath)
				}
			}
		}
	}
	tp := a.typed[a.cfg.EffectPkg]
	set := map[string]bool{}
	for _, f := range tp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := calleeOf(tp.info, call)
			if fn == nil || fn.Name() != "SetEffectGate" || fn.Pkg() == nil {
				return true
			}
			if len(call.Args) != 1 || tp.info.Types[call.Args[0]].IsNil() {
				a.find("hook", fn.Pkg().Path(), "SetEffectGate called with nil")
				return true
			}
			set[fn.Pkg().Path()] = true
			return true
		})
	}
	sort.Strings(hooked)
	for _, path := range hooked {
		if !set[path] {
			a.find("hook", path, "declares SetEffectGate, which %s never calls", a.cfg.EffectPkg)
		}
	}
	return nil
}

// stale finds census entries nothing matches any more.
func (a *analysis) stale() {
	for _, t := range a.cfg.Transports {
		found := false
		for _, o := range a.observed.Transports {
			if o.Func == t.Func && o.Kind == t.Kind {
				found = true
			}
		}
		if !found {
			a.find("stale", t.Func, "the census lists a %s that isn't there", t.Kind)
		}
	}
	for _, c := range a.cfg.Calls {
		found := false
		for _, o := range a.observed.Calls {
			if o == c {
				found = true
			}
		}
		if !found {
			a.find("stale", c.Caller, "the census lists a call to %s with %s that isn't there", c.Callee, c.Site)
		}
	}
}

// Load reads a census file.
func Load(path string) (Config, error) {
	var cfg Config
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return cfg, dec.Decode(&cfg)
}
