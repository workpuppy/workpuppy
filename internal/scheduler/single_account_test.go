package scheduler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

// TestTravelAccountScopesOneAndReportsFailure 单账号只请求该号；上游失败不 panic，
// 同步返回 fail 原因；未知 UID 与撞上在跑巡检分别返回 ErrAccountNotFound / ErrTravelBusy。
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
	s.travelMu.Lock()
	_, err = s.TravelAccount("u1")
	s.travelMu.Unlock()
	if !errors.Is(err, ErrTravelBusy) {
		t.Errorf("busy err=%v want ErrTravelBusy", err)
	}
	if stub.infoCalls.Load() != 1 {
		t.Errorf("忙碌时不应发请求，info=%d want 1", stub.infoCalls.Load())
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
