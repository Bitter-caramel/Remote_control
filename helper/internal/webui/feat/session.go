package feat

import (
	"sync"
	"time"
)

// sessionCheckInterval 长连接复核会话的间隔；测试里可改小。
var sessionCheckInterval = 30 * time.Second

// WatchSession 在长连接（WebSocket）存续期间定期复核会话。
//
// 普通 HTTP 请求每次都会重新验会话，但连接升级成 WebSocket 之后就不再经过中间件：
// 改口令、被踢下线、会话过期以后，已经打开的终端 / 远程桌面 / 聊天不会自己断开。
// 这里按固定间隔调用 valid 复查，一旦失效就回调 onInvalid（由调用方决定怎么关连接）；
// 返回值用于在连接结束时停止复核，避免 goroutine 泄漏。
func WatchSession(valid func() bool, onInvalid func()) func() {
	if valid == nil || onInvalid == nil {
		return func() {}
	}

	stop := make(chan struct{})
	var once sync.Once

	go func() {
		t := time.NewTicker(sessionCheckInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if !valid() {
					onInvalid()
					return
				}
			}
		}
	}()

	return func() {
		once.Do(func() { close(stop) })
	}
}
