package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// The record the checks read (Dir/state.json) only ever moves forward, one whole snapshot at a
// time, however many recorders run at once: every read of it parses, no read has fewer records than
// an earlier one, and the last has them all (review repair: an older snapshot renamed last, or two
// writes interleaved in the temp file, would have shown a check an empty or stale record).
func TestTheRecordFilePublishesInOrder(t *testing.T) {
	dir := t.TempDir()
	p := New(dir)
	const writers, each = 32, 40
	stop := make(chan struct{})
	var bad atomic.Value
	var wg sync.WaitGroup
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		seen := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			data, err := os.ReadFile(filepath.Join(dir, "state.json"))
			if os.IsNotExist(err) {
				continue
			}
			var records []Record
			if err != nil || json.Unmarshal(data, &records) != nil {
				bad.Store("a read of the record didn't parse")
				return
			}
			if len(records) < seen {
				bad.Store("a read of the record went back")
				return
			}
			seen = len(records)
		}
	}()
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				p.record(Record{Type: "ping", Session: "s", ID: string(rune('a'+w%26)) + string(rune('a'+i%26))})
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-readerDone
	if v := bad.Load(); v != nil {
		t.Fatal(v)
	}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records []Record
	if err = json.Unmarshal(data, &records); err != nil || len(records) != writers*each {
		t.Fatalf("the last record has %d of %d (%v)", len(records), writers*each, err)
	}
}
