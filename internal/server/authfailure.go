// authfailure.go 把「上游拒绝凭证」接线成池内的「凭证失效」内存标记（懒判定）。
//
// 为什么接线点在这里而不是各调用方：401（auth_rejected）与 12153（session dead）
// 会从 chat / token refresh / billing（余额、签到）/ growth（猫猫）任意域冒出来，
// 挂在 upstream.Client 的单一回调上才覆盖全 —— 一个号在任意接口被拒，就说明
// 这份凭证已被上游否定。
package server

import (
	"strings"

	"wp/internal/logfmt"
	"wp/internal/pool"
	"wp/internal/upstream"
)

// WireAuthFailureHook 接线「上游拒绝凭证 → 池侧立即标记 token 失效」。
//
// 效果（懒加载语义）：
//   - 该账号**立即**退出选号与全部自动任务（不再白打上游、不再推高风控分）；
//   - 标记**同时写进 auth 文件**（顶层 token_invalid 键），重启后依然有效 ——
//     auths 目录是凭证真相，结论跟着凭证走；
//   - 账号页 ⚠️ + 「凭证失效」红徽章（原因带上游原文摘要），counts 里单列；
//   - 恢复只有重新扫码/接码覆盖 auth 文件换一份凭证（新 Auth 天然不带标记），
//     或任一次上游调用成功（证明还活着）。点「启用」不解除这个标记——它清的是
//     禁用位，不代表上游重新接受这份凭证（用户实测反馈：启用后依旧 401）。
//
// 只认 401 两类：WAF 403 / 429 / 5xx 是 IP、限流、上游故障信号，凭证可能完好
// （WAF 403 实测换 IP 即好），标成失效会误杀整池。
//
// nil 安全：p 或 up 为空时什么都不做（纯 API / 嵌入形态）。
func WireAuthFailureHook(p *pool.Pool, up *upstream.Client) {
	if p == nil || up == nil {
		return
	}
	up.OnAuthFailure = func(uid string, kind upstream.ErrKind, msg string) {
		p.MarkTokenInvalid(uid, authFailureReason(kind, msg))
	}
}

// authFailureReason 组装「凭证失效」原因：分类 + 上游原文摘要（单行）。
// 上游原文是排障唯一线索，所以保留；但 HTML 401 页是多行的，折叠 + 截断后才放进
// 账号页 tooltip（否则一张拦截页会把弹层撑满）。
func authFailureReason(kind upstream.ErrKind, msg string) string {
	reason := "上游拒绝凭证（" + kind.String() + "）"
	if s := strings.TrimSpace(msg); s != "" {
		reason += "：" + truncateForReason(s)
	}
	return reason
}

// truncateForReason 把上游错误原文压成一行：折叠空白 + 截断 160 字节
// （logfmt.Truncate 按 rune 边界回退，不会切出乱码）。
func truncateForReason(s string) string {
	return logfmt.Truncate(strings.Join(strings.Fields(s), " "), 160)
}
