// travel.go 猫猫旅行巡检状态机：随旅行时点（travel_time，默认 09 点）对池内每个可用账号单趟推进一次。
// 无猫 → 同意协议 + 领养；有猫 → 按 travel/status 分派 派出 / 领奖 / 跳过。
package scheduler

import (
	"context"
	"log"
	"strconv"
	"time"

	"wp/internal/auth"
	"wp/internal/logfmt"
	"wp/internal/pool"
	"wp/internal/upstream"
)

const (
	// travelLocationID 派出地点固定 4（古镇客栈）：4 个地点收益/时长区间完全相同，无最优解。
	travelLocationID = 4

	// travelStateIdle 空闲可派出；travelStateTraveling 在途；travelStateArrived 到站可领奖。
	travelStateIdle      = "idle"
	travelStateTraveling = "traveling"
	travelStateArrived   = "arrived"
)

// TravelStatus 单账号手动旅行的最终结果。对外只区分「真的推进了一步」「按规则跳过」
// 「请求失败」，具体发生了什么由 Detail 给出一句可直接展示的中文说明。
type TravelStatus string

const (
	TravelAdopted  TravelStatus = "adopted"  // 已发起领养
	TravelDeparted TravelStatus = "departed" // 已派出
	TravelClaimed  TravelStatus = "claimed"  // 已领奖
	TravelSkipped  TravelStatus = "skipped"  // 未满足执行条件/今日进度已完成的正常跳过
	TravelFailed   TravelStatus = "fail"     // 上游请求失败或结果未知
)

// TravelOutcome 单账号同步旅行巡检的回执（与批量巡检共用 travelOne 状态机）。
type TravelOutcome struct {
	UID      string       `json:"uid"`
	Nickname string       `json:"nickname,omitempty"`
	Status   TravelStatus `json:"status"`
	Detail   string       `json:"detail,omitempty"`
	Reward   int64        `json:"reward,omitempty"`
}

// activityReportGap 同一账号内连续上报之间的间隔：5 连发模拟同一会话多轮对话，
// 秒发易触发风控，故 1.5s 一条。测试可置 0。
var activityReportGap = 1500 * time.Millisecond

// sleepCtx 可取消的等待：ctx 取消立即返回 false（优雅停机不必等 sleep 醒来），
// 等满返回 true。d<=0 立即放行（测试把延迟置 0 时不白等）。
// 替换 time.Sleep：账号间/账号内限速值不变，只换等待方式。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// cstZone 上游每日重置按自然日 00:00 CST（Asia/Shanghai）。中国无夏令时，固定 +8 即可，
// 不依赖容器 tzdata。
var cstZone = time.FixedZone("CST", 8*60*60)

// travelDay 返回 t 所属的上游自然日（CST），格式 2006-01-02。
func travelDay(t time.Time) string {
	return t.In(cstZone).Format("2006-01-02")
}

// RunTravelNow 立即对池内所有可用账号执行一趟旅行巡检（无 ctx 的外部入口：
// 测试与潜在的手动触发——cmd 侧从未接线，不存在 cmd/travel 入口，部署验证
// 场景由 RunActivityNow 覆盖）。内部走 runTravel，取背景 ctx（不可取消，
// 语义与引入前 time.Sleep 版一致）。
func (s *Scheduler) RunTravelNow() {
	s.runTravel(context.Background())
}

// TravelAccount 单账号同步旅行巡检：只推进弹窗对应的这个账号，返回本次真实结果。
//
// 与一键旅行共用 travelOne 状态机；并发保护精确到 UID（travelInFlight）而不是整把
// travelMu：整批巡检可能因账号间隔/摊开窗口持续很久，正在处理别的号时不应阻止本号。
// 只有「这个号正在被整批或另一个单号请求处理」才返回 ErrTravelBusy——此时它很可能
// 马上就会被领养/派出/领奖，提示稍后重试即可，绝不同时向同一账号发重复写请求。
// 账号间等待对单账号无意义；账号内的随机请求间隔、领养前置、防抖及「一次最多一步」
// 全部保持原语义。不满足参与条件的账号也同步返回 skipped + 原因，不发起上游调用。
func (s *Scheduler) TravelAccount(uid string) (TravelOutcome, error) {
	var zero TravelOutcome
	if s.cfg.Pool == nil {
		return zero, ErrAccountNotFound
	}
	st, ok := s.cfg.Pool.Status(uid)
	if !ok {
		return zero, ErrAccountNotFound
	}
	oc := TravelOutcome{UID: st.UID, Nickname: st.Nickname}
	skip := func(reason string) (TravelOutcome, error) {
		oc.Status, oc.Detail = TravelSkipped, reason
		return oc, nil
	}
	if st.Disabled {
		return skip("账号已禁用，未执行猫猫旅行")
	}
	if st.TokenInvalid {
		return skip("凭证失效，未执行猫猫旅行")
	}
	if s.cfg.Pool.RiskPaused(uid) {
		return skip("账号处于刷新风控暂停，未执行猫猫旅行")
	}
	a := s.cfg.Pool.AuthByUID(uid)
	if a == nil || a.RefreshTokenValue() == "" {
		return skip("没有可用凭证，未执行猫猫旅行")
	}
	if a.IsGlobal() {
		return skip("国际版账号不支持猫猫旅行，未执行")
	}
	// 门控通过后才占位：禁用/凭证失效等本来就不发请求，不该被当成「任务正在跑」。
	if !s.tryReserveTravel(uid) {
		return zero, ErrTravelBusy
	}
	defer s.releaseManualTravel(uid)
	oc, _ = s.travelOneState(context.Background(), a, false)
	return oc, nil
}

// tryReserveTravel 尝试占用某账号的旅行在途位；已被占用返回 false。
// 批量巡检和单账号入口都必须先拿到它，保证同一 UID 同时最多一个旅行状态机。
func (s *Scheduler) tryReserveTravel(uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.travelInFlight == nil {
		s.travelInFlight = make(map[string]bool)
	}
	if s.travelInFlight[uid] {
		return false
	}
	s.travelInFlight[uid] = true
	return true
}

func (s *Scheduler) releaseTravel(uid string) {
	s.mu.Lock()
	delete(s.travelInFlight, uid)
	s.mu.Unlock()
}

// releaseManualTravel 单账号手动旅行结束时释放占位，并记下完成序号。
// 删除占位与递增序号必须在同一临界区：整批巡检据此判断「本号刚被单号推进过」，
// 若分成两步会留下已释放但尚未记账的窗口，导致整批在同一轮里重复处理。
func (s *Scheduler) releaseManualTravel(uid string) {
	s.mu.Lock()
	delete(s.travelInFlight, uid)
	s.travelTouch++
	if s.travelTouchedAt == nil {
		s.travelTouchedAt = make(map[string]uint64)
	}
	s.travelTouchedAt[uid] = s.travelTouch
	s.mu.Unlock()
}

// travelBaseline 整批巡检启动时记下的单号完成基准序号。
func (s *Scheduler) travelBaseline() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.travelTouch
}

// tryReserveBatchTravel 整批巡检尝试处理某号：这个号正被单号占用，或在本次整批
// 启动之后已经被单号完整推进过，就跳过（交给单号的结果，不在同一轮重复请求）。
func (s *Scheduler) tryReserveBatchTravel(uid string, baseline uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.travelInFlight[uid] {
		return false
	}
	if s.travelTouchedAt[uid] > baseline {
		return false
	}
	if s.travelInFlight == nil {
		s.travelInFlight = make(map[string]bool)
	}
	s.travelInFlight[uid] = true
	return true
}

// runTravel 旅行巡检遍历，随 ctx 取消立即退出。
// 禁用账号跳过；401/查询失败只跳过该账号本轮（不强刷 token，交 22:00 keepalive）；
// 定时触发时整批用 spread_window 分桶摊开（spread.go）；手动触发按
// manual_account_delay 逐号间隔。
func (s *Scheduler) runTravel(ctx context.Context) {
	s.runTravelSubset(ctx, s.travelTargets(), false)
}

// travelTargets 筛出本次巡检真正要跑的账号（禁用 / 风控暂停 / 无凭证 / global 跳过）。
func (s *Scheduler) travelTargets() []*auth.Auth {
	targets := make([]*auth.Auth, 0, 8)
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled || st.TokenInvalid || s.cfg.Pool.RiskPaused(st.UID) {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			continue
		}
		if a.IsGlobal() {
			continue // D4 门控：global 无猫猫旅行体系，不发起任何上游调用
		}
		targets = append(targets, a)
	}
	return targets
}

// runTravelSubset 对**给定账号集合**做一趟巡检（启动补跑按本地快照挑出子集后复用）。
//
// catchUp=true 表示这是重启后的补跑：领奖成功后如果今天还没派出过，就顺手把当日
// 派出也补上（重启正好跨过「21:00 领奖」与「当日派出」两个步骤时，一趟巡检就能把
// 两步都追平，而不是干等到明天）。定时/手动链路保持 false——它们后面还有时点兜着，
// 不必在一次巡检里连做两个动作。
//
// travelMu 串行化整批巡检：同一时刻只允许一趟批量在跑。定时时点、手动「一键猫猫旅行」、
// 启动补跑三条入口可能在启动瞬间撞在一起（例如恰好在 09:30 重启），两趟并发
// 会对同一账号各查一次状态、然后各自 depart 一次（重复写操作）。撞车时后来的
// 那趟直接放弃——前一趟做的是同样的事，不会漏。
// 单账号手动旅行不再被这把整批锁挡住；同账号互斥由每个账号的 travelInFlight 负责。
func (s *Scheduler) runTravelSubset(ctx context.Context, targets []*auth.Auth, catchUp bool) {
	if !s.travelMu.TryLock() {
		log.Printf("travel: 已有一趟巡检在跑，本轮跳过（%d 个账号交给那一趟）", len(targets))
		return
	}
	defer s.travelMu.Unlock()
	// 基准必须在拿到整批锁之后取：此后单号完成的账号都晚于基准，本轮不再重复处理。
	batchBaseline := s.travelBaseline()

	pacer := s.newAccountPacer(ctx, taskTravel, len(targets))
	if pacer.Active() {
		log.Printf("travel spread: %d account(s) within %s", len(targets), pacer.Window().Round(time.Second))
	}
	for k, idx := range pacer.Order() {
		if !pacer.Wait(k) {
			return // 优雅停机：剩余账号下轮再巡
		}
		if _, keepGoing := s.travelOne(ctx, targets[idx], catchUp, batchBaseline); !keepGoing {
			return // ctx 取消：本号已打完在途请求，剩余账号下轮再巡
		}
	}
}

// travelOne 供整批巡检逐号调用：先占用该账号的在途位，再做状态机。
// 若这个号正由单账号请求处理，或本次整批启动后单号已经完整推进过这个号，就跳过它
// 继续后面的账号——对方已经/正在做同样的事，不重复查状态、领奖、领养或派出；也不写
// 猫猫快照，避免用旧快照覆盖单号刚写入的结果。baseline 是整批启动时的完成基准序号。
func (s *Scheduler) travelOne(ctx context.Context, a *auth.Auth, catchUp bool, baseline uint64) (TravelOutcome, bool) {
	if !s.tryReserveBatchTravel(a.UID, baseline) {
		log.Printf("travel %s: skip (该账号正在由单账号操作处理，或本轮已由单账号推进)", logfmt.Label(a.UID, a.Nickname))
		return TravelOutcome{UID: a.UID, Nickname: a.Nickname, Status: TravelSkipped, Detail: "该账号的猫猫旅行正在进行中"}, true
	}
	defer s.releaseTravel(a.UID)
	return s.travelOneState(ctx, a, catchUp)
}

// travelOneState 单账号单趟状态机：查有无猫 + 查状态 + 最多一个动作，不轮询不等待。
// 调用方必须已经通过 tryReserveTravel 占用本 UID 的 travelInFlight。
//
// 账号内的请求（buddy-info → [领养前置上报] → travel/status → 派出/领奖）之间隔一个
// 0.5~3s 的随机间隔（s.intraJitter）：同一账号同一秒连打多个请求本身就是机器特征。
// 第二个返回值 keepGoing=false 表示 ctx 取消，调用方应停止本轮遍历。第一个返回值是
// 本号实际推进/跳过/失败的结构化回执，供单账号手动入口同步展示。
//
// catchUp=true（启动补跑）时允许在领奖之后补一次当日派出，见 runTravelSubset。
//
// 顺带把"这次看到什么"记进池（pool.CatState）：账号页的猫猫列读这份快照，
// 不额外打上游（上游没有批量查猫接口）。记录失败不影响巡检本身。
func (s *Scheduler) travelOneState(ctx context.Context, a *auth.Auth, catchUp bool) (TravelOutcome, bool) {
	oc := TravelOutcome{UID: a.UID, Nickname: a.Nickname}
	failed := func(detail string, keepGoing bool) (TravelOutcome, bool) {
		oc.Status, oc.Detail = TravelFailed, detail
		return oc, keepGoing
	}
	buddy, err := s.cfg.Upstream.BuddyInfo(a)
	if err != nil {
		log.Printf("travel %s: buddy-info: %v", logfmt.Label(a.UID, a.Nickname), err)
		s.recordCat(a, pool.CatState{State: "error", Detail: "buddy-info 查询失败"})
		return failed("查询猫猫信息失败", true)
	}
	if buddy == nil {
		// 领养前置：上游 chat_5（5 次对话）必须先达成，否则 buddy/first 必然 400。
		// 「一键猫猫旅行」也是这条链路，所以这里自己把上报补上，不再依赖活跃上报排程
		// 恰好先跑过；当日已上报过 / 已有猫（已走过领养流程）都会自动跳过。
		ok, justSent := s.ensureActivityReported(ctx, a, "travel")
		if !ok {
			if ctx.Err() != nil {
				return failed("操作已取消", false) // 优雅停机：剩余账号下轮再巡
			}
			s.recordCat(a, pool.CatState{State: "none", Detail: "领养前置上报失败"})
			return failed("领养前置上报失败，未发起领养", true) // 上报没发满：本轮不领养（400 是必然结果，不必白打）
		}
		if !s.intraJitter(ctx) {
			return failed("操作已取消", false)
		}
		// justSent=true 说明门槛刚达成，属新状态，豁免 adoptTried 当日防抖。
		res, detail := s.travelAdopt(a, justSent)
		cat := pool.CatState{State: "none"}
		switch res {
		case adoptAccepted:
			oc.Status, oc.Detail = TravelAdopted, detail
			cat.Detail = "已发起领养"
		case adoptThreshold, adoptAlreadyTried:
			oc.Status, oc.Detail = TravelSkipped, detail
			cat.Detail = detail
		default:
			oc.Status, oc.Detail = TravelFailed, detail
			cat.Detail = "领养失败"
		}
		s.recordCat(a, cat)
		return oc, true
	}
	if !s.intraJitter(ctx) {
		return failed("操作已取消", false)
	}
	ts, err := s.cfg.Upstream.TravelStatus(a)
	if err != nil {
		log.Printf("travel %s: status: %v", logfmt.Label(a.UID, a.Nickname), err)
		s.recordCat(a, pool.CatState{State: "error", Buddy: buddy.Name, Detail: "travel/status 查询失败"})
		return failed("查询旅行状态失败", true)
	}
	if !s.intraJitter(ctx) {
		return failed("操作已取消", false)
	}
	cat := pool.CatState{
		State:             ts.State,
		Buddy:             buddy.Name,
		Reward:            ts.RewardCredit,
		DailyLimitReached: ts.DailyLimitReached,
	}
	switch ts.State {
	case travelStateArrived:
		reward, claimed := s.travelClaim(a, ts)
		if claimed {
			oc.Status, oc.Reward = TravelClaimed, reward
			// 领完奖猫就回到空闲：快照必须跟着变，否则列表会一直显示「可领 N」、
			// 悬停提示却写「已领奖」——语义自相矛盾（真实反馈）。
			cat.State = travelStateIdle
			cat.Reward = 0
			cat.Detail = "已领奖"
			if reward > 0 {
				cat.Detail = "已领奖 +" + strconv.FormatInt(reward, 10)
			}
			oc.Detail = cat.Detail
			// 启动补跑：本次重启可能正好跨过了「领奖」和「当日派出」两个步骤
			// （例如 21:00 的时点被升级吃掉，21:05 才起来）。领完奖猫已回到空闲，
			// 若今天还没派出过（daily_limit_reached 按自然日重置，昨天的行程到这里是
			// false），就顺手把今日派出也补上——一趟巡检把两步都追平，不用干等到明天。
			// 定时/手动链路不做这件事（catchUp=false）：后面还有时点兜着，且一次
			// 巡检连做两个动作会改变既有的节奏语义。
			if catchUp && !ts.DailyLimitReached {
				if !s.intraJitter(ctx) {
					s.recordCat(a, cat)
					return oc, false // ctx 取消：本号已领奖，派出留给下轮
				}
				if s.travelDepart(a, ts) {
					cat.State = travelStateTraveling
					cat.DailyLimitReached = true
					cat.Detail += "，已补派出"
					oc.Detail = cat.Detail
				}
			}
		} else {
			// 领奖没完成：保持 arrived，界面继续显示「可领 N」，但说明原因。
			cat.Detail = "领奖未完成"
			oc.Status, oc.Detail = TravelFailed, cat.Detail
		}
	case travelStateIdle:
		if ts.DailyLimitReached {
			cat.Detail = "今日已派出"
			oc.Status, oc.Detail = TravelSkipped, cat.Detail
		} else if s.travelDepart(a, ts) {
			// 派出成功后猫就在路上：快照必须跟着变成 traveling，
			// 否则账号页会一直显示「待派出」，与实际状态不符。
			cat.State = travelStateTraveling
			cat.DailyLimitReached = true
			cat.Detail = "已派出"
			oc.Status, oc.Detail = TravelDeparted, cat.Detail
		} else {
			cat.Detail = "派出失败"
			oc.Status, oc.Detail = TravelFailed, cat.Detail
		}
	case travelStateTraveling:
		log.Printf("travel %s: skip (traveling record=%d)", logfmt.Label(a.UID, a.Nickname), ts.RecordID)
		cat.Detail = "旅行中"
		oc.Status, oc.Detail = TravelSkipped, "旅行中，尚未到站"
	default:
		log.Printf("travel %s: skip (unknown state %q)", logfmt.Label(a.UID, a.Nickname), ts.State)
		// 未知状态统一落到 error，界面显示「查询失败」+ 原始状态说明；
		// 不要把上游的原始字符串直接透到徽章上（会显示英文状态码）。
		cat.State = "error"
		cat.Detail = "未知状态 " + ts.State
		oc.Status, oc.Detail = TravelFailed, cat.Detail
	}
	s.recordCat(a, cat)
	return oc, true
}

// recordCat 把本号这次巡检看到的猫猫状态记进池（只读展示用，不做任何判定）。
func (s *Scheduler) recordCat(a *auth.Auth, cat pool.CatState) {
	if s.cfg.Pool == nil || a == nil {
		return
	}
	cat.UpdatedAt = time.Now()
	s.cfg.Pool.SetCat(a.UID, cat)
}

// travelDepart 空闲且未达当日上限时派出（每日 1 次，自然日 00:00 CST 重置）。
// 返回是否真的派出成功（调用方据此把快照改成 traveling）。
func (s *Scheduler) travelDepart(a *auth.Auth, ts *upstream.TravelState) bool {
	if ts.DailyLimitReached {
		log.Printf("travel %s: skip (daily limit reached)", logfmt.Label(a.UID, a.Nickname))
		return false
	}
	if err := s.cfg.Upstream.TravelDepart(a, travelLocationID); err != nil {
		log.Printf("travel %s: depart: %v", logfmt.Label(a.UID, a.Nickname), err)
		return false
	}
	log.Printf("travel %s: depart ok location=%d", logfmt.Label(a.UID, a.Nickname), travelLocationID)
	return true
}

// travelClaim 到站领奖（必须带 record_id）。返回实际到账积分与是否成功。
func (s *Scheduler) travelClaim(a *auth.Auth, ts *upstream.TravelState) (int64, bool) {
	if ts.RecordID == 0 {
		log.Printf("travel %s: claim skipped (arrived but no record_id)", logfmt.Label(a.UID, a.Nickname))
		return 0, false
	}
	reward, err := s.cfg.Upstream.TravelClaim(a, ts.RecordID)
	if err != nil {
		log.Printf("travel %s: claim record=%d: %v", logfmt.Label(a.UID, a.Nickname), ts.RecordID, err)
		return 0, false
	}
	log.Printf("travel %s: claim ok record=%d reward=%d", logfmt.Label(a.UID, a.Nickname), ts.RecordID, reward)
	return reward, true
}

// adoptResult 内部领养结果：区分真的发起成功、门槛未达/当日已试的正常跳过、
// 以及协议/领养接口的请求失败，供单账号回执说清「为什么没推进」。
type adoptResult int

const (
	adoptFailed adoptResult = iota
	adoptAccepted
	adoptThreshold
	adoptAlreadyTried
)

// travelAdopt 旅行巡检时领养。force=true 时豁免 adoptTriedToday 当日防抖
// （本趟刚把 chat_5 前置上报补满，属"门槛刚达成"的新状态）。
func (s *Scheduler) travelAdopt(a *auth.Auth, force bool) (adoptResult, string) {
	return s.adoptBuddy(a, force)
}

// travelAdoptForce 活跃上报补满对话量后领养：豁免 adoptTriedToday 当日防抖。
// 背景：旅行排程 09 点已领养且因对话量未达 skip，10 点活跃上报 5 连发把
// 对话量补满——此时是「门槛刚达成」的新状态，不算对上游重试轰炸，放行重试。
// 有猫账号 BuddyInfo 非空时直接跳过（不重复领养）。
func (s *Scheduler) travelAdoptForce(a *auth.Auth) {
	if a.IsGlobal() {
		return // D4 门控：国际版任务中心没有 first_buddy / chat_5，不发起领养调用
	}
	buddy, err := s.cfg.Upstream.BuddyInfo(a)
	if err != nil {
		log.Printf("activity %s: buddy-info: %v", logfmt.Label(a.UID, a.Nickname), err)
		return
	}
	if buddy != nil {
		return // 已有猫，无需领养
	}
	s.adoptBuddy(a, true) // force=true 豁免当日防抖
}

// adoptBuddy 无猫时领养：先同意协议（幂等）再 buddy/first。
// conversation 门槛未达标（HTTP 400 first_buddy task not completed yet）属预期行为，
// 记一次当日已试后静默跳过，不再重试。force=true 时豁免当日防抖（活跃上报补满对话量后重试）。
func (s *Scheduler) adoptBuddy(a *auth.Auth, force bool) (adoptResult, string) {
	if !force && s.adoptTriedToday(a.UID) {
		return adoptAlreadyTried, "今日已尝试领养，本次未重复请求"
	}
	if err := s.cfg.Upstream.BuddyAgreement(a); err != nil {
		log.Printf("travel %s: agreement: %v", logfmt.Label(a.UID, a.Nickname), err)
		return adoptFailed, "同意领养协议失败，未发起领养"
	}
	err := s.cfg.Upstream.BuddyFirst(a)
	switch {
	case err == nil:
		log.Printf("travel %s: adopt ok (+300 credits)", logfmt.Label(a.UID, a.Nickname))
		return adoptAccepted, "已发起领养"
	case upstream.IsBuddyTaskIncomplete(err):
		s.markAdoptTried(a.UID)
		log.Printf("travel %s: adopt skipped (conversation threshold not reached, retry tomorrow)", logfmt.Label(a.UID, a.Nickname))
		return adoptThreshold, "领养门槛未达（需先完成 5 次对话）"
	default:
		log.Printf("travel %s: adopt: %v", logfmt.Label(a.UID, a.Nickname), err)
		return adoptFailed, "发起领养失败"
	}
}

// adoptTriedToday 该账号当日是否已判定领养门槛未达。
func (s *Scheduler) adoptTriedToday(uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.adoptTried[uid] == travelDay(time.Now())
}

// markAdoptTried 记录该账号当日已尝试领养且未过门槛。
func (s *Scheduler) markAdoptTried(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.adoptTried[uid] = travelDay(time.Now())
}
