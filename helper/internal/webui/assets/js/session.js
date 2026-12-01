/* 登录态：整个控制台由它决定何时启动。
   未登录时只有登录卡片，不构建任何面板；登录后按角色过滤左侧导航。

   角色：1 观察者（只读）/ 2 普通用户（可操作）/ 3 管理员（另有账号与机器管理）。
   前端隐藏只是为了界面清爽，真正的门禁在服务端：
   每个 /api/* 都会重新校验会话与角色。 */
(function () {
  "use strict";

  var UI = window.UI;

  var state = {
    userID: 0, username: "", displayName: "", role: 0, canOperate: false,
    mustChange: false,
  };

  var mask = document.getElementById("login");
  var form = document.getElementById("login-card");
  var userInput = document.getElementById("login-user");
  var passInput = document.getElementById("login-pass");
  var msgEl = document.getElementById("login-msg");
  var submitBtn = document.getElementById("login-submit");
  var toggleBtn = document.getElementById("login-toggle");

  /* 强制改密卡片：初始口令或被管理员重置的口令，登录后必须先改掉 */
  var chpwMask = document.getElementById("chpw");
  var chpwForm = document.getElementById("chpw-card");
  var chpwOld = document.getElementById("chpw-old");
  var chpwNew = document.getElementById("chpw-new");
  var chpwNew2 = document.getElementById("chpw-new2");
  var chpwMsg = document.getElementById("chpw-msg");
  var chpwSubmit = document.getElementById("chpw-submit");
  var chpwLogout = document.getElementById("chpw-logout");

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
    state.mustChange = !!u.must_change_password;
  }

  function setMsg(text) {
    if (!msgEl) return;
    msgEl.textContent = text || "";
    msgEl.className = "login-msg" + (text ? " bad" : "");
  }

  function showLogin(message) {
    if (chpwMask) chpwMask.hidden = true;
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

  function setChpwMsg(text, bad) {
    if (!chpwMsg) return;
    chpwMsg.textContent = text || "";
    chpwMsg.className = "login-msg" + (bad ? " bad" : "");
  }

  /* 强制改密：不构建任何面板，只留这一张卡片。
     oldValue 用于把刚输入的口令直接填进去，省得再输一遍。 */
  function showChpw(oldValue) {
    hideLogin();
    if (chpwMask) chpwMask.hidden = false;
    if (chpwOld) chpwOld.value = oldValue || "";
    if (chpwNew) chpwNew.value = "";
    if (chpwNew2) chpwNew2.value = "";
    setChpwMsg("");
    var focusEl = oldValue ? chpwNew : chpwOld;
    if (focusEl) focusEl.focus();
  }

  function hideChpw() {
    if (chpwMask) chpwMask.hidden = true;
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
        var pw = passInput.value;
        applyUser(await UI.api.login(name, pw));
        rememberUser(name);
        /* 初始口令 / 被重置的口令：先改口令，改完再登录 */
        if (state.mustChange) {
          showChpw(pw);
          return;
        }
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

  if (chpwForm) {
    chpwForm.addEventListener("submit", async function (ev) {
      ev.preventDefault();
      if (chpwSubmit && chpwSubmit.disabled) return;
      setChpwMsg("");
      if (!chpwOld.value) {
        setChpwMsg("请输入当前口令", true);
        return;
      }
      if (chpwNew.value.length < 6) {
        setChpwMsg("新口令至少 6 位", true);
        return;
      }
      if (chpwNew.value !== chpwNew2.value) {
        setChpwMsg("两次输入的新口令不一致", true);
        return;
      }
      if (chpwSubmit) {
        chpwSubmit.disabled = true;
        chpwSubmit.textContent = "提交中…";
      }
      try {
        var res = await UI.api.changePassword(chpwOld.value, chpwNew.value);
        /* 服务端已清掉 Cookie 与强制改密标记：回登录页用新口令重新登录 */
        state.mustChange = false;
        hideChpw();
        showLogin((res && res.message) || "口令已更新，请用新口令重新登录");
      } catch (e) {
        setChpwMsg(e.message || "修改口令失败", true);
      } finally {
        if (chpwSubmit) {
          chpwSubmit.disabled = false;
          chpwSubmit.textContent = "修改并重新登录";
        }
      }
    });
  }

  /* 改密卡片上的退出：登录错了账号时不必先改口令再登出（服务端此时只放行登出） */
  if (chpwLogout) {
    chpwLogout.addEventListener("click", async function () {
      if (chpwLogout.disabled) return;
      chpwLogout.disabled = true;
      try {
        await UI.api.logout();
      } catch (e) {
        /* 会话可能已失效，忽略即可 */
      }
      state.mustChange = false;
      hideChpw();
      showLogin("");
      chpwLogout.disabled = false;
    });
  }

  /* 会话失效（登出、被踢下线、超时）：由 api.js 在收到 401 时调用 */
  function expired() {
    var wasLoggedIn = state.role !== 0;
    state.role = 0;
    state.canOperate = false;
    state.mustChange = false;
    hideChpw();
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
      if (state.mustChange) {
        showChpw("");
        return;
      }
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
