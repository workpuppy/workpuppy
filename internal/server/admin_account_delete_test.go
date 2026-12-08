package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"wp/internal/adminauth"
	"wp/internal/auth"
	"wp/internal/pool"
	"wp/internal/upstream"
)

// 删除账号：删文件 + 立即对齐池 + 离池回调（接入配置同步由 accesssync 接）。
func TestAdminAccountDeleteRemovesFileAndPool(t *testing.T) {
	dir := t.TempDir()
	writeAuthFile(t, dir, "u1", "账号一", "cn")
	writeAuthFile(t, dir, "u2", "账号二", "cn")

	p := pool.New("")
	t.Cleanup(p.Close)
	auths, err := auth.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.SyncToDir(auths)
	if len(p.List()) != 2 {
		t.Fatalf("初始账号数=%d want 2", len(p.List()))
	}
	var removed []pool.RemovedAccount
	p.SetAccountsRemovedHook(func(rs []pool.RemovedAccount) { removed = append(removed, rs...) })

	h := NewHandler(Config{
		Pool:         p,
		Upstream:     upstream.New(),
		AccessKeys:   testAccessKeys(testAPIKey),
		AdminAuth:    adminauth.MustNew(testAdminPW),
		AdminEnabled: true,
		AuthDir:      dir,
	})

	rec := adminReq(h, http.MethodDelete, "/admin/accounts/u1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete code=%d body=%s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(dir, "workbuddy-u1.json")); !os.IsNotExist(err) {
		t.Fatalf("u1 文件未删除: %v", err)
	}
	if p.AuthByUID("u1") != nil {
		t.Error("u1 仍在内存池")
	}
	if p.AuthByUID("u2") == nil {
		t.Error("u2 应保留")
	}
	if len(removed) != 1 || removed[0].UID != "u1" || removed[0].Realm != "cn" {
		t.Fatalf("离池回调=%+v，want u1/cn", removed)
	}

	// 再删一次：文件已不存在 → 404。
	if rec := adminReq(h, http.MethodDelete, "/admin/accounts/u1", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("重复删除 code=%d want 404", rec.Code)
	}
}

// 未配置 auth_dir 时明确 501（而不是假装删了）。
func TestAdminAccountDeleteWithoutAuthDir(t *testing.T) {
	p := pool.New("")
	t.Cleanup(p.Close)
	h := NewHandler(Config{
		Pool: p, Upstream: upstream.New(), AccessKeys: testAccessKeys(testAPIKey),
		AdminAuth: adminauth.MustNew(testAdminPW), AdminEnabled: true,
	})
	rec := adminReq(h, http.MethodDelete, "/admin/accounts/u1", nil)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("code=%d want 501", rec.Code)
	}
}
