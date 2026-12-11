// 账号状态演进与查询：禁用/12153 连续计数判定、成功与错误入账、复活解冻，
// 以及状态查询（Status/AvailableUIDs/PickByUIDForModel/CountsDetailed/ServableNow/List）。
package pool

import (
	"log"
	"sort"
	"time"

	"wp/internal/auth"
	"wp/internal/logfmt"
)

// Disable 永久禁用（session 死亡 / 账号级授权封禁），需人工重登后手工恢复或文件替换。
// 经 disableLocked：置 disabled 并清冷却域（until/coolKind/softStreak/modelCooldowns），
// 熔断器保留（熔断是连续 5xx 信号，与授权/session 正交，见 transition.go）。
func (p *Pool) Disable(uid, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		p.disableLocked(e, reason)
	}
}

// NoteSessionDead 记录一次 ErrSessionDead（12153）——**不立即禁用**。
// 旧行为一次 12153 即 Disable，但 12153 会被临时性触发（网络抖动/上游闪断/refresh
// 竞态），一次失败就永久杀号会误杀健康账号（P0-1 侦察：13 个 disabled 号全部 refresh
// 成功，是历史误判的受害者）。改为连续 sessionDeadThreshold 次才禁用：
// 计数 +1，达到阈值 → Disable（reason=12153 session dead）并清计数；
// refresh 成功 / 任意成功 / 手工复活 → ClearSessionDead 清计数。
// 返回 true 表示本次已达阈值并完成禁用。
// 即使账号已 disabled，计数仍累计并返回 false 前 N-1 次——但 keepalive 会跳过
// disabled 号，实际只有「已 disabled 后复活且计数未清」这类场景才会走到这里。
func (p *Pool) NoteSessionDead(uid string) bool {
	return p.NoteAuthFailure(uid, sessionDeadReason)
}

// NoteAuthFailure 记录一次**账号级授权失败**——12153 session 失效（ErrSessionDead）
// 与「无 12153 的纯 401」（ErrAuthRejected）共用同一套连续计数：
// 计数 +1，达到 sessionDeadThreshold → Disable（reason 由调用方给出）并清计数。
//
// 为什么两类共用一套计数：两者表达的是同一件事（凭证被上游拒绝），只是上游的
// 响应形态不同 —— 有业务码 12153 时能直接定性，没有时（APISIX 网关 401 页 / 空体）
// 只能靠连续命中来区分「偶发抖动」与「真失效」。共用计数意味着同一账号先撞 2 次
// 12153 再撞 1 次纯 401 也会被判死，这正是期望行为（凭证状态不会自己好转）。
func (p *Pool) NoteAuthFailure(uid, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.sessionDeadFails++
	if e.sessionDeadFails < sessionDeadThreshold {
		p.dirty.Store(true)
		return false
	}
	e.sessionDeadFails = 0
	p.disableLocked(e, reason)
	return true
}

// ClearSessionDead 清连续 12153 计数——账号被证明未死的任何时刻调用：
// refresh 成功（RunKeepaliveNow）、chat 成功（NoteSuccess）、手工启用（ClearDisabled）。
func (p *Pool) ClearSessionDead(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok && e.sessionDeadFails != 0 {
		e.sessionDeadFails = 0
		p.dirty.Store(true)
	}
}

// MarkTokenInvalid 懒判定「这份凭证已经不可用」：上游任一次调用返回 401
// （auth_rejected，含 APISIX 拦截页）或 12153（session dead）即置位，账号**立即**
// 退出选号与全部自动任务（签到/旅行/上报/保活/开学季），账号页显示 ⚠️ 与
// 「凭证失效」徽章。
//
// 为什么不再等连续 N 次：401/12153 是凭证级终态（不是限流/抖动），让死号继续被
// 选中只会继续白打上游、继续推高风控分。连续计数（sessionDeadFails）保留作观测与
// 兜底（钩子没接线的嵌入场景仍走老路径）。
//
// 写入位置：**内存 + auth 文件双写**（Auth.TokenInvalid，文件顶层 token_invalid 键）——
// 重启后标记跟着文件恢复，不会"部署一下就复活"；重新扫码/接码覆盖文件后标记随文件
// 一起消失。解除条件见 ClearTokenInvalid。返回 (found, changed)。
func (p *Pool) MarkTokenInvalid(uid, reason string) (found, changed bool) {
	if uid == "" {
		return false, false
	}
	// 标记属于凭证（auth.Auth），**文件 I/O 必须在池锁之外**：先在池锁内占住
	// voidedCredits（保证核销只记一次），再在锁外写文件。
	p.mu.Lock()
	e, ok := p.byUID[uid]
	if !ok || e.a == nil {
		p.mu.Unlock()
		return false, false
	}
	a := e.a
	if a.TokenInvalidValue() {
		p.mu.Unlock()
		return true, false // 幂等：重复失败不刷新时间戳（也避免每次抖动文件 mtime 触发重扫）
	}
	amount := int64(0)
	if e.credits > 0 && e.voidedCredits == 0 {
		e.voidedCredits = e.credits
		amount = e.credits
		p.dirty.Store(true)
	}
	realm := a.Realm()
	p.mu.Unlock()

	if err := a.MarkTokenInvalid(reason, time.Now()); err != nil {
		log.Printf("WARN: [pool] %s 凭证失效标记写回 auth 文件失败：%v（内存标记仍生效）",
			logfmt.Label(uid, a.Nickname), err)
	}
	if amount > 0 {
		// 失效离池 = 这部分积分从「可用」变成「不可用」：记一笔校正（核销）。
		// 只在上面的状态跃迁里发一次；重启后 voidedCredits 仍非零，不会重复记。
		emitCreditAvailability(uid, realm, false, amount, 0)
	}
	log.Printf("WARN: [pool] %s 凭证被上游拒绝（%s）→ 已标记 token 失效并移出选号与自动任务；重新扫码/接码覆盖 auth 文件后自动恢复",
		logfmt.Label(uid, a.Nickname), reason)
	return true, true
}

// ClearTokenInvalid 解除「凭证失效」标记（内存 + auth 文件），返回是否确实有变更。
//
// 解除点只有两个：
//   - 重新扫码/接码覆盖 auth 文件（新 Auth 天然不带标记，watcher 热加载后自动消失）；
//   - 任一次上游调用成功（handler 侧在 NoteSuccess 后调用——证明账号还活着）。
//
// 面板「启用」**不解除**本标记：它清的是禁用位，而"上游拒绝过这份凭证"这件事
// 不会因为点一下按钮就改变（用户实测反馈：启用后依旧 401）。
func (p *Pool) ClearTokenInvalid(uid string) bool {
	p.mu.Lock()
	e, ok := p.byUID[uid]
	if !ok || e.a == nil {
		p.mu.Unlock()
		return false
	}
	a := e.a
	if !a.TokenInvalidValue() {
		p.mu.Unlock()
		return false
	}
	amount := int64(0)
	if e.voidedCredits > 0 {
		// 回池按**当前余额**记「获得」（Q3B）：失效期间该号被签到/刷新跳过，
		// 余额只因在途请求的 spent 变化；那部分已在 NoteModelCost 里单独记账，
		// 这里再按当前余额记一次，净额正好等于「失效前 − 失效期间消耗」。
		amount = e.credits
		e.voidedCredits = 0
		p.dirty.Store(true)
	}
	realm := a.Realm()
	p.mu.Unlock()

	if err := a.ClearTokenInvalid(); err != nil {
		log.Printf("WARN: [pool] %s 解除凭证失效标记写回 auth 文件失败：%v（内存标记已清）",
			logfmt.Label(uid, a.Nickname), err)
	}
	p.ClearSessionDead(uid) // 旧凭证的失败史不再适用（否则新 token 再吃 2 次就自动禁用）
	if amount > 0 {
		emitCreditAvailability(uid, realm, true, amount, amount)
	}
	return true
}

// TokenInvalidState 读「凭证失效」标记（管理面/测试用）。
func (p *Pool) TokenInvalidState(uid string) (invalid bool, reason string, at time.Time, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, "", time.Time{}, false
	}
	invalid, reason, atUnix := e.a.TokenInvalidInfo()
	if atUnix > 0 {
		at = time.Unix(atUnix, 0)
	}
	return invalid, reason, at, true
}

// BackfillVoidedCredits 启动时把「升级前就已经凭证失效」的账号补记一次核销，
// 让总积分立刻变成可用口径（Q5A）；同时处理反向：停机期间已经重扫/接码恢复的
// 账号补记一次获得，否则账本会漏掉「回池」这一笔，日终总计与净变化对不上。
// 只处理「状态与 voidedCredits 不一致」的账号：升级后正常跃迁的号在
// MarkTokenInvalid / ClearTokenInvalid 里已经记过，不会重复。
//
// 补记后立刻落盘：否则重启时 state.json 仍是旧标记，会再补记一次。
// 返回本次对齐的账号数（0 = 没有需要补记的）。
func (p *Pool) BackfillVoidedCredits() int {
	type event struct {
		uid       string
		realm     string
		available bool
		amount    int64
		balance   int64
	}
	var events []event
	p.mu.Lock()
	for uid, e := range p.byUID {
		if e.a == nil {
			continue
		}
		invalid := e.a.TokenInvalidValue()
		switch {
		case invalid && e.credits > 0 && e.voidedCredits == 0:
			// 升级前已失效：补记核销。
			e.voidedCredits = e.credits
			p.dirty.Store(true)
			events = append(events, event{uid: uid, realm: e.a.Realm(), available: false, amount: e.credits, balance: 0})
		case !invalid && e.voidedCredits > 0:
			// 停机期间已恢复（重扫/接码覆盖了 auth 文件）：补记获得。
			amount := e.credits
			e.voidedCredits = 0
			p.dirty.Store(true)
			events = append(events, event{uid: uid, realm: e.a.Realm(), available: true, amount: amount, balance: amount})
		}
	}
	p.mu.Unlock()
	for _, ev := range events {
		emitCreditAvailability(ev.uid, ev.realm, ev.available, ev.amount, ev.balance)
	}
	if len(events) > 0 {
		p.Flush()
	}
	return len(events)
}

// ClearDisabled 解除禁用（**唯一**的解除入口，手动禁用与系统禁用都由此解除），
// 让账号回到可接流状态；顺带清连续 12153 计数与禁用原因/来源。
//
// 为什么只有一个入口：旧模型把禁用拆成「手动停用 manual_disabled」与「系统禁用
// disabled」两位，运维要在"停用/封号"两种禁用之间猜该点哪个；合并成单一 disabled
// （disabledSource 只记录来源用于展示）后，管理面「启用」就是"让它能用"。
func (p *Pool) ClearDisabled(uid string) (found, changed bool, wasDisabled bool, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, false, false, ""
	}
	wasDisabled = e.disabled
	reason = e.reason
	if e.disabled {
		p.setDisabledLocked(e, false, "", "")
		changed = true
	}
	return true, changed, wasDisabled, reason
}

// SetDisabled 运维「禁用」/「启用」开关（issue #138/#118）。
//
// 禁用：置 disabled + source=manual + 原因，不接下游流量，且**所有自动任务不跑**
// （签到 / 上报 / 旅行 / 保活 / 开学季 / 夜猫子）——系统禁用与手动禁用是同一个位，
// 差别只在 disabledSource 的展示口径。若账号本就被系统禁用（source=system），
// 运维置位会把来源改写成 manual 并更新原因（运维意图优先）。
// 启用：内部走 ClearDisabled 语义（清 disabled/source/reason + 12153 计数）。
// 幂等：重复置位/清除不报错，重复置位只更新原因文案。
// 返回 (found, changed)：uid 不存在 → (false,false)；状态无变化 → (true,false)。
func (p *Pool) SetDisabled(uid string, disabled bool, reason string) (found, changed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, false
	}
	if !disabled {
		wasDisabled := e.disabled
		p.setDisabledLocked(e, false, "", "")
		return true, wasDisabled
	}
	if e.disabled && e.disabledSource == DisabledByManual && e.reason == reason {
		return true, false
	}
	p.setDisabledLocked(e, true, reason, DisabledByManual)
	return true, true
}

// checkinDay 返回 t 所属的上游自然日（CST）。签到按自然日重置。
func checkinDay(t time.Time) string {
	return t.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
}

// MarkCheckin 记录一次签到结果（持久化）。status: ok / already / fail。
func (p *Pool) MarkCheckin(uid, status string, at time.Time) {
	if uid == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	e.lastCheckinStatus = status
	e.lastCheckinAt = at
	if status == "ok" || status == "already" {
		e.lastCheckinDay = checkinDay(at)
	}
	p.dirty.Store(true)
}

// CheckedInToday 今天（CST）是否已签到成功；第二个返回值是最近一次的状态。
func (p *Pool) CheckedInToday(uid string, now time.Time) (bool, string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, ""
	}
	return e.lastCheckinDay == checkinDay(now), e.lastCheckinStatus
}

// SetResting 运维「休养」开关：开=不接下游流量（自动任务照跑），关=恢复正常接流。
//
// 与 SetDisabled 的区别：disabled 是"完全停"（连自动任务都不跑，账号会随时间失活），
// resting 是"主动歇一阵"（账号健康，只是不想让它接活，养号动作照旧）。两者都独立持久化。
func (p *Pool) SetResting(uid string, on bool) (found, changed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, false
	}
	if e.resting == on {
		return true, false
	}
	e.resting = on
	p.dirty.Store(true)
	return true, true
}

// RestingState 读单个账号的休养态。uid 不存在时 ok=false。
func (p *Pool) RestingState(uid string) (resting, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, false
	}
	return e.resting, true
}

// SetCat 记录最近一次猫猫巡检看到的状态（旅行任务写，账号页/接口只读展示）。
//
// 只是展示快照（见 CatState）：不参与选号、冷却、禁用判定。落盘走软档（30s），
// 因为它一天只更新几次，没必要挤进 5s 的关键档。
func (p *Pool) SetCat(uid string, cat CatState) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	c := cat
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = time.Now()
	}
	e.cat = &c
	p.softDirty.Store(true)
	return true
}

// CatOf 读单个账号的猫猫状态快照（无记录返回 nil, false）。
func (p *Pool) CatOf(uid string) (*CatState, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok || e.cat == nil {
		return nil, false
	}
	return cloneCat(e.cat), true
}

// DisabledState 读单个账号的禁用态与来源（供端点回显）。uid 不存在时 ok=false。
func (p *Pool) DisabledState(uid string) (disabled bool, reason string, source DisabledSource, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, found := p.byUID[uid]
	if !found {
		return false, "", "", false
	}
	return e.disabled, e.reason, e.disabledSource, true
}

// ReenableIfCredits 签到后解冻：仅当 remain > 0 且账号非禁用时，清冷却域（余额恢复）。
// 迁移经 transition.reviveCoolingLocked：只清冷却域（until/coolKind/softStreak/
// modelCooldowns）并更新 credits，不动熔断器（fails/retryCount/breakerUntil）——
// 签到成功只证明余额恢复与 billing 通道健康，不证明 chat 通道健康，熔断（连续 5xx
// 信号）不应被签到覆盖。remain==0 或禁用时只更新 credits（不动冷却/禁用）。
//
// 余额差额要上报积分日账本（>0 赚 / <0 调整）：签到/刷新余额是**权威回写**，也是
// 「获得」与「调整」唯一的来源。历史 bug：本方法静默改写 credits，而生产调用方紧接着
// 又调 SetCreditsDetailed 写同一个值，后者算出的 delta 恒为 0 —— 结果日账本的 earned /
// adjust 永远是 0，只有请求扣费（spent）有数。现在由本方法负责上报差额，setCredits 只在
// 差额非 0 时上报，所以"ReenableIfCredits → SetCreditsDetailed"这条生产顺序不会重复记账。
func (p *Pool) ReenableIfCredits(uid string, remain int64) {
	var delta, balance int64
	var realm string
	invalid := false
	p.mu.Lock()
	if e, ok := p.byUID[uid]; ok {
		prev := e.credits
		if remain > 0 && !e.disabled {
			p.reviveCoolingLocked(e, remain)
		} else {
			e.credits = remain
		}
		delta = e.credits - prev
		balance = e.credits
		realm = e.a.Realm()
		// 凭证失效期间整笔余额已经核销（adjust）；回池按当前余额记获得（Q3B）。
		// 这里再记一次权威回写差额会重复，所以跳过。
		invalid = e.a.TokenInvalidValue()
		p.dirty.Store(true)
	}
	p.mu.Unlock()
	if delta != 0 && !invalid {
		emitCredit(uid, realm, delta, 0, balance)
	}
}

// NoteError 记录一次错误：喂入唯一的连续失败计数器 fails + 累计错误 errTotal
// （仅状态展示；原成功率 EMA 已删，此处不再喂）。达到 breakerThreshold 触发熔断
// （指数退避），连续失败语义整体并入熔断器（不再有独立的 err 冷却）。
func (p *Pool) NoteError(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.errTotal++
		e.lastErr = time.Now()
		p.recordBreakerFailureLocked(e)
		// 熔断被触发（breakerUntil 落盘）是关键变更；只累加错误计数则是软计数。
		// 注：fails 计数本身不持久化（stateAccount 只存 breaker_until/retry_count），
		// 所以 fails 的变化不需要单独触发落盘。
		if !e.breakerUntil.IsZero() {
			p.dirty.Store(true)
		} else {
			p.softDirty.Store(true)
		}
	}
}

// ModelCost 读取账号在某模型上的实测扣费观测（CostPer1k 与是否存在有效观测）。
// DeptestOnly: 生产只写不读（NoteModelCost 有调用），读取侧仅
// handler_cost_test / global_e2e_test 断言账本内容（账本内容现经 state.json
// 持久化，但 /status 透出走 statusOf 的只读遍历，不经本方法）。跨包
// （internal/server）测试引用，迁 export_test.go 不可行（对包外不可见）。
// 无观测或观测过期（modelCostTTL）时 ok=false。
func (p *Pool) ModelCost(uid, model string) (per1k float64, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, exists := p.byUID[uid]
	if !exists {
		return 0, false
	}
	mc, ok := e.modelCostOf(model, time.Now())
	if !ok {
		return 0, false
	}
	return mc.CostPer1k, true
}

// NoteModelCost 记录一次实测扣费观测，更新该 (账号, 模型) 的成本账本，并顺带
// 扣减账号余额（credits/creditsExpiring，见下方「P1-A」段）。credit 为上游
// usage.credit（本次真实扣费=消耗量），tokens 为本次请求的 token 总数
// （prompt+completion，用于折算单位成本）。tokens<=0 时不记录：无法折算单价，
// 记进去会污染账本。
//
// 用 EMA 平滑（alpha=0.3，约 5 次观测收敛）：单次异常值不主导选号决策。
// 账本持久化到 state.json（stateAccount.ModelCosts，P1-anti-monopoly）：重启后
// 成本知识保留，限免/夜间免费的跨重启窗口不再重新付学费探测；落盘/恢复均按
// modelCostTTL 惰性过滤——陈旧价格（时段性优惠）不跨 TTL 复活。
// 限免结束事件：tier 0 观测（per1k≤0）被 credit>0 观测覆盖时打一条明确日志
// （运维据此知道"免费午餐结束了"），判定在写入口做、只看覆盖前值。
func (p *Pool) NoteModelCost(uid, model string, credit float64, tokens int) {
	if uid == "" || model == "" || tokens <= 0 {
		return
	}
	// 单价按每千 token 归一，消除请求长度差异。
	per1k := credit / float64(tokens) * 1000
	if per1k < 0 {
		per1k = 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	// P1-A credits 签到外回写：credit 是本次请求的**消耗量**（上游 usage.credit，
	// handler 侧 stats.Credit()/usageCreditTotal），不是剩余余额。顺手扣减 credits
	// 与 creditsExpiring，让三因子里的两个余额因子随消耗实时收敛——旧口径只在
	// 签到（每天 09:30/21:30 两次）刷新，两次签到之间（最长 12h）高消耗号持续
	// 高权重直到打空撞 402；global 账号不签到，credits 曾是终身冻结。
	// 签到仍定期覆盖（ReenableIfCredits/SetCreditsDetailed 以 authoritative 余额
	// 重置），扣减只是两次签到之间的内插估计；credit=0（免费请求）不动余额。
	creditsBeforeEmit := e.credits
	// 凭证失效期间不记 spent：失效时已按当时余额整笔核销（adjust），在途请求
	// 把余额扣到 current 后，回池按 current 记 earned（Q3B）——差额已经体现在
	// 「核销 − 获得」里；再记一笔 spent 会把同一笔消耗扣两次。
	invalid := e.a.TokenInvalidValue()
	if credit > 0 {
		d := int64(credit + 0.5) // 四舍五入，与测试口径一致（2.5 → 3）
		if d > e.credits {
			d = e.credits // 钳 0：扣穿（对账延迟/消费早于记账）不产生负余额
		}
		e.credits -= d
		if e.creditsExpiring > 0 {
			if d > e.creditsExpiring {
				d = e.creditsExpiring
			}
			e.creditsExpiring -= d
		}
	}
	if spent := creditsBeforeEmit - e.credits; spent > 0 && !invalid {
		emitCredit(uid, e.a.Realm(), 0, spent, e.credits)
	}
	if e.modelCost == nil {
		e.modelCost = make(map[string]modelCostEntry)
	}
	var alpha = 0.3
	prev, seen := e.modelCost[model]
	if !seen {
		e.modelCost[model] = modelCostEntry{CostPer1k: per1k, LastSeen: time.Now(), Samples: 1}
	} else {
		// 限免结束事件（判定在写入口，只看覆盖前值）：此前 tier 0（实测免费，
		// per1k≤0）且本次实测收费（per1k>0）——账号在该模型上的免费窗口结束，
		// EMA 混合后单价转正，下一轮选号即降 tier 2。打一条日志让运维看得见
		// 「免费午餐结束」这一关键状态迁移。
		if prev.CostPer1k <= 0 && per1k > 0 {
			log.Printf("[pool] model %s on uid %s: free tier ended, now %.3f credits/1k", model, logfmt.UID8(uid), per1k)
		}
		e.modelCost[model] = modelCostEntry{
			CostPer1k: prev.CostPer1k*(1-alpha) + per1k*alpha,
			LastSeen:  time.Now(),
			Samples:   prev.Samples + 1,
		}
	}
	// 软计数：成本台账 + 余额的请求内插估算。都属"丢了也不影响判定"的数据
	// （余额下次签到/刷新余额由上游权威值覆盖），按 softFlushInterval 合并落盘。
	p.softDirty.Store(true)
}

// NoteSuccess 成功请求累加成功计数、刷新 lastSuccess，并清空连续失败与熔断运行态。
// 二进制模型：清 fails + retryCount + breakerUntil；不碰 until/coolKind（那些是即时冷却，各自到期）。
// 额外清 softStreak：成功是账号已恢复的最强证据，连续软限流计数就此归零、退避回到基数。
// 同样清 sessionDeadFails：成功证明 session 未死（与 ClearSessionDead 语义一致）。
// 连败降权（issue #114）同样按「成功是恢复的最强证据」清零：consecutiveFails 归零、
// degradeUntil 清空——成功即回池，不等降权到期（与 NoteSuccess 清 breakerUntil 同口径）。
// **不碰 modelCooldowns**：6004 模型级 limit 每模型独立计时，其他模型成功不得抹掉
// 本模型的冷却截止（这正是"每模型独立"的语义）。模型级冷却只由到期/复活/账号级
// 冷却（Cooldown/reviveCoolingLocked）清除。
func (p *Pool) NoteSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		// 先判这次成功是否真的改变了「会被持久化且影响选号」的状态：清掉熔断/降权/
		// 连败/软退避计数时属关键变更（5s 内必须落盘）；纯粹累加成功计数则是软计数。
		critical := e.retryCount != 0 || !e.breakerUntil.IsZero() ||
			e.softStreak != 0 || e.sessionDeadFails != 0 ||
			e.consecutiveFails != 0 || !e.degradeUntil.IsZero()
		e.successCount++
		e.lastSuccess = time.Now()
		e.fails = 0
		e.retryCount = 0
		e.breakerUntil = time.Time{}
		e.softStreak = 0
		e.sessionDeadFails = 0
		e.consecutiveFails = 0
		e.degradeUntil = time.Time{}
		if critical {
			p.dirty.Store(true)
		} else {
			p.softDirty.Store(true)
		}
	}
}

// Status 查询单账号状态。
func (p *Pool) Status(uid string) (Status, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return Status{}, false
	}
	return p.statusOf(uid, e), true
}

// AuthByUID 返回账号的完整凭证（给调度器/运维接口用）。
func (p *Pool) AuthByUID(uid string) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.a
	}
	return nil
}

// AvailableUIDs 返回当前 healthy 且未占满在途名额的账号 UID 列表（按 UID 排序，稳定输出）。
// 供会话粘性路由（internal/session）做快路径命中校验 + 双段分配；无可用返回空切片。
func (p *Pool) AvailableUIDs() []string {
	return p.availableUIDsLocked("", nil, func(e *entry, now time.Time) bool { return e.healthy(now) })
}

// AvailableUIDsForModel 同 AvailableUIDs，但把健康口径换成 healthyForModel：
// 在该模型上被 6004 限流的账号不列入，而在**其他模型**被限流的账号照常列入
// （issue #31 模型豁免）。
// DeptestOnly: 仅 cost_test.go 引用；生产经 wiring.go 走
// AvailableUIDsForModelRealm（带 realm 维度）。保留作 ForModelRealm 的
// realm=="" 退化语义锚点测试。
// 供会话粘性按模型分配与命中校验；model 为空时等价于 AvailableUIDs。
func (p *Pool) AvailableUIDsForModel(model string) []string {
	return p.availableUIDsLocked("", nil,
		func(e *entry, now time.Time) bool { return e.healthyForModel(now, model) })
}

// availableUIDsLocked 是 AvailableUIDs 四变体（AvailableUIDs/ForModel/ForRealm/
// ForModelRealm/…Scoped）共用的遍历实现：realm 过滤（""=全池）+ 账号范围过滤
// （scope=nil 不限）+ 可替换健康口径（healthy / healthyForModel）+ 在途占满过滤，
// 输出按 UID 排序（稳定）。调用方必须不持锁。
func (p *Pool) availableUIDsLocked(realm string, scope Scope, health func(e *entry, now time.Time) bool) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	uids := make([]string, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !scopeAllows(scope, uid) {
			continue
		}
		if !health(e, now) {
			continue
		}
		if p.inFlightFull(e) {
			continue
		}
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return uids
}

// PickByUIDForModel 若 uid 当前 healthy（含模型级 6004 豁免口径）且未占满在途名额，
// 返回其凭证（记录 lastUsed 防撞号）；否则返回 nil。供会话粘性路由命中校验与直取使用。
// 绑定号在当前模型被 6004 限流时返回 nil，让调用方（handler）解绑并回落普通轮换——
// 这是粘性能"换得动"的关键：绑定只记 uid，若只按账号级 healthy 校验，
// 被模型级限额的号（账号整体仍健康）会被持续选中直到轮换次数耗尽。
func (p *Pool) PickByUIDForModel(uid, model string) *auth.Auth {
	return p.PickByUIDForModelScoped(uid, model, nil)
}

// PickByUIDForModelScoped 在 PickByUIDForModel 之上叠加账号范围：scope 不允许的
// uid 直接返回 nil，让 handler 解绑粘性并回落普通选号。这是「粘性不能把会话钉在
// key 无权使用的账号上」的最后一道闸（可用集合已按 scope 过滤，此处双保险）。
func (p *Pool) PickByUIDForModelScoped(uid, model string, scope Scope) *auth.Auth {
	if !scopeAllows(scope, uid) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return nil
	}
	now := time.Now()
	if !e.healthyForModel(now, model) {
		return nil
	}
	if p.inFlightFull(e) {
		return nil
	}
	// 保底积分（issue #364）：粘性号跌破阈值时也要让位，否则「一直用同一个号」
	// 会把保底直接吃穿。返回 nil 后 handler 会解绑并重新选号。
	if !p.creditFloorOKLocked(e) {
		return nil
	}
	e.lastUsed = now
	// 粘性路径同样推进 usedSeq/pickSeq：粘性重度使用的账号在 LRU 兜底
	// （pick 按 usedSeq 选最旧）眼中不再是"最旧"，与 pick 的严格全序语义对齐
	// （entry.usedSeq 注释声明「每次被选中时取 pickSeq 自增值」，粘性命中也是选中）。
	p.pickSeq++
	e.usedSeq = p.pickSeq
	return e.a
}

// CountsDetailed 返回 total/healthy/cooling/disabled/inFlightFull 五类计数。
// cooling 含常规冷却（until）与熔断期（breakerUntil）。
// 注意：healthy 口径不含 inFlight 维度（是状态机权威判定，只看 disabled/until/breakerUntil）；
// inFlightFull 是 healthy 的子集——healthy 里已达在途上限的账号数，供 /status 透出满载度。
// 与 ServableNow 的区别见该函数注释。
func (p *Pool) CountsDetailed() (total, healthy, cooling, disabled, inFlightFull int) {
	return p.countsDetailedForRealmScoped("", nil)
}

// CountsDetailedScoped 同 CountsDetailed，但只统计 scope 范围内的账号。
// /status 按接入 key 过滤时必须用同一个口径：账号列表缩了、汇总数却没缩，
// 下游会看到「0 个账号却有 20 个 healthy」的自相矛盾快照。
func (p *Pool) CountsDetailedScoped(scope Scope) (total, healthy, cooling, disabled, inFlightFull int) {
	return p.countsDetailedForRealmScoped("", scope)
}

// CountsDetailedForRealm 同 CountsDetailed，但仅统计 Realm()==realm 的账号；
// realm=="" 退化为全池（现状语义，走同一遍历 helper 避免重复代码）。
// 双 realm 共存时供 /status 按域分组暴露 CN/global 各自可用性。
func (p *Pool) CountsDetailedForRealm(realm string) (total, healthy, cooling, disabled, inFlightFull int) {
	return p.countsDetailedForRealmScoped(realm, nil)
}

// CountsDetailedForRealmScoped 在 CountsDetailedForRealm 之上叠加账号范围。
func (p *Pool) CountsDetailedForRealmScoped(realm string, scope Scope) (total, healthy, cooling, disabled, inFlightFull int) {
	return p.countsDetailedForRealmScoped(realm, scope)
}

// countsDetailedForRealmScoped 是几个 Counts 变体共用的遍历实现；realm=="" 不加
// 域谓词，scope=nil 不限范围（两者均为现状语义）。
//
// 五元组**不包含**「凭证失效」：disabled 只统计真正的禁用位（手动/系统），失效号
// 单独由 CountsWithTokenInvalid* 的第六个返回值给出。为什么不再并进 disabled：
// 两者对运维是两个动作（启用 vs 重登），混在一个数字里会让「已禁用账号」名不副实
// （账号页那条号明明显示"凭证失效"却没被禁用）。需要"不可用总数"的调用方自行相加。
func (p *Pool) countsDetailedForRealmScoped(realm string, scope Scope) (total, healthy, cooling, disabled, inFlightFull int) {
	b := p.countsBreakdownForRealmScoped(realm, scope)
	return b.total, b.healthy, b.cooling, b.disabled, b.inFlightFull
}

// CountsWithTokenInvalid 六桶计数（管理面账号页/概览专用）：把「凭证失效」单独报出，
// 运维才知道该重登（失效）还是该点启用（禁用）。
func (p *Pool) CountsWithTokenInvalid() (total, healthy, cooling, disabled, tokenInvalid, inFlightFull int) {
	return p.CountsWithTokenInvalidForRealmScoped("", nil)
}

// CountsWithTokenInvalidForRealmScoped 同 CountsWithTokenInvalid，但只统计指定 realm
// 与 scope 范围内的账号（/status 与概览按 key 的版本/账号范围收缩时必须同口径）。
func (p *Pool) CountsWithTokenInvalidForRealmScoped(realm string, scope Scope) (total, healthy, cooling, disabled, tokenInvalid, inFlightFull int) {
	b := p.countsBreakdownForRealmScoped(realm, scope)
	return b.total, b.healthy, b.cooling, b.disabled, b.tokenInvalid, b.inFlightFull
}

// countsBreakdownForRealmScoped 是六桶计数的唯一遍历实现（realm=="" 不限域，
// scope=nil 不限范围）；调用方必须不持锁。
func (p *Pool) countsBreakdownForRealmScoped(realm string, scope Scope) countsBreakdown {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	b := countsBreakdown{}
	for uid, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !scopeAllows(scope, uid) {
			continue
		}
		b.total++
		switch {
		// 禁用（手动/系统同一状态位）单独计数：对「多少号不参与选号」这个运维问题
		// 它与冷却等价，分开会让 total/healthy/cooling/disabled 不闭合。
		// 具体是哪种来源看 /status 账号级的 disabled_source。
		case e.disabled:
			b.disabled++
		// 凭证失效（懒判定）：与禁用同为「不参与选号」，但解除方式不同——
		// 它只能靠重新扫码/接码换一份凭证（或一次成功调用）恢复，点「启用」无效。
		// 六桶里单独一桶，账号页才能把「该重登」和「该启用」分开。
		case e.a.TokenInvalidValue():
			b.tokenInvalid++
		case !e.healthy(now):
			b.cooling++
		default:
			b.healthy++
			if p.inFlightFull(e) {
				b.inFlightFull++
			}
		}
	}
	return b
}

// countsBreakdown 六桶计数（内部分桶结果）。五元组口径见 countsDetailedForRealmScoped。
type countsBreakdown struct {
	total, healthy, cooling, disabled, tokenInvalid, inFlightFull int
}

// ServableNow 报告池当前是否可服务：存在至少一个（对任意模型）healthy 且未占满在途名额的账号。
// 与 CountsDetailed 的 healthy 口径不同：healthy 只看 disabled/until/breakerUntil（状态机权威判定），
// 不看 inFlight；ServableNow 额外叠加在途维度，与 chat 的真实可达性（Pick 会跳过 inFlightFull 账号）对齐。
// 专供 /healthz 用，避免"全账号 healthy 但都占满"时探活误报 200 而 chat 返回 503 的口径裂缝。
//
// 模型级豁免（issue #31 的探活侧补齐）：6004 模型级软冷却中的账号（modelExempt 形态）
// 对触发模型不可用、对其他模型仍可选，探活与 chat 必须同口径，否则"全号被某模型限流
// 但换模型可用"时 chat 实际 200 而 /healthz 误报 503。chat 侧按请求模型细粒度判定
// （healthyForModel：全账号健康且该模型不在独立冷却内才放行，模型豁免作用于选号），
// 探活侧没有请求模型上下文，取「存在豁免形态」的存在性语义——豁免账号（未禁用、
// 未熔断、存在模型级冷却条目）至少还剩触发模型之外的模型可用，ServableNow 计入。
// 注意与 chat 判定在"账号级 until 冷却 + 模型豁免并存"时并不完全重合：modelExempt
// 不检查 until，而 healthyForModel 会先判 until 再查模型冷却；该混合形态现实中不可达
// （plain Cooldown 会清空 modelCooldowns，6004 不写 until），此处仅为探活存在性语义，
// 不构成 chat 选号路径。
func (p *Pool) ServableNow() bool {
	return p.servableLocked("")
}

// ServableForRealm 报告某 realm 是否可服务：存在至少一个该 realm 的 healthy 且未占满在途名额的账号。
// 与 ServableNow 同口径（healthy 或模型豁免、排除 inFlightFull），仅叠加 Realm()==realm 谓词。
// realm=="" 退化为 ServableNow（现状语义）。供 /healthz 按 realm 暴露 CN/global 各自可达性。
func (p *Pool) ServableForRealm(realm string) bool {
	return p.servableLocked(realm)
}

// servableLocked 是 ServableNow / ServableForRealm 共用的遍历实现：
// 存在至少一个（realm 匹配、未占满在途名额、healthy 或模型豁免形态）的账号即 true。
// realm=="" 不加 realm 谓词（全池）。调用方必须不持锁。
func (p *Pool) servableLocked(realm string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	for _, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if p.inFlightFull(e) {
			continue
		}
		if e.healthy(now) || e.modelExempt() {
			return true
		}
	}
	return false
}

// List 返回所有账号状态（按 UID 排序，稳定输出）。
func (p *Pool) List() []Status { return p.ListScopedForRealm("", nil) }

// ListScoped 同 List，但只返回 scope 范围内的账号（nil = 全池）。
// /status 的数据面视图按接入 key 收缩到白名单，避免下游看到整池账号。
func (p *Pool) ListScoped(scope Scope) []Status {
	return p.ListScopedForRealm("", scope)
}

// ListScopedForRealm 在 ListScoped 之上叠加版本过滤（realm=="" 不限）。
// 接入 key 选定了 cn/global 后，/status 只能看到同区域的账号。
func (p *Pool) ListScopedForRealm(realm string, scope Scope) []Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	uids := make([]string, 0, len(p.byUID))
	for uid, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !scopeAllows(scope, uid) {
			continue
		}
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	out := make([]Status, 0, len(uids))
	for _, uid := range uids {
		out = append(out, p.statusOf(uid, p.byUID[uid]))
	}
	return out
}
func (p *Pool) statusOf(uid string, e *entry) Status {
	now := time.Now()
	// reason 过期清理：非 disabled 账号若 until 已过期/零值，reason 清空（与落盘
	// 清理 cooledReasonLocked 同口径）。disabled 账号的 reason 是禁用原因，保留。
	_, reason := cooledReasonLocked(e, now)
	// 凭证失效标记在**凭证**上（auth 文件 token_invalid 键），状态快照直接读它 ——
	// 内存与文件单一真相，重启后自动恢复、重扫覆盖文件后自动消失。
	tokenInvalid, tokenInvalidReason, tokenInvalidAtUnix := e.a.TokenInvalidInfo()
	var tokenInvalidAt time.Time
	if tokenInvalidAtUnix > 0 {
		tokenInvalidAt = time.Unix(tokenInvalidAtUnix, 0)
	}
	st := Status{
		RefreshRisk: e.refreshRiskStatus(now),
		UID:         uid,
		// 限额台账（issue #36）：仅「带解析时间 6004 的模型级软冷却」仍在生效时非空，
		// 每模型一行（modelCooldowns 内未到期的条目），多模型同时限流全部展示。
		// 到期判据 = 该模型的独立冷却 until 未过；条件满足才输出，随到期自然消失，
		// 普通软冷却（无模型级表）/硬冷却不产生台账（零回归）。
		RateLimitedModels: p.rateLimitedModelsLocked(e, now),
		// 成本台账（P1-anti-monopoly）：每模型一行（modelCost 内 TTL 未过期的
		// 条目），运维据此自查「为什么总选它」；只读遍历零风险，过期即消失。
		ModelCosts: p.modelCostsStatusLocked(e, now),
		Realm:      e.a.Realm(),
		Nickname:   e.a.Nickname,
		Credits:    e.credits,
		// Cooling 口径含连败降权（degradeUntil）：降权期账号不可选，运维在 /status
		// 应看到它处于非健康态（CoolRemaining 取三截止最远者，与 healthy 或门同口径）。
		Cooling:        now.Before(e.until) || now.Before(e.breakerUntil) || now.Before(e.degradeUntil) || e.refreshRiskActive(now),
		Reason:         reason,
		Disabled:       e.disabled,
		DisabledSource: string(e.disabledSource),
		Resting:        e.resting,
		// 凭证失效（懒判定）：与 disabled 分开透出 —— 前者只能靠重扫换凭证解除，
		// 后者靠「启用」；账号页据此显示 ⚠️ 与「凭证失效」徽章并把它从"在线"里摘掉。
		TokenInvalid:       tokenInvalid,
		TokenInvalidReason: tokenInvalidReason,
		TokenInvalidAt:     tokenInvalidAt,
		CheckedInToday:     e.lastCheckinDay == checkinDay(time.Now()),
		LastCheckinDay:     e.lastCheckinDay,
		LastCheckinStatus:  e.lastCheckinStatus,
		LastCheckinAt:      e.lastCheckinAt,
		Cat:                cloneCat(e.cat),
		SuccessCount:       e.successCount,
		ErrTotal:           e.errTotal,
		LastSuccessTime:    e.lastSuccess,
		LastErrTime:        e.lastErr,
		ConsecutiveFails:   e.consecutiveFails,
		// 凭证被拒的连续计数与阈值：与「禁用」是两个阶段（前置 N/3 的可见进度），
		// 运维据此判断"再撞一次就死"还是"已经撞过但被成功刷新清零了"。
		AuthFails:         e.sessionDeadFails,
		AuthFailThreshold: SessionDeadThreshold(),
		DegradeUntil:      e.degradeUntil,
		Until:             e.until,
		SoftStreak:        e.softStreak,
		InFlight:          int(e.inFlight.Load()),
		BreakerFails:      e.fails,
		BreakerUntil:      e.breakerUntil,
	}
	if st.Disabled {
		// 禁用账号透出禁用原因（运维看不到为什么死）。
		st.DisabledReason = e.reason
	}
	if st.Cooling {
		// 冷却剩余秒数（向上取整，避免 0 显示为已到期）。口径与 Cooling 判定一致：
		// 取 until / breakerUntil / degradeUntil 中更远的截止（发现 5——熔断冷却的号
		// 原实现只算 until，显示"冷却中却 0 秒恢复"；BreakerUntil 虽单独透出，两口径
		// 不一致误导排查）。全部过期不会进入本分支（Cooling=false）。
		remain := time.Until(e.until)
		if b := time.Until(e.breakerUntil); b > remain {
			remain = b
		}
		if d := time.Until(e.degradeUntil); d > remain {
			remain = d
		}
		st.CoolRemaining = int64(remain.Seconds() + 0.999)
		if st.CoolRemaining < 0 {
			st.CoolRemaining = 0
		}
		st.CoolKind = e.coolKind.String()
		// 纯降权形态（无生效的 until/熔断）时 reason 取连败文案：降权由 NoteFailures
		// 触发，不写 until/reason（coolKind 也不是它写的），运维在 /status 需要看到
		// "为什么非健康"。有生效冷却时以冷却 reason 为准（冷却通常语义更具体）。
		if st.Reason == "" && now.Before(e.degradeUntil) {
			st.Reason = degradeReason
			st.CoolKind = "degrade"
		}
	}
	if e.refreshRiskActive(now) {
		st.CoolKind = "refresh_risk"
		st.Reason = "token refresh HTTP 429; bounded account backoff"
		if e.refreshRisk.NeedsReview {
			st.Reason = "token refresh repeated HTTP 429; manual review required"
		}
		if remaining := e.refreshRisk.Until - now.Unix(); remaining > st.CoolRemaining {
			st.CoolRemaining = remaining
		}
	}
	return st
}

// rateLimitedModelsLocked 构建单账号的限额台账行，从 modelCooldowns 遍历输出——
// 每模型一行（含该模型的独立 until + 上游原始 resetAt），多模型同时 6004 全部展示。
// 有效期判据 = 该模型的独立冷却 until 未过；随到期自然消失（与 /status 观感一致）。
// 无模型级冷却（普通软冷却/硬冷却）→ nil（零回归）。调用方必须已持有 p.mu。
func (p *Pool) rateLimitedModelsLocked(e *entry, now time.Time) []RateLimitedModel {
	if len(e.modelCooldowns) == 0 {
		return nil
	}
	// 先排序模型名，保证 /status 输出稳定（map 遍历无序）。
	models := make([]string, 0, len(e.modelCooldowns))
	for m := range e.modelCooldowns {
		models = append(models, m)
	}
	sort.Strings(models)
	rows := make([]RateLimitedModel, 0, len(models))
	for _, m := range models {
		mc := e.modelCooldowns[m]
		if !mc.Until.IsZero() && now.Before(mc.Until) {
			row := RateLimitedModel{
				Model:  m,
				Until:  mc.Until,
				Reason: mc.Reason,
			}
			// 上游「将在 … 重置」的原始墙钟：无论是否被 soft_rate_max 截断都透出——
			// 未截断时 Until==ResetAt（两者同值），截断时 ResetAt 是真实恢复时刻，
			// 台账据此始终可见上游权威时点（omitempty 仅在无 ResetAt 的旧数据上省略）。
			if !mc.ResetAt.IsZero() {
				row.ResetAt = mc.ResetAt
			}
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return rows
}

// modelCostsStatusLocked 构建单账号的成本台账行，从 modelCost 遍历输出——
// 每模型一行（单价/最近观测/样本数），仅 modelCostTTL 内的有效观测，过期即
// 消失（与 modelCostOf 读取口径一致；与 rateLimitedModelsLocked 同构）。
// 先排序模型名保证 /status 输出稳定（map 遍历无序）。无观测 → nil（零回归）。
// 调用方必须已持有 p.mu。
func (p *Pool) modelCostsStatusLocked(e *entry, now time.Time) []ModelCostStatus {
	if len(e.modelCost) == 0 {
		return nil
	}
	models := make([]string, 0, len(e.modelCost))
	for m, mc := range e.modelCost {
		if mc.LastSeen.IsZero() || now.Sub(mc.LastSeen) > modelCostTTL {
			continue // 过期/零值：不进台账（与选号读取侧同口径）
		}
		models = append(models, m)
	}
	if len(models) == 0 {
		return nil
	}
	sort.Strings(models)
	rows := make([]ModelCostStatus, 0, len(models))
	for _, m := range models {
		mc := e.modelCost[m]
		rows = append(rows, ModelCostStatus{
			Model:     m,
			CostPer1k: mc.CostPer1k,
			LastSeen:  mc.LastSeen,
			Samples:   mc.Samples,
		})
	}
	return rows
}

// ---------------------------------------------------------------------------
// 持久化
// ---------------------------------------------------------------------------
