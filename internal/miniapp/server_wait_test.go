package miniapp

import (
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// TestPollWaitClampsInsteadOfOverflowing pins the arithmetic behind the poll's
// wait parameter.
//
// time.Duration is int64 nanoseconds, so ms*time.Millisecond overflows and
// wraps negative well before math.MaxInt: 9223372036855 ms is the first value
// that does. A negative wait made the poll answer an empty 200 immediately
// instead of holding the connection open, which is the bug this guards.
func TestPollWaitClampsInsteadOfOverflowing(t *testing.T) {
	limitMillis := int(maxPollWait / time.Millisecond)
	cases := []struct {
		name string
		ms   int
		want time.Duration
	}{
		{"zero", 0, 0},
		{"one millisecond", 1, time.Millisecond},
		{"one second", 1000, time.Second},
		{"exactly the cap", limitMillis, maxPollWait},
		{"one past the cap", limitMillis + 1, maxPollWait},
		{"overflowing product", 9223372036855, maxPollWait},
		{"max int", math.MaxInt, maxPollWait},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := pollWait(c.ms)
			if got != c.want {
				t.Errorf("pollWait(%d) = %v, want %v", c.ms, got, c.want)
			}
			if got < 0 || got > maxPollWait {
				t.Errorf("pollWait(%d) = %v, outside [0, %v]", c.ms, got, maxPollWait)
			}
		})
	}
}

// A negative request is rejected by handlePoll before this point, but the
// helper is total: it must never produce a negative duration.
func TestPollWaitNeverNegative(t *testing.T) {
	for _, ms := range []int{-1, math.MinInt} {
		if got := pollWait(ms); got < 0 {
			t.Errorf("pollWait(%d) = %v, want a non-negative duration", ms, got)
		}
	}
}

// TestQueryInitDataOnlyOnShellNavigation pins the boundary of the query-string
// credential: it is a 24-hour bearer token, so it is honoured only for the one
// navigation that cannot send a header, and never on an API route where it
// would leak through history, logs and Referer.
func TestQueryInitDataOnlyOnShellNavigation(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	if !server.servesShell(httptest.NewRequest(http.MethodGet, "/", nil)) {
		t.Fatal("the shell navigation should be exempt from authentication")
	}
	if server.servesShell(httptest.NewRequest(http.MethodGet, "/api/sessions", nil)) {
		t.Fatal("an API route should not be exempt")
	}

	initData := initDataFor(t, testToken, testUser, 0)
	apiQuery := httptest.NewRequest(http.MethodGet,
		"/api/sessions?initData="+url.QueryEscape(initData), nil)
	if _, _, err := server.identify(apiQuery); !errors.Is(err, ErrMissingInitData) {
		t.Errorf("identify accepted a query credential on an API route: %v", err)
	}

	shellQuery := httptest.NewRequest(http.MethodGet,
		"/?initData="+url.QueryEscape(initData), nil)
	user, _, err := server.identify(shellQuery)
	if err != nil || user == nil || user.ID != testUser {
		t.Errorf("identify rejected the query credential on the shell navigation: user=%v err=%v", user, err)
	}
}
