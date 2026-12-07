package sessionstore

import (
	"testing"
	"time"
)

func backdateCacheEntry(t *testing.T, s *fazeStorage, key string, age time.Duration) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.cache[key]
	st.usedAt = time.Now().Add(-age)
	s.cache[key] = st
}

func TestCacheEvictsIdleEntryOnPut(t *testing.T) {
	s := newFazeStorage()
	one := []Message{{Content: "a"}}
	s.cachePut("a", logState{msgs: one, inLog: true})
	s.cachePut("b", logState{msgs: one, inLog: true})
	backdateCacheEntry(t, s, "b", cacheIdleTTL+time.Minute)

	s.cachePut("c", logState{msgs: one, inLog: true})

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.cache["b"]; ok {
		t.Fatal("idle entry b survived the sweep on put")
	}
	if _, ok := s.cache["a"]; !ok {
		t.Fatal("fresh entry a was evicted")
	}
	if _, ok := s.cache["c"]; !ok {
		t.Fatal("just-put entry c is missing")
	}
}

func TestCachedMessagesExpireAfterIdle(t *testing.T) {
	s := newFazeStorage()
	s.cachePut("k", logState{msgs: []Message{{Content: "x"}}, inLog: true, msgSeq: 1})
	backdateCacheEntry(t, s, "k", cacheIdleTTL+time.Minute)

	if got := s.cachedMessages("k", 1); got != nil {
		t.Fatalf("idle-expired entry returned %v, want a miss", got)
	}
	s.mu.Lock()
	_, ok := s.cache["k"]
	s.mu.Unlock()
	if ok {
		t.Fatal("expired entry still cached after the miss")
	}
}

func TestCachedMessagesTouchRefreshesIdleClock(t *testing.T) {
	s := newFazeStorage()
	s.cachePut("k", logState{msgs: []Message{{Content: "x"}}, inLog: true, msgSeq: 1})
	backdateCacheEntry(t, s, "k", cacheIdleTTL-time.Minute)

	if got := s.cachedMessages("k", 1); len(got) != 1 {
		t.Fatalf("warm hit = %v, want the cached message", got)
	}
	s.mu.Lock()
	s.evictIdleLocked(time.Now().Add(cacheIdleTTL - time.Minute))
	_, ok := s.cache["k"]
	s.mu.Unlock()
	if !ok {
		t.Fatal("touched entry evicted before its refreshed idle age elapsed")
	}
}
