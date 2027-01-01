package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// SQLCipherConfig SQLCipher 加密配置
type SQLCipherConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Key     string `yaml:"key" json:"-"`         // 加密密钥，不序列化
	Cipher  string `yaml:"cipher" json:"cipher"` // aes-256-cbc (默认)
}

// OpenWithEncryption 使用 SQLCipher 加密打开数据库
// 注意: modernc.org/sqlite 纯 Go 实现不支持 SQLCipher
// 生产环境需要:
//  1. 使用 mattn/go-sqlite3 + CGO 编译，配合 SQLCipher
//  2. 或在文件系统层使用 fscrypt/luks 加密
//
// 此函数提供框架接口和回退方案
func OpenWithEncryption(dbPath string, config SQLCipherConfig) (*sql.DB, error) {
	dir := filepath.Dir(dbPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0750); err != nil {
			return nil, fmt.Errorf("failed to create db directory: %w", err)
		}
	}

	// 构建 DSN
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)", dbPath)

	// SEC-10: fail-fast — 纯 Go 驱动不支持 SQLCipher，若配置开启加密必须拒绝启动，
	// 杜绝"假加密"导致运维误以为数据已加密落盘
	if config.Enabled {
		return nil, fmt.Errorf(
			"storage encryption is enabled in config but this build uses the pure-Go SQLite driver (modernc.org/sqlite), which does NOT support SQLCipher. " +
				"Data would be silently stored in PLAINTEXT. To fix: 1) disable storage encryption, or " +
				"2) use filesystem-level encryption (LUKS/fscrypt/BitLocker) on the data directory, or " +
				"3) build with CGO + mattn/go-sqlite3 + SQLCipher")
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// 设置连接池
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)

	return db, nil
}
