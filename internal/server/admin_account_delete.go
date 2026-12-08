// admin_account_delete.go 账号页「删除」：删除磁盘上的 auth 文件并立即对齐账号池。
//
// 为什么不是只从内存池移除：账号的真相在 auths 文件；只移内存会在下一次
// watcher/SyncToDir（5s）或重启时复活。这里删文件 → LoadDir → SyncToDir，池与
// state.json 同步更新；SyncToDir 的「账号离池」回调再把接入配置里的失效引用裁掉。
package server

import (
	"net/http"
	"os"
	"path/filepath"

	"wp/internal/auth"
)

// adminAccountDelete DELETE /admin/accounts/{uid} —— 永久删除账号文件。
func (h *Handler) adminAccountDelete(w http.ResponseWriter, r *http.Request) {
	uid, ok := adminUID(w, r)
	if !ok {
		return
	}
	if h.cfg.AuthDir == "" {
		writeOpenAIError(w, http.StatusNotImplemented, "not_implemented", "未配置 auth_dir，无法删除账号文件")
		return
	}
	files, err := auth.FindFilesByUID(h.cfg.AuthDir, uid)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "delete_failed", "扫描账号文件失败: "+err.Error())
		return
	}
	if len(files) == 0 {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "没有找到该账号的 auth 文件: "+uid)
		return
	}
	removed := make([]string, 0, len(files))
	var firstErr error
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed = append(removed, filepath.Base(f))
	}
	if firstErr != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "delete_failed",
			"部分账号文件删除失败: "+firstErr.Error())
		return
	}

	// 立即重扫并对齐池（不等待 5s watcher）：删除接口的响应返回时，
	// 内存池/state.json 已没有该账号，后续 /status 与选号都不会再看到它。
	auths, err := auth.LoadDir(h.cfg.AuthDir)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_failed", "账号文件已删除，但重扫目录失败: "+err.Error())
		return
	}
	h.cfg.Pool.SyncToDir(auths)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"uid":           uid,
		"removed_files": removed,
		"hint":          "账号文件已删除，内存池已同步；接入配置中的失效账号引用会随离池回调同步移除",
	})
}
