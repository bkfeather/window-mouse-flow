// Package configdb 是 WindowMouseFlow 的本地配置数据库。
//
// 做法参考 go-voice-master 的本地配置库（third_party/conf-upd 的 bbolt 存储）：
//   - 数据库文件固定为 <配置根目录>/lconf/conf.mdb，内嵌 bbolt（纯 Go、无外部进程）
//   - bucket = group，记录名 = key + ".mcnf"，value = JSON 配置内容
//   - 读写通过 bbolt 事务原子落盘（带页校验），进程被强杀也不会写半截
//   - 打开时带 5 秒超时，库文件被占用时快速失败，不阻塞启动
//
// 与 conf-upd 的差异：这里只保存本机连接设置（无敏感信息），
// 因此直接存 JSON，不做 AES 加密和 upd/增量差分。
package configdb

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	// DirName 是配置数据库所在子目录（与 go-voice-master 的 lconf 目录一致）。
	DirName = "lconf"
	// DBFileName 是配置数据库文件名（与 go-voice-master 的 conf.mdb 一致）。
	DBFileName = "conf.mdb"
	// RecordExt 是 bucket 内记录名的后缀（与 conf-upd 的 .mcnf 约定一致）。
	RecordExt = ".mcnf"
	// AppDirName 是应用配置根目录名（位于用户配置目录下）。
	AppDirName = "WindowMouseFlow"
	// LegacyAppDirName 是 1.2.0 及以前使用的配置根目录名，仅用于迁移旧配置。
	LegacyAppDirName = "GoDeskFlow"
	// LegacyGroup 是旧版配置数据库中的 bucket 名，仅用于迁移。
	LegacyGroup = "godeskflow"
	// PathEnv 可通过环境变量指定数据库文件路径（测试 / 便携运行场景）。
	PathEnv = "WINDOWMOUSEFLOW_DB"
)

// ErrClosed 表示数据库已经关闭。
var ErrClosed = errors.New("config database is closed")

// DB 封装本地配置数据库句柄。
type DB struct {
	mu   sync.RWMutex
	db   *bolt.DB
	path string
}

// DefaultPath 返回本地配置数据库的默认路径：
// Windows 下为 %APPDATA%\WindowMouseFlow\lconf\conf.mdb。
func DefaultPath() (string, error) {
	if env := strings.TrimSpace(os.Getenv(PathEnv)); env != "" {
		return env, nil
	}
	return defaultPathFor(AppDirName)
}

// DefaultLegacyPath 返回 1.2.0 及以前版本的默认数据库路径
// （%APPDATA%\GoDeskFlow\lconf\conf.mdb），仅用于迁移旧配置。
func DefaultLegacyPath() (string, error) {
	return defaultPathFor(LegacyAppDirName)
}

func defaultPathFor(appDir string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		// 退回到可执行文件所在目录（便携运行场景）。
		exe, eerr := os.Executable()
		if eerr != nil {
			if err != nil {
				return "", err
			}
			return "", eerr
		}
		dir = filepath.Dir(exe)
	}
	return filepath.Join(dir, appDir, DirName, DBFileName), nil
}

// OpenReadOnly 以只读方式打开已有的数据库文件（用于读取旧版本配置），
// 不会创建文件；数据库被其它进程占用时最多等待 300 毫秒。
func OpenReadOnly(path string) (*DB, error) {
	bdb, err := bolt.Open(path, 0o644, &bolt.Options{ReadOnly: true, Timeout: 300 * time.Millisecond})
	if err != nil {
		return nil, fmt.Errorf("只读打开配置数据库 %s 失败: %w", path, err)
	}
	return &DB{db: bdb, path: path}, nil
}

// Open 打开（必要时创建）配置数据库。path 所在目录不存在时自动创建。
// 数据库文件被其它进程占用时最多等待 5 秒后返回错误。
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建配置数据库目录失败: %w", err)
	}
	bdb, err := bolt.Open(path, 0o644, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("打开配置数据库 %s 失败: %w", path, err)
	}
	return &DB{db: bdb, path: path}, nil
}

// Path 返回数据库文件路径。
func (d *DB) Path() string { return d.path }

// Close 关闭数据库；重复调用安全。
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.db == nil {
		return nil
	}
	err := d.db.Close()
	d.db = nil
	return err
}

func recordName(key string) string { return key + RecordExt }

// GetJSON 读取 group 桶中 key 对应的 JSON 配置并解析到 v。
// 记录不存在时返回 (false, nil)，v 保持不变。
func (d *DB) GetJSON(group, key string, v any) (bool, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.db == nil {
		return false, ErrClosed
	}
	var val []byte
	err := d.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(group))
		if b == nil {
			return nil
		}
		if raw := b.Get([]byte(recordName(key))); raw != nil {
			// bbolt 返回的切片只在事务内有效，拷贝后再使用。
			val = append([]byte(nil), raw...)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if val == nil {
		return false, nil
	}
	if err := json.Unmarshal(val, v); err != nil {
		return false, fmt.Errorf("解析配置 %s/%s 失败: %w", group, key, err)
	}
	return true, nil
}

// SaveJSON 把 v 序列化为 JSON 并写入 group 桶的 key（同一事务原子提交）。
func (d *DB) SaveJSON(group, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.db == nil {
		return ErrClosed
	}
	return d.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(group))
		if err != nil {
			return err
		}
		return b.Put([]byte(recordName(key)), data)
	})
}

// Delete 删除 group 桶中的 key；不存在时返回 nil。
func (d *DB) Delete(group, key string) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.db == nil {
		return ErrClosed
	}
	return d.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(group))
		if b == nil {
			return nil
		}
		return b.Delete([]byte(recordName(key)))
	})
}
