package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wp/internal/auth"
)

// writeCredFile 在 dir 下落一份可用凭证（文件即凭证真相，标记也落在这里）。
func writeCredFile(t *testing.T, dir, uid, accessToken string) *auth.Auth {
	t.Helper()
	a := auth.NewFromLogin(uid, "", "号"+uid, accessToken, "rt-"+uid, "copilot.tencent.com", "cn", 4102444800)
	a.FilePath = filepath.Join(dir, "workbuddy-"+uid+".json")
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("落盘 %s: %v", uid, err)
	}
	return a
}

// reloadDir 模拟 auths 目录热加载（watcher 每 5s 全量重扫）。
func reloadDir(t *testing.T, dir string) []*auth.Auth {
	t.Helper()
	auths, err := auth.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	return auths
}

// 懒判定「凭证失效」：上游一次 401/12153 就该把账号**立即**移出选号（不再等连续 N 次），
// 并把这个结论**写进 auth 文件**（重启后依然有效）。
func TestMarkTokenInvalidRemovesFromSelection(t *testing.T) {
	dir := t.TempDir()
	p := New("")
	t.Cleanup(p.Close)
	bad := writeCredFile(t, dir, "u1", "old-at")
	p.Add(bad)
	p.Add(writeCredFile(t, dir, "u2", "at2"))

	found, changed := p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")
	if !found || !changed {
		t.Fatalf("MarkTokenInvalid = (%v,%v) want (true,true)", found, changed)
	}
	// 幂等：重复标记不算变更（不刷时间戳、不重复写盘）。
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

	// 标记落在文件里：重启后不用再白撞一次上游。
	raw, err := os.ReadFile(bad.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"token_invalid": true`) {
		t.Fatalf("auth 文件应写入 token_invalid：%s", raw)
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

	// 计数：六桶把「失效」与「禁用」分开；五元组的 disabled **只含真正的禁用位**
	//（失效单列在 CountsWithTokenInvalid 的第六个返回值里）。
	total, healthy, _, _, invalid, _ := p.CountsWithTokenInvalid()
	if total != 2 || healthy != 1 || invalid != 1 {
		t.Fatalf("CountsWithTokenInvalid = total%d healthy%d invalid%d want 2/1/1", total, healthy, invalid)
	}
	total5, healthy5, cooling5, disabled5, _ := p.CountsDetailed()
	if total5 != 2 || healthy5 != 1 || cooling5 != 0 || disabled5 != 0 {
		t.Fatalf("CountsDetailed = %d/%d/%d/%d want 2/1/0/0（失效不计入 disabled）",
			total5, healthy5, cooling5, disabled5)
	}
}

// 容器重启：标记跟着 auth 文件恢复，死号不会「部署一下就复活」。
func TestTokenInvalidSurvivesReload(t *testing.T) {
	dir := t.TempDir()
	p1 := New("")
	t.Cleanup(p1.Close)
	p1.Add(writeCredFile(t, dir, "u1", "dead-at"))
	p1.MarkTokenInvalid("u1", "上游拒绝凭证（session_dead）")

	p2 := New("")
	t.Cleanup(p2.Close)
	p2.SyncToDir(reloadDir(t, dir))
	st, ok := p2.Status("u1")
	if !ok || !st.TokenInvalid {
		t.Fatalf("重启后仍应判失效：%+v", st)
	}
	if p2.PickByUIDForModel("u1", "") != nil {
		t.Fatal("重启后凭证失效账号仍不应被选中")
	}
}

// 用户要的恢复路径：重新扫码/接码覆盖 auth 文件 → 标记随文件一起消失。
// 只是重扫同一份死凭证（标记还在文件里）必须维持失效。
func TestRescanKeepsInvalidNewCredentialClears(t *testing.T) {
	dir := t.TempDir()
	p := New("")
	t.Cleanup(p.Close)
	p.Add(writeCredFile(t, dir, "u1", "dead-at"))
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	// watcher 重扫同一份文件（文件里仍带标记）→ 维持失效。
	p.SyncToDir(reloadDir(t, dir))
	if st, _ := p.Status("u1"); !st.TokenInvalid {
		t.Fatal("文件仍带标记时不应解除失效（否则死号被反复重试）")
	}

	// 重新扫码：新 token 覆盖文件（不带标记）→ 自动解除并回池。
	fresh := auth.NewFromLogin("u1", "", "号u1", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800)
	fresh.FilePath = filepath.Join(dir, "workbuddy-u1.json")
	if err := fresh.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	p.SyncToDir(reloadDir(t, dir))
	st, _ := p.Status("u1")
	if st.TokenInvalid {
		t.Fatal("新凭证覆盖文件后应解除凭证失效")
	}
	if got := p.AuthByUID("u1"); got == nil || got.AccessTokenValue() != "fresh-at" {
		t.Fatal("池内凭证应换成新的 accessToken")
	}
	if p.PickByUIDForModel("u1", "") == nil {
		t.Fatal("新凭证入池后应可被选中")
	}
}

// 手工解除（成功调用路径）：内存 + 文件一起清，并把连续凭证失败计数归零
// （否则新 token 再吃 2 次 401 就自动禁用，等于把自愈又绕回死路）。
func TestClearTokenInvalidClearsFileAndCounter(t *testing.T) {
	dir := t.TempDir()
	p := New("")
	t.Cleanup(p.Close)
	a := writeCredFile(t, dir, "u1", "at")
	p.Add(a)
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")
	p.NoteAuthFailure("u1", "401 auth rejected") // 计数到 1

	if !p.ClearTokenInvalid("u1") {
		t.Fatal("ClearTokenInvalid 应有变更")
	}
	if st, _ := p.Status("u1"); st.TokenInvalid || st.AuthFails != 0 {
		t.Fatalf("解除后应同时清标记与计数：%+v", st)
	}
	raw, _ := os.ReadFile(a.FilePath)
	if strings.Contains(string(raw), "token_invalid") {
		t.Fatalf("解除后文件不应再有标记：%s", raw)
	}
	if p.PickByUIDForModel("u1", "") == nil {
		t.Fatal("解除后应可再次被选中")
	}
}

// chat 撞 12153 会走 Disable（终态）。用户诉求是「重新扫码就恢复」，所以新凭证
// 到达时必须连这个凭证类系统禁用一起解除。
func TestNewCredentialClearsCredentialDisable(t *testing.T) {
	dir := t.TempDir()
	p := New("")
	t.Cleanup(p.Close)
	p.Add(writeCredFile(t, dir, "u1", "dead-at"))
	p.Disable("u1", "12153 session dead")
	p.MarkTokenInvalid("u1", "上游拒绝凭证（session_dead）")

	fresh := auth.NewFromLogin("u1", "", "号u1", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800)
	fresh.FilePath = filepath.Join(dir, "workbuddy-u1.json")
	if err := fresh.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	p.SyncToDir(reloadDir(t, dir))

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
	dir := t.TempDir()
	p := New("")
	t.Cleanup(p.Close)
	p.Add(writeCredFile(t, dir, "u1", "dead-at"))
	p.SetDisabled("u1", true, "手动禁用")
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	fresh := auth.NewFromLogin("u1", "", "号u1", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800)
	fresh.FilePath = filepath.Join(dir, "workbuddy-u1.json")
	if err := fresh.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	p.SyncToDir(reloadDir(t, dir))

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
	dir := t.TempDir()
	p := New("")
	t.Cleanup(p.Close)
	p.Add(writeCredFile(t, dir, "u1", "dead-at"))
	p.Disable("u1", "11140 upstream restriction")
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	fresh := auth.NewFromLogin("u1", "", "号u1", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800)
	fresh.FilePath = filepath.Join(dir, "workbuddy-u1.json")
	if err := fresh.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	p.SyncToDir(reloadDir(t, dir))

	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("非凭证类系统禁用应保留（重登救不回来）：%+v", st)
	}
}
