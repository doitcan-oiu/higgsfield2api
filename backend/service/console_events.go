package service

import (
	"errors"
	"net/http"
	"strconv"

	"higgsfield2api/backend/adminrepo"
)

func (c *console) registerEventDeletion(mux *http.ServeMux) {
	remove := func(w http.ResponseWriter, r *http.Request, ids []int64) {
		n, err := c.repo.DeleteEvents(r.Context(), ids)
		if errors.Is(err, adminrepo.ErrEventIDs) {
			apiError(w, 400, "invalid_log_ids", err.Error())
			return
		}
		c.respond(w, map[string]int64{"deleted": n}, err)
	}
	mux.HandleFunc("DELETE /admin/api/logs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			apiError(w, 400, "invalid_log_id", "日志 ID 必须为正整数")
			return
		}
		remove(w, r, []int64{id})
	})
	mux.HandleFunc("POST /admin/api/logs/delete", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			IDs []int64 `json:"ids"`
		}
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 8<<10), &p); err != nil {
			apiError(w, 400, "invalid_log_ids", "请提交包含正整数日志 ID 的 ids 数组")
			return
		}
		remove(w, r, p.IDs)
	})
}
