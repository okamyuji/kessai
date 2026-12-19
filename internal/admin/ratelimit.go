package admin

import (
	"sync"
	"time"
)

// RateLimiter ログイン試行のレート制限。アカウント単位・IP単位で使い分けます（03-basic-design 6章）。
// メモリ内カウンタで実装しています（単一プロセス想定。マルチノード化する場合はRedis等に差し替え可能）。
type RateLimiter struct {
	mu     sync.Mutex
	window time.Duration
	limit  int
	events map[string][]time.Time
	now    func() time.Time
}

// NewRateLimiter windowとlimitを指定して構築
func NewRateLimiter(window time.Duration, limit int) *RateLimiter {
	return &RateLimiter{window: window, limit: limit, events: map[string][]time.Time{}, now: time.Now}
}

// Limits 構築時に指定したwindowとlimitを返します
func (l *RateLimiter) Limits() (time.Duration, int) { return l.window, l.limit }

// Allow windowの中の試行がlimit未満ならkey（メール or IP）の試行として記録して許します。
// 拒んだ試行は記録しないので、連打されても記録はkeyごとにlimit件までにとどまります。
func (l *RateLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-l.window)
	kept := l.events[key][:0]
	for _, t := range l.events[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	allowed := len(kept) < l.limit
	if allowed {
		kept = append(kept, now)
	}
	l.events[key] = kept
	return allowed
}
