// Package scheduler 定时任务：签到 / 活跃上报 / 猫猫旅行 / token keepalive / 开学季 / 夜猫子 六类独立排程。
// 签到成功后重新查余额，余额 > 0 的冷却账号自动解冻。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"wp/internal/auth"
	"wp/internal/logfmt"
	"wp/internal/pool"
	"wp/internal/upstream"
)

// Config 调度器依赖。
//
// 任务开关用「禁用」命名而非「启用」：零值 Config 即六类任务都启用（时点回落默认），
// 与引入开关前的行为逐字一致（老调用方/老测试无需改动）。
type Config struct {
	// AccountDelayMin / AccountDelayMax 手动触发时叠加在 manual_account_delay 上的
	// 随机抖动区间（时间量，来源 schedule.account_delay_min/max）。
	// Max<=0 = 不加抖动；Max>0 还会让同一时刻的多类任务串行执行。
	AccountDelayMin    time.Duration
	AccountDelayMax    time.Duration
	RandomDelayMinutes int    // 0 = exact hours; 1..60 = randomized slot offset
	RandomDelaySeed    string // private stable deployment identity; never logged
	Pool               *pool.Pool
	Upstream           *upstream.Client
	// 六类任务的执行时刻：**自 00:00 起的分钟数**（0..1439，升序）。
	// 例：09:30 → 570、21:00 → 1260。由 internal/config 解析 "HH:MM" 后填入，
	// 调度器内部只用分钟数（避免每轮唤醒都解析字符串）。
	CheckinAt   []int // 默认 [570, 1290]（09:30 / 21:30）
	TravelAt    []int // 默认 [570, 1290]：一趟派出 + 一趟领奖闭环
	ActivityAt  []int // 默认 [630]（10:30）
	KeepaliveAt []int // 默认 [1350]（22:30）
	SchoolAt    []int // 默认 [750]（12:30）：开学季任务（迁移自系统 crontab）
	CatAt       []int // 默认 [90]（01:30）：夜猫子任务（迁移自系统 crontab）
	// Location 排程时区：上面六类 *_At（自 00:00 起的分钟数）都按它解释，
	// 自然日枚举也用它。来源 config schedule.timezone（默认 Asia/Shanghai）。
	// nil = time.Local（零值 Config 的老行为，测试依赖）。
	//
	// 为什么必须有这一项：Docker 容器默认 TZ=UTC，没有它时 "09:00" 实际是
	// 北京时间 17:00 才跑，用户配的时刻全部错位 8 小时。
	Location *time.Location

	// ActivityReportCount 每号每次活跃上报的条数：领猫前置需 5 次对话，
	// 默认 5 条同一 conversationId 内多轮上报把 chat_5 刷满；0/缺省=1 兼容旧行为。
	ActivityReportCount int

	// ExpiringSoonWindow 快过期积分窗口：签到查余额时，把到期时间 <= now+window 的
	// 套餐余额标记为"快过期"（pool 据此优先消耗，见 entry.creditsExpiring）。
	// <=0 时禁用分桶（全部归长期，行为与引入前一致）。默认建议 7*24h。
	ExpiringSoonWindow time.Duration

	// SpreadWindow 定时任务的「随机摊开」窗口：定时触发时，每个账号的执行时刻 =
	// 整点 + uniform(0, SpreadWindow)，避免整池账号在同一秒打上游（见 spread.go）。
	// 0（或负数）= 关闭，回到「到点立刻 + 固定间隔」的旧行为。
	// 来源：config.json 的 schedule.spread_window（默认 30m）；
	// 环境变量 WP_TASK_SPREAD 可临时覆盖（排障用）。
	SpreadWindow time.Duration

	// IntraJitterMin/Max 同一账号内**连续请求**之间的随机间隔区间（uniform[min,max]）。
	// 例如签到链路「刷新 → 签到 → 查余额」三连、旅行「查有无猫 → 查状态 → 派出/领奖」，
	// 这些请求同号同秒背靠背发出，比"整批账号挤在一起"更像机器。
	// 来源：config.json 的 schedule.intra_request_jitter_min/max（默认 1s / 3s）。
	// 两者都为 0 = 关闭（测试与排障用）；max<min 按 max=min 处理。
	IntraJitterMin time.Duration
	IntraJitterMax time.Duration

	// BalanceRefreshInterval 定期刷新全部账号余额的间隔（0 = 关闭）。
	// 与签到/旅行无关，只读 billing 接口；用于让积分余额与积分日账本的「调整」
	// 不再是"只有手动刷新才动"的状态。
	BalanceRefreshInterval time.Duration

	// CheckinDisabled 显式关闭签到排程（对应 config 的 schedule.checkin_enabled=false）。
	// 禁用后不再有任何签到时点。旅行不再搭签到便车（已剥离为独立排程）。
	CheckinDisabled bool
	// TravelDisabled 显式关闭猫猫旅行排程（schedule.travel_enabled=false）。
	TravelDisabled bool
	// ActivityDisabled 显式关闭活跃上报排程（schedule.activity_enabled=false）。
	ActivityDisabled bool
	// KeepaliveDisabled 显式关闭 token 保活排程（schedule.keepalive_enabled=false）。
	KeepaliveDisabled bool
	// SchoolDisabled 显式关闭开学季任务排程（schedule.school_enabled=false）。
	SchoolDisabled bool
	// CatDisabled 显式关闭夜猫子任务排程（schedule.cat_enabled=false）。
	CatDisabled bool
}

// Scheduler 调度器。
type Scheduler struct {
	cfg Config

	// mu/adoptTried 领养当日失败记录：uid → 自然日（CST）。门槛未达的账号当日不再重试，
	// 避免同日多趟对上游重试轰炸；进程重启即清零（无需持久化）。
	mu         sync.Mutex
	adoptTried map[string]string

	// rewardClaimed 连登奖励按自然日（CST）领取标记：uid → 当日日期。已领/已尝试的账号
	// 当日不再重打 redeem（领取类写操作按天幂等，避免对上游重复写请求）；自然日 00:00
	// CST 重置（上游增长体系按 CST 自然日刷新，见 travelDay/cstZone）。进程重启即清零
	// （服务端幂等兜底：重启后当日重复 redeem 会拿 409 正常态，无副作用）。
	rewardClaimed map[string]string

	// activityReported 当日「领养前置对话量」已上报标记：uid → 自然日（CST）。
	// 领养（buddy/first）的前置是上游 chat_5（5 次对话），靠发 N 条 chat_request_send
	// 上报事件刷满。旅行与活跃上报两条链路都要先确保这件事，所以标记放在调度器上共享：
	// 谁先跑到谁发，后跑到的直接沿用（同日不重复对上游打点）。进程重启即清零——
	// 重启后多发一轮只是重复事件，上游按请求去重，无副作用。
	activityReported map[string]string

	// checkinMu 串行化签到：定时入口与手动触发互斥，避免同一时刻重复打上游签到接口。
	checkinMu sync.Mutex

	// travelMu 串行化整批旅行巡检：定时时点 / 手动「一键猫猫旅行」/ 启动补跑三条入口
	// 可能在启动瞬间撞车（见 runTravelSubset）。撞车的后来者直接放弃，不重复 depart。
	// 单账号手动旅行不抢这把全局锁：整批可能正在别的账号上耗时很久，不该连坐；
	// 同一账号的互斥由 travelInFlight 精确到 UID（批量与单号共用）。
	travelMu sync.Mutex

	// travelInFlight 账号级旅行占位：uid → 正在执行。由 mu 保护。
	// 为什么需要它：travelMu 只管「整批之间不并发」；放开单号后，必须阻止同一账号
	// 被整批与单号同时推进（重复 depart/claim），同时允许不同账号各走各的。
	travelInFlight map[string]bool

	// travelTouch 单账号旅行完成序号（只增不减），travelTouchedAt 记录每个 UID 最近
	// 一次单号完成时的序号；二者都由 mu 保护。
	// 为什么还要它：整批拿到目标列表后要跑很久，期间单号可能已经替某个尚未轮到的
	// 账号推进过；仅看在途位会在单号结束后放行整批再次处理同一账号。整批开始时
	// 记下基准序号，轮到某号时发现它的完成序号晚于基准就跳过本轮。
	travelTouch     uint64
	travelTouchedAt map[string]uint64
}

// New 构建。
func New(cfg Config) *Scheduler {
	if len(cfg.CheckinAt) == 0 {
		cfg.CheckinAt = []int{9*60 + 30, 21*60 + 30}
	}
	if len(cfg.TravelAt) == 0 {
		cfg.TravelAt = []int{9*60 + 30, 21*60 + 30}
	}
	if len(cfg.ActivityAt) == 0 {
		cfg.ActivityAt = []int{10*60 + 30}
	}
	if len(cfg.KeepaliveAt) == 0 {
		cfg.KeepaliveAt = []int{22*60 + 30}
	}
	if len(cfg.SchoolAt) == 0 {
		cfg.SchoolAt = []int{12*60 + 30}
	}
	if len(cfg.CatAt) == 0 {
		cfg.CatAt = []int{1*60 + 30}
	}
	// 0/缺省 = 1 条（兼容旧行为：每号每天 1 条上报点亮连登）。
	if cfg.ActivityReportCount <= 0 {
		cfg.ActivityReportCount = 1
	}
	return &Scheduler{cfg: cfg, adoptTried: make(map[string]string), rewardClaimed: make(map[string]string),
		activityReported: make(map[string]string), travelInFlight: make(map[string]bool),
		travelTouchedAt: make(map[string]uint64)}
}

// checkinRefreshSkew 签到前判定"token 是否临近过期"的时间窗口（10 分钟）。
// 长时间停机/容器长期停跑后 access token 往往已过期，不先刷新则签到必然 401 白跑。
var checkinRefreshSkew = schedDefaults().CheckinRefreshSkewDur

// CheckinStatus 单账号签到结果状态。
type CheckinStatus string

const (
	CheckinOK      CheckinStatus = "ok"      // 签到成功
	CheckinAlready CheckinStatus = "already" // 上游判定今天已签到（幂等重复，视为正常）
	CheckinFail    CheckinStatus = "fail"    // 刷新 token / 签到 / 余额查询失败
	CheckinSkipped CheckinStatus = "skipped" // 禁用账号或无有效凭证，未参与
)

// CheckinOutcome 单账号签到结果（供手动签到回执与日志汇总）。
type CheckinOutcome struct {
	UID      string        `json:"uid"`
	Nickname string        `json:"nickname,omitempty"`
	Status   CheckinStatus `json:"status"`
	Credits  *int64        `json:"credits,omitempty"` // 签到后余额（余额查询成功才有值）
	Detail   string        `json:"detail,omitempty"`  // 失败/跳过原因（"已签到"不填）
}

// ErrBusy 已有一次签到正在执行（手动入口与定时撞车）。
var ErrBusy = errors.New("checkin already running")

// ErrTravelBusy 目标账号的猫猫旅行正在执行（定时/一键整批恰好正在处理这个号，
// 或另一个单账号请求尚未结束）。别的账号在跑不属于忙碌。
var ErrTravelBusy = errors.New("account travel already running")

// ErrAccountNotFound 指定 UID 不在池内（例如刚被删除，或弹窗打开后账号离池）。
// 账号不存在与「在池但被跳过」必须区分：前者是调用目标失效，后者仍要返回跳过原因。
var ErrAccountNotFound = errors.New("account not found")

// locFor 生效的排程时区：配了（config schedule.timezone）就用配的；没配则沿用
// now 自带时区——即改动前的老行为，保证零值 Config 的调用方/测试与本机时区无关。
//
// 刻意**不**回落到 time.Local：那会让同一份测试在 UTC 容器（CI）与 +8 开发机上
// 得到不同结果（真实事故：random_schedule_test 用 cstZone 造时刻，CI 上错位 8 小时）。
func (s *Scheduler) locFor(now time.Time) *time.Location {
	if s != nil && s.cfg.Location != nil {
		return s.cfg.Location
	}
	return now.Location()
}

// nextFireIn 返回 now 之后最近的一个时点；at 为**自 00:00 起的分钟数**（0..1439）。
// 支持精确到分：at=570 即 09:30。
//
// 时点按 loc 解释（而不是 now 自带的时区）：排程时刻是"用户作息"，
// 容器里 now 通常是 UTC，两者必须解耦。loc 为 nil 时退回 now 的时区。
func nextFireIn(loc *time.Location, now time.Time, at []int) time.Time {
	if loc == nil {
		loc = now.Location()
	}
	n := now.In(loc)
	var earliest time.Time
	for _, m := range at {
		t := time.Date(n.Year(), n.Month(), n.Day(), m/60, m%60, 0, 0, loc)
		if !t.After(now) {
			// 次日同一时刻：用日期加法而不是 +24h（有夏令时的时区会少/多一小时）。
			t = time.Date(n.Year(), n.Month(), n.Day()+1, m/60, m%60, 0, 0, loc)
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

// nextFire 保留旧签名：时点按 now 自带的时区解释（测试与零值时区配置用）。
func nextFire(now time.Time, at []int) time.Time {
	return nextFireIn(now.Location(), now, at)
}

// taskKind 调度任务类型。
type taskKind int

// slot 一个候选唤醒时刻（nextWake 的内部形状）。
type slot struct {
	at   time.Time
	kind taskKind
}

// schedule 一类任务的排程：小时表 + 该类的启用位。
type schedule struct {
	at       []int // 自 00:00 起的分钟数，升序
	kind     taskKind
	disabled bool
}

// schedules 六类任务的排程表（顺序即 kinds 的稳定顺序）。
func (s *Scheduler) schedules() []schedule {
	return []schedule{
		{s.cfg.CheckinAt, taskCheckin, s.cfg.CheckinDisabled},
		{s.cfg.TravelAt, taskTravel, s.cfg.TravelDisabled},
		{s.cfg.ActivityAt, taskActivity, s.cfg.ActivityDisabled},
		{s.cfg.KeepaliveAt, taskKeepalive, s.cfg.KeepaliveDisabled},
		{s.cfg.SchoolAt, taskSchool, s.cfg.SchoolDisabled},
		{s.cfg.CatAt, taskCat, s.cfg.CatDisabled},
	}
}

const (
	taskCheckin taskKind = iota
	taskTravel
	taskActivity
	taskKeepalive
	taskSchool
	taskCat
)

// nextWake 返回 now 之后最近的唤醒时刻，以及该时刻需要执行的全部任务。
// 多类任务若配到同一小时（如签到与旅行都含 9），该时刻多类任务需一并执行。
// 已显式禁用的任务不进候选（nextFire 对其零值返回零时间，nextWake 再跳过零时点）。
func (s *Scheduler) nextWake(now time.Time) (time.Time, []taskKind) {
	var slots []slot
	for _, sch := range s.schedules() {
		if sch.disabled {
			continue
		}
		slots = append(slots, slot{s.nextScheduledFire(now, sch), sch.kind})
	}
	var earliest time.Time
	for _, sl := range slots {
		if sl.at.IsZero() {
			continue
		}
		if earliest.IsZero() || sl.at.Before(earliest) {
			earliest = sl.at
		}
	}
	if earliest.IsZero() {
		return time.Time{}, nil
	}
	var kinds []taskKind
	for _, sl := range slots {
		if !sl.at.IsZero() && sl.at.Equal(earliest) {
			kinds = append(kinds, sl.kind)
		}
	}
	return earliest, kinds
}

// wakeupGraceDelay 迟到唤醒补跑的派发前网络宽限：Windows Modern Standby exit 后
// 网络栈/DNS 1-2s 才恢复（issue #152 实测 dial tcp lookup no such host 与
// Kernel-Power 507 standby exit ≤1s 重合），宽限 5s 覆盖 90%+ 唤醒场景。
// 只对迟到补跑生效（准点触发零延迟），零配置（分析报告裁定全套配置不成比例）。
// 测试可缩短（与 manualAccountDelay「测试可置 0」同口径）。
var wakeupGraceDelay = schedDefaults().WakeupGraceDur

// wakeupLateThreshold 迟到判定阈值：now 晚于槽位计划时刻超过 1s 才算迟到补跑。
// 毫秒级抖动（timer 正常触发的偏移量级）不算，避免准点触发被误宽限。
const wakeupLateThreshold = 1 * time.Second

// awaitWakeupGrace 迟到唤醒补跑派发前的网络宽限：槽位时刻已过点超过阈值
// （机器刚从睡眠唤醒）时先等满 wakeupGraceDelay 让网络栈/DNS 就绪再派发。
// 准点/阈值内抖动零延迟直接放行。ctx 取消立即返回 false（优雅停机不等宽限睡满，
// 本批放弃，下轮 nextWake 照旧从"现在"起算）。返回是否继续派发。
func awaitWakeupGrace(ctx context.Context, planned time.Time) bool {
	if late := time.Since(planned); late <= wakeupLateThreshold {
		return ctx.Err() == nil // 准点触发：零延迟放行
	}
	log.Printf("wakeup grace %s: late catch-up for slot %s", wakeupGraceDelay, planned.Format("15:04"))
	return sleepCtx(ctx, wakeupGraceDelay)
}

// ── 唤醒与补跑：睡眠 / 休眠跨过槽位 ─────────────────────────────
//
// 原实现用一个 `time.NewTimer(time.Until(next))` 直接睡到下一个槽位，而**定时器
// 走的是单调时钟，机器睡眠期间不推进**：睡眠结束后那个长 timer 只相当于「睡了
// 清醒时间的那么久」，槽位被整体顺延（macOS 实测：01:14 起睡 7h23m，09:00 的签到
// 到 15:02 仍没跑）；更糟的是 09:00 那一刻机器其实已经醒着，却因为没人再对一次
// **墙钟**而整段跳过 —— 一天里最重要的一次签到就这么没了。
//
// 两个对策：
//  1. waitForSlot 分段小睡（≤ slotPoll）并在每段醒来时重新对墙钟；
//  2. Run 用 cursor（已派发的最后一个槽位）而不是 time.Now() 作为起点，睡眠跨过的
//     多个槽位按时间顺序逐个补跑（超出 catchupWindow 的老槽位不补）。
var slotPoll = time.Minute

// nowFunc 取当前**墙钟**时间。抽成变量只为一件事：测试能拨表（模拟机器睡了一夜），
// 生产路径恒为 time.Now（与 wakeupGraceDelay 同口径：可注入、默认真实实现）。
var nowFunc = time.Now

// catchupWindow 补跑窗口：早于 now-catchupWindow 的槽位不再补跑（关机几天后不该把
// 几天的任务一次性全跑一遍）。
var catchupWindow = schedDefaults().CatchupWindowDur

// waitForSlot 等到 planned（按**墙钟**判定）到点；ctx 取消返回 false。
//
// 为什么分段：见上方说明。Round(0) 去掉可能带上的单调读数，保证下面的差值是墙钟差。
func waitForSlot(ctx context.Context, planned time.Time) bool {
	planned = planned.Round(0)
	for {
		d := planned.Sub(nowFunc())
		if d <= 0 {
			return ctx.Err() == nil
		}
		if d > slotPoll {
			d = slotPoll
		}
		if !sleepCtx(ctx, d) {
			return false
		}
	}
}

// dueSlot 一个待补跑的槽位（时刻 + 同刻需要执行的全部任务）。
type dueSlot struct {
	planned time.Time
	kinds   []taskKind
}

// dueSlots 返回 (cursor, now] 之间的槽位，按时间升序；同一时刻的多类任务合并成
// 一批（与 nextWake 同口径）。cursor 是**已派发的最后一个槽位**，从它往后枚举才能
// 保证「睡过 21:00 与 01:00 之后，09:00 的签到仍在醒来时补上」。
func (s *Scheduler) dueSlots(cursor, now time.Time) []dueSlot {
	start := cursor.Round(0).Add(time.Nanosecond) // 严格晚于已派发的那个
	if !start.Before(now) {
		return nil
	}
	// 按排程时区枚举自然日：start 本身可能带着容器本地时区（UTC），
	// 直接取 Year/Month/Day 会在跨日时段错一天（北京时间 07:00 = UTC 前一日 23:00）。
	loc := s.locFor(now)
	st := start.In(loc)
	var out []dueSlot
	for day := time.Date(st.Year(), st.Month(), st.Day(), 0, 0, 0, 0, loc); !day.After(now); day = day.AddDate(0, 0, 1) {
		for _, sch := range s.schedules() {
			if sch.disabled {
				continue
			}
			for _, at := range sch.at {
				t := s.scheduledSlot(day, at, sch.kind)
				if !t.After(cursor.Round(0)) || t.After(now) {
					continue
				}
				out = append(out, dueSlot{planned: t, kinds: []taskKind{sch.kind}})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].planned.Before(out[j].planned) })
	merged := make([]dueSlot, 0, len(out))
	for _, d := range out {
		if n := len(merged); n > 0 && merged[n-1].planned.Equal(d.planned) {
			merged[n-1].kinds = append(merged[n-1].kinds, d.kinds...)
			continue
		}
		merged = append(merged, d)
	}
	return merged
}

// Run 主循环，阻塞直到 ctx 取消。
func (s *Scheduler) Run(ctx context.Context) {
	if s.cfg.BalanceRefreshInterval > 0 {
		go s.runBalanceRefreshLoop(ctx)
	}
	// cursor：已派发的最后一个槽位（不是 time.Now()）。见上方「唤醒与补跑」。
	cursor := nowFunc()
	for {
		// ① 先补齐睡眠 / 休眠期间跨过的槽位（可能不止一个，按时间顺序）。
		for _, d := range s.dueSlots(cursor, nowFunc()) {
			if late := nowFunc().Sub(d.planned); late > catchupWindow {
				log.Printf("skip stale slot %s (%.0fh late, beyond catch-up window)",
					d.planned.Format("15:04"), late.Hours())
				cursor = d.planned
				continue
			}
			log.Printf("catch-up slot %s: %d task(s) late by %s",
				d.planned.Format("15:04"), len(d.kinds), nowFunc().Sub(d.planned).Round(time.Second))
			// 迟到补跑前的网络宽限（见 awaitWakeupGrace）。
			if !awaitWakeupGrace(ctx, d.planned) {
				return
			}
			s.runBatch(ctx, d.kinds)
			cursor = d.planned
		}
		// ② 再等下一个槽位：分段小睡、每段重新对墙钟（睡眠跨过槽位也能按时发现）。
		next, kinds := s.nextWake(cursor)
		if next.IsZero() {
			// 六类任务全部禁用：不空转，只等退出信号。
			<-ctx.Done()
			return
		}
		if !waitForSlot(ctx, next) {
			return // ctx 取消
		}
		// 同一个窗口判定也要管到这一条：机器关机/离线一周后，睡前列的**那一个**
		// 槽位（next）同样是陈旧的，不能因为它走的是「正常等待」这条路就补跑。
		if late := nowFunc().Sub(next); late > catchupWindow {
			log.Printf("skip stale slot %s (%.0fh late, beyond catch-up window)",
				next.Format("15:04"), late.Hours())
			cursor = next
			continue
		}
		// 到点任务在排程时确定（不依赖唤醒时刻的小时数），迟到唤醒也不会漏跑。
		// 迟到唤醒（睡眠跨过槽位时刻）先等网络宽限：唤醒瞬间 DNS 未就绪，零宽限
		// 派发等于把唯一一次补跑机会打在注定失败的窗口里（issue #152）；准点触发
		// 零延迟不受影响。
		if !awaitWakeupGrace(ctx, next) {
			return // ctx 取消：放弃本批，优雅退出
		}
		s.runBatch(ctx, kinds)
		cursor = next
	}
}

// runBatch 并行派发一批任务（同一唤醒时刻的多类任务），等全部完成返回。
// 供 Run 主循环与测试使用；ctx 取消时由各任务内部的 sleepCtx 快速收尾。
//
// account_delay_max>0 时改为**串行**：两批并发会在同一时间窗内对同一批账号
// 各打一轮请求，把「账号之间摊开」的效果抵消掉。这一项现在只剩"同刻任务串行化"语义
// （逐号间隔只在手动链路用 manual_account_delay，见 spread.go）。
func (s *Scheduler) runBatch(ctx context.Context, kinds []taskKind) {
	if s.cfg.AccountDelayMax > 0 {
		for _, kind := range kinds {
			if ctx.Err() != nil {
				return
			}
			s.dispatch(ctx, kind)
		}
		return
	}
	var wg sync.WaitGroup
	for _, k := range kinds {
		wg.Add(1)
		go func(k taskKind) {
			defer wg.Done()
			s.dispatch(ctx, k)
		}(k)
	}
	wg.Wait()
}

// dispatch 按任务类型分发到对应执行函数。脚本类（school/cat）失败只记 WARN、
// 不影响其余任务继续执行（与现有各任务"单账号失败不阻断遍历"同口径）。
// ctx 传导给带账号间限速的遍历（取消时立即放弃剩余账号），纯脚本类任务不感知。
func (s *Scheduler) dispatch(ctx context.Context, k taskKind) {
	ctx = scheduledCtx(ctx)
	switch k {
	case taskCheckin:
		s.runCheckinNow(ctx)
	case taskTravel:
		s.runTravel(ctx)
	case taskActivity:
		s.runActivity(ctx)
	case taskKeepalive:
		s.runKeepalive(ctx)
	case taskSchool:
		s.runSchool(ctx)
	case taskCat:
		s.runCat(ctx)
	}
}

// RunCheckinNow 定时触发的立即签到：逐账号结果由 CheckinAll 记日志，此处只兜住"撞车跳过"。
func (s *Scheduler) RunCheckinNow() { s.runCheckinNow(context.Background()) }

func (s *Scheduler) runCheckinNow(ctx context.Context) {
	if _, err := s.checkinAll(ctx); err != nil {
		log.Printf("scheduled checkin skipped: %v", err)
	}
}

// checkinRetryDelays 签到遇到上游瞬时拒绝时的退避序列（issue #256）。
//
// 只对 HTTP 5xx 与业务码 10001 生效；"今天已签到"（同样是 10001）在判定前已按
// 幂等成功处理，不会走到这里。重试次数 = len(checkinRetryDelays)，全部失败才
// 记 fail_checkin。测试可置空。
var checkinRetryDelays = schedDefaults().CheckinRetryDelaysDur

// checkinRetryable 报告签到错误是否属于上游瞬时拒绝（值得退避重试）。
// 单号手动签到都能成功而批量偶发失败，说明 10001 在这里表达的是"稍后重试"，
// 而不是账号或参数问题——这类错误直接记 fail 只能等下一轮定时，白白错过当天。
func checkinRetryable(err error) bool {
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		return false
	}
	if ue.Status >= 500 && ue.Status <= 599 {
		return true
	}
	return upstream.CodeOf(ue.Msg) == "10001"
}

// dailyCheckinWithRetry 执行签到，遇到上游瞬时失败（HTTP 5xx / code 10001）
// 按 checkinRetryDelays 退避重试；ctx 取消立即返回最后一次错误。
func (s *Scheduler) dailyCheckinWithRetry(ctx context.Context, a *auth.Auth, label string) error {
	err := s.cfg.Upstream.DailyCheckin(a)
	for i, delay := range checkinRetryDelays {
		if err == nil || upstream.IsAlreadyCheckin(err) || !checkinRetryable(err) {
			return err
		}
		log.Printf("checkin %s: %v — %s 后重试(%d/%d)", label, err, delay, i+1, len(checkinRetryDelays))
		if !sleepCtx(ctx, delay) {
			return err
		}
		err = s.cfg.Upstream.DailyCheckin(a)
	}
	return err
}

// CheckinAll 全量签到：按需刷新 token → daily-checkin → 查余额 → 解冻冷却账号。
// 冷却中的账号也参与（签到就是为了解冻它们）；禁用的跳过。
// 同一时刻只允许一次签到在跑，重复调用返回 ErrBusy（防止手动触发与定时撞车重复打上游）。
//
// session dead 走 Pool.NoteSessionDead 的**连续计数**语义（与 keepalive 一致）：
// 一次刷新失败不再立即杀号，连续 sessionDeadThreshold 次才禁用，刷新成功清计数。
func (s *Scheduler) CheckinAll() ([]CheckinOutcome, error) {
	return s.checkinAll(context.Background())
}

// CheckinAccount 单账号签到：只跑一键签到的范围过滤版实现（checkinAllScoped），
// 不另写一套状态机——已签到跳过、凭证预刷新、失败重试、余额回写与解冻都走同一条链路。
//
// 同步返回该账号的最终结果；手动单账号只有它一个目标，不会触发账号间等待。
// 与全量签到共用 checkinMu：撞上手动/定时批量时返回 ErrBusy，绝不并发打上游。
func (s *Scheduler) CheckinAccount(uid string) (CheckinOutcome, error) {
	var zero CheckinOutcome
	outcomes, err := s.checkinAllScoped(context.Background(), map[string]bool{uid: true})
	if err != nil {
		return zero, err
	}
	for _, oc := range outcomes {
		if oc.UID == uid {
			return oc, nil
		}
	}
	return zero, ErrAccountNotFound
}

func (s *Scheduler) checkinAll(ctx context.Context) ([]CheckinOutcome, error) {
	return s.checkinAllScoped(ctx, nil)
}

// checkinAllScoped 是全量签到的实现；only 非空时只处理这些 UID（新账号纳管补跑用，
// 见 CatchUpAccounts）。除范围过滤外，其余逻辑（跳过判定、节奏、重试、余额解冻）
// 与全量完全一致。
func (s *Scheduler) checkinAllScoped(ctx context.Context, only map[string]bool) ([]CheckinOutcome, error) {
	if !s.checkinMu.TryLock() {
		return nil, ErrBusy
	}
	defer s.checkinMu.Unlock()

	statuses := s.cfg.Pool.List()
	out := make([]CheckinOutcome, 0, len(statuses))
	var okN, alreadyN, failCheckinN, failResourceN, skipN int

	// 先筛出**真正要跑**的账号（跳过项直接落 out），再按它们做节奏规划：
	// 计划里混进不会执行的账号会把窗口稀释，摊开就名不副实了。
	type target struct {
		st pool.Status
		a  *auth.Auth
	}
	targets := make([]target, 0, len(statuses))
	for _, st := range statuses {
		if only != nil && !only[st.UID] {
			continue
		}
		if st.Disabled || st.TokenInvalid || s.cfg.Pool.RiskPaused(st.UID) {
			// detail 区分三种「不跑」：禁用（终态）/ 凭证失效（重登即自愈）/ 刷新风控暂停。
			// 「一键签到」回执直接展示 detail —— 只写 "disabled" 会让「为什么这个号没签」
			// 又变成要翻日志的悬案。
			reason := "disabled"
			if !st.Disabled {
				if st.TokenInvalid {
					reason = "token_invalid"
				} else {
					reason = "refresh paused"
				}
			}
			out = append(out, CheckinOutcome{UID: st.UID, Nickname: st.Nickname, Status: CheckinSkipped, Detail: reason})
			skipN++
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			out = append(out, CheckinOutcome{UID: st.UID, Nickname: st.Nickname, Status: CheckinSkipped, Detail: "no credentials"})
			skipN++
			continue
		}
		// 今天已签到成功 → 直接跳过（不白打上游）。手动「一键签到」与自动签到共用此判断。
		if done, last := s.cfg.Pool.CheckedInToday(st.UID, time.Now()); done {
			out = append(out, CheckinOutcome{
				UID: st.UID, Nickname: st.Nickname, Status: CheckinAlready,
				Detail: "checked_in_today (" + last + ")",
			})
			alreadyN++
			continue
		}
		targets = append(targets, target{st: st, a: a})
	}

	// 定时触发时把整批摊在 15 分钟窗口内（分层随机 + 随机顺序，见 spread.go）；
	// 手动触发保持原样（用户正在等结果）。
	pacer := s.newAccountPacer(ctx, taskCheckin, len(targets))
	if pacer.Active() {
		log.Printf("checkin spread: %d account(s) within %s", len(targets), pacer.Window().Round(time.Second))
	}

	for k, idx := range pacer.Order() {
		if !pacer.Wait(k) {
			return out, ctx.Err()
		}
		st, a := targets[idx].st, targets[idx].a
		oc := CheckinOutcome{UID: st.UID, Nickname: st.Nickname}
		// D4 门控：realm=global 账号无签到体系/任务中心，直接跳过（不发起任何上游调用，避免风控）。
		// 经 auth.Realm() 统一判定：逃生门（global.enabled=false）下 global 账号被降级为 cn、
		// 按 CN 处理——这是 D5 逃生门的刻意语义（纯 CN 部署锁死一切 global），与引用处一致。
		if a.IsGlobal() {
			oc.Status, oc.Detail = CheckinSkipped, "global"
			skipN++
			// 签到仍然跳过（global 没有签到体系），但**只读**余额必须刷新：
			// 否则 pool 里的 credits 恒 0，weightOf 的「余额 / 快过期」两个
			// 因子对 global 完全失效，选号退化成纯轮询（issue #228）。
			// UserResourceDetailed 只调 billing/meter 只读接口，不碰签到，
			// 风控语义与 D4 门控一致。
			if remain, buckets, err := s.cfg.Upstream.UserResourceDetailed(a, s.cfg.ExpiringSoonWindow); err != nil {
				log.Printf("user-resource(global) %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			} else {
				s.cfg.Pool.ReenableIfCredits(st.UID, remain)
				s.cfg.Pool.SetCreditsDetailed(st.UID, remain, buckets.Expiring)
				oc.Credits = &remain
			}
			out = append(out, oc)
			continue
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// 停机跨过 token 有效期（关机过夜/容器长期停跑）时先补一次刷新，否则签到必然 401 白跑。
		if a.NeedsRefresh(checkinRefreshSkew) {
			if err := s.cfg.Upstream.RefreshToken(a); err != nil {
				log.Printf("checkin %s refresh: %v", logfmt.Label(st.UID, st.Nickname), err)
				var ue *upstream.Error
				if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
					if s.cfg.Pool.NoteSessionDead(st.UID) {
						log.Printf("WARN: checkin %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(st.UID, st.Nickname), pool.SessionDeadThreshold())
					}
				}
				// 刷新只是"提前补票"：token 若仍有效，继续照常签到（否则刷新接口抖动
				// 会让本可成功的签到被白白跳过）；真正过期才判定失败。
				if a.NeedsRefresh(0) {
					oc.Status, oc.Detail = CheckinFail, "refresh: "+err.Error()
					failCheckinN++
					out = append(out, oc)
					continue
				}
			} else {
				a.BackfillRealm() // 老 auth 空 realm → 落盘前补标识（幂等：已有不动）
				if err := a.SaveAtomic(); err != nil {
					// 刷新成功但落盘失败：重启会用旧 token，必须暴露。
					log.Printf("checkin %s save: %v", logfmt.Label(st.UID, st.Nickname), err)
				}
			}
		}
		// 同一账号内的连续请求之间隔一个 0.5~3s 的随机间隔（见 spread.go 说明）：
		// 刷新 → 签到 → 查余额 三连背靠背发出去，比"整批账号挤在一起"更像机器。
		if !s.intraJitter(ctx) {
			return out, ctx.Err()
		}
		// 签到返回错误（含"今天已签到"）也继续查余额：余额恢复即可解冻账号。
		// 瞬时失败（HTTP 5xx / 10001）先在原地退避重试，避免错过当天签到。
		if err := s.dailyCheckinWithRetry(ctx, a, logfmt.Label(st.UID, st.Nickname)); err != nil {
			if upstream.IsAlreadyCheckin(err) {
				// "今天已签到"是幂等成功，不是错误：不填 detail，免得回执里
				// 出现一整段 400 报文、被误读成签到失败。
				oc.Status = CheckinAlready
			} else {
				oc.Status = CheckinFail
				oc.Detail = err.Error()
				log.Printf("checkin %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			}
		} else {
			oc.Status = CheckinOK
		}
		if !s.intraJitter(ctx) {
			return out, ctx.Err()
		}
		// 分桶查余额：快过期窗口内的积分单独标记，pool 优先消耗（issue:积分过期）。
		// ExpiringSoonWindow<=0 时退化为纯总量（与引入前一致）。
		remain, buckets, err := s.cfg.Upstream.UserResourceDetailed(a, s.cfg.ExpiringSoonWindow)
		if err != nil {
			log.Printf("user-resource %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			oc.Status = CheckinFail
			oc.Detail = joinDetail(oc.Detail, "resource: "+err.Error())
			failResourceN++
			out = append(out, oc)
			continue
		}
		s.cfg.Pool.ReenableIfCredits(st.UID, remain)
		s.cfg.Pool.SetCreditsDetailed(st.UID, remain, buckets.Expiring)
		oc.Credits = &remain
		switch oc.Status {
		case CheckinOK:
			okN++
		case CheckinAlready:
			alreadyN++
		default:
			failCheckinN++
		}
		// 记录签到状态（持久化）：成功后一键/自动都会跳过它。
		switch oc.Status {
		case CheckinOK, CheckinAlready:
			s.cfg.Pool.MarkCheckin(st.UID, string(oc.Status), time.Now())
		case CheckinFail:
			s.cfg.Pool.MarkCheckin(st.UID, "fail", time.Now())
		}
		out = append(out, oc)
	}
	// fail 保留原有语义（签到 + 余额查询失败合计）供既有解析器/面板统计口径不变；
	// 末尾追加拆分字段，排障时能直接区分「上游限流」与「账号/余额异常」。
	log.Printf("checkin done: total=%d ok=%d already=%d fail=%d skipped=%d fail_checkin=%d fail_resource=%d",
		len(statuses), okN, alreadyN, failCheckinN+failResourceN, skipN, failCheckinN, failResourceN)
	return out, nil
}

// joinDetail 拼接多段原因，避免后一段覆盖前一段的失败信息。
func joinDetail(existing, add string) string {
	if existing == "" {
		return add
	}
	return existing + "; " + add
}

// RunActivityNow 立即对池内所有可用账号执行对话活跃上报。
// 禁用账号跳过；无 AccessToken 的跳过；手动触发时按 manual_account_delay 逐号间隔。
// CN 与 global 账号**都上报**（PR #45 实测国际版 /v2/report 可用）；单账号失败
// 只记 WARN 不影响遍历。
//
// 每号上报 N 条（ActivityReportCount，默认 5）：N 条共用同一 conversationId
// （wp-<ms>），模拟同一会话内 N 轮对话——这是领养猫（buddy/first）对话量
// 门槛的实测刷法（chat_5 前置需 5 次对话）。requestId 各条独立（同会话多轮）。
// 账号内 N 条之间间隔 activityReportGap（1.5s）避免秒发触发风控。
//
// 0/缺省 ActivityReportCount = 1 条，兼容旧行为（仅点亮连登 + 解锁 first_buddy）。
//
// 上报成功后：① streak 自检（回读连登，发现「200 但静默丢弃」）；
// ② 无猫账号立即重试领养（travelAdoptForce）——对话量刚补满的新状态，不算重试，
// 豁免 adoptTriedToday 当日防抖（旅行排程 09 点已领养过且 skip，10 点上报补满后
// 不能依赖下一轮旅行领养，就地闭环）。
// RunActivityNow 立即对池内所有可用账号执行对话活跃上报（无 ctx 的外部入口：
// cmd/activity 一次性触发、测试）。内部走 runActivity，取背景 ctx（不可取消，
// 语义与引入前 time.Sleep 版一致）。
func (s *Scheduler) RunActivityNow() {
	s.runActivity(context.Background())
}

// runActivity 活跃上报遍历，随 ctx 取消立即退出。
func (s *Scheduler) runActivity(ctx context.Context) {
	// 先筛出真正要跑的账号（禁用/风险暂停/无 accessToken 的跳过），再规划节奏。
	targets := make([]*auth.Auth, 0, 8)
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled || st.TokenInvalid || s.cfg.Pool.RiskPaused(st.UID) {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.AccessTokenValue() == "" {
			continue
		}
		targets = append(targets, a)
	}
	pacer := s.newAccountPacer(ctx, taskActivity, len(targets))
	if pacer.Active() {
		log.Printf("activity spread: %d account(s) within %s", len(targets), pacer.Window().Round(time.Second))
	}
	for k, idx := range pacer.Order() {
		if !pacer.Wait(k) {
			return // 优雅停机：剩余账号下轮再报
		}
		a := targets[idx]
		// global 账号同样上报（PR #45 实测国际版 /v2/report 在 workbuddy.ai 上 code=0 OK，
		// 点亮连登）；realmBase 路由/头由 upstream.billingJSON/BillingHeaders 按 realm 切。
		// 单账号失败只记 WARN 不影响遍历。
		// 「当日已上报过」直接沿用（旅行链路可能 09:00 已经替这个号发过，见
		// ensureActivityReported）——同一天不重复对上游打点。
		if ok, _ := s.ensureActivityReported(ctx, a, "activity"); !ok {
			if ctx.Err() != nil {
				return // 优雅停机：剩余账号下轮再报
			}
			continue // N 条未发满：streak 自检与领养均无意义，下个账号
		}
		s.checkActivityStreak(a) // 上报到位 → 回读 streak 自检（只留结论行）
		s.travelAdoptForce(a)    // 无猫账号对话量刚补满 → 立即重试领养（豁免防抖）
		s.claimGrowthRewards(a)  // 连登奖励 + 抽奖：点亮连登后按天领取（finally 语义：失败不拖累上报）
	}
}

// reportActivityBurst 发一轮「chat_request_send」活跃上报：N 条共用同一 conversationId
// （同会话多轮）、requestId 各自独立，条间留 0.5~3s 随机间隔（秒发本身就是机器特征）。
//
// 这是领养前置 chat_5（5 次对话）的刷法，也是点亮连登的动作。tag 只用于日志前缀
// （"activity" / "travel"），便于分辨是谁替这个号发的。
// 返回 true 表示 N 条全部成功；任一条失败立刻停发（上游短路，续发只会继续失败）。
// ctx 取消时同样返回 false，调用方据 ctx.Err() 决定是停止本轮还是跳过本号。
func (s *Scheduler) reportActivityBurst(ctx context.Context, a *auth.Auth, tag string) bool {
	count := s.cfg.ActivityReportCount
	cid := fmt.Sprintf("wp-%d", time.Now().UnixMilli())
	for i := 1; i <= count; i++ {
		rid := fmt.Sprintf("%s-r%d", cid, i)
		if err := s.cfg.Upstream.ReportChatActivity(a, cid, rid); err != nil {
			log.Printf("%s %s: report %d/%d: %v", tag, logfmt.Label(a.UID, a.Nickname), i, count, err)
			return false
		}
		log.Printf("%s %s: report %d/%d ok", tag, logfmt.Label(a.UID, a.Nickname), i, count)
		if i < count && !s.intraJitter(ctx) {
			return false
		}
	}
	return true
}

// ensureActivityReported 确保该账号**当日**已完成领养前置的对话量上报。
//
// 两条链路共用（活跃上报排程、猫猫旅行领养分支），语义：
//   - 当日已上报过 → 直接返回 (true, false)，不重复发（"已经上报过的自动忽略"）；
//   - 否则发一轮，全部成功才记当日标记，返回 (true, true)。
//
// 第二个返回值 justSent 用来判断"门槛是刚达成的"：此时领养属于新状态、应豁免
// adoptTried 当日防抖（与活跃上报后 travelAdoptForce 的口径一致）。
func (s *Scheduler) ensureActivityReported(ctx context.Context, a *auth.Auth, tag string) (ok, justSent bool) {
	if s.activityReportedToday(a.UID) {
		return true, false
	}
	if !s.reportActivityBurst(ctx, a, tag) {
		return false, false
	}
	s.markActivityReported(a.UID)
	return true, true
}

// activityReportedToday 该账号当日是否已完成领养前置的对话量上报。
func (s *Scheduler) activityReportedToday(uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activityReported[uid] == travelDay(time.Now())
}

// markActivityReported 记录该账号当日已完成对话量上报。
func (s *Scheduler) markActivityReported(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activityReported[uid] = travelDay(time.Now())
}

// checkActivityStreak 上报成功后回读连登天数（只读 oracle，发现静默失败）。
// 背景：REPORT-active-map.md §2 实测「上报 200 但静默丢弃」（缺 userId 时 progress 不动），
// 上报 200 ≠ streak 计分——需要回读验证闭环。
// 异常检测口径：days==0 → warn（report OK but streak.days=0 (silent drop?)）；
// GET 失败 → warn 但不影响主流程（上报本身已成功，按天幂等，不做重试）。
// 日志每号一行、一眼可 grep：`activity %s: streak days=%d`（成功也打，方便对账）。
// 返回 true 表示「上报 OK 但 streak 可疑」（days==0 或回读失败），供测试断言。
func (s *Scheduler) checkActivityStreak(a *auth.Auth) bool {
	days, err := s.cfg.Upstream.GrowthStreak(a)
	if err != nil {
		log.Printf("WARN: activity %s: streak check failed (report OK): %v", logfmt.Label(a.UID, a.Nickname), err)
		return true
	}
	if days == 0 {
		log.Printf("WARN: activity %s: report OK but streak.days=0 (silent drop?)", logfmt.Label(a.UID, a.Nickname))
		return true
	}
	log.Printf("activity %s: streak days=%d", logfmt.Label(a.UID, a.Nickname), days)
	return false
}

// claimGrowthRewards 领取连登奖励（里程碑兑换）+ 执行连登抽奖。
// 在 runActivity 上报成功 + streak 自检之后调用：连登达标（days>=某档）才能领奖，
// 领奖送的 chances 才是抽奖次数来源，故先领奖后抽奖。
//
// 全链（panel 连登管家吸收版）：礼包/补偿领取 → 读 reward-state → 补签保连登
// （补签成功重读 state 吃恢复后的天数）→ 挑档 redeem → chances → draw。
//
// 幂等/风控语义（与现有 travel/travel 同口径：单号失败只该号 WARN，不影响其他账号）：
//   - 按天幂等：每日每号最多领一轮（rewardClaimedToday 闸；自然日 CST 重置，进程重启清零——
//     重启后当日重复 redeem 由上游 409 duplicate 正常态兜底，不刷 WARN）。
//   - 服务端正常态识别为静默跳过：redeem 409 duplicate/403 天数不足；lottery 400 无次数/未开启——
//     这些不是失败，不刷 WARN（见 upstream.IsRedeemAlreadyClaimed 等）。
//   - 领奖只领「本次新达标」的档位：状态非 claimed 且 days>=档位天数。跨档连领（14d 未领而
//     days 已到 28）是官方正常态（spa 按 byTier 逐档可兑），但每日一轮限一档，避免同日多写。
//   - 礼包/补偿是「有则领」的幂等写，业务错误静默；补签只在「昨日漏签且有卡」时触发，
//     无卡/无漏签不写。
//
// 日志每号一行可 grep：`activity %s: redeem tier=%s ...` / `activity %s: lottery ...`。
func (s *Scheduler) claimGrowthRewards(a *auth.Auth) {
	if a == nil || a.AccessTokenValue() == "" {
		return
	}
	// global 门控：连登奖励/抽奖链只服务 CN。国际版 /activity/growth/* 端点虽同构存在
	// （lottery/streak/redeem 都有），但真实 global 新账号 GET /activity/growth/streak
	// 返回 500——链上第一步就拿不到 days，无法挑档；且 streak 500 会每趟刷 WARN 污染日志。
	// 结论：证据不足，跳过 global（不发起任何领取类调用）。CN 账号无此问题（CN streak 200 days=N）。
	if a.IsGlobal() {
		return
	}
	if s.rewardClaimedToday(a.UID) {
		return // 当日已领过一轮，跳过（按天幂等）
	}
	// 0. 礼包/补偿领取（panel 连登管家口径）：每号一次 / 有则领的幂等写，
	// 业务错误静默跳过（不刷 WARN），先于 redeem——到账积分不依赖连登状态。
	s.claimGrowthBonus(a)
	state, err := s.cfg.Upstream.GrowthRewardState(a)
	if err != nil {
		log.Printf("WARN: activity %s: reward-state: %v", logfmt.Label(a.UID, a.Nickname), err)
		return
	}
	// 0.5 补签保连登（panel makeupYesterday 口径）：昨日漏签（heatmap score==0）且
	// 有补签卡 → 补昨日。放在 reward-state 之后：若补签把 streak 恢复到新档位，
	// 重读 state 让本日 redeem 直接吃到恢复后的天数（补签是保 7d/14d/28d 里程碑的关键）。
	if s.makeupYesterday(a) {
		if st2, err2 := s.cfg.Upstream.GrowthRewardState(a); err2 == nil {
			state = st2 // 补签成功 → 用恢复后的天数挑档
		}
	}
	days := state.Days()
	tier := growthEligibleTier(days, &state.Redemption)
	if tier == "" {
		// 无新达标档位：不动写接口（不刷 WARN，这是正常态——很多天没到 7d）。
		return
	}
	res, err := s.cfg.Upstream.GrowthRedeem(a, tier, "")
	switch {
	case err == nil:
		log.Printf("activity %s: redeem tier=%s ok (+%d credit, +%d energy, +%d chances)",
			logfmt.Label(a.UID, a.Nickname), tier, res.CreditGranted, res.EnergyGranted, res.ChancesGranted)
	case upstream.IsRedeemAlreadyClaimed(err) || upstream.IsRedeemNotEnoughDays(err):
		log.Printf("activity %s: redeem tier=%s skip (already claimed or days not enough)", logfmt.Label(a.UID, a.Nickname), tier)
	default:
		log.Printf("activity %s: redeem tier=%s: %v", logfmt.Label(a.UID, a.Nickname), tier, err)
	}
	// 标记当日已处理（无论 redeem 是否成功都记一次：领取类各状态当日不再重试，
	// 避免对上游重复写；成功→无需再领，失败→当日不轰炸，次日自然日重置/上游幂等兜底）。
	s.markRewardClaimed(a.UID)
	s.claimGrowthLottery(a)
}

// growthEligibleTier 按当前连登天数挑选「尚未领取且达标」的最高档位。
// 返回 "" 表示无可领档（未达标或全部已领），调用方据此跳过 redeem（正常态）。
func growthEligibleTier(days int, rs *upstream.GrowthRedemptionStatus) string {
	if rs == nil {
		return ""
	}
	// 档位按 days 升序，从高到低挑最高的已达标未领档（一次领一份，每日一轮）。
	for i := len(rs.Tiers) - 1; i >= 0; i-- {
		sp := rs.Tiers[i]
		if days >= sp.Days && !rs.Claimed(sp.Tier) {
			return sp.Tier
		}
	}
	return ""
}

// claimGrowthBonus 新手礼包 + 活动补偿领取（panel 连登管家口径）。
// 两者都是幂等写：礼包每号一次（已领业务错误静默）、补偿有则领（无则业务错误静默）。
// 只在成功到账时打日志（每号一生一次的事件，不值得每日刷行）；失败静默——
// 业务错误是常态（绝大多数号早已领过），无法与真错误可靠区分，不刷 WARN。
func (s *Scheduler) claimGrowthBonus(a *auth.Auth) {
	if credit, err := s.cfg.Upstream.ClaimGift(a); err == nil && credit > 0 {
		log.Printf("activity %s: gift ok (+%d credit)", logfmt.Label(a.UID, a.Nickname), credit)
	}
	if credit, err := s.cfg.Upstream.ClaimCompensation(a); err == nil && credit > 0 {
		log.Printf("activity %s: compensation ok (+%d credit)", logfmt.Label(a.UID, a.Nickname), credit)
	}
}

// makeupYesterday 昨日漏签且有补签卡时自动补签（保住连登连续天数，panel 口径）。
// 连续天数一断就要重攒 7 天，一张卡代价远小——有漏签 + 有卡即补。
// 判据链：heatmap 昨日格 score==0（漏签）→ streak.makeup_cards.balance>0（有卡）
// → POST makeup-cards/use {"target_date":昨日}。
// 无卡 / 无漏签 / 无该日格 / 查询失败均静默返回 false（不影响主流程）；
// 补签成功打一行日志并返回 true（调用方重读 streak 天数挑档）。
func (s *Scheduler) makeupYesterday(a *auth.Auth) bool {
	cells, err := s.cfg.Upstream.GrowthHeatmap(a)
	if err != nil {
		return false // 只读判据失败：静默（每日重试，无写风险）
	}
	yesterday := upstream.GrowthYesterdayDate(time.Now())
	score, ok := upstream.HeatmapDayScore(cells, yesterday)
	if !ok || score != 0 {
		return false // 昨日有分或无判据：无需补签
	}
	// 有漏签 → 查补签卡余额（streak 端点同一响应体）。
	st, err := s.cfg.Upstream.GrowthStreakWithCards(a)
	if err != nil || st.MakeupCards.Balance <= 0 {
		return false // 无卡或查询失败：静默（次日再判）
	}
	if err := s.cfg.Upstream.UseMakeupCard(a, yesterday); err != nil {
		log.Printf("activity %s: makeup %s: %v", logfmt.Label(a.UID, a.Nickname), yesterday, err)
		return false
	}
	log.Printf("activity %s: makeup ok %s (+streak kept)", logfmt.Label(a.UID, a.Nickname), yesterday)
	return true
}

// claimGrowthLottery 消耗连登奖励赠与的抽奖次数。仅抽 balance>0 的次数；无次数跳过
// （400 insufficient 正常态静默）；抽奖未开启（400 lottery disabled）静默。
// client_token 每次 draw 必须新键（security-relevant，见 upstream.GrowthLotteryDraw）。
func (s *Scheduler) claimGrowthLottery(a *auth.Auth) {
	chances, err := s.cfg.Upstream.GrowthLotteryChances(a)
	if err != nil {
		log.Printf("WARN: activity %s: lottery-chances: %v", logfmt.Label(a.UID, a.Nickname), err)
		return
	}
	if chances <= 0 {
		log.Printf("activity %s: lottery skip (no chances)", logfmt.Label(a.UID, a.Nickname))
		return
	}
	res, err := s.cfg.Upstream.GrowthLotteryDraw(a, "") // 每次自动新 client_token
	switch {
	case err == nil:
		log.Printf("activity %s: lottery drawn prize=%s (%s)", logfmt.Label(a.UID, a.Nickname), res.PrizeName, res.PrizeType)
	case upstream.IsLotteryNoChance(err) || upstream.IsLotteryDisabled(err):
		log.Printf("activity %s: lottery skip (no chances or disabled)", logfmt.Label(a.UID, a.Nickname))
	default:
		log.Printf("activity %s: lottery draw: %v", logfmt.Label(a.UID, a.Nickname), err)
	}
}

// rewardClaimedToday 该账号当日是否已处理过连登奖励领取（自然日 CST）。
func (s *Scheduler) rewardClaimedToday(uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rewardClaimed[uid] == travelDay(time.Now())
}

// markRewardClaimed 记录该账号当日已处理连登奖励领取。
func (s *Scheduler) markRewardClaimed(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rewardClaimed[uid] = travelDay(time.Now())
}

// RunKeepaliveNow 立即对所有账号刷新 token；session 死亡的自动禁用。
// 12153 禁用走 Pool.NoteSessionDead 的**连续计数**语义：一次刷新失败不再立即杀号，
// 连续 sessionDeadThreshold 次（3 次）才禁用（P0-1：13 个 disabled 号全是历史误判）。
// 刷新成功 → ClearSessionDead 清计数（错误判定的账号有复活路径）。
func (s *Scheduler) RunKeepaliveNow() { s.runKeepalive(context.Background()) }

func (s *Scheduler) runKeepalive(ctx context.Context) {
	checked, okN, failed, skipped := 0, 0, 0, 0
	defer func() {
		log.Printf("keepalive done: checked=%d ok=%d failed=%d skipped=%d", checked, okN, failed, skipped)
	}()
	// 先筛出真正要刷新的账号（跳过的计入 skipped），再规划节奏：
	// 定时触发摊在窗口内（spread.go），手动/关闭时退回固定间隔。
	targets := make([]*auth.Auth, 0, 8)
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled || st.TokenInvalid || s.cfg.Pool.RiskPaused(st.UID) {
			skipped++
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			skipped++
			continue
		}
		targets = append(targets, a)
	}
	pacer := s.newAccountPacer(ctx, taskKeepalive, len(targets))
	if pacer.Active() {
		log.Printf("keepalive spread: %d account(s) within %s", len(targets), pacer.Window().Round(time.Second))
	}
	for k, idx := range pacer.Order() {
		if !pacer.Wait(k) {
			return
		}
		if ctx.Err() != nil {
			return
		}
		a := targets[idx]
		checked++
		if err := s.cfg.Upstream.RefreshToken(a); err != nil {
			failed++
			log.Printf("keepalive %s: %v", logfmt.Label(a.UID, a.Nickname), err)
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
				if s.cfg.Pool.NoteSessionDead(a.UID) {
					log.Printf("WARN: keepalive %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(a.UID, a.Nickname), pool.SessionDeadThreshold())
				}
			}
			continue
		}
		okN++
		log.Printf("keepalive %s: ok", logfmt.Label(a.UID, a.Nickname))
		s.cfg.Pool.ClearSessionDead(a.UID) // 刷新成功清误判计数，失败不该累计
		a.BackfillRealm()                  // 老 auth 空 realm → 落盘前补标识（幂等：已有不动）
		if err := a.SaveAtomic(); err != nil {
			log.Printf("keepalive %s save: %v", logfmt.Label(a.UID, a.Nickname), err)
		}
	}
}
