package webui

// chat_limit.go：聊天室的频率限制与磁盘配额。
//
// 聊天室对所有已登录账号开放，没有限制时一个脚本就能把频道刷满，
// 或者反复上传 50MB 文件把磁盘写满（历史清理 6 小时才跑一次）。
// 这里放两把尺子：
//   - rateLimiter：按账号计数的令牌桶，发言与上传统一用它；
//   - overQuota：files 目录总容量上限，可用 RA_CHAT_FILES_MB 覆盖（单位 MB）。

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// rateLimiter 按 key（这里是账号 ID）计数的令牌桶。
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	rate    float64 // 每秒补充的令牌数
	burst   float64 // 桶容量，也就是允许的瞬时突发
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(rate, burst float64) *rateLimiter {
	return &rateLimiter{buckets: make(map[string]*tokenBucket), rate: rate, burst: burst}
}

// allow 取一个令牌；取不到返回 false。
func (l *rateLimiter) allow(key string) bool {
	if l == nil {
		return true
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	} else {
		b.tokens += now.Sub(b.last).Seconds() * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	l.pruneLocked(now)
	return true
}

// pruneLocked 账号多时清掉十分钟没动过的桶，避免 map 只增不减。
func (l *rateLimiter) pruneLocked(now time.Time) {
	if len(l.buckets) < 256 {
		return
	}
	for k, b := range l.buckets {
		if now.Sub(b.last) > 10*time.Minute {
			delete(l.buckets, k)
		}
	}
}

// 聊天室文件目录的默认上限；单文件 50MB × 保留 5000 条是 250GB，必须另设总闸。
const chatFilesQuotaDefault = int64(2) << 30 // 2GB

// chatFilesQuota 返回目录容量上限（字节）。RA_CHAT_FILES_MB 可覆盖，单位 MB。
func chatFilesQuota() int64 {
	if v := os.Getenv("RA_CHAT_FILES_MB"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n << 20
		}
	}
	return chatFilesQuotaDefault
}

// filesUsage 统计 files 目录当前占用；目录最多几千个文件，直接遍历即可
// （上传本身就要落盘几十 MB，几毫秒的遍历可以忽略，换来的是永远不会算错）。
func (s *Server) filesUsage() int64 {
	var total int64
	_ = filepath.WalkDir(s.filesDir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// overQuota 判断再写入 size 字节是否会超出目录上限。
func (s *Server) overQuota(size int64) bool {
	if chatFilesQuota() <= 0 {
		return false
	}
	return s.filesUsage()+size > chatFilesQuota()
}
