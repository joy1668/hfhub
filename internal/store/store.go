// Package store 管理应用状态：tokens、storages（HF 仓库）、sync jobs。
// 数据持久化到 config.json（与应用同目录或 HFHUB_HOME 指定）。
package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ---------- 数据模型 ----------

// Token 一个 HuggingFace 访问令牌
type Token struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Value string `json:"-"` // 加密存储，json 序列化时跳过明文
	Enc   string `json:"enc,omitempty"`
	Who   string `json:"who,omitempty"` // /api/whoami-v2 返回的 name
}

// Storage 一个 HF 仓库挂载（model/dataset/space）
type Storage struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	TokenID    string `json:"token_id"` // 可空：公开仓库匿名
	RepoType   string `json:"repo_type"`
	RepoID     string `json:"repo_id"`
	Revision   string `json:"revision"`
	Endpoint   string `json:"endpoint"` // 空 = 官方
	Private    bool   `json:"private"`
	DirectDl   bool   `json:"direct_dl"` // 下载直连（公开仓有效；私有仓强制中转）
	CreatedAt  string `json:"created_at"`
	LastVerify string `json:"last_verify,omitempty"`
}

// SyncJob 定时同步任务
type SyncJob struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	StorageID   string `json:"storage_id"`
	LocalDir    string `json:"local_dir"`
	RemoteDir   string `json:"remote_dir"`
	Direction   string `json:"direction"` // up=本地→HF | down=HF→本地 | both=双向；旧数据空视为 up
	CronSpec    string `json:"cron_spec"` // 简易间隔：10m/1h/6h/24h
	Compress    string `json:"compress"`  // "" | "zip" | "targz"（仅上传方向有效）
	Enabled     bool   `json:"enabled"`
	LastRun     string `json:"last_run,omitempty"`
	LastStatus  string `json:"last_status,omitempty"` // ok | error | running
	LastError   string `json:"last_error,omitempty"`
	NextRun     string `json:"next_run,omitempty"`
	Concurrency int    `json:"concurrency"` // 并发上传数，默认 3
	// Excludes 排除规则，每行一个 glob（*tmp / *.log / node_modules）。
	// 上行镜像、压缩打包与下行都遵守；不含斜杠的模式按路径段匹配。
	Excludes []string `json:"excludes,omitempty"`
}

// Config 全量配置
type Config struct {
	Tokens   []*Token   `json:"tokens"`
	Storages []*Storage `json:"storages"`
	Jobs     []*SyncJob `json:"jobs"`
	Salt     string     `json:"salt"` // 凭据加密盐
}

// ---------- Store ----------

type Store struct {
	mu      sync.RWMutex
	path    string
	cfg     Config
	key     []byte // 从 HFHUB_SECRET 或机器信息派生
	jobsMu  sync.Mutex
	running map[string]bool // jobID -> 是否正在执行（防重入）
}

func home() string {
	if v := os.Getenv("HFHUB_HOME"); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func New() (*Store, error) {
	dir := home()
	p := filepath.Join(dir, "config.json")
	s := &Store{path: p, running: map[string]bool{}}

	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		salt := randHex(16)
		s.cfg = Config{Salt: salt}
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		if err := json.Unmarshal(raw, &s.cfg); err != nil {
			return nil, fmt.Errorf("解析 config.json 失败: %w", err)
		}
		if s.cfg.Salt == "" {
			s.cfg.Salt = randHex(16)
		}
	}
	s.key = deriveKey(s.cfg.Salt)
	return s, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// deriveKey 用盐 + 机器密钥派生 AES key；凭据只做本机防窥（不是强安全边界）。
func deriveKey(salt string) []byte {
	machine := os.Getenv("HFHUB_SECRET")
	if machine == "" {
		hostname, _ := os.Hostname()
		machine = "hfhub-local:" + hostname
	}
	h := sha256.Sum256([]byte(machine + "|" + salt))
	return h[:]
}

func (s *Store) encrypt(plain string) string {
	if plain == "" {
		return ""
	}
	block, _ := aes.NewCipher(s.key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	out := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return hex.EncodeToString(out)
}

func (s *Store) decrypt(enc string) string {
	if enc == "" {
		return ""
	}
	b, err := hex.DecodeString(enc)
	if err != nil {
		return ""
	}
	block, _ := aes.NewCipher(s.key)
	gcm, _ := cipher.NewGCM(block)
	ns := gcm.NonceSize()
	if len(b) < ns+1 {
		return ""
	}
	plain, err := gcm.Open(nil, b[:ns], b[ns:], nil)
	if err != nil {
		return ""
	}
	return string(plain)
}

func (s *Store) saveLocked() error {
	b, err := json.MarshalIndent(&s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *Store) Snapshot() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// ---------- Token ----------

func (s *Store) AddToken(label, value string) *Token {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 同一 token 值重复添加时复用已有条目，避免多份引用各自为政
	for _, t := range s.cfg.Tokens {
		if s.decrypt(t.Enc) == value {
			if label != "" && t.Label != label {
				t.Label = label
				_ = s.saveLocked()
			}
			return &Token{ID: t.ID, Label: t.Label}
		}
	}
	t := &Token{ID: randHex(8), Label: label, Value: value, Enc: s.encrypt(value)}
	s.cfg.Tokens = append(s.cfg.Tokens, t)
	_ = s.saveLocked()
	return &Token{ID: t.ID, Label: t.Label}
}

func (s *Store) UpdateToken(id, label string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.cfg.Tokens {
		if t.ID == id {
			t.Label = label
			_ = s.saveLocked()
			return true
		}
	}
	return false
}

func (s *Store) DeleteToken(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.cfg.Tokens[:0]
	ok := false
	for _, t := range s.cfg.Tokens {
		if t.ID == id {
			ok = true
			continue
		}
		out = append(out, t)
	}
	s.cfg.Tokens = out
	if ok {
		_ = s.saveLocked()
	}
	return ok
}

// TokenValue 返回明文 token（内部使用）
func (s *Store) TokenValue(id string) (string, *Token) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.cfg.Tokens {
		if t.ID == id {
			return s.decrypt(t.Enc), t
		}
	}
	return "", nil
}

// ListTokens 返回脱敏副本
func (s *Store) ListTokens() []Token {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Token, 0, len(s.cfg.Tokens))
	for _, t := range s.cfg.Tokens {
		masked := "****"
		if v := s.decrypt(t.Enc); len(v) > 6 {
			masked = v[:3] + "…" + v[len(v)-3:]
		}
		out = append(out, Token{ID: t.ID, Label: t.Label, Who: t.Who, Enc: masked})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

func (s *Store) SetTokenWho(id, who string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.cfg.Tokens {
		if t.ID == id {
			t.Who = who
			_ = s.saveLocked()
			return
		}
	}
}

// ---------- Storage ----------

func (s *Store) AddStorage(st *Storage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.ID == "" {
		st.ID = randHex(8)
	}
	if st.CreatedAt == "" {
		st.CreatedAt = time.Now().Format(time.RFC3339)
	}
	s.cfg.Storages = append(s.cfg.Storages, st)
	_ = s.saveLocked()
}

func (s *Store) UpdateStorage(st *Storage) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, x := range s.cfg.Storages {
		if x.ID == st.ID {
			st.CreatedAt = x.CreatedAt
			st.LastVerify = x.LastVerify
			s.cfg.Storages[i] = st
			_ = s.saveLocked()
			return true
		}
	}
	return false
}

func (s *Store) DeleteStorage(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.cfg.Storages[:0]
	ok := false
	for _, x := range s.cfg.Storages {
		if x.ID == id {
			ok = true
			continue
		}
		out = append(out, x)
	}
	s.cfg.Storages = out
	if ok {
		_ = s.saveLocked()
	}
	return ok
}

func (s *Store) GetStorage(id string) *Storage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, x := range s.cfg.Storages {
		if x.ID == id {
			cp := *x
			return &cp
		}
	}
	return nil
}

func (s *Store) ListStorages() []Storage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Storage, 0, len(s.cfg.Storages))
	for _, x := range s.cfg.Storages {
		out = append(out, *x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

func (s *Store) SetStorageVerify(id, ts string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.cfg.Storages {
		if x.ID == id {
			x.LastVerify = ts
			_ = s.saveLocked()
			return
		}
	}
}

// ---------- SyncJob ----------

func (s *Store) AddJob(j *SyncJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.ID == "" {
		j.ID = randHex(8)
	}
	if j.Concurrency <= 0 {
		j.Concurrency = 3
	}
	if j.Direction == "" {
		j.Direction = "up"
	}
	s.cfg.Jobs = append(s.cfg.Jobs, j)
	_ = s.saveLocked()
}

func (s *Store) UpdateJob(j *SyncJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, x := range s.cfg.Jobs {
		if x.ID == j.ID {
			// 部分更新：空字段保留原值（前端 toggle 只传 id+enabled）
			if j.Label == "" {
				j.Label = x.Label
			}
			if j.StorageID == "" {
				j.StorageID = x.StorageID
			}
			if j.LocalDir == "" {
				j.LocalDir = x.LocalDir
			}
			if j.RemoteDir == "" {
				j.RemoteDir = x.RemoteDir
			}
			if j.CronSpec == "" {
				j.CronSpec = x.CronSpec
			}
			if j.Compress == "" {
				j.Compress = x.Compress
			}
			if j.Direction == "" {
				j.Direction = x.Direction
			}
			if j.Concurrency <= 0 {
				j.Concurrency = x.Concurrency
			}
			// nil = 这次没传（如前端只 toggle enabled），保留原规则；
			// 空数组是显式清空，必须能被写回。
			if j.Excludes == nil {
				j.Excludes = x.Excludes
			}
			j.LastRun = x.LastRun
			j.LastStatus = x.LastStatus
			j.LastError = x.LastError
			j.NextRun = x.NextRun
			s.cfg.Jobs[i] = j
			_ = s.saveLocked()
			return true
		}
	}
	return false
}

func (s *Store) DeleteJob(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.cfg.Jobs[:0]
	ok := false
	for _, x := range s.cfg.Jobs {
		if x.ID == id {
			ok = true
			continue
		}
		out = append(out, x)
	}
	s.cfg.Jobs = out
	if ok {
		_ = s.saveLocked()
	}
	return ok
}

func (s *Store) GetJob(id string) *SyncJob {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, x := range s.cfg.Jobs {
		if x.ID == id {
			cp := *x
			return &cp
		}
	}
	return nil
}

func (s *Store) ListJobs() []SyncJob {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SyncJob, 0, len(s.cfg.Jobs))
	for _, x := range s.cfg.Jobs {
		out = append(out, *x)
	}
	return out
}

func (s *Store) SetJobStatus(id, status, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.cfg.Jobs {
		if x.ID == id {
			x.LastRun = time.Now().Format(time.RFC3339)
			x.LastStatus = status
			x.LastError = errMsg
			_ = s.saveLocked()
			return
		}
	}
}

func (s *Store) SetJobNextRun(id, ts string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.cfg.Jobs {
		if x.ID == id {
			x.NextRun = ts
			_ = s.saveLocked()
			return
		}
	}
}

// TryLockJob 防止同一任务并发重入；返回是否抢到执行权。
func (s *Store) TryLockJob(id string) bool {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.running[id] {
		return false
	}
	s.running[id] = true
	return true
}

func (s *Store) UnlockJob(id string) {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	delete(s.running, id)
}
