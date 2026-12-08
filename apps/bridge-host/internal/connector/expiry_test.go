package connector

import (
	"testing"
	"time"
)

func TestGrantExpired(t *testing.T) {
	exp := int64(1_700_000_060)
	at := time.Unix(exp, 0)
	for _, c := range []struct {
		now  time.Time
		want bool
	}{
		{at.Add(-time.Second), false},
		{at.Add(-time.Nanosecond), false},
		{at, true},
		{at.Add(time.Nanosecond), true},
		{at.Add(900 * time.Millisecond), true},
	} {
		if got := grantExpired(c.now, exp); got != c.want {
			t.Errorf("at exp%+v: expired %v, want %v", c.now.Sub(at), got, c.want)
		}
	}
}
