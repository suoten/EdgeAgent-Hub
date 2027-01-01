package security

import (
	"testing"
	"time"
)

// 验证 SEC-05 修复：Token 撤销列表与用户凭证纪元
func TestTokenRevocationList(t *testing.T) {
	trl := NewTokenRevocationList(nil)

	token := "eyJhbGciOiJIUzI1NiJ9.test-token-payload.signature"
	tokenHash := HashToken(token)
	issuedAt := time.Now().Add(-1 * time.Hour)

	// 未吊销
	if trl.IsRevoked(tokenHash, "alice", issuedAt) {
		t.Error("token should not be revoked initially")
	}

	// 单个吊销
	trl.Revoke(tokenHash, time.Now().Add(time.Hour))
	if !trl.IsRevoked(tokenHash, "alice", issuedAt) {
		t.Error("token should be revoked after Revoke")
	}

	// 其他用户不受影响
	otherHash := HashToken("other-token")
	if trl.IsRevoked(otherHash, "bob", issuedAt) {
		t.Error("unrelated token should not be revoked")
	}
}

// 验证用户凭证纪元：改密后此前签发的全部令牌失效
func TestRevokeAllForUser(t *testing.T) {
	trl := NewTokenRevocationList(nil)

	oldIssuedAt := time.Now().Add(-2 * time.Hour)

	trl.RevokeAllForUser("carol")
	// 注意：必须取 RevokeAllForUser 之后的时间才是"纪元后签发"；
	// Linux 时钟纳秒精度下，取之前的时间会导致 Before(epoch) 恒为 true（CI 回归根因）
	newIssuedAt := time.Now()

	hash := HashToken("some-token")
	if !trl.IsRevoked(hash, "carol", oldIssuedAt) {
		t.Error("token issued before credential epoch should be revoked")
	}
	if trl.IsRevoked(hash, "carol", newIssuedAt) {
		t.Error("token issued after credential epoch should remain valid")
	}
	if trl.IsRevoked(hash, "dave", oldIssuedAt) {
		t.Error("other users should not be affected")
	}
}

// 验证短哈希前缀截断不 panic（SEC-05: 原 tokenHash[:8] 越界问题）
func TestTruncateHashPrefixNoPanic(t *testing.T) {
	cases := []string{"", "ab", "abcdefgh", "0123456789abcdef"}
	for _, c := range cases {
		_ = truncateHashPrefix(c, 8) // 不应 panic
	}
}

// 验证 JWT Token 类型区分（SEC-11）
func TestTokenTypes(t *testing.T) {
	svc := NewAuthService("test-secret-key-for-unit-tests", "HS256", 30*time.Minute, 168*time.Hour, nil)

	access, err := svc.GenerateAccessToken("alice", "admin")
	if err != nil {
		t.Fatalf("generate access token failed: %v", err)
	}
	refresh, err := svc.GenerateRefreshToken("alice", "admin")
	if err != nil {
		t.Fatalf("generate refresh token failed: %v", err)
	}

	// Access Token 不能通过 Refresh 校验（防止无限续签）
	if _, err := svc.ValidateRefreshToken(access); err == nil {
		t.Error("access token should NOT pass refresh token validation (SEC-11)")
	}
	// Refresh Token 不能通过 Access 校验
	if _, err := svc.ValidateAccessToken(refresh); err == nil {
		t.Error("refresh token should NOT pass access token validation (SEC-11)")
	}
	// 各自通过自己的校验
	if _, err := svc.ValidateAccessToken(access); err != nil {
		t.Errorf("access token should pass access validation: %v", err)
	}
	if _, err := svc.ValidateRefreshToken(refresh); err != nil {
		t.Errorf("refresh token should pass refresh validation: %v", err)
	}
}
