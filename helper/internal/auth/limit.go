package auth

// limit.go：登录失败限速。
//
// 目标：挡住「在线爆破」——脚本拿常见口令反复尝试同一个账号；
// 同时不制造新的麻烦：正常用户手滑几次不会被锁死。
//
// 两把尺子：
//   - 账号 + 来源 IP 这一对组合连续失败 5 次 → 锁定 5 分钟；
//   - 同一来源 IP 的失败合计 20 次 → 锁定 5 分钟。
//
// 只按账号锁定会让知道账号名的人隔空把人锁在门外，所以账号维度一定要带上 IP。
// 计数只在内存里，helper 重启即清空：这是限速，不是审计，没必要进库。

import (
	"fmt"
	"sync"
	"time"

	"remoteassist-helper/internal/store"
)

const (
	loginFailLimit  = 5               // 同一「账号 + IP」的失败上限
	loginIPLimit    = 20              // 同一 IP 的失败上限
	loginFailWindow = 5 * time.Minute // 统计窗口
	loginLockFor    = 5 * time.Minute // 触发后的锁定时长
)

// ErrTooManyAttempts 失败次数过多，暂时锁定
var ErrTooManyAttempts = fmt.Errorf("登录失败次数过多")

type failRecord struct {
	count int
	first time.Time // 本轮统计的起点
	until time.Time // 锁定截止时间
}

type loginLimiter struct {
	mu   sync.Mutex
	recs map[string]*failRecord
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{recs: make(map[string]*failRecord)}
}

// keys 返回本次登录需要计数的两个维度
func loginKeys(username, ip string) (account, source string) {
	return "u:" + store.NormalizeUsername(username) + "@" + ip, "ip:" + ip
}

// locked 返回剩余锁定时间（0 表示未锁定）
func (l *loginLimiter) locked(account, source string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	var wait time.Duration
	for _, k := range []string{account, source} {
		if r, ok := l.recs[k]; ok && now.Before(r.until) {
			if d := r.until.Sub(now); d > wait {
				wait = d
			}
		}
	}
	return wait
}

// fail 记一次失败；达到上限时给对应维度上锁
func (l *loginLimiter) fail(account, source string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	pairs := []struct {
		key   string
		limit int
	}{{account, loginFailLimit}, {source, loginIPLimit}}
	for _, p := range pairs {
		r, ok := l.recs[p.key]
		if !ok || now.Sub(r.first) > loginFailWindow {
			r = &failRecord{first: now}
			l.recs[p.key] = r
		}
		r.count++
		if r.count >= p.limit {
			r.until = now.Add(loginLockFor)
			r.count = 0
			r.first = now
		}
	}
	l.prune(now)
}

// reset 登录成功后清掉失败计数（不碰别人的记录）
func (l *loginLimiter) reset(account, source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.recs, account)
	delete(l.recs, source)
}

// prune 清掉早已过期且未处于锁定中的记录，避免 map 无限增长
func (l *loginLimiter) prune(now time.Time) {
	for k, r := range l.recs {
		if !now.Before(r.until) && now.Sub(r.first) > loginFailWindow {
			delete(l.recs, k)
		}
	}
}

// lockError 把剩余锁定时间包成一个可读的错误
func lockError(wait time.Duration) error {
	secs := int(wait.Seconds() + 0.5)
	if secs < 1 {
		secs = 1
	}
	return fmt.Errorf("%w，请 %d 秒后再试", ErrTooManyAttempts, secs)
}
