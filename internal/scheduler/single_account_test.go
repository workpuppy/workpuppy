package scheduler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wp/internal/auth"
	"wp/internal/pool"
	"wp/internal/upstream"
)

// TestCheckinAccountScopesToOne 单账号签到复用范围过滤版完整链路：
// 只请求并只改动指定 UID；同日重复点击直接 already；未知账号/撞上在跑任务分别报错。
func TestCheckinAccountScopesToOne(t *testing.T) {
	var u1Calls, u2Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			switch r.Header.Get("X-User-Id") {
			case "u1":
				u1Calls.Add(1)
			case "u2":
				u2Calls.Add(1)
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":500,"CycleCapacityUsed":0}]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p := pool.New("")
	defer p.Close()
	for _, uid := range []string{"u1", "u2"} {
		p.Add(&auth.Auth{UID: uid, AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	}
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})

	out, err := s.CheckinAccount("u2")
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if out.UID != "u2" || out.Status != CheckinOK || out.Credits == nil || *out.Credits != 500 {
		t.Fatalf("out=%+v want u2 ok credits=500", out)
	}
	if u2Calls.Load() != 1 || u1Calls.Load() != 0 {
		t.Errorf("daily-checkin calls u1=%d u2=%d want 0/1", u1Calls.Load(), u2Calls.Load())
	}
	if st, _ := p.Status("u1"); st.Credits != 0 {
		t.Errorf("u1 credits=%d want 0（不应被单号签到改动）", st.Credits)
	}
	if done, _ := p.CheckedInToday("u1", time.Now()); done {
		t.Error("u1 不应被记成今日已签")
	}
	if done, status := p.CheckedInToday("u2", time.Now()); !done || status != "ok" {
		t.Errorf("u2 checkedin=%v status=%q want true/ok", done, status)
	}

	// 同日再点只读本地状态：already，不重复打上游。
	out, err = s.CheckinAccount("u2")
	if err != nil {
		t.Fatalf("second err=%v", err)
	}
	if out.Status != CheckinAlready || !strings.Contains(out.Detail, "checked_in_today") {
		t.Errorf("second out=%+v want already/checked_in_today", out)
	}
	if u2Calls.Load() != 1 {
		t.Errorf("already 后不应再打 daily-checkin，calls=%d", u2Calls.Load())
	}

	if _, err := s.CheckinAccount("missing"); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("missing err=%v want ErrAccountNotFound", err)
	}
	s.checkinMu.Lock()
	_, err = s.CheckinAccount("u1")
	s.checkinMu.Unlock()
	if !errors.Is(err, ErrBusy) {
		t.Errorf("busy err=%v want ErrBusy", err)
	}
	if u1Calls.Load() != 0 {
		t.Errorf("撞上在跑任务时不应发请求，u1 calls=%d", u1Calls.Load())
	}
}

// TestTravelAccountOutcomes 单账号旅行同步返回真实推进的那一步或跳过/失败原因。
func TestTravelAccountOutcomes(t *testing.T) {
	const buddy = `{"id":7,"name":"档案喵"}`
	cases := []struct {
		name       string
		buddy      string
		state      string
		firstState int
		want       TravelStatus
		wantDetail string
		wantReward int64
	}{
		{name: "无猫-领养成功", buddy: "null", want: TravelAdopted, wantDetail: "已发起领养"},
		{name: "无猫-门槛未达", buddy: "null", firstState: 400, want: TravelSkipped, wantDetail: "领养门槛未达"},
		{name: "到站-领奖", buddy: buddy, state: `{"state":"arrived","record_id":42,"reward_credit":9}`, want: TravelClaimed, wantDetail: "已领奖 +9", wantReward: 9},
		{name: "空闲-派出", buddy: buddy, state: `{"state":"idle","daily_limit_reached":false}`, want: TravelDeparted, wantDetail: "已派出"},
		{name: "空闲-今日已派出", buddy: buddy, state: `{"state":"idle","daily_limit_reached":true}`, want: TravelSkipped, wantDetail: "今日已派出"},
		{name: "旅行中-未到站", buddy: buddy, state: `{"state":"traveling","record_id":42}`, want: TravelSkipped, wantDetail: "旅行中"},
		{name: "未知状态", buddy: buddy, state: `{"state":"teleporting"}`, want: TravelFailed, wantDetail: "未知状态"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fastTravel(t)
			stub := &travelStub{buddy: tc.buddy, state: tc.state, firstStatus: tc.firstState}
			srv := stub.server()
			defer srv.Close()
			s, _ := newTravelScheduler(t, srv, "u1")

			out, err := s.TravelAccount("u1")
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if out.UID != "u1" || out.Status != tc.want || !strings.Contains(out.Detail, tc.wantDetail) || out.Reward != tc.wantReward {
				t.Fatalf("out=%+v want status=%s detail含%q reward=%d", out, tc.want, tc.wantDetail, tc.wantReward)
			}
			// 每次最多推进一步：领奖成功后不会在同一趟里再派出。
			if tc.want == TravelClaimed && stub.departCalls.Load() != 0 {
				t.Errorf("单次应只领奖一步，depart calls=%d want 0", stub.departCalls.Load())
			}
		})
	}
}

// TestTravelAccountScopesOneAndReportsFailure 单账号只请求该号；整批锁被别的号占着
// 不应连坐（仍可处理本号）；只有本号自己已有在跑旅行才回 ErrTravelBusy；上游失败
// 同步返回 fail 原因。
func TestTravelAccountScopesOneAndReportsFailure(t *testing.T) {
	fastTravel(t)
	stub := &travelStub{
		buddy: `{"id":7,"name":"档案喵"}`,
		state: `{"state":"idle","daily_limit_reached":false}`,
	}
	srv := stub.server()
	defer srv.Close()
	s, p := newTravelScheduler(t, srv, "u1", "u2")

	out, err := s.TravelAccount("u2")
	if err != nil || out.Status != TravelDeparted {
		t.Fatalf("u2 out=%+v err=%v want departed", out, err)
	}
	if stub.infoCalls.Load() != 1 || stub.departCalls.Load() != 1 {
		t.Errorf("info=%d depart=%d want 1/1（只请求 u2）", stub.infoCalls.Load(), stub.departCalls.Load())
	}
	if _, ok := p.CatOf("u1"); ok {
		t.Error("u1 不应被巡检或写入猫猫快照")
	}
	if _, err := s.TravelAccount("missing"); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("missing err=%v want ErrAccountNotFound", err)
	}
	// 回归：整批巡检（一键/定时/启动补跑）持有 travelMu，可能正忙于别的账号很久；
	// 本号没有被占位时，单账号按钮必须照常工作，不能误报「任务正在执行」。
	s.travelMu.Lock()
	out, err = s.TravelAccount("u1")
	s.travelMu.Unlock()
	if err != nil || out.Status != TravelDeparted {
		t.Fatalf("整批锁持有但本号空闲时应照常推进: out=%+v err=%v", out, err)
	}
	if stub.infoCalls.Load() != 2 || stub.departCalls.Load() != 2 {
		t.Errorf("u1 应独立完成一次巡检，info=%d depart=%d want 2/2", stub.infoCalls.Load(), stub.departCalls.Load())
	}
	if cat, ok := p.CatOf("u1"); !ok || cat.State != "traveling" {
		t.Errorf("u1 snapshot=%+v ok=%v want traveling", cat, ok)
	}

	// 只有这个 UID 自己正被另一条旅行状态机处理时才忙，且不得再打上游。
	if !s.tryReserveTravel("u1") {
		t.Fatal("u1 应能被测试占位")
	}
	_, err = s.TravelAccount("u1")
	s.releaseTravel("u1")
	if !errors.Is(err, ErrTravelBusy) {
		t.Errorf("busy err=%v want ErrTravelBusy", err)
	}
	if stub.infoCalls.Load() != 2 {
		t.Errorf("本号忙碌时不应发请求，info=%d want 2", stub.infoCalls.Load())
	}

	// 上游查询直接失败：回执 status=fail，snapshot 仍写 error 供列表展示。
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer bad.Close()
	s2, p2 := newTravelScheduler(t, bad, "u1")
	out, err = s2.TravelAccount("u1")
	if err != nil || out.Status != TravelFailed || !strings.Contains(out.Detail, "查询猫猫信息失败") {
		t.Errorf("upstream down out=%+v err=%v want fail/查询猫猫信息失败", out, err)
	}
	if cat, ok := p2.CatOf("u1"); !ok || cat.State != "error" {
		t.Errorf("cat=%+v ok=%v want error snapshot", cat, ok)
	}
}

// TestBatchTravelSkipsAccountInFlight 单账号正在处理 u1 时，整批巡检仍可继续处理 u2，
// 但必须跳过 u1：同账号不重复查状态/领养/派出，也不覆盖单号正在写的结果；单号结束后
// 占位释放，后续批次可正常接管。
func TestBatchTravelSkipsAccountInFlight(t *testing.T) {
	fastTravel(t)
	stub := &travelStub{
		buddy: `{"id":7,"name":"档案喵"}`,
		state: `{"state":"idle","daily_limit_reached":false}`,
	}
	srv := stub.server()
	defer srv.Close()
	s, p := newTravelScheduler(t, srv, "u1", "u2")
	if !s.tryReserveTravel("u1") {
		t.Fatal("u1 应能被测试占位（模拟单账号状态机正在跑）")
	}

	s.RunTravelNow()

	if stub.infoCalls.Load() != 1 || stub.departCalls.Load() != 1 {
		t.Errorf("整批应跳过占位中的 u1、只处理 u2：info=%d depart=%d want 1/1", stub.infoCalls.Load(), stub.departCalls.Load())
	}
	if _, ok := p.CatOf("u1"); ok {
		t.Error("整批跳过 u1 时不应覆盖其猫猫快照")
	}
	if cat, ok := p.CatOf("u2"); !ok || cat.State != "traveling" || cat.Detail != "已派出" {
		t.Errorf("u2 应照常派出: cat=%+v ok=%v", cat, ok)
	}

	s.releaseTravel("u1")
	s.RunTravelNow()
	if stub.infoCalls.Load() != 3 {
		t.Errorf("占位释放后整批应重新覆盖 u1 与 u2：info=%d want 3", stub.infoCalls.Load())
	}
	if cat, ok := p.CatOf("u1"); !ok || cat.State != "traveling" {
		t.Errorf("释放后 u1 应被正常处理: cat=%+v ok=%v", cat, ok)
	}
}

// TestTravelAccountRunsWhileBatchBusyOnOtherAccount 复现用户现场：整批巡检（一键/
// 定时/启动补跑）正卡在账号 A 的慢请求上，整批锁一直持有；此时账号 B 仍未领养。
// 单账号按钮必须能立刻独立推进 B，而不是被 A 拖住报「任务正在执行」；同时整批
// 本轮稍后轮到 B 时必须跳过，不能把 B 再处理一遍。
func TestTravelAccountRunsWhileBatchBusyOnOtherAccount(t *testing.T) {
	fastTravel(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	var u1Info, u2Info, u2Depart atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-User-Id")
		switch r.URL.Path {
		case "/activity/growth/buddy/info":
			if uid == "u1" {
				u1Info.Add(1)
				startOnce.Do(func() { close(started) })
				<-release
			} else if uid == "u2" {
				u2Info.Add(1)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"buddy":{"id":7,"name":"档案喵"}}}`))
		case "/activity/growth/buddy/travel/status":
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"idle","daily_limit_reached":false}}`))
		case "/activity/growth/buddy/travel/depart":
			if uid == "u2" {
				u2Depart.Add(1)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s, p := newTravelScheduler(t, srv, "u1", "u2")

	batchDone := make(chan struct{})
	go func() {
		s.RunTravelNow()
		close(batchDone)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("整批巡检未进入 u1 的请求")
	}
	// 此刻 travelMu 由整批持有，u1 被整批占位且在等待上游响应。

	out, err := s.TravelAccount("u2")
	if err != nil || out.Status != TravelDeparted || out.Detail != "已派出" {
		t.Fatalf("整批忙于 u1 时，未领养的 u2 应能单号独立派出: out=%+v err=%v", out, err)
	}
	if u2Info.Load() != 1 || u2Depart.Load() != 1 {
		t.Errorf("u2 应由单号各请求一次：info=%d depart=%d want 1/1", u2Info.Load(), u2Depart.Load())
	}
	if cat, ok := p.CatOf("u2"); !ok || cat.State != "traveling" {
		t.Errorf("u2 应已有 traveling 快照: cat=%+v ok=%v", cat, ok)
	}

	// 正在处理的那个号（u1）才应该收到真实的忙碌提示；它当时仍然未领养（尚无快照）。
	if _, ok := p.CatOf("u1"); ok {
		t.Fatal("测试前提：u1 尚在请求中，不应已有猫猫快照")
	}
	if _, err := s.TravelAccount("u1"); !errors.Is(err, ErrTravelBusy) {
		t.Errorf("u1 正被整批处理时应返回 ErrTravelBusy，实际 %v", err)
	}
	if u1Info.Load() != 1 {
		t.Errorf("忙碌的 u1 不应再被单号重复请求，info=%d want 1", u1Info.Load())
	}

	unblock()
	select {
	case <-batchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("释放上游后整批巡检未结束")
	}
	if u1Info.Load() != 1 {
		t.Errorf("u1 整批只应查一次，info=%d want 1", u1Info.Load())
	}
	if cat, ok := p.CatOf("u1"); !ok || cat.State != "traveling" {
		t.Errorf("整批应继续完成 u1 的派出: cat=%+v ok=%v", cat, ok)
	}
	if u2Info.Load() != 1 || u2Depart.Load() != 1 {
		t.Errorf("整批稍后轮到 u2 时必须跳过已由单号推进的账号: info=%d depart=%d want 1/1", u2Info.Load(), u2Depart.Load())
	}
}

// TestTravelAccountSkipsIneligible 禁用/凭证失效/刷新风控暂停/无凭证/global
// 都保持一键旅行的门控：零上游请求，同步返回 skipped + 原因。
func TestTravelAccountSkipsIneligible(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*pool.Pool, *Scheduler)
		auth  *auth.Auth
		want  string
	}{
		{name: "禁用", setup: func(p *pool.Pool, _ *Scheduler) { p.Disable("u1", "test") }, want: "账号已禁用"},
		{name: "凭证失效", setup: func(p *pool.Pool, _ *Scheduler) { p.MarkTokenInvalid("u1", "401") }, want: "凭证失效"},
		{name: "刷新风控暂停", setup: func(p *pool.Pool, _ *Scheduler) { p.PauseRefreshRateLimited("u1", time.Minute) }, want: "风控暂停"},
		{name: "无凭证", auth: &auth.Auth{UID: "u1", AccessToken: "at"}, want: "没有可用凭证"},
		{name: "global", auth: &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"}, want: "国际版"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fastTravel(t)
			stub := &travelStub{buddy: `{"id":7,"name":"档案喵"}`, state: `{"state":"idle","daily_limit_reached":false}`}
			srv := stub.server()
			defer srv.Close()
			p := pool.New("")
			defer p.Close()
			a := tc.auth
			if a == nil {
				a = &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
			}
			p.Add(a)
			up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL, BillingBaseGlobal: srv.URL}
			s := New(Config{Pool: p, Upstream: up})
			if tc.setup != nil {
				tc.setup(p, s)
			}

			out, err := s.TravelAccount("u1")
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if out.Status != TravelSkipped || !strings.Contains(out.Detail, tc.want) {
				t.Errorf("out=%+v want skipped detail含%q", out, tc.want)
			}
			if stub.infoCalls.Load()+stub.statusCalls.Load()+stub.departCalls.Load()+stub.reportCalls.Load() != 0 {
				t.Error("不满足参与条件时不应发起任何上游调用")
			}
		})
	}
}
