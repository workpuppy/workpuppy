package pool

import (
	"testing"

	"wp/internal/auth"
)

// 懒判定「凭证失效」：上游一次 401/12153 就该把账号**立即**移出选号
// （不再等连续 N 次），账号页据此显示 ⚠️ 与「凭证失效」徽章。
func TestMarkTokenInvalidRemovesFromSelection(t *testing.T) {
	p := New("")
	t.Cleanup(p.Close)
	p.Add(auth.NewFromLogin("u1", "", "被拒号", "old-at", "rt", "copilot.tencent.com", "cn", 4102444800))
	p.Add(auth.NewFromLogin("u2", "", "好号", "at2", "rt2", "copilot.tencent.com", "cn", 4102444800))

	found, changed := p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")
	if !found || !changed {
		t.Fatalf("MarkTokenInvalid = (%v,%v) want (true,true)", found, changed)
	}
	// 幂等：重复标记不算变更（不刷时间戳、不重复打日志）。
	if _, changed := p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）"); changed {
		t.Fatal("重复标记应为幂等（changed=false）")
	}

	st, _ := p.Status("u1")
	if !st.TokenInvalid || st.TokenInvalidReason == "" || st.TokenInvalidAt.IsZero() {
		t.Fatalf("Status 应透出凭证失效标记：%+v", st)
	}
	if st.Disabled {
		t.Fatal("凭证失效不应写 disabled（前者自愈，后者是终态）")
	}

	// 移出选号：可用集合、按 uid 直取、粘性命中全部落空。
	for _, uid := range p.AvailableUIDs() {
		if uid == "u1" {
			t.Fatal("凭证失效账号不应出现在 AvailableUIDs")
		}
	}
	if got := p.PickByUIDForModel("u1", ""); got != nil {
		t.Fatal("凭证失效账号不应被按 uid 选中")
	}

	// 计数：六桶把「失效」与「禁用」分开，五元组仍闭合（失效并入 disabled）。
	total, healthy, _, _, invalid, _ := p.CountsWithTokenInvalid()
	if total != 2 || healthy != 1 || invalid != 1 {
		t.Fatalf("CountsWithTokenInvalid = total%d healthy%d invalid%d want 2/1/1", total, healthy, invalid)
	}
	total5, healthy5, cooling5, disabled5, _ := p.CountsDetailed()
	if total5 != 2 || healthy5 != 1 || cooling5 != 0 || disabled5 != 1 {
		t.Fatalf("CountsDetailed = %d/%d/%d/%d want 2/1/0/1（失效并入 disabled 桶）",
			total5, healthy5, cooling5, disabled5)
	}

	// 解除后回到可选状态。
	if !p.ClearTokenInvalid("u1") {
		t.Fatal("ClearTokenInvalid 应有变更")
	}
	if st, _ := p.Status("u1"); st.TokenInvalid {
		t.Fatal("解除后 Status.TokenInvalid 应为 false")
	}
	if p.PickByUIDForModel("u1", "") == nil {
		t.Fatal("解除后应可再次被选中")
	}
}

// 用户明确要的恢复路径：重新扫码/接码覆盖 auth 文件（accessToken 变了）→ 自动解除。
// 只是 touch 文件（token 未变）**不能**解除，否则死号会被反复放回池里打上游。
func TestSyncToDirClearsTokenInvalidOnNewCredential(t *testing.T) {
	p := New("")
	t.Cleanup(p.Close)
	p.Add(auth.NewFromLogin("u1", "", "号", "dead-at", "rt-old", "copilot.tencent.com", "cn", 4102444800))
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	// 同一 token 的"重新加载"（watcher 因别的文件变化而全量重扫）→ 保持失效。
	p.SyncToDir([]*auth.Auth{
		auth.NewFromLogin("u1", "", "号", "dead-at", "rt-old", "copilot.tencent.com", "cn", 4102444800),
	})
	if st, _ := p.Status("u1"); !st.TokenInvalid {
		t.Fatal("token 未变时不应解除凭证失效（否则死号会被反复重试）")
	}

	// 重新扫码得到新 accessToken → 自动解除并重新入池。
	p.SyncToDir([]*auth.Auth{
		auth.NewFromLogin("u1", "", "号", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800),
	})
	if st, _ := p.Status("u1"); st.TokenInvalid {
		t.Fatal("新凭证到达后应解除凭证失效")
	}
	if got := p.AuthByUID("u1"); got == nil || got.AccessTokenValue() != "fresh-at" {
		t.Fatal("池内凭证应换成新的 accessToken")
	}
	if p.PickByUIDForModel("u1", "") == nil {
		t.Fatal("新凭证入池后应可被选中")
	}
}

// 另外两个解除点：任意一次上游成功（NoteSuccess）与运维点「启用」（ClearDisabled）。
func TestTokenInvalidClearedBySuccessAndEnable(t *testing.T) {
	p := New("")
	t.Cleanup(p.Close)
	p.Add(auth.NewFromLogin("u1", "", "号", "at", "rt", "copilot.tencent.com", "cn", 4102444800))

	p.MarkTokenInvalid("u1", "上游拒绝凭证（session_dead）")
	p.NoteSuccess("u1")
	if st, _ := p.Status("u1"); st.TokenInvalid {
		t.Fatal("成功调用后应解除凭证失效（账号还活着的最强证据）")
	}

	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")
	if _, changed, _, _ := p.ClearDisabled("u1"); !changed {
		t.Fatal("「启用」应同时解除凭证失效（手动兜底）")
	}
	if st, _ := p.Status("u1"); st.TokenInvalid {
		t.Fatal("启用后应解除凭证失效")
	}
}

// chat 撞 12153 走的是 Disable（终态）。用户诉求是"重新扫码就恢复"，所以新凭证
// 到达时必须连这个凭证类系统禁用一起解除，否则账号会停在「系统禁用」等人工点启用。
func TestNewCredentialClearsCredentialDisable(t *testing.T) {
	p := New("")
	t.Cleanup(p.Close)
	p.Add(auth.NewFromLogin("u1", "", "号", "dead-at", "rt-old", "copilot.tencent.com", "cn", 4102444800))
	p.Disable("u1", "12153 session dead")
	p.MarkTokenInvalid("u1", "上游拒绝凭证（session_dead）")

	if st, _ := p.Status("u1"); !st.Disabled || st.DisabledSource != "system" {
		t.Fatalf("前置：应为系统禁用，实际 %+v", st)
	}

	p.SyncToDir([]*auth.Auth{
		auth.NewFromLogin("u1", "", "号", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800),
	})
	st, _ := p.Status("u1")
	if st.Disabled || st.TokenInvalid {
		t.Fatalf("新凭证到达后应解除凭证失效与凭证类系统禁用：%+v", st)
	}
	if p.PickByUIDForModel("u1", "") == nil {
		t.Fatal("应重新入池可选")
	}
}

// 手工禁用是运维意图：新凭证可以清「凭证失效」，但不得顺手解除手动禁用。
func TestNewCredentialKeepsManualDisable(t *testing.T) {
	p := New("")
	t.Cleanup(p.Close)
	p.Add(auth.NewFromLogin("u1", "", "号", "dead-at", "rt-old", "copilot.tencent.com", "cn", 4102444800))
	p.SetDisabled("u1", true, "手动禁用")
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	p.SyncToDir([]*auth.Auth{
		auth.NewFromLogin("u1", "", "号", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800),
	})
	st, _ := p.Status("u1")
	if st.TokenInvalid {
		t.Fatal("新凭证应解除凭证失效标记")
	}
	if !st.Disabled || st.DisabledSource != "manual" {
		t.Fatalf("手动禁用不应被新凭证自动解除：%+v", st)
	}
}

// WAF/封禁类系统禁用（与凭证无关）不因重登自动解除：重登救不回来，自动放回池子
// 只会反复被选中再失败。
func TestNewCredentialKeepsNonCredentialDisable(t *testing.T) {
	p := New("")
	t.Cleanup(p.Close)
	p.Add(auth.NewFromLogin("u1", "", "号", "dead-at", "rt-old", "copilot.tencent.com", "cn", 4102444800))
	p.Disable("u1", "11140 upstream restriction")
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	p.SyncToDir([]*auth.Auth{
		auth.NewFromLogin("u1", "", "号", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800),
	})
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("非凭证类系统禁用应保留（重登救不回来）：%+v", st)
	}
}
