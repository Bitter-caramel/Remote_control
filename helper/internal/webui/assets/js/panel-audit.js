/* 审计日志（仅管理员）：谁在什么时候改了什么。
   服务端把登录、账号变更、机器等级、授权、文件投放、桌面接入、聊天室告警等都写进
   audit_log 表；这里只做只读展示：一次取最近若干条，按分类与关键字在本地过滤。
   记录只增不改，删除账号后历史署名仍保留（服务端写入时冗余存了账号名）。 */
(function () {
  "use strict";

  var UI = window.UI;

  /* 动作 → [中文标签, 分类]。键与服务端 store/audit.go 的 Action* 常量一一对应，
     新增动作时两边一起补；未知动作直接显示原始键名，不会漏记录。 */
  var ACTIONS = {
    login: ["登录", "auth"],
    login_failed: ["登录失败", "auth"],
    logout: ["登出", "auth"],
    profile: ["改显示名", "auth"],
    self_password: ["修改口令", "auth"],

    user_create: ["新建账号", "account"],
    user_role: ["调整角色", "account"],
    user_password: ["重置口令", "account"],
    user_disabled: ["启用/停用账号", "account"],
    user_delete: ["删除账号", "account"],

    bot_min_role: ["机器可见等级", "machine"],
    bot_note: ["机器备注", "machine"],
    bot_token_reset: ["重置接入令牌", "machine"],

    ctx_open: ["打开上下文", "context"],
    ctx_request: ["申请观看/接续", "context"],
    ctx_answer: ["处理申请", "context"],
    ctx_grant: ["授权", "context"],
    ctx_revoke: ["收回授权", "context"],
    watch_default: ["默认可看", "context"],

    replay_policy: ["回放策略", "ops"],
    file_put: ["投放文件", "ops"],
    file_get: ["下载文件", "ops"],
    rd_connect: ["接入远程桌面", "ops"],
    rd_control: ["取得桌面操控权", "ops"],

    chat_alert: ["发布告警", "chat"],
    chat_notice: ["发布公告", "chat"],
    chat_file: ["上传聊天文件", "chat"],
  };

  var GROUPS = [
    { id: "", name: "全部" },
    { id: "auth", name: "登录与本人" },
    { id: "account", name: "账号管理" },
    { id: "machine", name: "机器管理" },
    { id: "context", name: "上下文授权" },
    { id: "ops", name: "文件 / 桌面 / 回放" },
    { id: "chat", name: "聊天室" },
  ];

  function actionLabel(action) {
    var hit = ACTIONS[action];
    return hit ? hit[0] : action || "未知动作";
  }

  function actionGroup(action) {
    var hit = ACTIONS[action];
    return hit ? hit[1] : "";
  }

  function mount(ctx) {
    var sideHead = ctx.sideHead, sideBody = ctx.sideBody, stage = ctx.stage;

    var entries = []; // 最近一次拉到的全部记录
    var group = ""; // 当前分类（空串 = 全部）
    var keyword = "";
    var disposed = false;

    var statusEl = UI.el("span", "status", "");
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "审计日志"), UI.el("span", "grow"), statusEl);

    var toolbar = UI.el("div", "stage-toolbar");
    var search = UI.el("input", "input");
    search.placeholder = "搜索账号 / 目标 / 详情 / IP（Esc 清空）";
    search.title = "输入即过滤";
    toolbar.append(search, UI.el("span", "grow"));
    stage.append(head, toolbar);

    var body = UI.el("div", "stage-body audit-body");
    stage.append(body);

    var refreshBtn = UI.el("button", "icon-btn", "刷新");
    refreshBtn.title = "重新拉取最近的审计记录";
    refreshBtn.addEventListener("click", function () { load(); });
    sideHead.append(UI.el("span", "title", "分类"), UI.el("span", "grow"), refreshBtn);

    var groupList = UI.el("div", "audit-groups");
    var note = UI.el("div", "side-note");
    note.append(
      UI.el("div", "side-note-title", "只读"),
      UI.el("div", "side-note-text",
        "审计记录只增不改，不提供删除入口；这里只展示最近 " +
        "500 条，更早的记录请连库查 audit_log 表。")
    );
    sideBody.append(groupList, note);

    function setStatus(text, bad) {
      statusEl.textContent = text || "";
      statusEl.className = "status" + (bad ? " bad" : "");
    }

    function filtered() {
      var kw = keyword.trim().toLowerCase();
      return entries.filter(function (e) {
        if (group && actionGroup(e.action) !== group) return false;
        if (!kw) return true;
        var text = [e.username, e.target, e.detail, e.ip, e.action]
          .join(" ").toLowerCase();
        return text.indexOf(kw) >= 0;
      });
    }

    function renderGroups() {
      var counts = {};
      entries.forEach(function (e) {
        var g = actionGroup(e.action);
        counts[g] = (counts[g] || 0) + 1;
      });
      groupList.textContent = "";
      GROUPS.forEach(function (g) {
        var n = g.id ? (counts[g.id] || 0) : entries.length;
        var row = UI.el("div", "row" + (g.id === group ? " active" : ""));
        row.append(UI.el("span", "dot"));
        var main = UI.el("div", "row-main");
        main.append(
          UI.el("div", "row-title", g.name),
          UI.el("div", "row-sub", n + " 条")
        );
        row.append(main);
        UI.clickable(row, function () {
          group = g.id;
          renderGroups();
          renderList();
        });
        groupList.append(row);
      });
    }

    function renderList() {
      var rows = filtered();
      body.textContent = "";
      if (rows.length === 0) {
        body.append(UI.empty({
          icon: "empty",
          title: entries.length ? "没有匹配的审计记录" : "还没有审计记录",
          hint: entries.length
            ? "换个分类，或清空搜索关键字再试。"
            : "登录、改账号、改机器等级、授权等操作都会自动记录在这里。",
        }));
        return;
      }
      var list = UI.el("div", "audit-list");
      rows.forEach(function (e) {
        var row = UI.el("div", "audit-row" + (e.action === "login_failed" ? " bad" : ""));
        row.append(UI.el("span", "audit-time", UI.fmt.short(e.at)));
        row.append(UI.el("span", "audit-who", e.username || "—"));
        row.append(UI.el("span", "audit-act", actionLabel(e.action)));

        var main = UI.el("div", "audit-main");
        if (e.target) main.append(UI.el("span", "audit-target", e.target));
        if (e.detail) main.append(UI.el("span", "audit-detail", e.detail));
        row.append(main);

        row.append(UI.el("span", "audit-ip", e.ip || "—"));
        row.title = [UI.fmt.dateTime(e.at), actionLabel(e.action), e.target, e.detail]
          .filter(Boolean).join(" · ");
        list.append(row);
      });
      body.append(list);
    }

    function paint() {
      setStatus(entries.length + " 条（最近）");
      renderGroups();
      renderList();
    }

    async function load() {
      refreshBtn.disabled = true;
      setStatus("读取中…");
      try {
        var res = await UI.api.audit(500);
        if (disposed) return;
        entries = (res && res.entries) || [];
        paint();
      } catch (e) {
        if (!disposed) setStatus("读取失败: " + e.message, true);
      } finally {
        if (!disposed) refreshBtn.disabled = false;
      }
    }

    var timer = null;
    search.addEventListener("input", function () {
      clearTimeout(timer);
      timer = setTimeout(function () {
        keyword = search.value;
        renderList();
      }, 120);
    });
    /* Esc 清空关键字，与机器页一致 */
    search.addEventListener("keydown", function (e) {
      if (e.key !== "Escape" || !search.value) return;
      search.value = "";
      keyword = "";
      renderList();
    });

    search.focus();
    load();

    return function dispose() {
      disposed = true;
      clearTimeout(timer);
    };
  }

  UI.registerPanel({
    id: "audit",
    name: "审计",
    icon: "audit",
    order: 60,
    minRole: 3,
    mount: mount,
  });
})();
