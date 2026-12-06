package memtrim

import (
	"testing"
	"time"
)

func TestInterval(t *testing.T) {
	cases := []struct {
		env    string
		want   time.Duration
		wantOn bool
	}{
		{env: "", want: 10 * time.Minute, wantOn: true},
		{env: "30", want: 30 * time.Second, wantOn: true},
		{env: "0", want: 0, wantOn: false},
		{env: "-5", want: 0, wantOn: false},
		{env: "junk", want: 10 * time.Minute, wantOn: true},
	}
	for _, c := range cases {
		t.Setenv("CERAA_GO_TRIM_SECS", c.env)
		got, on := interval()
		if got != c.want || on != c.wantOn {
			t.Errorf("CERAA_GO_TRIM_SECS=%q: got (%v, %v), want (%v, %v)", c.env, got, on, c.want, c.wantOn)
		}
	}
}

func TestLoopDisabledReturns(t *testing.T) {
	t.Setenv("CERAA_GO_TRIM_SECS", "0")
	// Disabled must not start a goroutine that later trims; returning is
	// enough to observe here, the interval test covers the decision.
	Loop(time.Second)
}
