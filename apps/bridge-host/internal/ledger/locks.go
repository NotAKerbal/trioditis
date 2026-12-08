package ledger

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
)

// Locks are the host's install and cleanup locks ("One lock order"): at most one account lock,
// (network, login_id), first; then the key locks, each once, in ascending bytewise order of the
// network's name, a zero byte and the key's 32-byte digest. An operation names every lock it
// needs at once and Acquire takes them in that one order, so no two operations wait on each other
// in a cycle (an X row holds a session fingerprint and key entries, so two can need the same
// two keys). The locks are the normal path; the trust store's records hold through crashes, a
// second host process and bugs.
type Locks struct {
	mu    sync.Mutex
	held  map[string]chan struct{}
	order func(names []string) // tests: each acquisition's order
}

// AccountLock names an account's lock.
func AccountLock(network, loginID string) string { return "account\x00" + network + "\x00" + loginID }

// keyLock names a key's lock by its sort key: the network's name, a zero byte and the digest's
// bytes.
func keyLock(network, key string) string {
	b, err := hex.DecodeString(key)
	if err != nil || len(b) != 32 {
		b = []byte(key)
	}
	return "key\x00" + network + "\x00" + string(b)
}

// Names is the locks Acquire takes for an account and keys, in the order it takes them.
func Names(account, network string, keys []string) []string {
	var names []string
	if account != "" {
		names = append(names, account)
	}
	var ks []string
	for _, k := range keys {
		if k == "" {
			continue
		}
		name := keyLock(network, k)
		if !slices.Contains(ks, name) {
			ks = append(ks, name)
		}
	}
	slices.SortFunc(ks, strings.Compare)
	return append(names, ks...)
}

func (l *Locks) ch(name string) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[string]chan struct{}{}
	}
	c, ok := l.held[name]
	if !ok {
		c = make(chan struct{}, 1)
		l.held[name] = c
	}
	return c
}

// Acquire takes the account's lock (if any) and the keys' locks in the one order, waiting until
// ctx ends; it returns the release of all of them, or ctx's error having taken none.
func (l *Locks) Acquire(ctx context.Context, account, network string, keys []string) (func(), error) {
	names := Names(account, network, keys)
	if l.order != nil {
		l.order(names)
	}
	var taken []chan struct{}
	release := func() {
		for i := len(taken) - 1; i >= 0; i-- {
			<-taken[i]
		}
	}
	for _, name := range names {
		c := l.ch(name)
		select {
		case c <- struct{}{}:
			taken = append(taken, c)
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	return func() { once.Do(release) }, nil
}
