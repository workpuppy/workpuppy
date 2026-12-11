// Pool 账号池核心：结构定义、构造（New/Set* 注入）、在途租约（Acquire/Release）
// 与账号增删（Add/SyncToDir/upsertLocked）。选号/冷却/状态/持久化见同包其他文件。
package pool

import (
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wp/internal/auth"
	"wp/internal/logfmt"
)

type Pool struct {
	mu      sync.RWMutex
	byUID   map[string]*entry
	stateFp string
	// dirty 关键状态有变更：禁用/休养/签到日/冷却/熔断/刷新风控这类会改变选号与任务
	// 行为的字段。落盘上界 = flushInterval（默认 5s）。
	dirty atomic.Bool
	// softDirty 软计数有变更：余额的请求内插估算、成功/失败计数、模型成本台账。
	// 这些数据丢一段不影响判定（余额下次签到/刷新余额由上游权威值覆盖，成本台账有
	// 6h TTL），所以按 softFlushInterval（默认 30s）合并落盘，平时顺手搭关键落盘的
	// 顺风车。为什么分两级：纯接流的部署里每个成功请求都会改这些计数，若随关键状态
	// 每 5s 全量重写 state.json，写放大没有任何收益。
	softDirty atomic.Bool
	// saves 落盘次数（仅测试观测用：验证"软计数合批"与"无变更不写盘"）。
	saves atomic.Int64
	// store 池状态快照镜像（redisstore.Store）；nil = 无需镜像（未配置 Redis / Noop 之外也可能 nil）。
	// SaveState/LoadState 经它接线，与本地 state.json 并存作启动恢复备份。
	store StoreSnapshotter
	// 熔断器调优（SetBreaker 注入；默认值见 defaultBreaker*）。
	breakerThreshold   int
	breakerCooldown    time.Duration
	breakerCooldownMax time.Duration
	// softRateMax 软冷却指数退避的封顶（SetSoftRateMax 注入；默认 defaultSoftRateMax）。
	softRateMax time.Duration
	// creditExhausted 积分耗尽后的冷却时长（SetCreditExhausted 注入；0 = 旧行为
	// 「硬冷却到次日 04:00，等签到恢复」）。配了就只退出这一小段，到期回到候选池
	// —— 用户可能在期间充值、上游也可能刷新额度，挂一整天是浪费。
	creditExhausted time.Duration
	// creditFloor 保底积分（issue #364）：账号可用积分低于该值时不再被选中，
	// 除非没有别的候选（否则阈值设高会直接 503）。`credits > 0` 才判断 —— 0 同时
	// 表示「还没同步到余额」，启动时不能因此把整池排除。0 = 关闭（默认）。
	creditFloor int64
	// costExploreInterval costTier 条件探索窗口（issue #136 方案 a′，SetCostExploreInterval
	// 注入；默认 defaultCostExploreInterval 30m）。tier 0 垄断 + tier 1 存在且距上次
	// 探索 ≥ 窗口时，本次 pick 生效层切 tier 1-only（探索=搭车改道，零新增上游请求）。
	// 0 = 关停（完全回到现状行为）。
	costExploreInterval time.Duration
	// exploreLast 各 (realm, 模型) 的上次探索时刻，键 = realm + "\x1f" + model。
	// 运行态（不持久化，同 lastUsed/usedSeq 口径）：重启归零 → 每个仍冻结的
	// (域, 模型) 多至 1 次即时重探；已毕业号经 ModelCosts 恢复 tier，学费不重付。
	// 只在探索事件时写入（tier 1 枯竭期间停走，陈旧无害）；不做对称清理。
	exploreLast map[string]time.Time
	// costExploreEvents 累计探索事件数（/status 透出；pick 写锁内 ++，无需 atomic）。
	costExploreEvents int64
	// degradeThreshold / degradeCooldown / degradeCooldownMax 连败降权参数
	// （SetDegrade 注入；默认值见 defaultDegrade*，issue #114）。
	degradeThreshold   int
	degradeCooldown    time.Duration
	degradeCooldownMax time.Duration
	// 三因子加权调优（SetWeights 注入；默认值见 defaultIdle*）。
	idleWeightPerHour float64
	idleWeightMax     float64
	// maxInFlight 单账号最大在途请求数；0 = 不限（租约关闭）。
	maxInFlight int
	// maxInFlightGlobal global 域单账号在途上限分档（WAF 403 修复 P1-1：global 域
	// WAF 风控更紧，压低并发）；0 = 未设置，回落 maxInFlight（不分档，零回归）。
	maxInFlightGlobal int
	// randInt64N 仅供测试注入确定性随机源；nil 时用 math/rand/v2 全局源。
	// 生产代码不应设置此字段。
	randInt64N func(n int64) int64
	// onAccountsAdded 「新账号入池」回调（SetAccountsAddedHook 注入；nil = 不通知）。
	// 运行期新增的凭证（扫码加号 / 手工放文件）由 auths 目录监听捡起来，调度器据此
	// 给新号补当天的签到与猫猫旅行——注意回调**必须在池锁之外**触发，否则回调里
	// 读池（scheduler 要 List/CheckedInToday）会自死锁。
	onAccountsAdded func(uids []string)
	// onAccountsRemoved 「账号离池」回调（SetAccountsRemovedHook 注入；nil = 不通知）。
	// 文件被删除/解析失败导致 SyncToDir 剔除账号时触发；接入配置据此同步移除已失效
	// 的账号引用。与新增回调一样必须在锁外触发，且携带离池时的 realm（离池后查不到）。
	onAccountsRemoved func([]RemovedAccount)
	// onAccountsSynced 每次 SyncToDir 完成后触发（SetAccountsSyncedHook 注入）。
	// 不携带变更：接入配置可借此按“auths 文件是否仍存在”做一次幂等对齐——
	// 覆盖“文件-only/缺 token 账号被删”这种池里本来就没有、不会触发 removed 的情况。
	onAccountsSynced func()
	// persistFails 本地 state.json 连续落盘失败计数（仅 saveLocked 在持锁下读写，无需 atomic）。
	// 用于落盘失败的日志节流：首败/每 N 次提醒/恢复各打一条，避免磁盘满时刷屏。
	persistFails int
	// weightOfHook / weightOfMaxHook 仅供测试观测（DeptestOnly）：分别统计 weightOf
	// 被调次数与收到的 maxCredits 口径，验证「单次 pick 只算一次 + 全集口径」的重构
	// 契约（TestWeightOfCalledOncePerPick / TestWeightOfMaxCreditsPassedVerbatim）。
	// 生产恒 nil，零开销（nil 函数调用分支预测友好）。
	weightOfHook    func()
	weightOfMaxHook func(maxCredits int64)
	// pickSeq 选号单调序号源：仅 pick 在持 p.mu 写锁时自增并赋给 entry.usedSeq，
	// 无需 atomic。见 entry.usedSeq 注释（解决 Windows 时钟精度导致的 LRU 失效）。
	pickSeq uint64
	// stopCh 关闭信号：Close 关闭它使 startFlusher 的后台 goroutine 退出。
	// nil = 未启动 flusher（stateFp 为空时 New 不起 flusher）。
	stopCh chan struct{}
	// closeOnce 保证 Close 幂等（多次调用不重复 close channel）。
	closeOnce sync.Once
}

// New 构建池；stateFp 非空时尝试加载旧状态，并启动后台周期性落盘 goroutine。
func New(stateFp string) *Pool {
	p := &Pool{
		byUID:              map[string]*entry{},
		stateFp:            stateFp,
		breakerThreshold:   defaultBreakerThreshold,
		breakerCooldown:    defaultBreakerCooldown,
		breakerCooldownMax: defaultBreakerCooldownMax,
		idleWeightPerHour:  defaultIdleWeightPerHour,
		idleWeightMax:      defaultIdleWeightMax,
		degradeThreshold:   defaultDegradeThreshold,
		degradeCooldown:    defaultDegradeCooldown,
		degradeCooldownMax: defaultDegradeCooldownMax,
		// 探索缺省 30m：tier 0 垄断下的 tier 1 探索窗口（issue #136）。用户经
		// config 显式 "0" 关停（SetCostExploreInterval(0)）。
		costExploreInterval: defaultCostExploreInterval,
		exploreLast:         map[string]time.Time{},
	}
	if stateFp != "" {
		p.load()
		p.startFlusher()
	}
	return p
}

// SetBreaker 注入熔断器参数（main 从 config 解析后调用）。非正值保留原值（用默认）。
func (p *Pool) SetBreaker(threshold int, cooldown, cooldownMax time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if threshold > 0 {
		p.breakerThreshold = threshold
	}
	if cooldown > 0 {
		p.breakerCooldown = cooldown
	}
	if cooldownMax > 0 {
		p.breakerCooldownMax = cooldownMax
	}
}

// SetSoftRateMax 注入软冷却指数退避的封顶时长（main 从 config 解析后调用）。
// 非正值保留原值（用默认 2h），风格同 SetBreaker。
func (p *Pool) SetSoftRateMax(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d > 0 {
		p.softRateMax = d
	}
}

// SetCreditExhausted 注入「积分耗尽后的冷却时长」（cooldown.credit_exhausted）。
// 0 = 不启用（保持「冷却到次日 04:00」的旧行为）。
func (p *Pool) SetCreditExhausted(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creditExhausted = d
}

// SetCreditFloor 设置保底积分（issue #364）：低于该值的账号只作为最后候选。
// 0 或负数 = 关闭。credits==0（未知）不受影响，避免启动时误排除整池。
func (p *Pool) SetCreditFloor(floor int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if floor < 0 {
		floor = 0
	}
	p.creditFloor = floor
}

// creditFloorOKLocked 该账号是否满足保底积分；调用方必须已持有 p.mu。
func (p *Pool) creditFloorOKLocked(e *entry) bool {
	if p.creditFloor <= 0 || e.credits <= 0 {
		return true
	}
	return e.credits >= p.creditFloor
}

// SetCostExploreInterval 注入 costTier 条件探索窗口（main 从 config 解析后调用，
// issue #136）。0 = 关停（完全回到现状行为）；正值覆盖默认 30m。
// 注意：与 SetSoftRateMax「非正值保留默认」不同，0 在这里是**合法值**（关停开关，
// 与 config 的 "0" 关停语义对齐）——不设 0 语义就无法关停探索。
func (p *Pool) SetCostExploreInterval(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d < 0 {
		return // 负值非法，保留现值
	}
	p.costExploreInterval = d
}

// CostExploreStatus 透出探索台账（/status 用）：累计探索事件数 + 各 (域, 模型)
// 的最近探索时刻（键内 \x1f 分隔符输出为 "|"，与 model_costs 行对照即可读出
// 「探索→毕业」全链路）。RLock 只读遍历；map 大小受「服务过的 (域, 模型)」集合
// 约束（与 modelCost 同界，天然有界）。
func (p *Pool) CostExploreStatus() (events int64, last map[string]time.Time) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	last = make(map[string]time.Time, len(p.exploreLast))
	for k, ts := range p.exploreLast {
		// 键 realm+"\x1f"+model → 输出 "|"（JSON 安全可读；\x1f 不可打印）。
		last[strings.ReplaceAll(k, "\x1f", "|")] = ts
	}
	return p.costExploreEvents, last
}

// SetDegrade 注入连败降权参数（main 从 config 解析后调用，issue #114）。
// 非正值保留原值（用默认，见 defaultDegrade*），风格同 SetBreaker/SetSoftRateMax。
func (p *Pool) SetDegrade(threshold int, cooldown, cooldownMax time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if threshold > 0 {
		p.degradeThreshold = threshold
	}
	if cooldown > 0 {
		p.degradeCooldown = cooldown
	}
	if cooldownMax > 0 {
		p.degradeCooldownMax = cooldownMax
	}
}

// SetWeights 注入三因子加权的闲置补偿参数。非正值保留原值（用默认）。
func (p *Pool) SetWeights(idlePerHour, idleMax float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if idlePerHour > 0 {
		p.idleWeightPerHour = idlePerHour
	}
	if idleMax > 0 {
		p.idleWeightMax = idleMax
	}
}

// SetMaxInFlight 注入单账号最大在途请求数；0 = 不限。负值保留原值。
func (p *Pool) SetMaxInFlight(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n >= 0 {
		p.maxInFlight = n
	}
}

// SetMaxInFlightGlobal 注入 global 域单账号在途上限（WAF 403 修复 P1-1 分档）；
// 0 = 未设置，global 账号回落 maxInFlight（不分档）。负值保留原值。
func (p *Pool) SetMaxInFlightGlobal(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n >= 0 {
		p.maxInFlightGlobal = n
	}
}

// inFlightLimit 报告账号的生效在途上限（global 分档优先，回落 maxInFlight）；
// 0 = 不限。调用方需已持 p.mu（或快照过 limit，见 Acquire 注释）。
func (p *Pool) inFlightLimit(e *entry) int {
	if p.maxInFlightGlobal > 0 && e.a.Realm() == "global" {
		return p.maxInFlightGlobal
	}
	return p.maxInFlight
}

// SetStore 注入池状态快照镜像（redisstore.Store）。nil 表示不镜像（纯本地恢复）。
// 必须在 SyncToDir 之前调用，使"择新恢复"发生在账号对齐之前。
func (p *Pool) SetStore(s StoreSnapshotter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.store = s
}

// Acquire 为 uid 占一个在途名额（会话粘性命中后调用）；池上限内返回 true。
// 名额用 entry.inFlight 原子自增，满额返回 false。上限按账号 realm 分档
// （global 档 maxInFlightGlobal，P1-1；未设置回落 maxInFlight）。
func (p *Pool) Acquire(uid string) bool {
	p.mu.RLock()
	e, ok := p.byUID[uid]
	if !ok {
		p.mu.RUnlock()
		return false
	}
	limit := p.inFlightLimit(e)
	p.mu.RUnlock()
	if limit <= 0 {
		// 不限：计数仍累加（供状态观测），但永不拒绝。
		e.inFlight.Add(1)
		return true
	}
	for {
		cur := e.inFlight.Load()
		if cur >= int64(limit) {
			return false
		}
		if e.inFlight.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// Release 释放一个在途名额。幂等减到 0 为止（防重复释放扣成负数）。
func (p *Pool) Release(uid string) {
	p.mu.RLock()
	e, ok := p.byUID[uid]
	p.mu.RUnlock()
	if !ok {
		return
	}
	for {
		cur := e.inFlight.Load()
		if cur <= 0 {
			return
		}
		if e.inFlight.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// SetRandomSource 仅供测试注入确定性随机源；生产代码不应调用。
// 注入源取 n∈[0,n) 后，pickWeighted 的抽签结果完全可预测。
func (p *Pool) SetRandomSource(fn func(n int64) int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.randInt64N = fn
}

// Add 加入账号；已存在则保留原状态、更新凭证（upsert 单账号）。
// 真正的新号会触发「新账号入池」回调（见 SetAccountsAddedHook）。
func (p *Pool) Add(a *auth.Auth) {
	p.mu.Lock()
	_, existed := p.byUID[a.UID]
	ev := p.creditAvailabilityTransitionLocked(a)
	p.upsertLocked(a)
	p.mu.Unlock()
	if ev != nil {
		emitCreditAvailability(ev.uid, ev.realm, ev.available, ev.amount, ev.balance)
	}
	if !existed {
		p.fireAccountsAdded([]string{a.UID})
	}
}

// SetAccountsAddedHook 注册「新账号入池」回调（uids 为本批新增的 UID）。
//
// 用途：运行期新纳管的账号（扫码加号 / 手工放凭证文件）交给调度器补当天的任务。
// 回调在**池锁之外**由触发方 goroutine 同步调用，因此实现里不要做长耗时工作
// （cmd/server 用 go 包了一层）；重复注册覆盖旧回调，传 nil 取消。
func (p *Pool) SetAccountsAddedHook(fn func(uids []string)) {
	p.mu.Lock()
	p.onAccountsAdded = fn
	p.mu.Unlock()
}

// fireAccountsAdded 在锁外触发新账号回调（空列表不触发）。
func (p *Pool) fireAccountsAdded(uids []string) {
	if len(uids) == 0 {
		return
	}
	p.mu.RLock()
	fn := p.onAccountsAdded
	p.mu.RUnlock()
	if fn != nil {
		fn(uids)
	}
}

// RemovedAccount 离池账号（带离池时的 realm，供接入配置决定哪些 key 的模型需要复核）。
type RemovedAccount struct {
	UID   string
	Realm string
}

// SetAccountsRemovedHook 注册「账号离池」回调（本批被剔除的账号）。
func (p *Pool) SetAccountsRemovedHook(fn func([]RemovedAccount)) {
	p.mu.Lock()
	p.onAccountsRemoved = fn
	p.mu.Unlock()
}

// SetAccountsSyncedHook 注册「账号池已与目录对齐」回调（每次 SyncToDir 后）。
// 回调在池锁之外执行；用于让接入配置按“文件是否仍存在”做幂等对齐。
func (p *Pool) SetAccountsSyncedHook(fn func()) {
	p.mu.Lock()
	p.onAccountsSynced = fn
	p.mu.Unlock()
}

// fireAccountsSynced 在锁外触发同步完成回调。
func (p *Pool) fireAccountsSynced() {
	p.mu.RLock()
	fn := p.onAccountsSynced
	p.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// fireAccountsRemoved 在锁外触发离池回调（空列表不触发）。
func (p *Pool) fireAccountsRemoved(removed []RemovedAccount) {
	if len(removed) == 0 {
		return
	}
	p.mu.RLock()
	fn := p.onAccountsRemoved
	p.mu.RUnlock()
	if fn != nil {
		fn(removed)
	}
}

// SyncToDir 用最新扫描结果对齐池：新账号加入、消失的账号剔除（状态保留）。
// 剔除结果持久化回 state.json，避免已删账号在下次启动时被 load() 复活。
// 新增的 UID 会触发「新账号入池」回调（见 SetAccountsAddedHook）；
// 被剔除的 UID 会触发「账号离池」回调（见 SetAccountsRemovedHook）。
func (p *Pool) SyncToDir(auths []*auth.Auth) {
	added := make([]string, 0, len(auths))
	var availEvents []creditAvailabilityEvent
	p.mu.Lock()
	seen := make(map[string]bool, len(auths))
	for _, a := range auths {
		seen[a.UID] = true
		if _, ok := p.byUID[a.UID]; !ok {
			added = append(added, a.UID)
		}
		if ev := p.creditAvailabilityTransitionLocked(a); ev != nil {
			availEvents = append(availEvents, *ev)
		}
		p.upsertLocked(a)
	}
	changed := false
	var removed []RemovedAccount
	for uid, e := range p.byUID {
		if !seen[uid] {
			removed = append(removed, RemovedAccount{UID: uid, Realm: e.a.Realm()})
			delete(p.byUID, uid)
			changed = true
		}
	}
	sort.Slice(removed, func(i, j int) bool { return removed[i].UID < removed[j].UID })
	if changed {
		p.saveLocked()
	}
	p.mu.Unlock()
	// 可用性跃迁在锁外上报：账本回调可能写盘，不能在池锁内做。
	for _, ev := range availEvents {
		emitCreditAvailability(ev.uid, ev.realm, ev.available, ev.amount, ev.balance)
	}
	p.fireAccountsAdded(added)
	p.fireAccountsRemoved(removed)
	p.fireAccountsSynced()
}

// creditAvailabilityEvent 一次「凭证失效/回池」跃迁（供锁外上报日账本）。
type creditAvailabilityEvent struct {
	uid       string
	realm     string
	available bool
	amount    int64
	balance   int64
}

// creditAvailabilityTransitionLocked 在换凭证前判定 token_invalid 的跃迁：
//   - 旧凭证失效、新凭证有效 → 回池，记获得（按当前余额，Q3B）；
//   - 旧凭证有效、新凭证失效 → 失效，记核销（按当前余额）。
//
// 正常失效走 MarkTokenInvalid（上游 401/12153），这里兜住「重新扫码/接码覆盖
// auth 文件」与「手工改 auth 文件」两条路径。调用方必须已持 p.mu；返回的事件
// 必须在锁外 emit（账本回调可能落盘）。
func (p *Pool) creditAvailabilityTransitionLocked(a *auth.Auth) *creditAvailabilityEvent {
	e, ok := p.byUID[a.UID]
	if !ok || e.a == nil {
		return nil
	}
	// 启动时从 state.json 恢复的占位凭证不是一次真实跃迁：真凭证替换它时
	// 只记录当前状态，核销交给 pool.Configure 之后的 BackfillVoidedCredits。
	if e.placeholder {
		return nil
	}
	oldInvalid := e.a.TokenInvalidValue()
	newInvalid := a.TokenInvalidValue()
	switch {
	case !oldInvalid && newInvalid && e.credits > 0 && e.voidedCredits == 0:
		e.voidedCredits = e.credits
		p.dirty.Store(true)
		return &creditAvailabilityEvent{uid: a.UID, realm: a.Realm(), available: false, amount: e.credits, balance: 0}
	case oldInvalid && !newInvalid && e.voidedCredits > 0:
		amount := e.credits
		e.voidedCredits = 0
		p.dirty.Store(true)
		return &creditAvailabilityEvent{uid: a.UID, realm: a.Realm(), available: true, amount: amount, balance: amount}
	}
	return nil
}

// reasonIsCredential 判定一条系统禁用原因是否属于「凭证被上游拒绝」。
//
// 用途：新凭证到达时只自动解除这一类禁用（12153 session dead / 401 auth rejected）。
// WAF 403、11140 账号封禁、渠道校验这些即使重登也救不回来，自动解除只会让死号
// 反复被选中——那些仍需人工判断。
func reasonIsCredential(reason string) bool {
	r := strings.ToLower(reason)
	for _, marker := range []string{"12153", "session dead", "auth rejected", "401"} {
		if strings.Contains(r, marker) {
			return true
		}
	}
	return false
}

// upsertLocked 更新或插入单个账号；已存在则只换凭证、保留 credits/cooling 状态。
// 调用方必须已持有 p.mu；Add 与 SyncToDir 共用此 upsert 逻辑。
func (p *Pool) upsertLocked(a *auth.Auth) {
	if e, ok := p.byUID[a.UID]; ok {
		// 新凭证到达（重新扫码/接码覆盖了 auth 文件）→ 凭证失效标记随文件一起"归零"：
		// 新 Auth 里没有 token_invalid 键，换上去就干净了；反之若文件仍带标记
		// （watcher 只是重扫同一份死凭证），新 Auth 依然带标记，失效状态维持。
		// 这里只需要处理池侧状态：连续凭证失败计数清零 + 凭证类系统禁用自动解除。
		//
		// 判据只看 accessToken 是否**真的变了**：watcher 在目录任何变化时都会整份
		// 重解析，若按"文件被读过/被 touch"就放行，一个只被 touch 的死号会被反复
		// 放回池里打上游。用 AccessTokenValue() 取值（e.a 的 token 由 refresh 在 a.mu
		// 内改写，直读字段会构成数据竞争；本函数只持 p.mu）。
		if oldTok := e.a.AccessTokenValue(); a.AccessTokenValue() != "" && a.AccessTokenValue() != oldTok {
			p.clearCredentialFailuresLocked(e, a)
		}
		e.a = a // 保留 credits/cooling 状态
		e.placeholder = false
		return
	}
	p.byUID[a.UID] = &entry{a: a}
}

// clearCredentialFailuresLocked 新凭证到达时清掉「旧凭证的失败史」：连续凭证失败计数
// 归零，凭证类系统禁用自动解除（用户诉求正是"重登即恢复"）。调用方必须已持 p.mu。
//
// 只动凭证类：手工禁用与 WAF/11140 封禁不受影响 —— 那些重登也救不回来，自动解除
// 只会让死号反复被选中。凭证失效标记本身不在这里清：它跟着 e.a 换新自动消失。
func (p *Pool) clearCredentialFailuresLocked(e *entry, a *auth.Auth) {
	if e.sessionDeadFails != 0 {
		e.sessionDeadFails = 0
		p.dirty.Store(true)
		log.Printf("INFO: [pool] %s 收到新凭证（auth 文件已更新）→ 连续凭证失败计数清零",
			logfmt.Label(a.UID, a.Nickname))
	}
	if e.disabled && e.disabledSource == DisabledBySystem && reasonIsCredential(e.reason) {
		wasReason := e.reason
		p.setDisabledLocked(e, false, "", "")
		log.Printf("INFO: [pool] %s 新凭证到达 → 同时解除凭证类系统禁用（原：%s）",
			logfmt.Label(a.UID, a.Nickname), wasReason)
	}
}
