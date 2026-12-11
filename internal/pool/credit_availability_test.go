// credit_availability_test.go 凭证失效离池 / 回池的积分可用性记账。
//
// 口径（与日账本一致）：
//   - 失效离池：该号当前余额从「可用」变成「不可用」→ 记一笔 adjust（核销）；
//   - 回池：按回池时当前余额记一笔 earned（获得）。
//
// 只覆盖 token_invalid（禁用/休养/冷却/删除不在本口径内）。
package pool

import (
	"path/filepath"
	"testing"
	"time"

	"wp/internal/auth"
)

// creditAvailEvent 捕获到的一条可用性跃迁。
type creditAvailEvent struct {
	uid       string
	realm     string
	available bool
	amount    int64
	balance   int64
}

// captureCreditAvailability 接管包级可用性回调，返回收集切片；测试结束自动还原。
func captureCreditAvailability(t *testing.T) *[]creditAvailEvent {
	t.Helper()
	old := creditAvailabilitySink
	events := &[]creditAvailEvent{}
	creditAvailabilitySink = func(uid, realm string, available bool, amount, balance int64) {
		*events = append(*events, creditAvailEvent{
			uid: uid, realm: realm, available: available, amount: amount, balance: balance,
		})
	}
	t.Cleanup(func() { creditAvailabilitySink = old })
	return events
}

// 失效离池：一次 MarkTokenInvalid 只记一笔核销（金额=当时余额），重复标记不再记。
func TestMarkTokenInvalidWritesOffCredits(t *testing.T) {
	avail := captureCreditAvailability(t)
	p := New("")
	t.Cleanup(p.Close)
	p.Add(writeCredFile(t, t.TempDir(), "u1", "at"))
	p.SetCredits("u1", 1000)

	if found, changed := p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）"); !found || !changed {
		t.Fatalf("MarkTokenInvalid = (%v,%v) want (true,true)", found, changed)
	}
	ev := *avail
	if len(ev) != 1 {
		t.Fatalf("应恰好记一笔核销，实际 %d 条：%+v", len(ev), ev)
	}
	if ev[0].available || ev[0].amount != 1000 || ev[0].balance != 0 {
		t.Errorf("核销事件 = %+v want available=false amount=1000 balance=0", ev[0])
	}
	if ev[0].uid != "u1" || ev[0].realm != "cn" {
		t.Errorf("uid/realm = %q/%q want u1/cn", ev[0].uid, ev[0].realm)
	}
	if got := p.byUID["u1"].voidedCredits; got != 1000 {
		t.Errorf("voidedCredits = %d want 1000", got)
	}

	// 幂等：重复失败不重复记核销。
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")
	if n := len(*avail); n != 1 {
		t.Fatalf("重复标记不应再记核销，实际 %d 条：%+v", n, *avail)
	}
}

// 回池：按**当前余额**记获得（Q3B），失效期间在途请求的 spent 不再重复记。
func TestClearTokenInvalidRestoresCurrentBalance(t *testing.T) {
	avail := captureCreditAvailability(t)
	credit := captureCredit(t)
	p := New("")
	t.Cleanup(p.Close)
	p.Add(writeCredFile(t, t.TempDir(), "u1", "at"))
	p.SetCredits("u1", 1000)
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	// 失效期间在途请求把余额扣到 975：核销已经是 1000，这里不再记 spent，
	// 否则回池按 975 记获得后会把同一笔消耗扣两次。
	*credit = (*credit)[:0]
	p.NoteModelCost("u1", "glm-5.2", 25, 1000)
	if n := len(*credit); n != 0 {
		t.Fatalf("失效期间的消耗不应再记 spent，实际 %d 条：%+v", n, *credit)
	}
	if got := p.byUID["u1"].credits; got != 975 {
		t.Fatalf("credits = %d want 975", got)
	}

	if !p.ClearTokenInvalid("u1") {
		t.Fatal("ClearTokenInvalid 应有变更")
	}
	ev := *avail
	if len(ev) != 2 {
		t.Fatalf("应有一笔核销 + 一笔获得，实际 %d 条：%+v", len(ev), ev)
	}
	if !ev[1].available || ev[1].amount != 975 || ev[1].balance != 975 {
		t.Errorf("获得事件 = %+v want available=true amount=975 balance=975", ev[1])
	}
	if got := p.byUID["u1"].voidedCredits; got != 0 {
		t.Errorf("voidedCredits = %d want 0", got)
	}
}

// 重新扫码/接码覆盖 auth 文件（新 Auth 不带标记）→ 自动回池并记获得。
func TestNewCredentialRestoresCredits(t *testing.T) {
	avail := captureCreditAvailability(t)
	p := New("")
	t.Cleanup(p.Close)
	p.Add(writeCredFile(t, t.TempDir(), "u1", "dead-at"))
	p.SetCredits("u1", 800)
	p.MarkTokenInvalid("u1", "上游拒绝凭证（auth_rejected）")

	fresh := &auth.Auth{UID: "u1", AccessToken: "fresh-at"}
	p.Add(fresh)
	ev := *avail
	if len(ev) != 2 {
		t.Fatalf("应有一笔核销 + 一笔获得，实际 %d 条：%+v", len(ev), ev)
	}
	if !ev[1].available || ev[1].amount != 800 {
		t.Errorf("获得事件 = %+v want available=true amount=800", ev[1])
	}
	if got := p.byUID["u1"].voidedCredits; got != 0 {
		t.Errorf("voidedCredits = %d want 0", got)
	}
}

// 停机期间已经重扫/接码恢复：启动对齐补记一次获得，并清掉 voided_credits。
func TestBackfillRestoredCredits(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	p := New(stateFile)
	a := writeCredFile(t, dir, "u1", "dead-at")
	if err := a.MarkTokenInvalid("上游拒绝凭证（auth_rejected）", time.Now()); err != nil {
		t.Fatal(err)
	}
	p.SyncToDir(reloadDir(t, dir))
	p.SetCredits("u1", 1200)
	captureCreditAvailability(t)
	if n := p.BackfillVoidedCredits(); n != 1 {
		t.Fatalf("先补记核销 = %d want 1", n)
	}
	p.Flush()
	p.Close()

	// 停机期间重扫：新凭证覆盖 auth 文件（不带标记）。
	fresh := auth.NewFromLogin("u1", "", "号u1", "fresh-at", "rt-new", "copilot.tencent.com", "cn", 4102444800)
	fresh.FilePath = filepath.Join(dir, "workbuddy-u1.json")
	if err := fresh.SaveAtomic(); err != nil {
		t.Fatal(err)
	}

	p2 := New(stateFile)
	t.Cleanup(p2.Close)
	p2.SyncToDir(reloadDir(t, dir))
	avail := captureCreditAvailability(t)
	if n := p2.BackfillVoidedCredits(); n != 1 {
		t.Fatalf("启动对齐 = %d want 1（已恢复应补记获得）", n)
	}
	ev := *avail
	if len(ev) != 1 || !ev[0].available || ev[0].amount != 1200 || ev[0].balance != 1200 {
		t.Fatalf("获得事件 = %+v want available=true amount=1200 balance=1200", ev)
	}
	if got := p2.byUID["u1"].voidedCredits; got != 0 {
		t.Errorf("voidedCredits = %d want 0", got)
	}
}

// 启动补记：升级前已失效的号补记一次核销，记完落盘；重启不重复补记。
func TestBackfillVoidedCredits(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")
	p := New(stateFile)
	t.Cleanup(p.Close)
	a := writeCredFile(t, dir, "u1", "dead-at")
	if err := a.MarkTokenInvalid("上游拒绝凭证（auth_rejected）", time.Now()); err != nil {
		t.Fatal(err)
	}
	p.SyncToDir(reloadDir(t, dir))
	p.SetCredits("u1", 1200)

	avail := captureCreditAvailability(t)
	if n := p.BackfillVoidedCredits(); n != 1 {
		t.Fatalf("BackfillVoidedCredits = %d want 1", n)
	}
	ev := *avail
	if len(ev) != 1 || ev[0].available || ev[0].amount != 1200 || ev[0].balance != 0 {
		t.Fatalf("补记事件 = %+v want available=false amount=1200 balance=0", ev)
	}
	if got := p.byUID["u1"].voidedCredits; got != 1200 {
		t.Errorf("voidedCredits = %d want 1200", got)
	}
	// 已记过：再跑一次不应重复补记。
	if n := p.BackfillVoidedCredits(); n != 0 {
		t.Fatalf("第二次 BackfillVoidedCredits = %d want 0", n)
	}

	// 重启：voided_credits 跟着 state.json 恢复，不重复补记。
	p2 := New(stateFile)
	t.Cleanup(p2.Close)
	p2.SyncToDir(reloadDir(t, dir))
	if got := p2.byUID["u1"].voidedCredits; got != 1200 {
		t.Errorf("重启后 voidedCredits = %d want 1200", got)
	}
	if n := p2.BackfillVoidedCredits(); n != 0 {
		t.Fatalf("重启后不应重复补记，实际 %d", n)
	}
}
