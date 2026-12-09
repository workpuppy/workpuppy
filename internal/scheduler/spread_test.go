package scheduler

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"wp/internal/auth"
	"wp/internal/pool"
)

// withScheduled 模拟定时触发的 ctx（dispatch 会给它塞 scheduledAccountKey）。
func withScheduled(ctx context.Context) context.Context {
	return context.WithValue(ctx, scheduledAccountKey{}, true)
}

// 窗口解析优先级：环境变量（临时覆盖）> 设置项；环境变量写 0/off 表示临时关闭；
// 环境变量写坏则回落设置项（不能因为一个临时开关写错就让任务停摆）。
func TestSpreadWindowResolution(t *testing.T) {
	s := New(Config{SpreadWindow: 10 * time.Minute})

	os.Unsetenv("WP_TASK_SPREAD")
	if got := s.spreadWindow(); got != 10*time.Minute {
		t.Fatalf("未设环境变量时应取设置项 10m，实际 %v", got)
	}

	t.Setenv("WP_TASK_SPREAD", "3m")
	if got := s.spreadWindow(); got != 3*time.Minute {
		t.Fatalf("环境变量应覆盖设置项，实际 %v", got)
	}

	for _, off := range []string{"0", "off", "OFF", "false"} {
		t.Setenv("WP_TASK_SPREAD", off)
		if got := s.spreadWindow(); got != 0 {
			t.Fatalf("环境变量 %q 应关闭摊开，实际 %v", off, got)
		}
	}

	t.Setenv("WP_TASK_SPREAD", "not-a-duration")
	if got := s.spreadWindow(); got != 10*time.Minute {
		t.Fatalf("环境变量非法应回落设置项，实际 %v", got)
	}

	// 设置项为 0（未配置/显式关闭）时就是关闭。
	os.Unsetenv("WP_TASK_SPREAD")
	if got := New(Config{}).spreadWindow(); got != 0 {
		t.Fatalf("设置项为空应视为关闭，实际 %v", got)
	}
}

// 核心语义：**分桶随机**——把窗口切成 n 个等宽桶，第 i 个（按偏移升序）必落在第 i 个桶里。
// 这样既保证整段窗口被均匀覆盖（不扎堆、不长空档），又保留桶内的随机间隔（不是等距直线）。
func TestPacerStratifiedWithinWindow(t *testing.T) {
	const window = 12 * time.Minute
	const n = 12
	s := New(Config{SpreadWindow: window})
	ctx := withScheduled(context.Background())

	// 固定墙钟：偏移可以精确断言（不依赖调用前后几微秒的抖动）。
	base := time.Date(2026, 9, 11, 9, 30, 0, 0, cstZone)
	fixedNow(t, base)

	p := s.newAccountPacer(ctx, taskCheckin, n)
	if !p.Active() {
		t.Fatal("定时 + 窗口>0 时应处于摊开模式")
	}
	if p.Window() != window {
		t.Fatalf("窗口 = %v，want %v", p.Window(), window)
	}
	if len(p.at) != n || len(p.Order()) != n {
		t.Fatalf("计划长度 = %d/%d，want %d", len(p.at), len(p.Order()), n)
	}

	step := window / time.Duration(n)
	for i, at := range p.at {
		off := at.Sub(base)
		if i > 0 && at.Before(p.at[i-1]) {
			t.Fatalf("执行时刻必须升序（第 %d 个 %v 早于前一个 %v）", i, at, p.at[i-1])
		}
		// 分桶性质：第 i 个偏移 ∈ [i*step, (i+1)*step)。
		if off < time.Duration(i)*step || off >= time.Duration(i+1)*step {
			t.Fatalf("第 %d 个偏移 %v 不在桶 [%v,%v) 内", i, off, time.Duration(i)*step, time.Duration(i+1)*step)
		}
	}
}

// fixedDraw 返回一个**遵守 [0,n) 契约**的确定性随机源：同一个种子值映射到各次抽签。
// 注入时不能直接返回超界常量——洗牌（Fisher–Yates）同样走这个源，越界会导致下标 panic。
func fixedDraw(v int64) func(int64) int64 {
	return func(n int64) int64 {
		if n <= 1 {
			return 0
		}
		return v % n
	}
}

// 桶内随机必须真的用满桶：把随机源钉到 0 与 step-1，偏移应正好落在每个桶的两端。
func TestPacerBucketsUseInjectedRandom(t *testing.T) {
	const window = 10 * time.Second
	const n = 5
	base := time.Date(2026, 9, 11, 9, 30, 0, 0, cstZone)
	fixedNow(t, base)
	step := window / time.Duration(n)

	old := spreadRandInt63n
	t.Cleanup(func() { spreadRandInt63n = old })

	for _, tc := range []struct {
		name string
		draw int64
		want time.Duration // 第 i 个桶的期望偏移 = i*step + want（洗牌不影响升序后的取值集合）
	}{
		{"桶起点", 0, 0},
		{"桶末端", int64(step) - 1, step - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spreadRandInt63n = fixedDraw(tc.draw)
			s := New(Config{SpreadWindow: window})
			p := s.newAccountPacer(withScheduled(context.Background()), taskCheckin, n)
			if !p.Active() {
				t.Fatal("应处于摊开模式")
			}
			for i, at := range p.at {
				want := time.Duration(i)*step + tc.want
				if got := at.Sub(base); got != want {
					t.Fatalf("第 %d 个偏移 = %v want %v", i, got, want)
				}
			}
		})
	}
}

// 顺序必须是 0..n-1 的排列（每个账号恰好执行一次）。
func TestPacerOrderIsPermutation(t *testing.T) {
	const n = 9
	s := New(Config{SpreadWindow: 10 * time.Minute})
	p := s.newAccountPacer(withScheduled(context.Background()), taskTravel, n)

	seen := make(map[int]bool, n)
	for _, idx := range p.Order() {
		if idx < 0 || idx >= n {
			t.Fatalf("下标越界：%d", idx)
		}
		if seen[idx] {
			t.Fatalf("下标 %d 重复", idx)
		}
		seen[idx] = true
	}
	if len(seen) != n {
		t.Fatalf("只覆盖 %d/%d 个账号", len(seen), n)
	}
}

// 非摊开模式的两种语义：
//   - 定时（窗口=0 或单账号）→ 立即执行，账号之间不加人为等待；
//   - 手动 → 第 0 个立即执行，其余按 manual_account_delay 间隔（含可选抖动）。
func TestPacerNonActiveSemantics(t *testing.T) {
	old := manualAccountDelay
	manualAccountDelay = 40 * time.Millisecond
	t.Cleanup(func() { manualAccountDelay = old })

	// 定时 + 窗口关闭：立即执行。
	scheduled := New(Config{SpreadWindow: 0})
	p := scheduled.newAccountPacer(withScheduled(context.Background()), taskCheckin, 3)
	if p.Active() {
		t.Fatal("定时 + 窗口=0 不应进入摊开模式")
	}
	for i, idx := range p.Order() {
		if idx != i {
			t.Fatalf("非摊开模式应保持原顺序：order[%d]=%d", i, idx)
		}
	}
	start := time.Now()
	if !p.Wait(0) || !p.Wait(1) || !p.Wait(2) {
		t.Fatal("定时未摊开时应立即放行全部账号")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("定时未摊开却等待了 %v", elapsed)
	}

	// 定时 + 单账号：立即。
	p1 := New(Config{SpreadWindow: time.Minute}).newAccountPacer(withScheduled(context.Background()), taskCheckin, 1)
	if p1.Active() {
		t.Fatal("单账号无需摊开")
	}

	// 手动：第一个立即，第二个等基线间隔。
	manual := New(Config{}).newAccountPacer(context.Background(), taskCheckin, 2)
	if manual.Active() {
		t.Fatal("手动触发不应摊开")
	}
	start = time.Now()
	if !manual.Wait(0) {
		t.Fatal("第 0 个应立即放行")
	}
	if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
		t.Fatalf("手动第 0 个不应等待（等了 %v）", elapsed)
	}
	start = time.Now()
	if !manual.Wait(1) {
		t.Fatal("手动第 1 个应等完基线后放行")
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("手动第 1 个应立即等待基线间隔（等了 %v）", elapsed)
	}
}

// 窗口比账号数还细（step=0）时退化为立即执行，不应 panic 或产生负延迟。
func TestPacerDegeneratesWhenWindowSmallerThanAccounts(t *testing.T) {
	s := New(Config{SpreadWindow: 2 * time.Nanosecond})
	p := s.newAccountPacer(withScheduled(context.Background()), taskCheckin, 5)
	if p.Active() {
		t.Fatal("窗口细于账号数时应退化为立即执行")
	}
	if !p.Wait(4) {
		t.Fatal("退化模式应立即放行")
	}
}

// ctx 取消时 Wait 必须立刻返回 false（优雅停机不能挂在随机等待上）。
func TestPacerWaitHonoursCancel(t *testing.T) {
	s := New(Config{SpreadWindow: 10 * time.Minute})

	ctx, cancel := context.WithCancel(withScheduled(context.Background()))
	cancel()
	p := s.newAccountPacer(ctx, taskCheckin, 3)
	start := time.Now()
	if p.Wait(0) {
		t.Fatal("取消后 Wait 应返回 false")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("取消后不应等待（等了 %v）", elapsed)
	}
}

// 端到端：定时签到在摊开模式下——所有账号都跑到、总耗时落在窗口量级。
func TestScheduledCheckinSpreads(t *testing.T) {
	s, p := newCheckinS(t, &checkinStub{checkinBody: `{"code":0,"data":{}}`, resourceRemain: 100})
	s.cfg.SpreadWindow = 200 * time.Millisecond
	for _, uid := range []string{"u2", "u3", "u4"} {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	}

	start := time.Now()
	out, err := s.checkinAll(withScheduled(context.Background()))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("checkinAll: %v", err)
	}
	if len(out) != 4 {
		t.Fatalf("应有 4 个结果，实际 %d", len(out))
	}
	if elapsed < 20*time.Millisecond {
		t.Fatalf("整批在 %v 内跑完——看起来没有摊开", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("整批耗时 %v，远超窗口 200ms", elapsed)
	}
}

// 端到端：脚本类任务在摊开模式下按**单账号**逐个起子进程（而不是一次 ALL）。
func TestScheduledScriptTaskRunsPerAccount(t *testing.T) {
	installTaskBins(t, TaskBinSchool)
	p := pool.New("")
	t.Cleanup(p.Close)
	for _, uid := range []string{"s1", "s2", "s3"} {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	}
	s := New(Config{Pool: p, SpreadWindow: 60 * time.Millisecond})

	var mu sync.Mutex
	var calls [][]string
	orig := newScriptCmd
	newScriptCmd = func(name string, args ...string) scriptRunner {
		mu.Lock()
		calls = append(calls, append([]string{name}, args...))
		mu.Unlock()
		return &fakeScriptExec{}
	}
	t.Cleanup(func() { newScriptCmd = orig })

	s.runSchool(withScheduled(context.Background()))

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("应逐账号起 3 个子进程，实际 %d：%v", len(calls), calls)
	}
	seen := map[string]bool{}
	for _, c := range calls {
		if len(c) < 3 {
			t.Fatalf("参数过短：%v", c)
		}
		if !strings.HasSuffix(c[0], TaskBinSchool) {
			t.Errorf("应执行 %s，实际 %s", TaskBinSchool, c[0])
		}
		if c[1] == "ALL" {
			t.Errorf("摊开模式不应再用 ALL 一次跑完：%v", c)
		}
		seen[c[1]] = true
	}
	for _, uid := range []string{"s1", "s2", "s3"} {
		if !seen[uid] {
			t.Errorf("账号 %s 未被调度（seen=%v）", uid, seen)
		}
	}
}

// 同一账号内的连续请求之间要有随机间隔：单号签到时是「签到 → 查余额」两次背靠背
// 调用，把区间设为 30ms~30ms（固定 30ms）后总耗时应 ≥ 55ms。
// 区间来自 config.json 的 schedule.intra_request_jitter_min/max，这里直接设 Config。
func TestIntraAccountJitterApplied(t *testing.T) {
	s, _ := newCheckinS(t, &checkinStub{checkinBody: `{"code":0,"data":{}}`, resourceRemain: 100})
	s.cfg.IntraJitterMin = 30 * time.Millisecond
	s.cfg.IntraJitterMax = 30 * time.Millisecond
	start := time.Now()
	if _, err := s.CheckinAll(); err != nil { // 手动触发：不摊开，只有账号内抖动
		t.Fatalf("CheckinAll: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 55*time.Millisecond {
		t.Fatalf("单号签到耗时 %v：账号内两次请求之间没有加抖动", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("单号签到耗时 %v，抖动没有上限约束？", elapsed)
	}
}
