package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wp/internal/adminauth"
	"wp/internal/auth"
	"wp/internal/loginsvc"
	"wp/internal/pool"
	"wp/internal/upstream"
)

// 测试用的两套凭据：数据面（/v1、/status）用接入 key，管理面用 adminPW。
// 刻意取不同值——「拿接入 key 打 /admin」必须是 401，这是本次改动的核心断言。
const testAdminPW = "admin-test-pw"

var testAPIKey = testSecret("v1-test-key")

// newAdminHandler 构造一个开启管理面的 handler（无状态文件、纯内存池）。
func newAdminHandler(t *testing.T, poolAccs []*auth.Auth, authDir string) *Handler {
	t.Helper()
	p := pool.New("")
	for _, a := range poolAccs {
		p.Add(a)
	}
	t.Cleanup(p.Close)
	return NewHandler(Config{
		Pool:         p,
		Upstream:     upstream.New(),
		AccessKeys:   testAccessKeys(testAPIKey),
		AdminAuth:    adminauth.MustNew(testAdminPW),
		AdminEnabled: true,
		AuthDir:      authDir,
	})
}

// adminReq 发一次带**管理密码**的管理面请求。
func adminReq(h *Handler, method, target string, body io.Reader) *httptest.ResponseRecorder {
	var r *http.Request
	if body != nil {
		r = httptest.NewRequest(method, target, body)
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.Header.Set("Authorization", "Bearer "+testAdminPW)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// apiKeyReq 发一次带**数据面接入 key** 的请求（用于证明它打不进管理面）。
func apiKeyReq(h *Handler, method, target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	r.Header.Set("Authorization", "Bearer "+testAPIKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// writeAuthFile 在 dir 下写一个账号文件（走生产同一条 SaveAtomic 路径）。
func writeAuthFile(t *testing.T, dir, uid, nickname, realm string) string {
	t.Helper()
	a := auth.NewFromLogin(uid, "", nickname, "access-"+uid, "refresh-"+uid, "copilot.tencent.com", realm, 4102444800)
	a.FilePath = filepath.Join(dir, "workbuddy-"+uid+".json")
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("write auth file: %v", err)
	}
	return a.FilePath
}

// 管理面整体受 admin.enabled 闸门：未开启时这些路径必须**根本不存在**（404），
// 而不是 401/403 —— 后者等于告诉扫描者「这里有管理面，只是没给钥匙」。
func TestAdminRoutesAbsentWhenDisabled(t *testing.T) {
	p := pool.New("")
	defer p.Close()
	h := NewHandler(Config{Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey)})

	for _, target := range []string{"/admin/accounts", "/admin/models"} {
		w := adminReq(h, http.MethodGet, target, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s 未开启管理面时应 404，实际 %d（body=%s）", target, w.Code, w.Body.String())
		}
	}
}

// 管理面只认管理密码：不带头必须是 401（细粒度矩阵见 admin_test.go / ui_mount_test.go）。
func TestAdminMissingPasswordGets401(t *testing.T) {
	h := newAdminHandler(t, nil, "")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/accounts", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("缺管理密码应 401，实际 %d", w.Code)
	}
}

// 核心断言：/v1 的接入 key **不能**用来进管理面（本次改动的目的就在这）。
func TestAccessKeyCannotReachAdmin(t *testing.T) {
	h := newAdminHandler(t, nil, "")

	w := apiKeyReq(h, http.MethodGet, "/admin/accounts")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("用接入 key 打 /admin/accounts 应 401，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	// 同一把 key 打数据面接口仍然正常（不能把 /v1 一起改坏）。
	if w := apiKeyReq(h, http.MethodGet, "/status"); w.Code != http.StatusOK {
		t.Fatalf("/status 用接入 key 应 200，实际 %d", w.Code)
	}
	// 管理凭据打管理面正常。
	if w := adminReq(h, http.MethodGet, "/admin/accounts", nil); w.Code != http.StatusOK {
		t.Fatalf("管理密码打 /admin/accounts 应 200，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// 管理凭据未初始化时**一律拒绝**（428 setup_required）；前端据此切到初始化向导。
func TestAdminRejectsWhenPasswordUninitialized(t *testing.T) {
	p := pool.New("")
	t.Cleanup(p.Close)
	// 不传 AdminAuth（nil）：等价于"还没初始化"。
	h := NewHandler(Config{
		Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey), AdminEnabled: true,
	})

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/admin/accounts"},
		{http.MethodGet, "/admin/status"},
		{http.MethodPost, "/admin/login"},
	} {
		w := adminReq(h, tc.method, tc.path, nil)
		if w.Code != http.StatusPreconditionRequired {
			t.Fatalf("%s %s 未初始化应 428，实际 %d（body=%s）", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

// 登录端点：密码对 → 200；密码错/为空 → 401（文案不区分，避免探测）。
func TestAdminLogin(t *testing.T) {
	h := newAdminHandler(t, nil, "")

	ok := adminReq(h, http.MethodPost, "/admin/login", strings.NewReader(`{"password":"`+testAdminPW+`"}`))
	if ok.Code != http.StatusOK || !strings.Contains(ok.Body.String(), `"ok":true`) {
		t.Fatalf("正确密码应 200 且 ok=true，实际 %d %s", ok.Code, ok.Body.String())
	}
	for _, body := range []string{`{"password":"wrong"}`, `{}`, `{"password":""}`} {
		w := htptestPost(h, "/admin/login", body)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("密码 %s 应 401，实际 %d（body=%s）", body, w.Code, w.Body.String())
		}
	}
}

// /admin/status 与 /status 同形，但只走管理凭据（数据面接口保持不变）。
func TestAdminStatusPayload(t *testing.T) {
	h := newAdminHandler(t, []*auth.Auth{auth.NewFromLogin("9", "", "n", "a", "r", "copilot.tencent.com", "cn", 4102444800)}, "")

	w := adminReq(h, http.MethodGet, "/admin/status", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accounts"`) {
		t.Fatalf("/admin/status 应 200 且含 accounts，实际 %d %s", w.Code, w.Body.String())
	}
	if w := apiKeyReq(h, http.MethodGet, "/admin/status"); w.Code != http.StatusUnauthorized {
		t.Fatalf("/admin/status 用接入 key 应 401，实际 %d", w.Code)
	}
}

// htptestPost 发一个不带鉴权的 POST（登录端点本身不需要 Bearer）。
func htptestPost(h *Handler, target, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// 账号清单要同时覆盖「池里的号」与「只在文件里、没进池的号」：缺后者的表现是
// 「我加了这个号但列表里没有」，属于最难查的一类。
func TestAdminAccountsMergesPoolAndFiles(t *testing.T) {
	dir := t.TempDir()

	inPool := auth.NewFromLogin("111", "", "池里的号", "a1", "r1", "copilot.tencent.com", "cn", 4102444800)
	fileOnly := writeAuthFile(t, dir, "222", "只有文件的号", "global")

	h := newAdminHandler(t, []*auth.Auth{inPool}, dir)

	w := adminReq(h, http.MethodGet, "/admin/accounts", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Accounts []map[string]any `json:"accounts"`
		Total    int              `json:"total"`
		AuthDir  string           `json:"auth_dir"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if resp.AuthDir != dir {
		t.Fatalf("auth_dir 应回显 %q，实际 %q", dir, resp.AuthDir)
	}
	byUID := map[string]map[string]any{}
	for _, a := range resp.Accounts {
		uid, _ := a["uid"].(string)
		byUID[uid] = a
	}
	if _, ok := byUID["111"]; !ok {
		t.Fatalf("池里的账号 111 应出现在清单里：%v", byUID)
	}
	row, ok := byUID["222"]
	if !ok {
		t.Fatalf("只在文件里的账号 222 也必须列出（否则加号后看不见）：%v", byUID)
	}
	if inPool, _ := row["in_pool"].(bool); inPool {
		t.Fatalf("222 不在池里，in_pool 应为 false：%v", row)
	}
	if row["realm"] != "global" {
		t.Fatalf("222 的 realm 应来自文件（global），实际 %v", row["realm"])
	}
	if fileOnly == "" {
		t.Fatal("测试自身写文件失败")
	}
}

// 单账号详情：不存在 → 404；存在 → 带上凭证侧元信息。
func TestAdminAccountDetail(t *testing.T) {
	acc := auth.NewFromLogin("333", "ent-1", "明细号", "a3", "r3", "copilot.tencent.com", "cn", 4102444800)
	h := newAdminHandler(t, []*auth.Auth{acc}, "")

	w := adminReq(h, http.MethodGet, "/admin/accounts/333", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["realm"] != "cn" || resp["can_refresh"] != true {
		t.Fatalf("详情字段不符：%v", resp)
	}

	missing := adminReq(h, http.MethodGet, "/admin/accounts/nope", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("不存在的账号应 404，实际 %d", missing.Code)
	}
}

// 聊天测试台：`?uid=` 把选号钉到指定账号，且沿用 /v1 的响应形状。
func TestAdminPlaygroundForcedAccount(t *testing.T) {
	target := auth.NewFromLogin("444", "", "首选号", "a4", "r4", "copilot.tencent.com", "cn", 4102444800)
	other := auth.NewFromLogin("555", "", "备选号", "a5", "r5", "copilot.tencent.com", "cn", 4102444800)

	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(target)
	p.Add(other)

	up := upstream.New()
	var seenAuth string
	// 上游对聊天一律按 SSE 回（非流式请求也走同一条链路，由 handler 聚合），
	// 所以 fake 必须给 event-stream：一段普通 JSON 会被判成「流里没有有效事件」。
	up.ChatHTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seenAuth = r.Header.Get("Authorization")
		body := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5.2\"," +
			"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"pong\"}}]}\n\n" +
			"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5.2\"," +
			"\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]," +
			"\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}

	h := NewHandler(Config{Pool: p, Upstream: up, AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true})

	payload := `{"model":"glm-5.2","messages":[{"role":"user","content":"ping"}]}`
	w := adminReq(h, http.MethodPost, "/admin/playground/chat?uid=444", strings.NewReader(payload))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "pong") {
		t.Fatalf("响应应透传上游内容：%s", w.Body.String())
	}
	if seenAuth != "Bearer a4" {
		t.Fatalf("应使用指定账号 444 的 accessToken，实际 %q", seenAuth)
	}
	// 定点验证的可观测性：响应头回传本条请求实际使用的账号。
	if got := w.Header().Get(servedAccountHeader); got != "444" {
		t.Fatalf("响应头 %s = %q want 444（调用方靠它确认测的就是这个号）", servedAccountHeader, got)
	}
	if got := p.List()[0].InFlight; got != 0 {
		t.Fatalf("请求结束应释放在途租约，实际 in_flight=%d", got)
	}
}

// 测试台指定账号 = 定点验证：该号不可用时要报**这个号**的原因，
// 而不是 no_healthy_account（"池里没号"），更不能打上游或偷偷换号。
func TestAdminPlaygroundForcedAccountUnavailable(t *testing.T) {
	target := auth.NewFromLogin("666", "", "禁用号", "a6", "r6", "copilot.tencent.com", "cn", 4102444800)
	other := auth.NewFromLogin("777", "", "好号", "a7", "r7", "copilot.tencent.com", "cn", 4102444800)

	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(target)
	p.Add(other)
	p.Disable("666", "手动禁用")

	up := upstream.New()
	var calls int
	up.ChatHTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})}

	h := NewHandler(Config{Pool: p, Upstream: up, AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true})

	payload := `{"model":"glm-5.2","messages":[{"role":"user","content":"ping"}]}`
	w := adminReq(h, http.MethodPost, "/admin/playground/chat?uid=666", strings.NewReader(payload))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("禁用号应 503，实际 %d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "forced_account_unavailable") {
		t.Fatalf("错误码应为 forced_account_unavailable：%s", body)
	}
	if !strings.Contains(body, "禁用") || !strings.Contains(body, "手动禁用") {
		t.Fatalf("错误文案应说明该号被禁用及原因：%s", body)
	}
	if calls != 0 {
		t.Fatalf("指定号不可用时应零上游调用，实际 %d 次", calls)
	}
}

// strict 定点验证：指定号失败（429）不得轮转到别的号——否则测试台回 200，
// 会让人误判"这个号是好的"。
func TestAdminPlaygroundForcedAccountStrictNoRotate(t *testing.T) {
	target := auth.NewFromLogin("888", "", "被限流号", "a8", "r8", "copilot.tencent.com", "cn", 4102444800)
	other := auth.NewFromLogin("999", "", "备胎号", "a9", "r9", "copilot.tencent.com", "cn", 4102444800)

	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(target)
	p.Add(other)

	up := upstream.New()
	var calls int
	var seen []string
	up.ChatHTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		seen = append(seen, r.Header.Get("Authorization"))
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":6004,"msg":"rate limit exceeded"}`)),
		}, nil
	})}

	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 3, AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true})

	payload := `{"model":"glm-5.2","messages":[{"role":"user","content":"ping"}]}`
	w := adminReq(h, http.MethodPost, "/admin/playground/chat?uid=888", strings.NewReader(payload))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("应透传上游 429，实际 %d body=%s", w.Code, w.Body.String())
	}
	if calls != 1 || len(seen) != 1 || seen[0] != "Bearer a8" {
		t.Fatalf("strict 下只应打指定号一次，实际 calls=%d auth=%v", calls, seen)
	}

	// 显式 ?strict=0 回到旧语义：指定号不可用时允许轮转（这里 888 已进冷却）。
	w = adminReq(h, http.MethodPost, "/admin/playground/chat?uid=888&strict=0", strings.NewReader(payload))
	if w.Code != http.StatusTooManyRequests {
		// 备胎号同样 429；关键是它被尝试过（calls 增加），证明确实轮转了。
		t.Fatalf("strict=0 应轮转，实际 %d body=%s", w.Code, w.Body.String())
	}
	if calls != 3 {
		t.Fatalf("strict=0 应轮转到备胎号（两次请求共 3 次上游调用），实际 %d", calls)
	}
}

// 定点验证打到「上游 401（无 12153 的 APISIX 拦截页）」时：
//  1. 错误码必须钉在账号上（forced_account_failed），不再是 no_healthy_account；
//  2. 文案里带上「上游已连续 N/阈值 次拒绝该凭证」——账号页此前看不见这段空窗；
//  3. 池里只记 1 次（连续计数），不该一次就判死。
func TestAdminPlaygroundForcedAccount401ReportsAuthFails(t *testing.T) {
	dir := t.TempDir()
	target := auth.NewFromLogin("123", "", "被拒号", "a1b2", "r1", "copilot.tencent.com", "cn", 4102444800)
	target.FilePath = filepath.Join(dir, "workbuddy-123.json")
	if err := target.SaveAtomic(); err != nil {
		t.Fatal(err)
	}

	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(target)

	up := upstream.New()
	var calls int
	up.ChatHTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		// 真实形态：APISIX 的 HTML 401 页（没有 12153 业务码）。
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"text/html"}},
			Body: io.NopCloser(strings.NewReader(
				"<html><head><title>401 Authorization Required</title></head>" +
					"<body><center><h1>401 Authorization Required</h1></center>" +
					"<hr><center>openresty</center></body></html>")),
		}, nil
	})}
	// 生产接线在 cmd/server，这里显式接上：验证「一次 401 即判失效」的完整链路。
	WireAuthFailureHook(p, up)

	h := NewHandler(Config{Pool: p, Upstream: up, AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true})

	payload := `{"model":"glm-5.2","messages":[{"role":"user","content":"ping"}]}`
	w := adminReq(h, http.MethodPost, "/admin/playground/chat?uid=123", strings.NewReader(payload))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("401 被拒应 503，实际 %d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "forced_account_failed") {
		t.Fatalf("错误码应为 forced_account_failed（不能伪装成全池没号）：%s", body)
	}
	if strings.Contains(body, "no_healthy_account") {
		t.Fatalf("定点验证失败不应再回 no_healthy_account：%s", body)
	}
	// 懒判定已生效：文案必须指向"已标记凭证失效、要重扫"，不能再说"点启用可复位"。
	if !strings.Contains(body, "凭证失效") || !strings.Contains(body, "重新扫码") {
		t.Fatalf("文案应说明已判凭证失效且需重扫：%s", body)
	}
	if strings.Contains(body, "启用") {
		t.Fatalf("文案不应暗示「启用」能恢复凭证失效：%s", body)
	}

	st, ok := p.Status("123")
	if !ok {
		t.Fatal("账号缺失")
	}
	if st.AuthFails != 1 {
		t.Fatalf("上游 401 应记 1 次凭证被拒，实际 auth_fails=%d", st.AuthFails)
	}
	if st.Disabled {
		t.Fatal("单次 401 不应禁用（连续 3 次才判死）")
	}
	// 懒判定：一次 401 就该标成「凭证失效」并移出选号（不等 3 次）。
	if !st.TokenInvalid {
		t.Fatal("上游 401 后应立即标记 token_invalid（懒判定），否则账号还会继续被选中")
	}

	// 再打同一号：已经失效，直接 503 说清原因，且**不再**打上游。
	w2 := adminReq(h, http.MethodPost, "/admin/playground/chat?uid=123", strings.NewReader(payload))
	if w2.Code != http.StatusServiceUnavailable {
		t.Fatalf("第二次应 503（凭证已失效），实际 %d body=%s", w2.Code, w2.Body.String())
	}
	if body2 := w2.Body.String(); !strings.Contains(body2, "forced_account_unavailable") ||
		!strings.Contains(body2, "凭证已被上游拒绝") {
		t.Fatalf("应说明是该号凭证失效（而不是池里没号）：%s", body2)
	}
	if calls != 1 {
		t.Fatalf("凭证失效后不应再打上游，实际累计 %d 次", calls)
	}
}

// 凭证失效（懒判定）在账号页的呈现：已被上游拒绝的账号必须**立刻**从"在线/入池"
// 里摘出来（InPool=false）、带 ⚠️，且 counts 里与禁用分开单列（解除动作不同：
// 重登 vs 点启用）。
func TestAdminAccountsShowsTokenInvalid(t *testing.T) {
	dir := t.TempDir()
	a777 := auth.NewFromLogin("777", "", "被拒号", "at", "rt", "copilot.tencent.com", "cn", 4102444800)
	a777.FilePath = filepath.Join(dir, "workbuddy-777.json")
	if err := a777.SaveAtomic(); err != nil {
		t.Fatal(err)
	}

	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(a777)
	p.MarkTokenInvalid("777", "上游拒绝凭证（auth_rejected）：401 Authorization Required")

	h := NewHandler(Config{Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true})

	w := adminReq(h, http.MethodGet, "/admin/accounts", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Accounts []struct {
			UID                string `json:"uid"`
			InPool             bool   `json:"in_pool"`
			TokenInvalid       bool   `json:"token_invalid"`
			TokenInvalidReason string `json:"token_invalid_reason"`
			TokenWarning       bool   `json:"token_warning"`
			TokenWarningReason string `json:"token_warning_reason"`
		} `json:"accounts"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	var found bool
	for _, a := range resp.Accounts {
		if a.UID != "777" {
			continue
		}
		found = true
		if a.InPool {
			t.Fatal("凭证失效账号不应显示为「入池/在线」")
		}
		if !a.TokenInvalid || a.TokenInvalidReason == "" {
			t.Fatalf("应透出 token_invalid 与原因：%+v", a)
		}
		if !a.TokenWarning || !strings.Contains(a.TokenWarningReason, "凭证被上游拒绝") {
			t.Fatalf("昵称前应有 ⚠️ 且说明凭证被上游拒绝，实际 %+v", a)
		}
	}
	if !found {
		t.Fatalf("账号 777 未出现在清单里：%s", w.Body.String())
	}
	if resp.Counts["token_invalid"] != 1 {
		t.Fatalf("counts.token_invalid = %d want 1（失效与禁用分开计数）", resp.Counts["token_invalid"])
	}
	if resp.Counts["disabled"] != 0 {
		t.Fatalf("counts.disabled = %d want 0（凭证失效不应混进禁用）", resp.Counts["disabled"])
	}
}

// 「启用」不得解除「凭证失效」标记。
//
// 用户实测反馈：启用后下一跳依旧 401 —— 启用清的是禁用位，而"上游拒绝过这份凭证"
// 这件事不会因为点一下按钮就改变。恢复只能重扫换凭证（或任一次调用成功），
// 所以账号页 ⚠️ 提示里也不再写"或点启用"。
func TestAdminEnableDoesNotClearTokenInvalid(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "workbuddy-888.json")
	a := auth.NewFromLogin("888", "", "被拒号", "at", "rt", "copilot.tencent.com", "cn", 4102444800)
	a.FilePath = fp
	if err := a.SaveAtomic(); err != nil {
		t.Fatal(err)
	}

	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(a)
	p.MarkTokenInvalid("888", "上游拒绝凭证（auth_rejected）：401 Authorization Required")
	// 常见组合：chat 撞 12153 已把账号系统禁用，运维点「启用」。
	p.Disable("888", "12153 session dead")

	h := NewHandler(Config{Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true})

	w := adminReq(h, http.MethodPost, "/admin/accounts/888/enable", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("enable status=%d body=%s", w.Code, w.Body.String())
	}
	st, _ := p.Status("888")
	if st.Disabled {
		t.Fatal("启用应解除禁用位")
	}
	if !st.TokenInvalid {
		t.Fatal("启用不应解除凭证失效标记（只能重扫换凭证恢复）")
	}
	raw, _ := os.ReadFile(fp)
	if !strings.Contains(string(raw), `"token_invalid": true`) {
		t.Fatalf("auth 文件里的标记不应被启用抹掉：%s", raw)
	}
	if p.PickByUIDForModel("888", "") != nil {
		t.Fatal("凭证失效的号不应因启用而回到选号")
	}
}

// 账号页：401/12153 的「N/阈值」进度与 ⚠️ 告警必须透出，否则运维看到
// 「响应说凭证被拒、账号却一片在线」无从下手。
func TestAdminAccountsShowsAuthFailProgress(t *testing.T) {
	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(auth.NewFromLogin("321", "", "被拒号", "a321", "r321", "copilot.tencent.com", "cn", 4102444800))
	p.NoteAuthFailure("321", "401 auth rejected")

	h := NewHandler(Config{Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true})

	w := adminReq(h, http.MethodGet, "/admin/accounts", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Accounts []struct {
			UID                string `json:"uid"`
			AuthFails          int    `json:"auth_fails"`
			AuthFailThreshold  int    `json:"auth_fail_threshold"`
			TokenWarning       bool   `json:"token_warning"`
			TokenWarningReason string `json:"token_warning_reason"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	var got bool
	for _, a := range resp.Accounts {
		if a.UID != "321" {
			continue
		}
		got = true
		if a.AuthFails != 1 || a.AuthFailThreshold != pool.SessionDeadThreshold() {
			t.Fatalf("账号页应透出 1/%d，实际 %d/%d", pool.SessionDeadThreshold(), a.AuthFails, a.AuthFailThreshold)
		}
		if !a.TokenWarning {
			t.Fatal("上游已拒凭证时账号行必须带 ⚠️ 告警")
		}
		if !strings.Contains(a.TokenWarningReason, "1/3") {
			t.Fatalf("告警文案应带进度，实际 %q", a.TokenWarningReason)
		}
	}
	if !got {
		t.Fatalf("账号 321 未出现在清单里：%s", w.Body.String())
	}
}

// 扫码加号：start → poll(pending) → poll(saved) 全链路，落盘到 auth_dir，
// 且文件能被池正常解析回来。
func TestAdminAuthStartPollWritesFile(t *testing.T) {
	dir := t.TempDir()
	var pollCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/plugin/auth/state"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"st-1","authUrl":"https://example.test/qr/st-1"}}`))
		case strings.HasPrefix(r.URL.Path, "/v2/plugin/auth/token"):
			pollCalls++
			if pollCalls == 1 {
				// 第一次：还没扫码（上游用 code!=0 表示 pending）
				_, _ = w.Write([]byte(`{"code":10001,"msg":"login ing"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"AT","refreshToken":"RT","expiresIn":7200,"domain":"copilot.tencent.com"}}`))
		case strings.HasPrefix(r.URL.Path, "/v2/plugin/login/account"):
			if r.Header.Get("Authorization") != "Bearer AT" {
				t.Errorf("账号端点必须带 Bearer token，实际 %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"uid":"777","enterpriseId":"e1","nickname":"新号"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	login := loginsvc.New()
	login.SetBases(srv.URL, srv.URL)
	p := pool.New("")
	t.Cleanup(p.Close)
	h := NewHandler(Config{
		Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW),
		AdminEnabled: true, AuthDir: dir, Login: login,
	})

	w := adminReq(h, http.MethodPost, "/admin/auth/start", strings.NewReader(`{"realm":"cn"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", w.Code, w.Body.String())
	}
	var start struct {
		State   string `json:"state"`
		AuthURL string `json:"auth_url"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &start)
	if start.State != "st-1" || start.AuthURL == "" {
		t.Fatalf("start 响应不符：%s", w.Body.String())
	}

	pending := adminReq(h, http.MethodGet, "/admin/auth/poll?state="+start.State+"&realm=cn", nil)
	if pending.Code != http.StatusOK || !strings.Contains(pending.Body.String(), "pending") {
		t.Fatalf("首次 poll 应为 pending，实际 %d %s", pending.Code, pending.Body.String())
	}

	saved := adminReq(h, http.MethodGet, "/admin/auth/poll?state="+start.State+"&realm=cn", nil)
	if saved.Code != http.StatusOK || !strings.Contains(saved.Body.String(), "saved") {
		t.Fatalf("二次 poll 应 saved，实际 %d %s", saved.Code, saved.Body.String())
	}

	auths, err := auth.LoadDir(dir)
	if err != nil || len(auths) != 1 {
		t.Fatalf("落盘后应能解析出 1 个账号：err=%v n=%d", err, len(auths))
	}
	got := auths[0]
	if got.UID != "777" || got.Nickname != "新号" || got.Realm() != "cn" {
		t.Fatalf("落盘内容不符：uid=%s nickname=%s realm=%s", got.UID, got.Nickname, got.Realm())
	}
	if got.AccessTokenValue() != "AT" || got.RefreshTokenValue() != "RT" {
		t.Fatalf("token 未按预期写入")
	}
	if got.ExpiresAt == 0 {
		t.Fatal("expiresAt 必须由 expiresIn 换算后写入，否则 token 会被判成永久有效")
	}

	// state 是一次性的：同一个 state 不能再换一次账号。
	again := adminReq(h, http.MethodGet, "/admin/auth/poll?state="+start.State+"&realm=cn", nil)
	if again.Code == http.StatusOK && strings.Contains(again.Body.String(), "saved") {
		t.Fatalf("state 应一次性消费，重放仍成功：%s", again.Body.String())
	}
}

// uid 会拼进文件名：非法形态必须拒绝落盘（防目录穿越）。
func TestAdminAuthPollRejectsBadUID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/plugin/auth/state"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"s","authUrl":"u"}}`))
		case strings.HasPrefix(r.URL.Path, "/v2/plugin/auth/token"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"AT","refreshToken":"RT","expiresIn":1}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{"uid":"../../evil","nickname":"x"}}`))
		}
	}))
	defer srv.Close()

	login := loginsvc.New()
	login.SetBases(srv.URL, srv.URL)
	dir := t.TempDir()
	p := pool.New("")
	t.Cleanup(p.Close)
	h := NewHandler(Config{Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey), AdminAuth: adminauth.MustNew(testAdminPW),
		AdminEnabled: true, AuthDir: dir, Login: login})

	w := adminReq(h, http.MethodGet, "/admin/auth/poll?state=s&realm=cn", nil)
	if w.Code == http.StatusOK {
		t.Fatalf("非法 uid 不应落盘成功：%s", w.Body.String())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("非法 uid 不应写出任何文件：%v", entries)
	}
}

// 批量签到在「调度器未接线」时回 501，而不是静默成功。
func TestAdminCheckinAllWithoutScheduler(t *testing.T) {
	h := newAdminHandler(t, nil, "")
	w := adminReq(h, http.MethodPost, "/admin/accounts/checkin", strings.NewReader("{}"))
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("未接线应 501，实际 %d body=%s", w.Code, w.Body.String())
	}
}
