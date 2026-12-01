package webui

// audit_api.go：审计日志查询（仅管理员）。
//
// 审计记录由 store/audit.go 写入（登录、账号变更、机器等级、授权、
// 文件投放/下载、远程桌面、聊天室告警与公告……），此前只能连库查。
// 这里补一个只读接口：不做服务端筛选，直接返回最近 N 条，
// 由前端面板按分类与关键字本地过滤——审计是管理动作级别的数据量，
// 一次取几百条足够，也省得再写一套查询条件。

import (
	"net/http"
	"strconv"
)

const (
	auditDefaultLimit = 300
	auditMaxLimit     = 1000
)

// handleAuditList GET /api/audit?limit=300
func (s *Server) handleAuditList(w http.ResponseWriter, r *http.Request) {
	limit := auditDefaultLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if limit <= 0 {
		limit = auditDefaultLimit
	}
	if limit > auditMaxLimit {
		limit = auditMaxLimit
	}
	list, err := s.st.ListAudit(limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审计日志失败: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"entries": list, "limit": limit})
}
