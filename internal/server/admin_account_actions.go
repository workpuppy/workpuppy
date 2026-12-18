// admin_account_actions.go 账号页顶部的「批量动作」端点：
//   - 一键刷新余额：把导入后从未打过上游的账号拉一次余额（导入的号 credits 常为 0）；
//   - 一键猫猫旅行：手动补一次自动任务（领养 / 派出 / 领奖闭环）。
//
// 以及「账号明细」弹窗里的单账号同步动作（签到 / 猫猫旅行）：与一键版共用调度器
// 状态机和防重入锁，只缩小处理范围并把这一次的真实结果同步返回。
package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"wp/internal/balancerefresh"
	"wp/internal/scheduler"
)

// adminRefreshBalances POST /admin/accounts/refresh —— 逐账号拉一次余额（只读）。
//
// 为什么需要：从旧平台导入的 auth 文件里**没有积分字段**，池里的 credits 只有在
// 签到 / 手动刷新 / 定时刷新后才有值；而积分日账本的「调整」也只有权威回写产生
// 负差额时才会出现。这里手动触发一轮，与定时任务共用 balancerefresh 的单飞锁：
//   - 串行 + 账号间 sleep，不打爆上游；
//   - 只调 billing 只读接口（UserResource），不碰签到；
//   - 结果回写池（credits / creditsExpiring），并顺手解冻"积分恢复"的冷却账号。
func (h *Handler) adminRefreshBalances(w http.ResponseWriter, r *http.Request) {
	res, err := balancerefresh.Refresh(context.Background(), h.cfg.Pool, h.cfg.Upstream)
	if errors.Is(err, balancerefresh.ErrBusy) {
		writeOpenAIError(w, http.StatusConflict, "busy", err.Error())
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "refresh_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": res.OK, "skipped": res.Skipped, "fail": res.Fail, "total": res.Total,
		"accounts": res.Rows,
		"hint":     "余额来自上游 billing 只读接口；导入的账号首次刷新后才有值",
	})
}

// adminTravelRun POST /admin/travel/run —— 手动补一次「猫猫旅行」巡检
// （领养 / 派出 / 领奖闭环），作为自动计划任务错过时的补偿。
//
// 同步调用会按账号节奏跑很久（每号几百毫秒 + 抖动），所以异步执行、立刻回 202：
// 前端只需要"已开始"，进度看账号页/日志。
func (h *Handler) adminTravelRun(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Scheduler == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "调度器未接线")
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("WARN: 手动猫猫旅行 panic: %v", rec)
			}
		}()
		h.cfg.Scheduler.RunTravelNow()
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{
		"started": true,
		"hint":    "已在后台执行一轮猫猫旅行（领养/派出/领奖）；结果看日志与账号页",
	})
}

// adminAccountCheckin POST /admin/accounts/{uid}/checkin —— 单账号同步签到。
//
// 200 表示「本次请求已处理完」：status=ok/already/fail/skipped 都在响应体里说明，
// 与一键签到一致——上游业务失败是账号级结果，不是接口故障。404=账号不在池内，
// 409=已有签到任务（手动或定时）正在执行，501=调度器未接线。
func (h *Handler) adminAccountCheckin(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "uid is required")
		return
	}
	if h.cfg.Scheduler == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "调度器未接线")
		return
	}
	oc, err := h.cfg.Scheduler.CheckinAccount(uid)
	switch {
	case errors.Is(err, scheduler.ErrBusy):
		writeOpenAIError(w, http.StatusConflict, "busy", "已有签到任务正在执行，请稍后再试")
	case errors.Is(err, scheduler.ErrAccountNotFound):
		writeOpenAIError(w, http.StatusNotFound, "not_found", "account not found: "+uid)
	case err != nil:
		writeOpenAIError(w, http.StatusInternalServerError, "checkin_failed", err.Error())
	default:
		writeJSON(w, http.StatusOK, oc)
	}
}

// adminAccountTravel POST /admin/accounts/{uid}/travel —— 单账号同步猫猫旅行。
//
// 与一键旅行的异步 202 不同：单号就等这一趟结束，按钮才能按真实结果反馈并刷新快照。
// 状态码约定同单账号签到；旅行中的暂停/跳过/上游失败也放在 200 的 status/detail 里。
func (h *Handler) adminAccountTravel(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.PathValue("uid"))
	if uid == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "uid is required")
		return
	}
	if h.cfg.Scheduler == nil {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "调度器未接线")
		return
	}
	oc, err := h.cfg.Scheduler.TravelAccount(uid)
	switch {
	case errors.Is(err, scheduler.ErrTravelBusy):
		writeOpenAIError(w, http.StatusConflict, "busy", "该账号的猫猫旅行正在进行中，请稍后重试")
	case errors.Is(err, scheduler.ErrAccountNotFound):
		writeOpenAIError(w, http.StatusNotFound, "not_found", "account not found: "+uid)
	case err != nil:
		writeOpenAIError(w, http.StatusInternalServerError, "travel_failed", err.Error())
	default:
		writeJSON(w, http.StatusOK, oc)
	}
}
