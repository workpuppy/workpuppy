package pool

import (
	"testing"

	"wp/internal/auth"
)

// Status 透出「凭证被上游拒绝」的连续计数与阈值。
//
// 背景：401（APISIX 拦截页 / 空体）与 12153 共用同一个连续计数器，达到阈值才自动
// 禁用。此前 /status 与账号页都看不到这个计数——表现就是「响应说凭证被拒，
// 账号页却一片在线」，只能翻日志猜。这里钉住三点：零值也透出阈值、401 与 12153
// 同计数、成功即清零（清零点与禁用点必须同源，徽章才可信）。
func TestStatusExposesAuthFails(t *testing.T) {
	p := New("")
	t.Cleanup(p.Close)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 4102444800})

	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("账号缺失")
	}
	if st.AuthFails != 0 {
		t.Fatalf("初始 auth_fails=%d want 0", st.AuthFails)
	}
	if st.AuthFailThreshold != SessionDeadThreshold() {
		t.Fatalf("阈值应恒透出（前端画分母用）：%d want %d", st.AuthFailThreshold, SessionDeadThreshold())
	}

	// 401（无 12153）与 12153 走同一计数器：两种形态都要看得见。
	p.NoteAuthFailure("u1", "401 auth rejected")
	st, _ = p.Status("u1")
	if st.AuthFails != 1 {
		t.Fatalf("401 后 auth_fails=%d want 1", st.AuthFails)
	}
	if st.Disabled {
		t.Fatal("单次 401 不应禁用（连续达阈值才判死）")
	}

	p.NoteSessionDead("u1")
	st, _ = p.Status("u1")
	if st.AuthFails != 2 {
		t.Fatalf("12153 应累加到同一计数：%d want 2", st.AuthFails)
	}

	// 成功是「账号没死」的最强证据：计数清零，徽章随之消失。
	p.NoteSuccess("u1")
	st, _ = p.Status("u1")
	if st.AuthFails != 0 {
		t.Fatalf("成功后 auth_fails=%d want 0", st.AuthFails)
	}
}
