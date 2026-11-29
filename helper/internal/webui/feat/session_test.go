package feat

import (
	"sync/atomic"
	"testing"
	"time"
)

// 会话失效后要在下一次复核时回调，并且只回调一次。
func TestWatchSessionInvalidates(t *testing.T) {
	old := sessionCheckInterval
	sessionCheckInterval = 10 * time.Millisecond
	defer func() { sessionCheckInterval = old }()

	var alive atomic.Bool
	alive.Store(true)
	var hits atomic.Int32

	stop := WatchSession(func() bool { return alive.Load() }, func() { hits.Add(1) })
	defer stop()

	time.Sleep(30 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("会话仍有效时不应回调，实际 %d 次", n)
	}

	alive.Store(false)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && hits.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("会话失效后应回调 1 次，实际 %d 次", n)
	}
}

// 连接结束时停止复核：之后即使会话失效也不能再回调。
func TestWatchSessionStop(t *testing.T) {
	old := sessionCheckInterval
	sessionCheckInterval = 10 * time.Millisecond
	defer func() { sessionCheckInterval = old }()

	var hits atomic.Int32
	stop := WatchSession(func() bool { return false }, func() { hits.Add(1) })
	stop()
	time.Sleep(50 * time.Millisecond)

	if n := hits.Load(); n != 0 {
		t.Fatalf("停止后不应再回调，实际 %d 次", n)
	}
}
