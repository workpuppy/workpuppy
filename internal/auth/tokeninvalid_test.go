package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 凭证失效标记必须落在 auth 文件顶层（token_invalid / reason / at）：
// 重启后标记跟着文件恢复，死号不会被"部署一下就复活"重新选中。
func TestTokenInvalidRoundTrip(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "workbuddy-u1.json")
	a := NewFromLogin("u1", "", "号", "at-1", "rt-1", "copilot.tencent.com", "cn", 4102444800)
	a.FilePath = fp
	a.ProxyName = "route-a" // 顺带钉住：打标不得抹掉已有的 proxy/weight
	a.Weight = 2
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("首次落盘: %v", err)
	}

	at := time.Unix(1700000000, 0)
	if err := a.MarkTokenInvalid("上游拒绝凭证（auth_rejected）：401 Authorization Required", at); err != nil {
		t.Fatalf("MarkTokenInvalid: %v", err)
	}

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("文件不是合法 JSON: %v", err)
	}
	if doc["token_invalid"] != true {
		t.Fatalf("文件应有 token_invalid=true，实际 %v", doc["token_invalid"])
	}
	if s, _ := doc["token_invalid_reason"].(string); s == "" {
		t.Fatal("文件应带 token_invalid_reason（排障线索）")
	}
	if atVal, _ := doc["token_invalid_at"].(float64); int64(atVal) != at.Unix() {
		t.Fatalf("token_invalid_at=%v want %d", doc["token_invalid_at"], at.Unix())
	}
	// 打标是整份重建，不得顺手丢掉 proxy/weight。
	if doc["proxy"] != "route-a" || doc["weight"] != float64(2) {
		t.Fatalf("打标不应丢 proxy/weight：%v / %v", doc["proxy"], doc["weight"])
	}

	// 重新解析（=容器重启后的 LoadDir）→ 标记与原因都在。
	back, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !back.TokenInvalidValue() {
		t.Fatal("重新解析后应仍为凭证失效（持久化）")
	}
	if invalid, reason, gotAt := back.TokenInvalidInfo(); !invalid || reason == "" || gotAt != at.Unix() {
		t.Fatalf("原因/时刻未还原：invalid=%v reason=%q at=%d", invalid, reason, gotAt)
	}

	// 幂等：重复打标不写盘、不刷时间戳（避免每次失败都抖 mtime 触发目录重扫）。
	st1, _ := os.Stat(fp)
	if err := a.MarkTokenInvalid("另一个原因", time.Now()); err != nil {
		t.Fatalf("重复打标: %v", err)
	}
	st2, _ := os.Stat(fp)
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatal("重复打标不应改写文件")
	}

	// 解除：三个键从文件里消失，其他字段原样。
	if err := a.ClearTokenInvalid(); err != nil {
		t.Fatalf("ClearTokenInvalid: %v", err)
	}
	raw, _ = os.ReadFile(fp)
	doc = nil
	_ = json.Unmarshal(raw, &doc)
	if _, ok := doc["token_invalid"]; ok {
		t.Fatalf("解除后文件不应再有 token_invalid：%v", doc)
	}
	back, err = Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if back.TokenInvalidValue() {
		t.Fatal("解除后不应再判失效")
	}
	if back.ProxyName != "route-a" || back.Weight != 2 {
		t.Fatalf("解除不应丢 proxy/weight：%q / %v", back.ProxyName, back.Weight)
	}
}

// 重新扫码落盘（NewFromLogin 构造，不带标记）天然得到干净文件 —— 这就是
// 「覆盖 auth 文件即移除标记」的实现路径，不需要额外的清除步骤。
func TestNewLoginFileHasNoTokenInvalid(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "workbuddy-u1.json")
	old := NewFromLogin("u1", "", "号", "dead-at", "rt", "copilot.tencent.com", "cn", 4102444800)
	old.FilePath = fp
	if err := old.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	if err := old.MarkTokenInvalid("上游拒绝凭证（auth_rejected）", time.Now()); err != nil {
		t.Fatal(err)
	}

	fresh := NewFromLogin("u1", "", "号", "fresh-at", "rt2", "copilot.tencent.com", "cn", 4102444800)
	fresh.FilePath = fp
	if err := fresh.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(fp)
	back, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if back.TokenInvalidValue() {
		t.Fatal("重新扫码覆盖后不应再带失效标记")
	}
	if back.AccessToken != "fresh-at" {
		t.Fatalf("token=%q want fresh-at", back.AccessToken)
	}
}

// 扁平形 auth 文件（手写）同样能带标记，Parse 要认。
func TestParseTokenInvalidFlat(t *testing.T) {
	a, err := Parse([]byte(`{"accessToken":"at","expiresAt":1,"uid":"u2","token_invalid":true,` +
		`"token_invalid_reason":"401","token_invalid_at":1700000000}`))
	if err != nil {
		t.Fatal(err)
	}
	if !a.TokenInvalidValue() || a.TokenInvalidReason != "401" || a.TokenInvalidAt != 1700000000 {
		t.Fatalf("扁平形未解析标记：%+v", a)
	}
}
