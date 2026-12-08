// accounts_removed_test.go 「账号离池」回调：auths 文件删除/解析失败后，接入配置
// 需要同步移除失效账号引用。与新增回调一样，必须在池锁之外触发（回调会读池/写配置）。
package pool

import (
	"testing"
	"time"

	"wp/internal/auth"
)

func TestSyncToDirNotifiesRemovedAccounts(t *testing.T) {
	p := New("")
	var calls [][]RemovedAccount
	p.SetAccountsRemovedHook(func(removed []RemovedAccount) { calls = append(calls, removed) })

	cn := &auth.Auth{UID: "u1"}
	gl := auth.NewFromLogin("g1", "", "global", "at", "rt", "www.workbuddy.ai", "global", 4102444800)
	p.SyncToDir([]*auth.Auth{cn, gl})
	p.SyncToDir([]*auth.Auth{cn, gl}) // 无移除
	p.SyncToDir([]*auth.Auth{gl})     // 移除 u1
	p.SyncToDir([]*auth.Auth{})       // 移除 g1

	if len(calls) != 2 {
		t.Fatalf("回调次数=%d want 2: %+v", len(calls), calls)
	}
	if len(calls[0]) != 1 || calls[0][0].UID != "u1" || calls[0][0].Realm != "cn" {
		t.Errorf("第一批移除=%+v want u1/cn", calls[0])
	}
	if len(calls[1]) != 1 || calls[1][0].UID != "g1" || calls[1][0].Realm != "global" {
		t.Errorf("第二批移除=%+v want g1/global", calls[1])
	}
}

// 回调在池锁之外：回调里读池不能死锁。
func TestAccountsRemovedHookRunsOutsideLock(t *testing.T) {
	p := New("")
	var n int
	p.SetAccountsRemovedHook(func(removed []RemovedAccount) {
		n = len(p.List())
		_ = p.AvailableUIDs()
	})
	done := make(chan struct{})
	go func() {
		p.SyncToDir([]*auth.Auth{{UID: "u1"}, {UID: "u2"}})
		p.SyncToDir([]*auth.Auth{{UID: "u2"}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SyncToDir 卡住：离池回调可能在池锁内触发")
	}
	if n != 1 {
		t.Errorf("回调里读到账号数=%d want 1", n)
	}
}

func TestNilRemovedHookIsNoop(t *testing.T) {
	p := New("")
	p.SyncToDir([]*auth.Auth{{UID: "u1"}})
	p.SyncToDir([]*auth.Auth{})
	if len(p.List()) != 0 {
		t.Fatalf("账号未移除: %+v", p.List())
	}
}

// SyncToDir 每次完成都触发 synced 回调（含“池里本来没有”的文件-only 删除场景）。
func TestAccountsSyncedHook(t *testing.T) {
	p := New("")
	n := 0
	p.SetAccountsSyncedHook(func() { n++ })
	p.SyncToDir([]*auth.Auth{{UID: "u1"}})
	p.SyncToDir([]*auth.Auth{{UID: "u1"}})
	p.SyncToDir([]*auth.Auth{})
	if n != 3 {
		t.Fatalf("synced 回调次数=%d want 3", n)
	}
}
