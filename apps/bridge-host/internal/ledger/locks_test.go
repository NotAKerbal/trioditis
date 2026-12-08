package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// One lock order: the account first, then each key once, in ascending bytewise order of the
// network, a zero byte and the key's 32 bytes, whatever order the operation names them in.
func TestOneLockOrder(t *testing.T) {
	a, b, c := digest("a"), digest("b"), digest("c")
	names := Names(AccountLock("x", "acct"), "x", []string{c, a, b, a, ""})
	if len(names) != 4 || names[0] != AccountLock("x", "acct") {
		t.Fatalf("names: %q", names)
	}
	keys := names[1:]
	if !slices.IsSortedFunc(keys, strings.Compare) {
		t.Fatalf("keys out of order: %q", keys)
	}
	// Bytewise over the digest's bytes, not its hex: the same order here (lowercase hex keeps
	// it), and a key's name carries its network.
	for _, k := range keys {
		if !strings.HasPrefix(k, "key\x00x\x00") || len(k) != len("key\x00x\x00")+32 {
			t.Fatalf("a key lock's name: %q", k)
		}
	}
	if fmt.Sprint(Names("", "x", []string{b, a})) != fmt.Sprint(Names("", "x", []string{a, b})) {
		t.Fatal("two orders of the same keys name different locks")
	}
}

// Two operations naming the same two keys in opposite orders (an X row's session and key, say)
// never wait on each other in a cycle, however they interleave (run with -race).
func TestOppositeOrdersNeverDeadlock(t *testing.T) {
	var l Locks
	var order sync.Mutex
	var seen [][]string
	l.order = func(names []string) {
		order.Lock()
		seen = append(seen, names)
		order.Unlock()
	}
	k1, k2 := digest("session"), digest("key")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		keys := []string{k1, k2}
		if i%2 == 1 {
			keys = []string{k2, k1}
		}
		account := ""
		if i%3 == 0 {
			account = AccountLock("x", "acct")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				release, err := l.Acquire(ctx, account, "x", keys)
				if err != nil {
					t.Errorf("acquire: %v", err)
					return
				}
				release()
				release() // a second release does nothing
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatal("deadlocked")
	}
	for _, names := range seen {
		keys := names
		if len(keys) > 0 && strings.HasPrefix(keys[0], "account\x00") {
			keys = keys[1:]
		}
		if !slices.IsSortedFunc(keys, strings.Compare) {
			t.Fatalf("an acquisition out of order: %q", names)
		}
	}
}

// A waiter gives up when its context ends, holding nothing.
func TestAWaiterHoldsNothingWhenItGivesUp(t *testing.T) {
	var l Locks
	k := digest("k")
	release, err := l.Acquire(context.Background(), AccountLock("x", "a"), "x", []string{k})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// Wants another account's lock (free) and the same key (held): gives up, releasing the first.
	if _, err = l.Acquire(ctx, AccountLock("x", "b"), "x", []string{k}); err == nil {
		t.Fatal("acquired a held key")
	}
	other, err := l.Acquire(context.Background(), AccountLock("x", "b"), "x", nil)
	if err != nil {
		t.Fatal("a gave-up waiter kept the account lock")
	}
	other()
	release()
}
