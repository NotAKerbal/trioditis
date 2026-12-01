package networks

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFixtureQueue(t *testing.T) {
	type sent struct{ id, text string }
	collect := func(got *[]sent) func(id, text string) error {
		return func(id, text string) error {
			*got = append(*got, sent{id, text})
			return nil
		}
	}
	write := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("delivers each queued line once, then empties the queue", func(t *testing.T) {
		q := fixtureQueue{dir: t.TempDir()}
		write(t, filepath.Join(q.dir, "queue"), "marker one\n\n  marker two  \n")
		var got []sent
		n, err := q.take(1, collect(&got))
		if err != nil || n != 2 {
			t.Fatalf("take = %d, %v", n, err)
		}
		if !slices.Equal(got, []sent{{fixtureMessageID("marker one"), "marker one"}, {fixtureMessageID("marker two"), "marker two"}}) {
			t.Fatalf("delivered %v", got)
		}
		for _, name := range []string{"queue", "queue.taking"} {
			if _, err := os.Stat(filepath.Join(q.dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s left behind", name)
			}
		}
		if n, _ := q.take(1, collect(&got)); n != 0 {
			t.Errorf("delivered again: %d", n)
		}
	})

	t.Run("waits while off or with no login", func(t *testing.T) {
		q := fixtureQueue{dir: t.TempDir()}
		write(t, filepath.Join(q.dir, "queue"), "held\n")
		var got []sent
		if n, err := q.take(0, collect(&got)); n != 0 || err != nil {
			t.Fatalf("with no login: %d, %v", n, err)
		}
		write(t, filepath.Join(q.dir, "off"), "")
		if n, err := q.take(1, collect(&got)); n != 0 || err != nil {
			t.Fatalf("off: %d, %v", n, err)
		}
		if _, err := os.Stat(filepath.Join(q.dir, "queue")); err != nil {
			t.Fatalf("the queue went while it waited: %v", err)
		}
		if err := os.Remove(filepath.Join(q.dir, "off")); err != nil {
			t.Fatal(err)
		}
		if n, err := q.take(1, collect(&got)); n != 1 || err != nil || got[0].text != "held" {
			t.Fatalf("on again: %d, %v, %v", n, err, got)
		}
	})

	t.Run("a failed round keeps what it took, with the same IDs next time, and new lines wait", func(t *testing.T) {
		q := fixtureQueue{dir: t.TempDir()}
		write(t, filepath.Join(q.dir, "queue"), "a\nb\n")
		var got []sent
		calls := 0
		_, err := q.take(1, func(id, text string) error {
			calls++
			if calls == 2 {
				return errors.New("bridge busy")
			}
			got = append(got, sent{id, text})
			return nil
		})
		if err == nil {
			t.Fatal("the failure wasn't reported")
		}
		write(t, filepath.Join(q.dir, "queue"), "c\n")
		got = nil
		if n, err := q.take(1, collect(&got)); n != 2 || err != nil {
			t.Fatalf("retry: %d, %v", n, err)
		}
		if !slices.Equal(got, []sent{{fixtureMessageID("a"), "a"}, {fixtureMessageID("b"), "b"}}) {
			t.Fatalf("retry delivered %v", got)
		}
		got = nil
		if n, err := q.take(1, collect(&got)); n != 1 || err != nil || got[0].text != "c" {
			t.Fatalf("next round: %d, %v, %v", n, err, got)
		}
	})
}
