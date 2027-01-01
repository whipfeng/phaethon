package db

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
	"phaethon/util"
)

// 数据库敏感字段静态加密（docs/plans/db-field-encryption-design.md）。
//
// 存储层透明加解密：业务代码读写到的永远是明文；落盘敏感字段为
// phnenc:v<N>:<base64(nonce||ciphertext)> 形式。无前缀的值按明文读（存量兼容）。
// 密钥来自外部（环境变量或 dataDir 之外的文件），不随数据库/备份传播。

const (
	encPrefix            = "phnenc:v1:"
	cryptoMetaVersion    = 1
	cryptoKeyCheckPlain  = "phaethon-db-key-check"
	cryptoSecretFieldRaw = "@raw"
)

var (
	cryptoMetaBucket = []byte("crypto-meta")
	cryptoMetaKey    = []byte("meta")
	cryptoCheckAAD   = []byte("phaethon-db-key-check-v1")

	cryptoKeyMu    sync.RWMutex
	cryptoKeyBytes []byte

	currentDBPath string
)

type cryptoMeta struct {
	Version   int    `json:"version"`
	KID       string `json:"kid"`
	Check     string `json:"check"`
	Compacted bool   `json:"compacted"`
}

var proxySecretFields = map[string]bool{
	"username":               true,
	"password":               true,
	"private-key":            true,
	"private-key-passphrase": true,
	"uuid":                   true,
	"url":                    true,
	"health-check-url":       true,
}

// recordSecretFields 每个 bucket 需要加密的 JSON 字段名（小写比较）。
// bucket 未列出则完全跳过 JSON 遍历（热路径如 fakeip 不受影响）。
var recordSecretFields = map[string]map[string]bool{
	string(BucketAdminConfig):       {"token": true, "username": true, "password": true},
	string(BucketProxies):           proxySecretFields,
	string(BucketProxyGroups):       {"health-check-url": true},
	string(BucketSubscriptions):     {"url": true},
	string(BucketSubscriptionNodes): proxySecretFields,
	string(BucketMappings):          {"username": true, "password": true},
	string(BucketReverseConfs): {
		"registry-user":     true,
		"registry-password": true,
		"listener-user":     true,
		"listener-password": true,
	},
	string(BucketPublishTokens): {"username": true, "password": true, "url": true},
	string(BucketBindings):      {"identity": true},
	string(BucketWebhooks):      {"url": true, "secret": true, "token": true, "password": true, "username": true},
	string(BucketCertificates):  {"private-key": true, "key": true, "password": true, "token": true, "secret": true},
}

// ===== 密钥状态 =====

func setCryptoState(key []byte, kid string) {
	cryptoKeyMu.Lock()
	defer cryptoKeyMu.Unlock()
	if key == nil {
		cryptoKeyBytes = nil
		return
	}
	cryptoKeyBytes = append([]byte(nil), key...)
}

func cryptoEnabled() bool {
	cryptoKeyMu.RLock()
	defer cryptoKeyMu.RUnlock()
	return len(cryptoKeyBytes) == 32
}

func currentCryptoKey() []byte {
	cryptoKeyMu.RLock()
	defer cryptoKeyMu.RUnlock()
	if len(cryptoKeyBytes) != 32 {
		return nil
	}
	return cryptoKeyBytes
}

func keyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}

// loadDBKey 按环境变量 → 显式密钥文件 → 平台默认路径顺序加载 32 字节密钥。
// 未找到任何密钥返回 (nil, "", nil)，表示明文模式；显式指定但无效一律报错。
func loadDBKey() ([]byte, string, error) {
	if v := strings.TrimSpace(os.Getenv("PHAETHON_DB_KEY")); v != "" {
		k, err := parseKeyMaterial(v)
		if err != nil {
			return nil, "env PHAETHON_DB_KEY", fmt.Errorf("PHAETHON_DB_KEY 无效: %w", err)
		}
		return k, "env PHAETHON_DB_KEY", nil
	}
	path := strings.TrimSpace(os.Getenv("PHAETHON_DB_KEY_FILE"))
	explicit := path != ""
	if path == "" {
		path = defaultDBKeyPath()
	}
	if path == "" {
		return nil, "", nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) && !explicit {
			return nil, path, nil
		}
		return nil, path, fmt.Errorf("读取数据库密钥文件 %s 失败: %w", path, err)
	}
	if fi.IsDir() {
		return nil, path, fmt.Errorf("数据库密钥路径 %s 是目录", path)
	}
	if err := checkDBKeyFilePerms(fi, path); err != nil {
		return nil, path, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, path, fmt.Errorf("读取数据库密钥文件 %s 失败: %w", path, err)
	}
	k, err := parseKeyMaterial(string(data))
	if err != nil {
		return nil, path, fmt.Errorf("数据库密钥文件 %s 内容无效: %w", path, err)
	}
	return k, path, nil
}

// parseKeyMaterial 解析 32 字节密钥：64 位 hex 或 base64（标准/URL-safe，可无填充）。
func parseKeyMaterial(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("密钥为空")
	}
	if len(s) == 64 {
		if k, err := hex.DecodeString(s); err == nil && len(k) == 32 {
			return k, nil
		}
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if k, err := enc.DecodeString(s); err == nil && len(k) == 32 {
			return k, nil
		}
	}
	return nil, fmt.Errorf("密钥必须是 32 字节（64 位 hex 或 base64 编码）")
}

// ===== 加解密原语 =====

func encryptStringWithKey(key []byte, plain string, aad []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("生成随机 nonce 失败: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, []byte(plain), aad)
	buf := make([]byte, 0, len(nonce)+len(sealed))
	buf = append(buf, nonce...)
	buf = append(buf, sealed...)
	return encPrefix + base64.StdEncoding.EncodeToString(buf), nil
}

func decryptStringWithKey(key []byte, enc string, aad []byte) (string, error) {
	if !strings.HasPrefix(enc, encPrefix) {
		return "", fmt.Errorf("不是加密值")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, encPrefix))
	if err != nil {
		return "", fmt.Errorf("密文 base64 解码失败: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns+gcm.Overhead() {
		return "", fmt.Errorf("密文长度无效")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], aad)
	if err != nil {
		return "", fmt.Errorf("密文认证失败（密钥不匹配或数据损坏）: %w", err)
	}
	return string(plain), nil
}

func aadFor(bucket, key []byte, path string) []byte {
	out := make([]byte, 0, len(bucket)+len(key)+len(path)+2)
	out = append(out, bucket...)
	out = append(out, 0)
	out = append(out, key...)
	out = append(out, 0)
	out = append(out, path...)
	return out
}

// ===== 元数据初始化与校验 =====

func initCrypto(database *bolt.DB) error {
	key, source, err := loadDBKey()
	if err != nil {
		return err
	}
	meta, err := readCryptoMeta(database)
	if err != nil {
		return err
	}
	if meta == nil {
		if key == nil {
			setCryptoState(nil, "")
			return nil
		}
		kid := keyID(key)
		check, err := encryptStringWithKey(key, cryptoKeyCheckPlain, cryptoCheckAAD)
		if err != nil {
			return fmt.Errorf("初始化数据库密钥校验失败: %w", err)
		}
		m := &cryptoMeta{Version: cryptoMetaVersion, KID: kid, Check: check}
		if err := writeCryptoMeta(database, m); err != nil {
			return err
		}
		setCryptoState(key, kid)
		util.LogModuleInfo("db", "数据库字段加密已启用 (kid=%s, key=%s)", kid, source)
		return nil
	}
	if meta.Version > cryptoMetaVersion {
		return fmt.Errorf("数据库加密元数据版本 %d 高于当前支持版本 %d", meta.Version, cryptoMetaVersion)
	}
	if key == nil {
		return fmt.Errorf("数据库已启用字段加密 (kid=%s)，但未配置密钥：请设置 PHAETHON_DB_KEY 或提供密钥文件 %s", meta.KID, keySourceHint())
	}
	if got := keyID(key); got != meta.KID {
		return fmt.Errorf("数据库密钥不匹配: 数据库 kid=%s，当前密钥 kid=%s", meta.KID, got)
	}
	plain, err := decryptStringWithKey(key, meta.Check, cryptoCheckAAD)
	if err != nil || plain != cryptoKeyCheckPlain {
		return fmt.Errorf("数据库密钥校验失败 (kid=%s)：密钥错误或元数据损坏", meta.KID)
	}
	setCryptoState(key, meta.KID)
	return nil
}

func keySourceHint() string {
	if strings.TrimSpace(os.Getenv("PHAETHON_DB_KEY")) != "" {
		return "PHAETHON_DB_KEY"
	}
	if p := strings.TrimSpace(os.Getenv("PHAETHON_DB_KEY_FILE")); p != "" {
		return p
	}
	return defaultDBKeyPath()
}

func readCryptoMeta(database *bolt.DB) (*cryptoMeta, error) {
	var meta *cryptoMeta
	err := database.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(cryptoMetaBucket)
		if b == nil {
			return nil
		}
		data := b.Get(cryptoMetaKey)
		if data == nil {
			return nil
		}
		var m cryptoMeta
		if err := json.Unmarshal(data, &m); err != nil {
			return fmt.Errorf("解析 %s/%s 失败: %w", string(cryptoMetaBucket), string(cryptoMetaKey), err)
		}
		meta = &m
		return nil
	})
	return meta, err
}

func writeCryptoMeta(database *bolt.DB, m *cryptoMeta) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return database.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(cryptoMetaBucket)
		if err != nil {
			return err
		}
		return b.Put(cryptoMetaKey, data)
	})
}

// ===== JSON 字段级加解密 =====

// transformRecord 遍历记录 JSON，按 bucket 白名单加密/解密字符串字段。
// 返回 (转换后的数据, 是否发生变化)。
func transformRecord(bucketName, recordKey string, data []byte, encrypt bool) ([]byte, bool, error) {
	fields := recordSecretFields[bucketName]
	if len(fields) == 0 {
		return data, false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var root interface{}
	if err := dec.Decode(&root); err != nil {
		return nil, false, fmt.Errorf("解析 %s/%s JSON 失败: %w", bucketName, recordKey, err)
	}
	newRoot, changed, err := walkSecretJSON(root, "", "", fields, encrypt, bucketName, recordKey, false)
	if err != nil {
		return nil, false, err
	}
	if !changed {
		return data, false, nil
	}
	out, err := json.Marshal(newRoot)
	if err != nil {
		return nil, false, fmt.Errorf("序列化 %s/%s 失败: %w", bucketName, recordKey, err)
	}
	return out, true, nil
}

func walkSecretJSON(node interface{}, path, parentKey string, fields map[string]bool, encrypt bool, bucketName, recordKey string, inWSHeaders bool) (interface{}, bool, error) {
	switch v := node.(type) {
	case map[string]interface{}:
		changedAny := false
		for k, child := range v {
			lower := strings.ToLower(k)
			childPath := path + "/" + k
			if s, ok := child.(string); ok {
				if fields[lower] || inWSHeaders {
					nv, changed, err := transformSecretString(bucketName, recordKey, childPath, s, encrypt)
					if err != nil {
						return nil, false, err
					}
					if changed {
						v[k] = nv
						changedAny = true
					}
				}
				continue
			}
			childHeaders := inWSHeaders || (lower == "headers" && parentKey == "ws-opts")
			nv, changed, err := walkSecretJSON(child, childPath, lower, fields, encrypt, bucketName, recordKey, childHeaders)
			if err != nil {
				return nil, false, err
			}
			if changed {
				v[k] = nv
				changedAny = true
			}
		}
		return v, changedAny, nil
	case []interface{}:
		changedAny := false
		for i, child := range v {
			childPath := path + "/" + strconv.Itoa(i)
			nv, changed, err := walkSecretJSON(child, childPath, parentKey, fields, encrypt, bucketName, recordKey, inWSHeaders)
			if err != nil {
				return nil, false, err
			}
			if changed {
				v[i] = nv
				changedAny = true
			}
		}
		return v, changedAny, nil
	default:
		return node, false, nil
	}
}

func transformSecretString(bucketName, recordKey, path, s string, encrypt bool) (string, bool, error) {
	if s == "" {
		return s, false, nil
	}
	key := currentCryptoKey()
	if len(key) == 0 {
		return s, false, nil
	}
	if encrypt {
		if strings.HasPrefix(s, encPrefix) {
			return s, false, nil
		}
		out, err := encryptStringWithKey(key, s, aadFor([]byte(bucketName), []byte(recordKey), path))
		if err != nil {
			return "", false, fmt.Errorf("加密 %s/%s%s 失败: %w", bucketName, recordKey, path, err)
		}
		return out, true, nil
	}
	if !strings.HasPrefix(s, encPrefix) {
		return s, false, nil
	}
	out, err := decryptStringWithKey(key, s, aadFor([]byte(bucketName), []byte(recordKey), path))
	if err != nil {
		return "", false, fmt.Errorf("解密 %s/%s%s 失败: %w", bucketName, recordKey, path, err)
	}
	return out, true, nil
}

// sealRecord 写库前加密敏感字段；未启用密钥或 bucket 无策略时原样返回。
func sealRecord(bucket, key, data []byte) ([]byte, error) {
	if !cryptoEnabled() {
		return data, nil
	}
	if _, ok := recordSecretFields[string(bucket)]; !ok {
		return data, nil
	}
	out, _, err := transformRecord(string(bucket), string(key), data, true)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// openRecord 读库后解密敏感字段。未启用密钥或 bucket 无策略时原样返回。
func openRecord(bucket, key, data []byte) ([]byte, error) {
	if !cryptoEnabled() {
		return data, nil
	}
	if _, ok := recordSecretFields[string(bucket)]; !ok {
		return data, nil
	}
	// 快路径：记录里没有密文时不解析 JSON。
	if !bytes.Contains(data, []byte(encPrefix)) {
		return data, nil
	}
	out, _, err := transformRecord(string(bucket), string(key), data, false)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ===== 原始字节秘密（peer-tokens 等）=====

func sealRawBytes(bucket, key, value []byte) ([]byte, error) {
	if !cryptoEnabled() || len(value) == 0 {
		return value, nil
	}
	if bytes.HasPrefix(value, []byte(encPrefix)) {
		return value, nil
	}
	enc, err := encryptStringWithKey(currentCryptoKey(), string(value), aadFor(bucket, key, cryptoSecretFieldRaw))
	if err != nil {
		return nil, fmt.Errorf("加密 %s/%s 失败: %w", string(bucket), key, err)
	}
	return []byte(enc), nil
}

func openRawBytes(bucket, key, value []byte) ([]byte, error) {
	if !bytes.HasPrefix(value, []byte(encPrefix)) {
		return value, nil
	}
	k := currentCryptoKey()
	if len(k) == 0 {
		return nil, fmt.Errorf("%s/%s 已加密但未配置数据库密钥", string(bucket), key)
	}
	plain, err := decryptStringWithKey(k, string(value), aadFor(bucket, key, cryptoSecretFieldRaw))
	if err != nil {
		return nil, fmt.Errorf("解密 %s/%s 失败: %w", string(bucket), key, err)
	}
	return []byte(plain), nil
}

// ===== []byte 型秘密（runtime-state session-secret/tls-key、ssh host key）=====
//
// 历史格式：Put([]byte) 的 JSON 编码是 base64 字符串；启用加密后存 JSON 字符串
// 形式的 phnenc 信封。读取两种都兼容。

func putSecretBytes(bucket, key, value []byte) error {
	if cryptoEnabled() {
		enc, err := encryptStringWithKey(currentCryptoKey(), string(value), aadFor(bucket, key, cryptoSecretFieldRaw))
		if err != nil {
			return fmt.Errorf("加密 %s/%s 失败: %w", string(bucket), key, err)
		}
		return Put(bucket, key, enc)
	}
	return Put(bucket, key, value)
}

func getSecretBytes(bucket, key []byte) ([]byte, error) {
	var s string
	err := View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		if b == nil {
			return fmt.Errorf("bucket %s 不存在", string(bucket))
		}
		v := b.Get(key)
		if v == nil {
			return ErrNotFound
		}
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("解析 %s/%s 失败: %w", string(bucket), key, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(s, encPrefix) {
		k := currentCryptoKey()
		if len(k) == 0 {
			return nil, fmt.Errorf("%s/%s 已加密但未配置数据库密钥", string(bucket), key)
		}
		plain, err := decryptStringWithKey(k, s, aadFor(bucket, key, cryptoSecretFieldRaw))
		if err != nil {
			return nil, fmt.Errorf("解密 %s/%s 失败: %w", string(bucket), key, err)
		}
		return []byte(plain), nil
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("解码 %s/%s 失败: %w", string(bucket), key, err)
	}
	return raw, nil
}

// ===== 存量明文迁移与压缩清理 =====

// EnsureEncryptedAtRest 在首次携带密钥启动后把存量明文敏感字段重写为密文，
// 并压缩数据库文件以清除旧明文页残留。幂等：完成后再次调用直接返回。
// 必须在业务 goroutine 启动前调用（内部会短暂关闭并重新打开数据库）。
func EnsureEncryptedAtRest() error {
	if !cryptoEnabled() {
		return nil
	}
	meta, err := readCryptoMeta(globalDB)
	if err != nil {
		return err
	}
	if meta == nil {
		return fmt.Errorf("加密元数据缺失（不应发生）")
	}
	if meta.Compacted {
		return nil
	}
	rewritten, err := reencryptExistingPlaintext()
	if err != nil {
		return fmt.Errorf("重加密存量记录失败: %w", err)
	}
	if rewritten > 0 {
		util.LogModuleInfo("db", "数据库字段加密迁移：重写 %d 条存量记录", rewritten)
	}

	path := currentDBPath
	if path == "" {
		return fmt.Errorf("数据库路径未知，无法压缩")
	}
	if err := globalDB.Close(); err != nil {
		globalDB = nil
		return fmt.Errorf("关闭数据库以压缩失败: %w", err)
	}
	globalDB = nil
	if cerr := compactDBFile(path); cerr != nil {
		util.LogModuleWarn("db", "数据库压缩清除明文残留失败（下次启动重试）: %v", cerr)
		if rerr := openDBFile(path); rerr != nil {
			return fmt.Errorf("重新打开数据库失败: %w", rerr)
		}
		return nil
	}
	if err := openDBFile(path); err != nil {
		return fmt.Errorf("压缩后重新打开数据库失败: %w", err)
	}
	meta, err = readCryptoMeta(globalDB)
	if err != nil {
		return err
	}
	if meta != nil {
		meta.Compacted = true
		if err := writeCryptoMeta(globalDB, meta); err != nil {
			return fmt.Errorf("写入加密元数据失败: %w", err)
		}
	}
	util.LogModuleInfo("db", "数据库字段加密迁移完成：存量明文已清除")
	return nil
}

// reencryptExistingPlaintext 在一个写事务里重写所有白名单 bucket 中仍是明文的
// 敏感字段，以及原始字节/字节型秘密。返回被改写的记录数。
func reencryptExistingPlaintext() (int, error) {
	count := 0
	err := globalDB.Update(func(tx *bolt.Tx) error {
		for bucketName := range recordSecretFields {
			b := tx.Bucket([]byte(bucketName))
			if b == nil {
				continue
			}
			type kv struct{ k, v []byte }
			var updates []kv
			if err := b.ForEach(func(k, v []byte) error {
				out, changed, err := transformRecord(bucketName, string(k), v, true)
				if err != nil {
					return err
				}
				if changed {
					updates = append(updates, kv{append([]byte(nil), k...), out})
				}
				return nil
			}); err != nil {
				return err
			}
			for _, u := range updates {
				if err := b.Put(u.k, u.v); err != nil {
					return err
				}
				count++
			}
		}

		// peer-tokens：原始 bytes 值
		if b := tx.Bucket(BucketPeerTokens); b != nil {
			type kv struct{ k, v []byte }
			var updates []kv
			if err := b.ForEach(func(k, v []byte) error {
				if len(v) == 0 || bytes.HasPrefix(v, []byte(encPrefix)) {
					return nil
				}
				enc, err := encryptStringWithKey(currentCryptoKey(), string(v), aadFor(BucketPeerTokens, k, cryptoSecretFieldRaw))
				if err != nil {
					return err
				}
				updates = append(updates, kv{append([]byte(nil), k...), []byte(enc)})
				return nil
			}); err != nil {
				return err
			}
			for _, u := range updates {
				if err := b.Put(u.k, u.v); err != nil {
					return err
				}
				count++
			}
		}

		// runtime-state / ssh 的 []byte 秘密
		for _, item := range []struct {
			bucket []byte
			key    []byte
		}{
			{BucketRuntimeState, []byte("session-secret")},
			{BucketRuntimeState, []byte("tls-key")},
			{BucketSSH, sshHostKeyItem},
		} {
			changed, err := migrateSecretBytesTx(tx, item.bucket, item.key)
			if err != nil {
				return err
			}
			if changed {
				count++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func migrateSecretBytesTx(tx *bolt.Tx, bucket, key []byte) (bool, error) {
	b := tx.Bucket(bucket)
	if b == nil {
		return false, nil
	}
	v := b.Get(key)
	if v == nil {
		return false, nil
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return false, fmt.Errorf("解析 %s/%s 失败: %w", string(bucket), key, err)
	}
	if s == "" || strings.HasPrefix(s, encPrefix) {
		return false, nil
	}
	plain, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return false, fmt.Errorf("解码 %s/%s 失败: %w", string(bucket), key, err)
	}
	enc, err := encryptStringWithKey(currentCryptoKey(), string(plain), aadFor(bucket, key, cryptoSecretFieldRaw))
	if err != nil {
		return false, err
	}
	data, err := json.Marshal(enc)
	if err != nil {
		return false, err
	}
	if err := b.Put(key, data); err != nil {
		return false, err
	}
	return true, nil
}

// compactDBFile 用 bolt.Compact 生成新库并原子替换旧文件。
// 调用前必须已关闭 globalDB 且无其他进程打开该文件。
func compactDBFile(path string) error {
	dir := filepath.Dir(path)
	tmp := filepath.Join(dir, filepath.Base(path)+".compact.tmp")
	_ = os.Remove(tmp)

	src, err := bolt.Open(path, 0600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return fmt.Errorf("打开源数据库失败: %w", err)
	}
	dst, err := bolt.Open(tmp, 0600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		_ = src.Close()
		return fmt.Errorf("创建压缩临时文件失败: %w", err)
	}
	cerr := bolt.Compact(dst, src, 4*1024*1024)
	derr := dst.Close()
	serr := src.Close()
	if cerr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("压缩失败: %w", cerr)
	}
	if derr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭压缩文件失败: %w", derr)
	}
	if serr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭源数据库失败: %w", serr)
	}
	var rerr error
	for i := 0; i < 10; i++ {
		rerr = os.Rename(tmp, path)
		if rerr == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if rerr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换数据库文件失败: %w", rerr)
	}
	return nil
}
