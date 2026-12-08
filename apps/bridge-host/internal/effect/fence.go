package effect

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// The fence lease (gap 21). A fence is, per scope (the host, and each account), a set of live
// leases and a state: open, closing or fenced, behind one mutex held only to change them, never
// across I/O. There is no reader-writer lock: Go's RWMutex makes a second reader wait behind a
// waiting writer, so a gate reached under another (a gated transport under a gated dial) would
// deadlock against a fence. A check or a dial takes a lease only while every scope it is in is
// open, and is refused at once, never queued, while one is closing or fenced.
//
// A fence enters closing, waits at most DrainLimit for its live leases, then revokes the rest:
// it cancels each one's context, closes what the lease was given (a dial's raw connection, a
// write's connection, an HTTP request's cancel), and closes the connections registered with the
// scope. A revoked lease refuses everything after it. An operation still running AckLimit after
// its revocation leaves its scope stuck: fenced until the process is replaced (`bridge-fence
// recover`, 3d). So a fence lands within DrainLimit + AckLimit (12 s), whatever a provider does.

// State is a scope's fence state.
type State uint8

const (
	Open State = iota
	Closing
	Fenced
)

func (s State) String() string {
	switch s {
	case Open:
		return "open"
	case Closing:
		return "closing"
	default:
		return "fenced"
	}
}

// HostScope is the scope every lease is in: the whole host.
const HostScope = "host"

// AccountScope is an account's own scope (an install's freeze, a later sub-slice).
func AccountScope(loginID string) string { return "account:" + loginID }

type scope struct {
	key    string
	state  State
	leases map[*Lease]struct{}
	conns  map[io.Closer]struct{}
	stuck  bool
}

// Fence holds every scope's state, leases and registered connections.
type Fence struct {
	mu     sync.Mutex
	scopes map[string]*scope
	// changed is closed and replaced whenever a lease ends, so a closing fence can wait on it.
	changed chan struct{}
	// OnRevoke, if set, is told of each lease a fence revokes (the gate logs it; a send's own
	// outcome is decided by its crossing record).
	OnRevoke func(site Site)
}

// NewFence makes a fence with every scope open.
func NewFence() *Fence {
	return &Fence{scopes: make(map[string]*scope), changed: make(chan struct{})}
}

func (f *Fence) scope(key string) *scope {
	s := f.scopes[key]
	if s == nil {
		s = &scope{key: key, leases: make(map[*Lease]struct{}), conns: make(map[io.Closer]struct{})}
		f.scopes[key] = s
	}
	return s
}

// State is a scope's state; Stuck says it can't be lifted in this process.
func (f *Fence) State(key string) (state State, stuck bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.scope(key)
	return s.state, s.stuck
}

// Lease is one gated operation's hold on the fence: a write, a request to its response
// headers, a dial through its handshake. It ends by End, or for a dial by Register, which
// registers the connection with the fence in the same step.
type Lease struct {
	fence  *Fence
	scopes []*scope
	site   Site
	// parent is set on a joined handle: a gate reached under a live lease runs every check but
	// takes no second lease.
	parent *Lease
	// permit is what the lease was taken under (nil for a read's): a cleanup joins only its own
	// lease (3c-2b).
	permit *Permit

	mu      sync.Mutex
	ended   bool
	revoked bool
	cancel  context.CancelFunc
	// keepCtx leaves the lease's context alive after End: a request's body is read after its
	// headers, so the gated transport cancels it when the body is closed instead.
	keepCtx bool
	closers []io.Closer
}

// acquire takes a lease in every scope keys names, if all are open.
func (f *Fence) acquire(keys []string, site Site) (*Lease, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	scopes := make([]*scope, 0, len(keys))
	for _, key := range keys {
		s := f.scope(key)
		if s.state != Open {
			return nil, false
		}
		scopes = append(scopes, s)
	}
	l := &Lease{fence: f, scopes: scopes, site: site}
	for _, s := range scopes {
		s.leases[l] = struct{}{}
	}
	return l, true
}

// open says whether every scope of l is still open (for a joined check).
func (l *Lease) open() bool {
	l.fence.mu.Lock()
	defer l.fence.mu.Unlock()
	for _, s := range l.scopes {
		if s.state != Open {
			return false
		}
	}
	return true
}

func (l *Lease) root() *Lease {
	if l.parent != nil {
		return l.parent
	}
	return l
}

// Live says the lease has neither ended nor been revoked.
func (l *Lease) Live() bool {
	r := l.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.ended && !r.revoked
}

// Revoked says a fence revoked the lease.
func (l *Lease) Revoked() bool {
	r := l.root()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.revoked
}

// Give hands the lease something to close if it is revoked: a dial's raw connection before its
// handshake, the connection a write is on, a request's cancel. Given to a revoked lease, it is
// closed at once.
func (l *Lease) Give(c io.Closer) {
	if c == nil {
		return
	}
	r := l.root()
	r.mu.Lock()
	if r.revoked {
		r.mu.Unlock()
		_ = c.Close()
		return
	}
	r.closers = append(r.closers, c)
	r.mu.Unlock()
}

// End ends the lease. A joined handle's End does nothing: the lease it joined ends it.
func (l *Lease) End() {
	if l.parent != nil {
		return
	}
	l.mu.Lock()
	if l.ended {
		l.mu.Unlock()
		return
	}
	l.ended = true
	l.closers = nil
	cancel, keep := l.cancel, l.keepCtx
	l.mu.Unlock()
	l.fence.release(l)
	if cancel != nil && !keep {
		cancel()
	}
}

// Register ends a dial's lease and registers its connection with the fence in the same step, so
// a fence that starts after the dial finds it and closes it. A revoked lease, or a scope no
// longer open, closes the connection instead and refuses.
func (l *Lease) Register(c io.Closer) error {
	if l.parent != nil {
		return errors.New("effect: a joined lease can't register a connection")
	}
	f := l.fence
	f.mu.Lock()
	l.mu.Lock()
	refused := l.revoked || l.ended
	if !refused {
		for _, s := range l.scopes {
			if s.state != Open {
				refused = true
			}
		}
	}
	wasEnded := l.ended
	l.ended = true
	l.closers = nil
	revoked := l.revoked
	cancel := l.cancel
	l.mu.Unlock()
	if cancel != nil {
		// The handshake is over: its context goes (never the connection's own lifetime).
		defer cancel()
	}
	if !refused {
		for _, s := range l.scopes {
			s.conns[c] = struct{}{}
		}
	}
	if !wasEnded {
		for _, s := range l.scopes {
			delete(s.leases, l)
		}
		f.signal()
	}
	f.mu.Unlock()
	if refused {
		_ = c.Close()
		if revoked {
			return ErrRevoked
		}
		return refuse(l.site, CodeFenced)
	}
	return nil
}

// Unregister forgets a registered connection (the library closed it itself).
func (f *Fence) Unregister(c io.Closer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.scopes {
		delete(s.conns, c)
	}
}

// signal wakes a waiting fence. The caller holds f.mu.
func (f *Fence) signal() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *Fence) release(l *Lease) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range l.scopes {
		delete(s.leases, l)
	}
	f.signal()
}

// revoke cuts a lease off: its context is cancelled and what it was given is closed. It
// returns false if the lease had already ended.
func (l *Lease) revoke() bool {
	l.mu.Lock()
	if l.ended || l.revoked {
		l.mu.Unlock()
		return false
	}
	l.revoked = true
	closers, cancel := l.closers, l.cancel
	l.closers = nil
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, c := range closers {
		_ = c.Close()
	}
	return true
}

// Result is how a fence landed.
type Result struct {
	Drained int
	Revoked int
	// Stuck is set when a revoked operation was still running AckLimit after its revocation:
	// the scope stays fenced until the process is replaced.
	Stuck bool
	Took  time.Duration
}

// Start fences a scope and returns once it has landed: closing at once (every new check and
// dial in it refused), then at most DrainLimit for live leases, then revocation, then at most
// AckLimit for the revoked operations to end; registered connections are closed and the scope
// is fenced. Fencing the host scope fences every lease. Starting a scope that isn't open
// returns at once.
func (f *Fence) Start(key string) Result {
	return f.start(key, DrainLimit, AckLimit)
}

// StartNow fences a scope without waiting for its leases (a host lease lost: cancel, close,
// revoke at once), still giving revoked operations AckLimit to end.
func (f *Fence) StartNow(key string) Result {
	return f.start(key, 0, AckLimit)
}

func (f *Fence) start(key string, drain, ack time.Duration) Result {
	began := time.Now()
	f.mu.Lock()
	s := f.scope(key)
	if s.state != Open {
		f.mu.Unlock()
		return Result{Stuck: s.stuck}
	}
	s.state = Closing
	initial := len(s.leases)
	f.mu.Unlock()

	// Drain: wait for the scope's live leases to end, at most drain.
	deadline := time.NewTimer(drain)
	defer deadline.Stop()
	for {
		f.mu.Lock()
		remaining := len(s.leases)
		changed := f.changed
		f.mu.Unlock()
		if remaining == 0 {
			break
		}
		select {
		case <-changed:
			continue
		case <-deadline.C:
		}
		break
	}

	// Revoke what is left.
	f.mu.Lock()
	var left []*Lease
	for l := range s.leases {
		left = append(left, l)
	}
	f.mu.Unlock()
	res := Result{Drained: initial - len(left)}
	var revoked []*Lease
	for _, l := range left {
		if l.revoke() {
			revoked = append(revoked, l)
			if f.OnRevoke != nil {
				f.OnRevoke(l.site)
			}
		}
	}
	res.Revoked = len(revoked)

	// The revoked operations have AckLimit to end.
	if len(revoked) > 0 {
		ackDeadline := time.NewTimer(ack)
		defer ackDeadline.Stop()
	wait:
		for {
			f.mu.Lock()
			pending := 0
			for _, l := range revoked {
				if _, live := s.leases[l]; live {
					pending++
				}
			}
			changed := f.changed
			f.mu.Unlock()
			if pending == 0 {
				break
			}
			select {
			case <-changed:
			case <-ackDeadline.C:
				res.Stuck = true
				break wait
			}
		}
	}

	f.mu.Lock()
	conns := make(map[io.Closer]struct{}, len(s.conns))
	for c := range s.conns {
		conns[c] = struct{}{}
	}
	// A connection is registered in each of its scopes; a fence of the host closes every
	// account's too.
	for _, other := range f.scopes {
		if key == HostScope || other == s {
			for c := range other.conns {
				conns[c] = struct{}{}
			}
			clear(other.conns)
		} else {
			for c := range conns {
				delete(other.conns, c)
			}
		}
	}
	s.state = Fenced
	if res.Stuck {
		s.stuck = true
	}
	f.mu.Unlock()
	for c := range conns {
		_ = c.Close()
	}
	res.Took = time.Since(began)
	return res
}

// Reset opens every scope and forgets every lease and connection: a new host in a process
// whose previous one stopped (tests; a server runs one host per process).
func (f *Fence) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scopes = make(map[string]*scope)
	f.signal()
}

// ErrStuck is a fence lift refused: an operation never acknowledged its revocation, so only
// replacing the process (`bridge-fence recover`, 3d) lifts it.
var ErrStuck = errors.New("effect: the scope is stuck fenced until the process is replaced")

// Lift opens a fenced scope again, unless it is stuck.
func (f *Fence) Lift(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.scope(key)
	if s.stuck {
		return ErrStuck
	}
	if s.state == Fenced {
		s.state = Open
	}
	return nil
}
