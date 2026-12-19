package admin

import (
	"testing"
	"time"
)

func TestRateLimiter_Limits_returns_constructor_values(t *testing.T) {
	if w, n := NewRateLimiter(time.Minute, 30).Limits(); w != time.Minute || n != 30 {
		t.Fatalf("%v %d", w, n)
	}
}

func TestRateLimiter_does_not_record_rejected_attempts(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	now := t0
	rl := NewRateLimiter(time.Minute, 3)
	rl.now = func() time.Time { return now }
	for range 3 {
		if !rl.Allow("k") {
			t.Fatal("最初の3回は許す")
		}
	}
	now = t0.Add(30 * time.Second)
	for range 1000 {
		if rl.Allow("k") {
			t.Fatal("窓の中の4回目以降は拒む")
		}
	}
	// 拒んだ要求を記録すると、連打が続く限り記録が増え続け、窓が過ぎても拒み続ける
	if n := len(rl.events["k"]); n != 3 {
		t.Fatalf("記録は上限の件数までにとどめる: %d件", n)
	}
	now = t0.Add(61 * time.Second)
	if !rl.Allow("k") {
		t.Fatal("最初の3回から窓が過ぎたら再び許す")
	}
}
