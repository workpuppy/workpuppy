// Package accesskey 管理下游接入 key：每个 key 独立授权「可调用的账号」与
// 「可用的模型」。
//
// 为什么单独成包、并且不放进 config.json：接入 key 是**运行期运维数据**（在管理
// 后台随时增删改），不是启动配置——写进 config.json 就意味着改一次要重启容器，
// 也没法给每把 key 存自己的账号/模型白名单。落盘文件与 state.json 同目录
// （data/access-keys.json），权限 0600：文件里是**明文**密钥，与旧 config.api_key
// 同口径，方便运维随时复制；拖库风险由宿主机权限与 admin 面鉴权承担。
//
// 与旧 api_key 的语义差异：旧 key 只有「能用 / 不能用」两态；这里的每把 key 自带
// 两个白名单，选号、会话粘性、/v1/models、/status 都按它过滤（见 pool.Scope 与
// server.withAccessKey）。**空列表 = 该维度全部拒绝**（显式授权，避免漏配把整池
// 放出去）；要放开某维度必须显式勾选「全部账号 / 全部模型」。
package accesskey

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"wp/internal/atomicfile"
)

// FileName 接入 key 的落盘文件名。cmd/server 与本地运维 CLI 共用这一处，
// 避免各自拼字面量（改名时只改这里）。
const FileName = "access-keys.json"

// PathFor 返回与配置文件同目录的接入 key 文件路径。
//
// 本地运维 CLI（stats / acct / login）按这个约定找 key：config.json 与
// access-keys.json 同为 data 目录下的运行期数据，运维只需指定 -config 一处。
func PathFor(configPath string) string {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return FileName
	}
	dir := filepath.Dir(configPath)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, FileName)
}

// FirstEnabledSecret 读取 path 指向的密钥文件并返回第一把启用 key 的明文。
//
// 仅供本地运维 CLI（/status、/v1/stats 这类只读视图）使用：它们只需要一把能通过
// 数据面鉴权的 key，没有"选哪把"的业务语义。文件不存在/没有启用 key → 空串。
// 网关进程自己不用这个函数（启动时整份 Load 进 Store）。
func FirstEnabledSecret(path string) (string, error) {
	st := New(path)
	if err := st.Load(); err != nil {
		return "", err
	}
	for _, k := range st.List() {
		if k.Enabled {
			return k.Key, nil
		}
	}
	return "", nil
}

const (
	fileVersion = 1
	maxNameLen  = 64
	maxListLen  = 1000
	maxUIDLen   = 80
	maxModelLen = 200
)

// secretPattern 客户端 API Key 的格式：sk- 前缀 + 32–61 位字母/数字。
//
// 生成规则固定为 sk- + 32 位；编辑允许用户改长一点（总长最多 64，即 body 最多 61），
// 但不允许更短/其它字符。旧版本生成的 wp-xxx key 不再自动生成，但已落盘的旧 key
// 仍然可以正常鉴权与编辑（编辑时只有“真正改动”才会按新规则校验）。
const (
	secretPrefix   = "sk-"
	secretBodyLen  = 32
	secretMaxTotal = 64
	secretAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

var secretPattern = regexp.MustCompile(`^sk-[A-Za-z0-9]{32,61}$`)

// validateSecret 校验编辑/自定义的客户端 key。调用方负责先 TrimSpace。
//
// 单独拆出来是为了让 Create（自定义值）与 Update（编辑改动）共用同一口径；
// 长度错误先报，文案里明确“含 sk- 前缀”，避免用户只数后半段。
func validateSecret(secret string) error {
	if len(secret) > secretMaxTotal {
		return invalid("Key 总长度不能超过 %d 个字符（含 sk- 前缀）", secretMaxTotal)
	}
	if !secretPattern.MatchString(secret) {
		return invalid("Key 必须是 sk- 开头，后接 32–61 位大小写字母或数字")
	}
	return nil
}

// ErrNotFound 目标 key 不存在（管理面映射为 404）。
var ErrNotFound = errors.New("access key not found")

// ErrConflict 密钥文本已存在（管理面映射为 409）。
var ErrConflict = errors.New("access key secret already exists")

// ValidationError 输入不合法（管理面映射为 400，文案可直接给用户看）。
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

func invalid(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

// Key 一把下游接入 key 及其授权范围。
type Key struct {
	// ID 稳定内部标识（生成后不变），用作管理面 URL 段与会话粘性的命名空间。
	ID string `json:"id"`
	// Name 备注名，只用于管理后台展示。
	Name string `json:"name"`
	// Key 明文密钥（下游用 Authorization: Bearer <Key> 调用）。
	Key string `json:"key"`
	// Enabled false = 立即失效（保留配置，便于临时停用而不是删除）。
	Enabled bool `json:"enabled"`
	// Realm 版本：cn（默认）/ global。key 只能调用该区域的账号与模型；
	// 旧文件缺省该字段时按 cn 处理（与数据面「裸名=cn」口径一致）。
	Realm string `json:"realm"`

	// AllAccounts true = 允许所有账号（含以后新加入的号）；false 时只看 Accounts。
	// 与「空列表 = 全部拒绝」配合：两个都为 false/空 → 该 key 一把账号都用不了。
	AllAccounts bool `json:"all_accounts"`
	// AllModels true = 允许所有模型（含上游以后新增的）；false 时只看 Models。
	AllModels bool `json:"all_models"`

	// Accounts 允许调用的账号 UID 白名单（AllAccounts=false 时生效）。
	Accounts []string `json:"accounts"`
	// Models 允许调用的模型 ID 白名单（与 /v1/models 的 id 同形，含 cn:/global:
	// 前缀）。匹配规则见 AllowsModel：裸名与 cn: 等价，global: 必须单独勾选。
	Models []string `json:"models"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AllowsAccount 报告账号是否在该 key 的授权范围内。
func (k Key) AllowsAccount(uid string) bool {
	if k.AllAccounts {
		return true
	}
	for _, u := range k.Accounts {
		if u == uid {
			return true
		}
	}
	return false
}

// AllowsModel 报告请求里的 model 是否在该 key 的授权范围内。
//
// 匹配口径（与产品约定一致）：
//   - 白名单项按 /v1/models 的完整 id 存储（cn:xxx / global:xxx）；
//   - 请求里的裸名等价于 cn: 前缀（老客户端不带前缀，不能因此被拒）；
//   - 跨域仍需分别勾选：勾了 cn:xxx 不代表允许 global:xxx。
func (k Key) AllowsModel(model string) bool {
	realm, bare := SplitModel(model)
	// 版本约束：global key 不能调 cn 模型，反之亦然（裸名按 cn 解释）。
	// Realm 为空只可能来自旧文件/测试零值；加载时 normalizeStored 会补 cn。
	if k.Realm != "" && realm != k.Realm {
		return false
	}
	if k.AllModels {
		return true
	}
	if bare == "" {
		return false
	}
	for _, m := range k.Models {
		mr, mb := SplitModel(m)
		if mr == realm && mb == bare {
			return true
		}
	}
	return false
}

// SplitModel 解析网关模型名协议："[realm:]model"。
//
// 取第一个 ":"，前段恰为 "cn"/"global"（大小写敏感）才剥离；否则视为裸名，
// realm=cn、bare=原串。与 internal/server.resolveModel 同口径——后者已改为直接
// 调用本函数，保证两处不会各写一份而漂移。
func SplitModel(model string) (realm, bare string) {
	idx := strings.IndexByte(model, ':')
	if idx < 0 {
		return "cn", model
	}
	prefix := model[:idx]
	if prefix != "cn" && prefix != "global" {
		return "cn", model
	}
	return prefix, model[idx+1:]
}

// DefaultReloadInterval 接入 key 文件的外部变更回读周期。与「整点整分第 0/30 秒」
// 对齐（Unix 时间按 30s 截断），兼顾性能与准实时：手工改文件最多 30s 生效。
const DefaultReloadInterval = 30 * time.Second

// Store 接入 key 的并发安全存储（内存 + 原子落盘）。
//
// path 为空 = 仅内存（测试与纯 API 部署）；非空时每次写操作都整份原子重写文件，
// 与项目里其它运行期数据（state.json / credit-daily.json）保持一致的落盘风格。
type Store struct {
	mu   sync.RWMutex
	path string
	keys map[string]Key // id → Key
	// lastRaw 最近一次成功读/写的原始文件内容。RunReload 每 30s 读文件，
	// 与它相同则直接返回（避免无变更时反复解析与日志）。
	lastRaw []byte
}

// New 构造存储；path 为空表示不落盘。构造后需调用 Load 读取已有文件。
func New(path string) *Store {
	return &Store{path: path, keys: map[string]Key{}}
}

// Path 返回落盘路径（观测/排障用；空 = 内存态）。
func (s *Store) Path() string { return s.path }

// Load 读取落盘文件。文件不存在视为空存储（首次启动的正常形态）；解析失败返回
// 错误，由调用方决定是否阻断启动——密钥文件损坏时**不应静默当成空**，否则所有
// 下游会突然 401，排障却没有线索。
func (s *Store) Load() error {
	if s.path == "" {
		return nil
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.keys = map[string]Key{}
		s.lastRaw = nil
		return nil
	}
	if err != nil {
		return err
	}
	var doc fileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("解析 %s: %w", s.path, err)
	}
	next := make(map[string]Key, len(doc.Keys))
	for _, k := range doc.Keys {
		k = normalizeStored(k)
		if k.ID == "" || k.Key == "" {
			log.Printf("WARN: [accesskey] 忽略 %s 里缺少 id/key 的条目（name=%q）", s.path, k.Name)
			continue
		}
		next[k.ID] = k
	}
	s.mu.Lock()
	s.keys = next
	s.lastRaw = append(s.lastRaw[:0], raw...)
	s.mu.Unlock()
	return nil
}

// Reload 从本地文件回读并覆盖内存配置（供每 30s 的对齐巡检使用）。
//
// 语义：
//   - 文件内容与上次读/写一致 → 直接返回（零解析、零日志）；
//   - 文件是合法 JSON → 整份替换内存，外部改文件即生效；
//   - 文件坏/不可读 → 返回错误并**保留内存配置**（不能因为一次半截写入让全站 401）；
//   - 文件被删除 → 清空内存（文件是配置真相；日志给出明确 WARN）。
//
// API 写入走 saveLocked，会同时更新 keys 与 lastRaw，因此巡检不会用旧文件
// 覆盖刚通过接口做的修改。整个读+解析在写锁内完成，避免与 API 写并发交错。
func (s *Store) Reload() error {
	if s.path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if len(s.keys) == 0 {
				s.lastRaw = nil
				return nil
			}
			s.keys = map[string]Key{}
			s.lastRaw = nil
			log.Printf("WARN: [accesskey] %s 已被删除，内存中的接入 key 已清空（下游将 401）", s.path)
			return nil
		}
		return err
	}
	if bytes.Equal(raw, s.lastRaw) {
		return nil
	}
	var doc fileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		// 记下坏内容：同一份坏文件不每 30s 重复解析/刷日志；文件再变才重试。
		s.lastRaw = append(s.lastRaw[:0], raw...)
		return fmt.Errorf("解析 %s: %w", s.path, err)
	}
	next := make(map[string]Key, len(doc.Keys))
	for _, k := range doc.Keys {
		k = normalizeStored(k)
		if k.ID == "" || k.Key == "" {
			continue
		}
		next[k.ID] = k
	}
	s.keys = next
	s.lastRaw = append(s.lastRaw[:0], raw...)
	log.Printf("[accesskey] 已从 %s 重新加载 %d 把接入 key（每 30s 对齐回读）", s.path, len(next))
	return nil
}

// RunReload 每 interval 从文件回读一次，直到 ctx 结束。第一次检查对齐到下一个
// 「整 30 秒」边界（:00/:30），启动时已有一次 Load，不必立刻重复。
// interval<=0 用 DefaultReloadInterval；path 为空（纯内存）直接返回。
func (s *Store) RunReload(ctx context.Context, interval time.Duration) {
	if s.path == "" {
		return
	}
	if interval <= 0 {
		interval = DefaultReloadInterval
	}
	for {
		t := time.NewTimer(time.Until(nextAligned(time.Now(), interval)))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
			if err := s.Reload(); err != nil {
				log.Printf("WARN: [accesskey] 回读 %s 失败（保留内存配置）: %v", s.path, err)
			}
		}
	}
}

// nextAligned 返回 now 之后最近的一个 interval 整数倍时刻（Unix 时间轴）。
// 30s 的整数倍在所有固定偏移时区里都落在 :00/:30（偏移是 30s 的整数倍）。
func nextAligned(now time.Time, interval time.Duration) time.Time {
	next := now.Truncate(interval).Add(interval)
	if !next.After(now) {
		next = next.Add(interval)
	}
	return next
}

// fileDoc 落盘结构。带 version 是为了将来扩展（迁移时能识别旧格式）；
// 读出时不校验版本——未知版本按同构处理，字段缺省即零值。
type fileDoc struct {
	Version int   `json:"version"`
	Keys    []Key `json:"keys"`
}

// List 返回全部 key（按创建时间、ID 稳定排序），含明文密钥（仅管理面使用）。
func (s *Store) List() []Key {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Key, 0, len(s.keys))
	for _, k := range s.keys {
		out = append(out, k)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Count 返回 key 数量（启动日志用）。
func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.keys)
}

// Get 按 ID 取 key。
func (s *Store) Get(id string) (Key, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k, ok := s.keys[id]
	return k, ok
}

// Lookup 按明文密钥查找（数据面鉴权入口）。
//
// 用常量时间比较：与旧 api_key 的鉴权同口径，避免公网暴露下按响应时间逐字节
// 探测密钥前缀。遍历全部条目（不提前 return），使命中位置也不产生时间差。
func (s *Store) Lookup(secret string) (Key, bool) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return Key{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var found Key
	hit := 0
	for _, k := range s.keys {
		if subtle.ConstantTimeCompare([]byte(k.Key), []byte(secret)) == 1 {
			found = k
			hit = 1
		}
	}
	return found, hit == 1
}

// Input 创建/更新 key 的入参（管理面请求体同构）。
//
// Secret：创建时为空 = 自动生成 sk- + 32 位字母/数字；非空 = 用指定值（须符合
// sk- + 32–61 位字母/数字、总长≤64）。更新时非空（trim 后）且与原值不同 = 改 key，
// 空/纯空白/与原值相同 = 保持原 key。换密钥也可以走 Regenerate（随机生成）。
type Input struct {
	Name        string   `json:"name"`
	Realm       string   `json:"realm"` // 空 = cn
	Secret      string   `json:"secret,omitempty"`
	Enabled     *bool    `json:"enabled,omitempty"`
	AllAccounts bool     `json:"all_accounts"`
	AllModels   bool     `json:"all_models"`
	Accounts    []string `json:"accounts"`
	Models      []string `json:"models"`
}

// Create 新建一把 key（默认启用）。
func (s *Store) Create(in Input) (Key, error) {
	realm, name, accounts, models, err := validateInput(in)
	if err != nil {
		return Key{}, err
	}
	secret := strings.TrimSpace(in.Secret)
	if secret == "" {
		if secret, err = generateSecret(); err != nil {
			return Key{}, err
		}
	} else if err := validateSecret(secret); err != nil {
		return Key{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secretTakenLocked(secret) {
		return Key{}, ErrConflict
	}
	id, err := s.newIDLocked()
	if err != nil {
		return Key{}, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	now := time.Now().UTC()
	k := Key{
		ID:          id,
		Name:        name,
		Key:         secret,
		Enabled:     enabled,
		Realm:       realm,
		AllAccounts: in.AllAccounts,
		AllModels:   in.AllModels,
		Accounts:    accounts,
		Models:      models,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	s.keys[id] = k
	if err := s.saveLocked(); err != nil {
		delete(s.keys, id) // 落盘失败不让内存先行（否则重启后"消失"）
		return Key{}, err
	}
	return k, nil
}

// Update 更新名称/启用态/授权范围；Secret 非空（trim 后）时同时改密钥。
//
// 密钥编辑的语义与产品约定一致：新增走自动生成，编辑时**只要填了非空值就视为
// 要改 key**；留空/纯空白 = 保持原 key 不变。改完旧 key 立即失效（下游必须换）。
// 密钥冲突回 ErrConflict，由管理面映射成 409。
func (s *Store) Update(id string, in Input) (Key, error) {
	realm, name, accounts, models, err := validateInput(in)
	if err != nil {
		return Key{}, err
	}
	secret := strings.TrimSpace(in.Secret)
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.keys[id]
	if !ok {
		return Key{}, ErrNotFound
	}
	if secret != "" && secret != cur.Key {
		if err := validateSecret(secret); err != nil {
			return Key{}, err
		}
		if s.secretTakenLocked(secret) {
			return Key{}, ErrConflict
		}
	}
	prev := cur
	cur.Name = name
	cur.Realm = realm
	cur.AllAccounts = in.AllAccounts
	cur.AllModels = in.AllModels
	cur.Accounts = accounts
	cur.Models = models
	if secret != "" {
		cur.Key = secret
	}
	if in.Enabled != nil {
		cur.Enabled = *in.Enabled
	}
	cur.UpdatedAt = time.Now().UTC()
	s.keys[id] = cur
	if err := s.saveLocked(); err != nil {
		s.keys[id] = prev
		return Key{}, err
	}
	return cur, nil
}

// SetEnabled 只切换启用态（管理面「停用/启用」按钮）。
func (s *Store) SetEnabled(id string, enabled bool) (Key, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.keys[id]
	if !ok {
		return Key{}, ErrNotFound
	}
	prev := cur
	cur.Enabled = enabled
	cur.UpdatedAt = time.Now().UTC()
	s.keys[id] = cur
	if err := s.saveLocked(); err != nil {
		s.keys[id] = prev
		return Key{}, err
	}
	return cur, nil
}

// Regenerate 换一把新密钥（其它字段不动），用于密钥泄露后的轮换。
func (s *Store) Regenerate(id string) (Key, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.keys[id]
	if !ok {
		return Key{}, ErrNotFound
	}
	for i := 0; i < 5; i++ {
		secret, err := generateSecret()
		if err != nil {
			return Key{}, err
		}
		if s.secretTakenLocked(secret) {
			continue
		}
		prev := cur
		cur.Key = secret
		cur.UpdatedAt = time.Now().UTC()
		s.keys[id] = cur
		if err := s.saveLocked(); err != nil {
			s.keys[id] = prev
			return Key{}, err
		}
		return cur, nil
	}
	return Key{}, fmt.Errorf("生成唯一密钥失败（重试 5 次）")
}

// Delete 删除 key（立即失效）。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.keys[id]
	if !ok {
		return ErrNotFound
	}
	delete(s.keys, id)
	if err := s.saveLocked(); err != nil {
		s.keys[id] = cur
		return err
	}
	return nil
}

// saveLocked 整份原子落盘（tmp + fsync + rename），调用方必须已持写锁。
// 0600：文件里是明文密钥；目录不存在时补建（首次在空 data 目录里创建 key）。
//
// 走 atomicfile：密钥文件同样不能"rename 了但内容没落盘"——断电后一份 0 字节的
// access-keys.json 会让所有下游突然 401，而文件本身看起来还在。
func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	doc := fileDoc{Version: fileVersion, Keys: s.sortedLocked()}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := atomicfile.Write(s.path, raw, 0o600); err != nil {
		return err
	}
	// 与 RunReload 的“内容未变则跳过”共用同一份快照：接口写入后巡检不会
	// 再把它当成外部变更重复解析/打日志。
	s.lastRaw = append(s.lastRaw[:0], raw...)
	return nil
}

// Prune 对每把 key 执行裁剪回调，并把变更一次性原子落盘。
//
// 与 Update 的区别：裁剪是**系统维护**而非用户编辑，允许把 accounts/models 裁成空
// （key 保持启用但不可用），因此不跑 validateInput。回调在写锁内执行，必须只做
// 内存筛选、不能访问网络/长时间阻塞；需要探测上游时先在外面算好删除集合。
// 保存失败会回滚整批修改，避免内存与文件不一致。
func (s *Store) Prune(fn func(Key) (Key, bool)) ([]Key, error) {
	if fn == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	backup := make(map[string]Key, len(s.keys))
	for id, k := range s.keys {
		backup[id] = k
	}
	now := time.Now().UTC()
	changed := make([]Key, 0)
	for id, cur := range s.keys {
		next, ok := fn(cur)
		if !ok {
			continue
		}
		next.ID = cur.ID
		next.Key = cur.Key
		next.CreatedAt = cur.CreatedAt
		next.UpdatedAt = now
		s.keys[id] = next
		changed = append(changed, next)
	}
	if len(changed) == 0 {
		return nil, nil
	}
	if err := s.saveLocked(); err != nil {
		s.keys = backup
		return nil, err
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].ID < changed[j].ID })
	return changed, nil
}

// sortedLocked 与 List 同序，供落盘输出稳定（diff 友好）。调用方必须已持锁。
func (s *Store) sortedLocked() []Key {
	out := make([]Key, 0, len(s.keys))
	for _, k := range s.keys {
		out = append(out, k)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Store) secretTakenLocked(secret string) bool {
	for _, k := range s.keys {
		if k.Key == secret {
			return true
		}
	}
	return false
}

func (s *Store) newIDLocked() (string, error) {
	for i := 0; i < 5; i++ {
		buf := make([]byte, 8)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		id := "ak_" + hex.EncodeToString(buf)
		if _, exists := s.keys[id]; !exists {
			return id, nil
		}
	}
	return "", fmt.Errorf("生成唯一 key id 失败（重试 5 次）")
}

// generateSecret 生成 sk- + 32 位字母/数字（约 190 bit 熵）。
//
// 用 crypto/rand.Int 逐字符取值而不是 byte%62：后者 256 % 62 != 0，会让前 8 个
// 字符出现频率略高；认证密钥不做这种“微小偏差”的假设。
func generateSecret() (string, error) {
	var sb strings.Builder
	sb.Grow(len(secretPrefix) + secretBodyLen)
	sb.WriteString(secretPrefix)
	max := big.NewInt(int64(len(secretAlphabet)))
	for i := 0; i < secretBodyLen; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		sb.WriteByte(secretAlphabet[n.Int64()])
	}
	return sb.String(), nil
}

// validateInput 归一化并校验授权范围。空列表 + 未勾「全部」= 显式拒绝，
// 直接报错而不是静默放行——这正是「漏配等于全权」的防线。
//
// Realm 为空 → cn（新界面默认中国）；非法值报错。模型白名单必须与 key 版本一致，
// 避免 cn key 里塞 global:xxx 这种运行期永远不会生效的配置。
func validateInput(in Input) (realm, name string, accounts, models []string, err error) {
	realm = strings.ToLower(strings.TrimSpace(in.Realm))
	if realm == "" {
		realm = "cn"
	}
	if realm != "cn" && realm != "global" {
		return "", "", nil, nil, invalid("版本只能是 cn 或 global")
	}
	name = strings.TrimSpace(in.Name)
	if name == "" {
		name = "未命名接入"
	}
	if utf8.RuneCountInString(name) > maxNameLen {
		return "", "", nil, nil, invalid("名称最长 %d 个字符", maxNameLen)
	}
	accounts = cleanList(in.Accounts)
	models = cleanList(in.Models)
	if len(accounts) > maxListLen {
		return "", "", nil, nil, invalid("账号最多 %d 个", maxListLen)
	}
	if len(models) > maxListLen {
		return "", "", nil, nil, invalid("模型最多 %d 个", maxListLen)
	}
	for _, uid := range accounts {
		if len(uid) > maxUIDLen {
			return "", "", nil, nil, invalid("账号 UID 过长（%d > %d）：%s", len(uid), maxUIDLen, uid)
		}
	}
	for _, m := range models {
		if utf8.RuneCountInString(m) > maxModelLen {
			return "", "", nil, nil, invalid("模型 ID 过长（%d > %d）：%s", utf8.RuneCountInString(m), maxModelLen, m)
		}
		if mr, _ := SplitModel(m); mr != realm {
			return "", "", nil, nil, invalid("模型 %s 不属于版本 %s", m, realm)
		}
	}
	if !in.AllAccounts && len(accounts) == 0 {
		return "", "", nil, nil, invalid("至少选择一个账号（或勾选「全部账号」）")
	}
	if !in.AllModels && len(models) == 0 {
		return "", "", nil, nil, invalid("至少选择一个模型（或勾选「全部模型」）")
	}
	return realm, name, accounts, models, nil
}

// cleanList 去空白、去空项、去重，保持原顺序（界面勾选顺序即落盘顺序）。
func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// normalizeStored 读取期清洗：只做无副作用的归一（不因坏条目丢整份配置）。
// 空列表保留原样（该维度按「全部拒绝」处理），由管理界面引导用户补勾。
func normalizeStored(k Key) Key {
	k.Name = strings.TrimSpace(k.Name)
	k.Key = strings.TrimSpace(k.Key)
	k.Realm = strings.ToLower(strings.TrimSpace(k.Realm))
	if k.Realm != "global" {
		k.Realm = "cn" // cn / 空 / 脏值一律回落 cn（与裸名=cn 口径一致）
	}
	k.Accounts = cleanList(k.Accounts)
	k.Models = cleanList(k.Models)
	return k
}
