package webui

// me_api.go：与「当前登录者自己」相关的设置接口。
//
// 与 admin.go 的区别：那里是管理员改别人，这里只能改自己，
// 因此不需要角色门禁，但仍要校验旧口令这类「本人确认」。

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"remoteassist-helper/internal/auth"
	"remoteassist-helper/internal/store"
)

const displayNameLimit = 24 // 显示名最大字符数（够用又不至于把列表挤爆）

// handleProfile POST /api/me/profile
// 修改自己的显示名。显示名只影响界面展示，不改权限、不失效令牌。
func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	var in struct {
		DisplayName string `json:"display_name"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.DisplayName)
	if name == "" {
		writeError(w, http.StatusBadRequest, "显示名不能为空")
		return
	}
	if utf8.RuneCountInString(name) > displayNameLimit {
		writeError(w, http.StatusBadRequest, "显示名过长（最多 24 字）")
		return
	}
	if err := s.st.SetUserDisplayName(id.UserID, name); err != nil {
		writeError(w, http.StatusInternalServerError, "保存显示名失败: "+err.Error())
		return
	}
	s.audit(id, r, store.ActionProfile, "", "显示名改为 "+name)

	info := newSessionInfo(id)
	info.DisplayName = name
	writeJSON(w, info)
}

// handlePassword POST /api/me/password
// 修改自己的口令：必须提供旧口令；成功后该账号所有旧令牌失效（含当前这条）。
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	var in struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.NewPassword == "" {
		writeError(w, http.StatusBadRequest, "新口令不能为空")
		return
	}

	acct, err := s.st.AccountByID(id.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取账号失败: "+err.Error())
		return
	}
	if !auth.Verify(in.OldPassword, acct.Salt, acct.PasswordHash, acct.Iterations) {
		writeError(w, http.StatusForbidden, "当前口令不正确")
		return
	}
	hash, salt, iterations, err := auth.HashPassword(in.NewPassword)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.st.SetUserPassword(id.UserID, hash, salt, iterations); err != nil {
		writeError(w, http.StatusInternalServerError, "保存新口令失败: "+err.Error())
		return
	}
	// 初始口令/被重置口令只认「本人改过一次」，此处顺手清掉强制改密标记
	if err := s.st.SetMustChangePassword(id.UserID, false); err != nil {
		writeError(w, http.StatusInternalServerError, "更新口令状态失败: "+err.Error())
		return
	}
	s.audit(id, r, store.ActionSelfPassword, "", "修改自己的登录口令")

	// 旧令牌已随 token_version 一起失效，顺手把浏览器 Cookie 也清掉，
	// 前端据此直接切回登录页，而不是等下一次请求 401。
	auth.ClearSessionCookie(w)
	writeJSON(w, map[string]string{
		"status":  "ok",
		"message": "口令已更新，请用新口令重新登录",
	})
}
