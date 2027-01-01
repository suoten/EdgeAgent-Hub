package security

import (
	"testing"
	"time"
)

func TestLoginProtectorLockout(t *testing.T) {
	p := NewLoginProtector(3, 50*time.Millisecond)
	user := "alice"
	for i := 0; i < 3; i++ {
		p.RecordFailure(user)
	}
	if !p.IsLocked(user) {
		t.Fatal("user should be locked after max attempts")
	}
	if got := p.RemainingAttempts(user); got != 0 {
		t.Fatalf("remaining = %d, want 0", got)
	}
	time.Sleep(60 * time.Millisecond)
	p.Cleanup()
	if p.IsLocked(user) {
		t.Fatal("lockout should be cleared after expiry + cleanup")
	}
}

func TestLoginProtectorRecordSuccessResets(t *testing.T) {
	p := NewLoginProtector(5, time.Minute)
	user := "bob"
	p.RecordFailure(user)
	p.RecordFailure(user)
	p.RecordSuccess(user)
	if got := p.RemainingAttempts(user); got != 5 {
		t.Fatalf("success should reset attempts, remaining = %d", got)
	}
}

func TestLoginProtectorCleanupTruncates(t *testing.T) {
	p := NewLoginProtector(5, time.Minute)
	p.maxKeys = 100
	for i := 0; i < 150; i++ {
		p.RecordFailure(string(rune('a'+i%26)) + time.Now().Add(time.Duration(i)*time.Millisecond).String())
	}
	if len(p.failedAttempts) <= 100 {
		// 未超上限则跳过截断验证
		return
	}
	p.Cleanup()
	if len(p.failedAttempts) > 100 {
		t.Fatalf("cleanup should truncate to <= maxKeys, got %d", len(p.failedAttempts))
	}
}
