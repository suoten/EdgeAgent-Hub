package security

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// TokenRevocationList Token 撤销列表
// 内存实现，支持单个 Token 吊销与按用户全量吊销（改密/删除用户时立即失效全部旧令牌）
// 重启后撤销记录丢失的影响有限：撤销的主要是 30 分钟短期 Access Token；
// 长期 Refresh Token 通过用户凭证纪元（credential epoch）机制在改密时失效。
type TokenRevocationList struct {
	mu        sync.RWMutex
	revoked   map[string]time.Time // tokenHash -> expiry
	userEpoch map[string]time.Time // username -> 全量吊销时间点（此前签发的令牌全部失效）
	logger    *logrus.Entry
}

// NewTokenRevocationList 创建 Token 撤销列表
func NewTokenRevocationList(logger *logrus.Entry) *TokenRevocationList {
	return &TokenRevocationList{
		revoked:   make(map[string]time.Time),
		userEpoch: make(map[string]time.Time),
		logger:    logger,
	}
}

// logf 安全记录日志（logger 为 nil 时跳过）
func (t *TokenRevocationList) logf(level, format string, args ...any) {
	if t.logger == nil {
		return
	}
	switch level {
	case "info":
		t.logger.Infof(format, args...)
	case "warn":
		t.logger.Warnf(format, args...)
	default:
		t.logger.Debugf(format, args...)
	}
}

// HashToken 计算 Token 的 SHA-256 哈希（作为撤销列表的键）
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// truncateHashPrefix 安全截断哈希前缀用于日志（避免短字符串切片越界）
func truncateHashPrefix(hash string, n int) string {
	if len(hash) < n {
		return hash
	}
	return hash[:n]
}

// Revoke 撤销一个 Token（记录其哈希和过期时间）
func (t *TokenRevocationList) Revoke(tokenHash string, expiry time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.revoked[tokenHash] = expiry
	t.logf("info", "Token revoked: %s... (expires: %s)", truncateHashPrefix(tokenHash, 8), expiry.Format(time.RFC3339))
}

// RevokeToken 按原始 Token 字符串吊销
func (t *TokenRevocationList) RevokeToken(token string, expiry time.Time) {
	t.Revoke(HashToken(token), expiry)
}

// RevokeAllForUser 吊销某用户在指定时间点之前签发的全部令牌
// 用于改密/重置密码/删除用户后立即失效所有已签发的 JWT
func (t *TokenRevocationList) RevokeAllForUser(username string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.userEpoch[username] = time.Now()
	t.logf("warn", "All tokens revoked for user: %s (credential epoch updated)", username)
}

// IsRevoked 检查 Token 是否已被撤销
// tokenHash: Token 哈希; username: 令牌所属用户; issuedAt: 令牌签发时间
func (t *TokenRevocationList) IsRevoked(tokenHash, username string, issuedAt time.Time) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if _, revoked := t.revoked[tokenHash]; revoked {
		return true
	}
	if epoch, ok := t.userEpoch[username]; ok && issuedAt.Before(epoch) {
		return true
	}
	return false
}

// Cleanup 清理已过期的撤销记录
func (t *TokenRevocationList) Cleanup() {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for hash, expiry := range t.revoked {
		if now.After(expiry) {
			delete(t.revoked, hash)
		}
	}
}

// StartCleanupTask 启动定期清理任务
func (t *TokenRevocationList) StartCleanupTask(interval time.Duration, stopCh <-chan struct{}) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				t.Cleanup()
			}
		}
	}()
}
