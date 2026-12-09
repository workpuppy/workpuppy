// spread.go 定时批量任务的「均匀摊开」：把一批账号的执行时刻匀在一个窗口里。
//
// 为什么需要它：时点只回答「几点开始」（如 09:30 签到）。如果到点就按顺序连打，
// N 个账号在时间轴上是一条密密麻麻的直线；如果纯随机撒点，又会扎堆 + 大空档。
// 两种都容易被服务端看出「不是人」。
//
// 做法：**分桶随机（stratified sampling）**
//   - 把窗口 [0, W) 切成 n 个等宽桶，第 i 个账号的位置在**第 i 个桶内**均匀取一点；
//   - 结果既有"均匀覆盖"（不会扎堆、不会长时间空档），又保留随机间隔（不是等距机器节奏）；
//   - 按位置升序执行（睡眠不能往前跳），但"哪个账号占哪个桶"另外洗一次牌，
//     使「哪个号先跑」也不可预测。
//
// 窗口由**设置项**给定：`config.json` 的 `schedule.spread_window`（时长字符串，
// 如 "30m"；"0" = 到点立即执行、不摊开）。排障时也可用环境变量临时覆盖：
//
//	WP_TASK_SPREAD=20m   # 临时改窗口
//	WP_TASK_SPREAD=0     # 临时关闭（立即执行）
//
// 只对**定时触发**生效（含启动补跑 / 新账号纳管）：手动点「全部签到」时用户正等着结果，
// 不能把它摊成半小时——手动链路用 schedule.manual_account_delay 的固定间隔（见 pacing.go）。
package scheduler

import (
	"context"
	"math/rand"
	"os"
	"strings"
	"time"
)

// spreadRandInt63n 随机源（[0,n)）。包级变量便于测试注入确定值。
var spreadRandInt63n = func(n int64) int64 {
	if n <= 1 {
		return 0
	}
	return rand.Int63n(n)
}

// spreadWindow 返回当前生效的窗口；0 表示关闭（定时模式到点立即执行）。
// 优先级：WP_TASK_SPREAD（临时覆盖/排障）> schedule.spread_window（设置项）。
func (s *Scheduler) spreadWindow() time.Duration {
	if v := strings.TrimSpace(os.Getenv("WP_TASK_SPREAD")); v != "" {
		switch strings.ToLower(v) {
		case "0", "off", "false", "no":
			return 0
		}
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			return d
		}
		// 解析失败回落设置项：环境变量只是临时开关，不该让任务停摆。
	}
	return s.cfg.SpreadWindow
}

// accountPacer 一次批量任务的「账号投放节奏」。
//
// 三种情形：
//   - active（定时 + 窗口>0 + 至少 2 个账号）：每个账号等自己桶里的随机时刻；
//   - 定时 + 未摊开（窗口=0 / 单账号）：**立即执行**，账号之间不做额外等待；
//   - 手动触发：第 1 个立即执行，其余按 `manualGap()`（基线 + 可选抖动）间隔。
type accountPacer struct {
	ctx       context.Context
	s         *Scheduler
	scheduled bool // 是否定时链路（ctx 带 scheduledAccountKey）
	active    bool
	window    time.Duration
	at        []time.Time // active 时：按执行顺序排列的绝对时刻（升序）
	order     []int       // 执行顺序：order[k] 指向调用方传入的列表下标
}

// newAccountPacer 生成节奏器。n 是**实际要处理**的账号数（调用方应先过滤掉跳过项，
// 否则计划里会混进不会执行的账号，把分桶摊开稀释掉）。
func (s *Scheduler) newAccountPacer(ctx context.Context, kind taskKind, n int) *accountPacer {
	p := &accountPacer{ctx: ctx, s: s}

	// 是否定时触发：只有定时链路才会塞这个键（dispatch / 补跑里设置）。
	p.scheduled, _ = ctx.Value(scheduledAccountKey{}).(bool)
	window := s.spreadWindow()
	if !p.scheduled || window <= 0 || n <= 1 {
		p.order = identityOrder(n)
		return p
	}
	// 桶宽必须是正的：窗口比账号数还"细"时退化为立即执行（无意义的分桶）。
	step := window / time.Duration(n)
	if step <= 0 {
		p.order = identityOrder(n)
		return p
	}

	p.active = true
	p.window = window

	start := nowFunc()
	offsets := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		// 分桶随机：第 i 个位置落在 [i*step, (i+1)*step) 内均匀取点。
		offsets[i] = time.Duration(i)*step + time.Duration(spreadRandInt63n(int64(step)))
	}
	// 升序执行（睡眠不能往前跳）；「哪个账号占哪个桶」由下方洗牌决定。
	sortDurations(offsets)
	p.at = make([]time.Time, n)
	for i, off := range offsets {
		p.at[i] = start.Add(off)
	}
	p.order = shuffledOrder(n)
	return p
}

// Active 是否处于「均匀摊开」模式。
func (p *accountPacer) Active() bool { return p.active }

// Window 生效窗口（仅 active 时有意义），用于日志。
func (p *accountPacer) Window() time.Duration { return p.window }

// Order 返回执行顺序（下标指向调用方传入的账号列表）。
func (p *accountPacer) Order() []int { return p.order }

// Wait 等到第 k 个执行位（0-based）。false = ctx 取消，调用方应立即返回。
func (p *accountPacer) Wait(k int) bool {
	if p.ctx.Err() != nil {
		return false
	}
	if p.active {
		if k >= len(p.at) {
			return true
		}
		if d := p.at[k].Sub(nowFunc()); d > 0 {
			return sleepCtx(p.ctx, d)
		}
		return true
	}
	// 非摊开模式：第一个都立即跑。
	if k == 0 {
		return true
	}
	// 定时 + 未摊开（窗口=0 / 单账号）→ 立即执行，账号之间不加人为等待。
	if p.scheduled {
		return true
	}
	// 手动触发：按 manual_account_delay（含可选抖动）逐号间隔。
	return sleepCtx(p.ctx, p.s.manualGap())
}

func identityOrder(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// shuffledOrder Fisher–Yates 洗牌（用可注入的随机源）。
func shuffledOrder(n int) []int {
	out := identityOrder(n)
	for i := n - 1; i > 0; i-- {
		j := int(spreadRandInt63n(int64(i + 1)))
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// sortDurations 升序排序（插入排序，N 是账号数、几十到几百，足够）。
func sortDurations(d []time.Duration) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j] < d[j-1]; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

// ── 同一账号内的连续请求间隔 ────────────────────────────────────────
//
// 为什么单独做一件事：一个账号在一次任务里往往要连打好几个请求（签到链路是
// 「刷新 token → 签到 → 查余额」；旅行是「查有无猫 → 查旅行状态 → 派出/领奖」）。
// 这些请求同一账号、同一域名、同一秒内背靠背发出——比"整批账号挤在一起"更像机器。
//
// 间隔区间由 config.json 的 `schedule.intra_request_jitter_min/max` 决定
// （默认 10s~30s；两者都设 0 = 关闭）。取值语义：
//   - 每次等待 = uniform[min, max]；
//   - max <= min 时退化为固定间隔 min（配置里 min>max 会在加载期报错）；
//   - 两个都为 0 → 不等待（测试与排障用）。
func (s *Scheduler) intraJitter(ctx context.Context) bool {
	min := s.cfg.IntraJitterMin
	max := s.cfg.IntraJitterMax
	if max < min {
		max = min
	}
	d := min
	if span := int64(max - min); span > 0 {
		d += time.Duration(spreadRandInt63n(span))
	}
	return sleepCtx(ctx, d)
}
