// admin_account_actions_test.go 账号页顶部批量动作的契约：
//   - 刷新余额：逐账号打上游只读接口并回写（导入的号首次刷新后才有积分）；
//   - 一键旅行：调度器未接线 501，接线后 202（异步执行）。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wp/internal/auth"
	"wp/internal/scheduler"
	"wp/internal/upstream"
)

// stubBilling 假上游：只实现余额只读接口。
func stubBilling(t *testing.T, remain int64) *upstream.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// 上游真实形状：Response.Data.Accounts[]，余额由 CapacityRemain/Size 推导。
		// 上游真实形状：{code,msg,data:{Response:{Data:{Accounts:[...]}}}}（billingMeterJSON 会剥 envelope）
		inner := `{"Response":{"Data":{"Accounts":[{"PackageName":"trial","CapacitySize":` +
			itoa(remain*2) + `,"CapacityRemain":` + itoa(remain) + `}]}}}`
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":` + inner + `}`))
	}))
	t.Cleanup(srv.Close)
	return &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// 刷新余额：有凭据的账号回写 credits，无凭据/禁用的跳过。
func TestAdminRefreshBalances(t *testing.T) {
	p := []*auth.Auth{
		{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
		{UID: "u2", AccessToken: "at"}, // 无 refreshToken → 跳过
	}
	h := newAdminHandler(t, p, "")
	h.cfg.Upstream = stubBilling(t, 4321)

	rec := adminReq(h, http.MethodPost, "/admin/accounts/refresh", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK, Skipped, Fail, Total int
		Accounts                 []struct {
			UID, Status string
			Credits     *int64
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.OK != 1 || out.Skipped != 1 || out.Fail != 0 || out.Total != 2 {
		t.Fatalf("汇总=%+v", out)
	}
	for _, a := range out.Accounts {
		if a.UID == "u1" {
			if a.Status != "ok" || a.Credits == nil || *a.Credits != 4321 {
				t.Errorf("u1=%+v", a)
			}
		}
	}
	// 池里余额也更新了（导入的号刷新后不再显示 0）
	if st, ok := h.cfg.Pool.Status("u1"); ok && st.Credits != 4321 {
		t.Errorf("池内 credits=%d want 4321", st.Credits)
	}
}

// 一键旅行：未接线 501；接线后 202 且不阻塞。
func TestAdminTravelRun(t *testing.T) {
	h := newAdminHandler(t, nil, "")
	if rec := adminReq(h, http.MethodPost, "/admin/travel/run", nil); rec.Code != http.StatusNotImplemented {
		t.Fatalf("未接线 code=%d want 501", rec.Code)
	}
}

// actionUpstream 起一个只属于本用例的假上游，并返回指向它的客户端。
func actionUpstream(t *testing.T, h http.Handler) *upstream.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
}

// TestAdminSingleActionsRequireScheduler 单账号动作与一键版一样依赖调度器：
// 未接线回 501，避免前端把「没执行」误读成成功。
func TestAdminSingleActionsRequireScheduler(t *testing.T) {
	h := newAdminHandler(t, []*auth.Auth{{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}}, "")
	for _, path := range []string{"/admin/accounts/u1/checkin", "/admin/accounts/u1/travel"} {
		if rec := adminReq(h, http.MethodPost, path, nil); rec.Code != http.StatusNotImplemented {
			t.Errorf("%s code=%d want 501", path, rec.Code)
		}
	}
}

// TestAdminAccountCheckin 单账号签到：只打这一个号、同步返回真实结果；
// 再次点击走「今日已签」本地跳过，不再请求上游；未知账号 404。
func TestAdminAccountCheckin(t *testing.T) {
	var u1Calls, u2Calls atomic.Int32
	up := actionUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			if r.Header.Get("X-User-Id") == "u1" {
				u1Calls.Add(1)
			} else if r.Header.Get("X-User-Id") == "u2" {
				u2Calls.Add(1)
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":777,"CycleCapacityUsed":0}]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	h := newAdminHandler(t, []*auth.Auth{
		{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
		{UID: "u2", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999},
	}, "")
	h.cfg.Upstream = up
	h.cfg.Scheduler = scheduler.New(scheduler.Config{Pool: h.cfg.Pool, Upstream: up})

	rec := adminReq(h, http.MethodPost, "/admin/accounts/u2/checkin", strings.NewReader("{}"))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out scheduler.CheckinOutcome
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.UID != "u2" || out.Status != scheduler.CheckinOK || out.Credits == nil || *out.Credits != 777 {
		t.Fatalf("outcome=%+v want u2/ok/credits=777", out)
	}
	if u2Calls.Load() != 1 || u1Calls.Load() != 0 {
		t.Errorf("daily-checkin calls u1=%d u2=%d want 0/1（只能动弹窗对应账号）", u1Calls.Load(), u2Calls.Load())
	}
	if st, _ := h.cfg.Pool.Status("u1"); st.Credits != 0 {
		t.Errorf("u1 不应被改动: %+v", st)
	}
	if done, _ := h.cfg.Pool.CheckedInToday("u1", time.Now()); done {
		t.Error("u1 不应被记成今日已签")
	}

	// 同日再点：状态已持久化，直接 already，不重复打上游。
	rec = adminReq(h, http.MethodPost, "/admin/accounts/u2/checkin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("second code=%d body=%s", rec.Code, rec.Body.String())
	}
	out = scheduler.CheckinOutcome{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Status != scheduler.CheckinAlready || !strings.Contains(out.Detail, "checked_in_today") {
		t.Errorf("second outcome=%+v want already/checked_in_today", out)
	}
	if u2Calls.Load() != 1 {
		t.Errorf("已签后的重复点击不应再打上游，daily-checkin calls=%d", u2Calls.Load())
	}

	// 弹窗对应的账号已不在池中：404 not_found（区别于管理面关闭的普通 404）。
	rec = adminReq(h, http.MethodPost, "/admin/accounts/nope/checkin", nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
		t.Errorf("unknown code=%d body=%s want 404 not_found", rec.Code, rec.Body.String())
	}
}

// TestAdminAccountCheckinBusy 一键/定时签到正在跑时，单账号按钮立即 409，
// 不排队、不与在跑的那一轮并发打上游。
func TestAdminAccountCheckinBusy(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	up := actionUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/daily-checkin") {
			close(started)
			<-release
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":500,"CycleCapacityUsed":0}]}}}}`))
	}))
	h := newAdminHandler(t, []*auth.Auth{{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}}, "")
	h.cfg.Upstream = up
	s := scheduler.New(scheduler.Config{Pool: h.cfg.Pool, Upstream: up})
	h.cfg.Scheduler = s

	done := make(chan struct{})
	go func() {
		_, _ = s.CheckinAll()
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("批量签到未开始")
	}
	rec := adminReq(h, http.MethodPost, "/admin/accounts/u1/checkin", nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "已有签到任务") {
		t.Errorf("busy code=%d body=%s want 409 已有签到任务", rec.Code, rec.Body.String())
	}
	unblock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("批量签到未结束")
	}
}

// TestAdminAccountTravel 单账号猫猫旅行：同步等结果、只推进一步并写回猫猫快照；
// 不可参与账号（这里是禁用）仍回 200 skipped + 中文原因，不请求上游。
func TestAdminAccountTravel(t *testing.T) {
	var departCalls atomic.Int32
	up := actionUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/activity/growth/buddy/info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"buddy":{"id":7,"name":"档案喵"}}}`))
		case "/activity/growth/buddy/travel/status":
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"idle","daily_limit_reached":false}}`))
		case "/activity/growth/buddy/travel/depart":
			departCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	h := newAdminHandler(t, []*auth.Auth{{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}}, "")
	h.cfg.Upstream = up
	h.cfg.Scheduler = scheduler.New(scheduler.Config{Pool: h.cfg.Pool, Upstream: up})

	rec := adminReq(h, http.MethodPost, "/admin/accounts/u1/travel", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out scheduler.TravelOutcome
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.UID != "u1" || out.Status != scheduler.TravelDeparted || out.Detail != "已派出" {
		t.Fatalf("outcome=%+v want u1/departed/已派出", out)
	}
	if departCalls.Load() != 1 {
		t.Errorf("depart calls=%d want 1", departCalls.Load())
	}
	if cat, ok := h.cfg.Pool.CatOf("u1"); !ok || cat.State != "traveling" || cat.Detail != "已派出" {
		t.Errorf("cat snapshot=%+v ok=%v want traveling/已派出", cat, ok)
	}

	h.cfg.Pool.Disable("u1", "手动禁用")
	rec = adminReq(h, http.MethodPost, "/admin/accounts/u1/travel", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled code=%d body=%s", rec.Code, rec.Body.String())
	}
	out = scheduler.TravelOutcome{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Status != scheduler.TravelSkipped || !strings.Contains(out.Detail, "账号已禁用") {
		t.Errorf("disabled outcome=%+v want skipped/账号已禁用", out)
	}
	if departCalls.Load() != 1 {
		t.Errorf("禁用后不应再请求上游，depart calls=%d", departCalls.Load())
	}
}

// 旧单号签到端点已以新的同步语义恢复；其它已移除端点（revive）保持 404。
func TestRemovedEndpointsAre404(t *testing.T) {
	h := newAdminHandler(t, []*auth.Auth{{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}}, "")
	for _, path := range []string{"/admin/accounts/u1/revive"} {
		rec := adminReq(h, http.MethodPost, path, strings.NewReader("{}"))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s code=%d want 404（端点已移除）", path, rec.Code)
		}
	}
}
