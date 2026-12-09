package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wp/internal/auth"
	"wp/internal/pool"
	"wp/internal/upstream"
)

// 上游拒绝凭证（401 auth_rejected / 12153 session_dead）→ 池侧立即标记 token 失效
// 并移出选号（懒判定），且标记**同时写进 auth 文件**（重启后仍有效）。
func TestWireAuthFailureHookMarksPool(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "workbuddy-u1.json")
	a := auth.NewFromLogin("u1", "", "号", "at", "rt", "copilot.tencent.com", "cn", 4102444800)
	a.FilePath = fp
	if err := a.SaveAtomic(); err != nil {
		t.Fatal(err)
	}

	p := pool.New("")
	t.Cleanup(p.Close)
	p.Add(a)

	up := upstream.New()
	WireAuthFailureHook(p, up)
	if up.OnAuthFailure == nil {
		t.Fatal("OnAuthFailure 未接线：401 将不会被标记（账号还会继续被选中）")
	}

	// 真实形态：APISIX 的多行 HTML 401 页。
	up.OnAuthFailure("u1", upstream.ErrAuthRejected,
		"<html>\n<head><title>401 Authorization Required</title></head>\n<body>openresty</body></html>")

	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("账号缺失")
	}
	if !st.TokenInvalid {
		t.Fatal("401 后应立刻标记 token_invalid")
	}
	if st.Disabled {
		t.Fatal("懒判定不应写 disabled（前者自愈，后者是终态）")
	}
	if p.PickByUIDForModel("u1", "") != nil {
		t.Fatal("标记后应已移出选号")
	}
	// 原因必须是单行（HTML 原文折叠空白），否则账号页 tooltip 会撑成一整页。
	if strings.Contains(st.TokenInvalidReason, "\n") {
		t.Fatalf("原因不应含换行：%q", st.TokenInvalidReason)
	}
	if !strings.Contains(st.TokenInvalidReason, "auth_rejected") ||
		!strings.Contains(st.TokenInvalidReason, "401 Authorization Required") {
		t.Fatalf("原因应带分类与上游原文摘要，实际 %q", st.TokenInvalidReason)
	}

	// 内存 + auth 文件双写：文件里必须能看到这个结论（重启后据此恢复）。
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"token_invalid": true`) {
		t.Fatalf("auth 文件应写入 token_invalid：%s", raw)
	}
}

// 未接线 / 空池时不得 panic：嵌入形态（纯 API、无 cmd/server）也要安全。
func TestWireAuthFailureHookNilSafe(t *testing.T) {
	WireAuthFailureHook(nil, upstream.New())
	WireAuthFailureHook(pool.New(""), nil)

	p := pool.New("")
	t.Cleanup(p.Close)
	up := upstream.New()
	WireAuthFailureHook(p, up)
	up.OnAuthFailure("nope", upstream.ErrAuthRejected, "401") // 不在池内 → 静默忽略
}
