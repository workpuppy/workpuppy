package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"wp/internal/auth"
)

// token 缺失/过期只告警、不裁配置：账号页行带 token_warning；文件还在的缺 token
// 账号也会出现在清单里（in_pool=false）。
func TestAdminAccountsTokenWarning(t *testing.T) {
	dir := t.TempDir()
	// 文件存在但缺 accessToken：LoadDir 会跳过，ScanFiles/账号页要保留并告警。
	if err := os.WriteFile(filepath.Join(dir, "workbuddy-bad.json"),
		[]byte(`{"uid":"bad1","nickname":"待接码","realm":"cn"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	expired := &auth.Auth{UID: "expired1", Nickname: "过期号", AccessToken: "old", ExpiresAt: time.Now().Add(-time.Hour).Unix()}
	h := newAdminHandler(t, []*auth.Auth{expired}, dir)

	rec := adminReq(h, http.MethodGet, "/admin/accounts", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Accounts []struct {
			UID                string `json:"uid"`
			InPool             bool   `json:"in_pool"`
			TokenWarning       bool   `json:"token_warning"`
			TokenWarningReason string `json:"token_warning_reason"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byUID := map[string]struct {
		InPool, Warning bool
		Reason          string
	}{}
	for _, a := range resp.Accounts {
		byUID[a.UID] = struct {
			InPool, Warning bool
			Reason          string
		}{a.InPool, a.TokenWarning, a.TokenWarningReason}
	}
	if !byUID["bad1"].Warning || byUID["bad1"].InPool {
		t.Fatalf("bad1 应告警且不在池: %+v", byUID["bad1"])
	}
	if !byUID["expired1"].Warning || !byUID["expired1"].InPool {
		t.Fatalf("expired1 应在池但告警: %+v", byUID["expired1"])
	}
	if byUID["bad1"].Reason == "" || byUID["expired1"].Reason == "" {
		t.Fatalf("告警原因不能为空: %+v", byUID)
	}
}
