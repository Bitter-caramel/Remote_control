/* 登录态：整个控制台由它决定何时启动。
   未登录时只有登录卡片，不构建任何面板；登录后按角色过滤左侧导航。

   角色：1 观察者（只读）/ 2 普通用户（可操作）/ 3 管理员（另有账号与机器管理）。
   前端隐藏只是为了界面清爽，真正的门禁在服务端：
   每个 /api/* 都会重新校验会话与角色。 */
(function () {
  "use strict";

  var UI = window.UI;

  var state = { userID: 0, username: "", displayName: "", role: 0, canOperate: false };

  var mask = document.getElementById("login");
  var form = document.getElementById("login-card");
  var userInput = document.getElementById("login-user");
  var passInput = document.getElementById("login-pass");
  var msgEl = document.getElementById("login-msg");
  var submitBtn = document.getElementById("login-submit");
  var toggleBtn = document.getElementById("login-toggle");

  /* 只记账号名，密码永远不落地：下次打开省得再想自己叫什么 */
  var REMEMBER_KEY = "ra.login.user";

  function recallUser() {
    try {
      return localStorage.getItem(REMEMBER_KEY) || "";
    } catch (e) {
      return ""; // 隐私模式下 localStorage 不可用
    }
  }

  function rememberUser(name) {
    try {
      if (name) localStorage.setItem(REMEMBER_KEY, name);
      else localStorage.removeItem(REMEMBER_KEY);
    } catch (e) {
      /* 存不进去也不影响登录 */
    }
  }

  if (toggleBtn && passInput) {
    toggleBtn.addEventListener("click", function () {
      var show = passInput.type === "password";
      passInput.type = show ? "text" : "password";
      toggleBtn.textContent = show ? "隐藏" : "显示";
      toggleBtn.title = show ? "隐藏密码" : "显示密码";
      passInput.focus();
    });
  }

  function roleName(role) {
    var hit = UI.ROLES.filter(function (r) { return r.value === role; })[0];
    return hit ? hit.label : "未登录";
  }

  /* 当前身份是否达到某个角色档位（面板按此决定是否出现在导航栏） */
  function can(minRole) { return state.role >= (minRole || 0); }

  function applyUser(u) {
    state.userID = u.user_id || 0;
    state.username = u.username;
    state.displayName = u.display_name || u.username;
    state.role = u.role;
    state.canOperate = !!u.can_operate;
  }

  function setMsg(text) {
    if (!msgEl) return;
    msgEl.textContent = text || "";
    msgEl.className = "login-msg" + (text ? " bad" : "");
  }

  function showLogin(message) {
    if (mask) mask.hidden = false;
    setMsg(message);
    if (userInput && !userInput.value) userInput.value = recallUser();
    if (passInput) {
      passInput.value = "";
      passInput.focus();
    }
  }

  function hideLogin() {
    if (mask) mask.hidden = true;
  }

  function setBusy(busy) {
    if (!submitBtn) return;
    submitBtn.disabled = busy;
    submitBtn.textContent = busy ? "登录中…" : "登录";
  }

  if (form) {
    form.addEventListener("submit", async function (ev) {
      ev.preventDefault();
      if (submitBtn && submitBtn.disabled) return;
      setBusy(true);
      setMsg("");
      try {
        var name = userInput.value.trim();
        applyUser(await UI.api.login(name, passInput.value));
        rememberUser(name);
        hideLogin();
        /* 外壳已启动说明这是会话失效后的重新登录：旧面板、旧连接都还在，
           原地接着用会看到上一个账号的残留数据，因此整体刷新重来。 */
        if (!UI.startShell()) location.reload();
      } catch (e) {
        setMsg(e.message || "登录失败");
      } finally {
        setBusy(false);
      }
    });
  }

  /* 会话失效（登出、被踢下线、超时）：由 api.js 在收到 401 时调用 */
  function expired() {
    var wasLoggedIn = state.role !== 0;
    state.role = 0;
    state.canOperate = false;
    if (wasLoggedIn) {
      showLogin("登录状态已失效，请重新登录");
    }
  }

  async function logout() {
    if (!window.confirm("确定退出登录？")) return;
    try {
      await UI.api.logout();
    } catch (e) {
      /* 会话可能已失效，忽略即可 */
    }
    location.reload();
  }

  async function boot() {
    try {
      applyUser(await UI.api.me());
      hideLogin();
      UI.startShell();
    } catch (e) {
      /* 首次打开尚未登录属于正常情况，api.js 已把 401 转过来了 */
      showLogin("");
    }
  }

  window.UI.session = {
    state: state,
    roleName: roleName,
    can: can,
    applyUser: applyUser,
    showLogin: showLogin,
    expired: expired,
    logout: logout,
    boot: boot,
  };
})();
