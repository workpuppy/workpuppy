package upstream

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"wp/internal/auth"
)

// 401 / 12153 是「凭证被上游拒绝」的两种形态，必须在**所有**走 doJSON 的域
// （chat 非流式、refresh、billing 余额/签到、growth 猫猫）都触发 OnAuthFailure：
// 池侧据此立即把账号标成"凭证失效"并移出选号（懒判定），不再等连续 N 次。
func TestOnAuthFailureFiresOn401(t *testing.T) {
	var gotUID string
	var gotKind ErrKind
	var gotMsg string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(401, "<html><head><title>401 Authorization Required</title></head>"+
			"<body><center>openresty</center></body></html>"), nil
	})
	c.OnAuthFailure = func(uid string, kind ErrKind, msg string) {
		gotUID, gotKind, gotMsg = uid, kind, msg
	}

	a := &auth.Auth{UID: "u401", AccessToken: "at", Domain: "copilot.tencent.com"}
	_, err := c.BuddyInfo(a)
	if err == nil {
		t.Fatal("want error")
	}
	if gotUID != "u401" || gotKind != ErrAuthRejected {
		t.Fatalf("hook=(%q,%v) want (u401,%v)", gotUID, gotKind, ErrAuthRejected)
	}
	if !strings.Contains(gotMsg, "401 Authorization Required") {
		t.Fatalf("hook 应带上游原文（排障唯一线索），实际 %q", gotMsg)
	}
}

// 12153 走业务信封（HTTP 200 + code!=0）也必须触发。
func TestOnAuthFailureFiresOn12153Envelope(t *testing.T) {
	fired := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(200, `{"code":12153,"msg":"Offline user session not found"}`), nil
	})
	c.OnAuthFailure = func(uid string, kind ErrKind, msg string) {
		fired++
		if kind != ErrSessionDead {
			t.Fatalf("kind=%v want ErrSessionDead", kind)
		}
	}

	_, err := c.BuddyInfo(&auth.Auth{UID: "u12153", AccessToken: "at", Domain: "copilot.tencent.com"})
	if err == nil {
		t.Fatal("want error")
	}
	if fired != 1 {
		t.Fatalf("12153 应触发一次 OnAuthFailure，实际 %d", fired)
	}
}

// 429 / WAF 403 / 5xx 不是凭证问题：**不得**触发（否则会把整池一起标成失效）。
func TestOnAuthFailureIgnoresNonAuthErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"429 限流", 429, `{"code":6004,"msg":"rate limit exceeded"}`},
		{"WAF 403 拦截页", 403, "<html><body>403 Forbidden</body></html>"},
		{"上游 500", 500, `{"code":500,"msg":"internal error"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fired := 0
			c := testClient(func(r *http.Request) (*http.Response, error) {
				return jsonResp(tc.status, tc.body), nil
			})
			c.OnAuthFailure = func(string, ErrKind, string) { fired++ }
			_, _ = c.BuddyInfo(&auth.Auth{UID: "u", AccessToken: "at", Domain: "copilot.tencent.com"})
			if fired != 0 {
				t.Fatalf("%s 不应触发 OnAuthFailure（凭证可能完好），实际 %d 次", tc.name, fired)
			}
		})
	}
}

// 聊天 SSE 路径的 401 同样要上报：chat 是死号最常暴露的地方。
func TestOnAuthFailureFiresOnStream401(t *testing.T) {
	fired := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(401, "<html><body>401 Authorization Required</body></html>"), nil
	})
	c.OnAuthFailure = func(uid string, kind ErrKind, msg string) {
		fired++
		if kind != ErrAuthRejected {
			t.Fatalf("kind=%v want ErrAuthRejected", kind)
		}
	}

	_, _, _, err := c.ChatStreamContext(context.Background(),
		&auth.Auth{UID: "u-stream", AccessToken: "at", Domain: "copilot.tencent.com"},
		[]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), "",
		ChatMeta{ConversationRequestID: "req-401"})
	if err == nil {
		t.Fatal("want error")
	}
	if fired != 1 {
		t.Fatalf("chat 流式 401 应触发一次 OnAuthFailure，实际 %d", fired)
	}
}

// nil 回调 / 空 uid 时不得 panic（嵌入场景未接线、或手工构造的 Auth）。
func TestOnAuthFailureToleratsUnwired(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return jsonResp(401, "401 Authorization Required"), nil
	})
	// 未接线：不应 panic。
	if _, err := c.BuddyInfo(&auth.Auth{UID: "u", AccessToken: "at"}); err == nil {
		t.Fatal("want error")
	}
	// 已接线但 uid 为空：跳过回调（没有可标记的账号）。
	fired := 0
	c.OnAuthFailure = func(string, ErrKind, string) { fired++ }
	if _, err := c.BuddyInfo(&auth.Auth{AccessToken: "at"}); err == nil {
		t.Fatal("want error")
	}
	if fired != 0 {
		t.Fatalf("空 uid 不应回调，实际 %d", fired)
	}
}
