/* 运维聊天室：公共频道（类似微信群聊，但面向安全运维/普通运维）。
   形态：单频道 + 运维定制——告警卡片、管理员公告置顶、斜杠命令。

   数据流：
     - 历史用 REST 分页（向上翻页拿更早的消息）；
     - 实时用 /api/chat/ws 只收推送（新消息 / 撤回 / 在线成员）；
     - 发送走 REST，权限错误能拿到明确提示，而不是「消息凭空消失」。 */
(function () {
  "use strict";

  var UI = window.UI;
  var PAGE = 50;
  var MAX_LEN = 2000;

  var COMMANDS = [
    { cmd: "/who", desc: "在线成员" },
    { cmd: "/online", desc: "在线机器" },
    { cmd: "/bots", desc: "机器概况" },
    { cmd: "/ctx", desc: "我的上下文" },
    { cmd: "/alert", desc: "发布告警", needOperate: true, arg: true },
    { cmd: "/notice", desc: "发布公告", minRole: 3, arg: true },
    { cmd: "/help", desc: "命令帮助" },
  ];

  function pad(n) { return n < 10 ? "0" + n : String(n); }

  function timeText(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) return "";
    var now = new Date();
    var hm = pad(d.getHours()) + ":" + pad(d.getMinutes());
    if (d.toDateString() === now.toDateString()) return hm;
    return (d.getMonth() + 1) + "-" + pad(d.getDate()) + " " + hm;
  }

  function initial(name) {
    var s = (name || "?").trim();
    return s ? s.slice(0, 1).toUpperCase() : "?";
  }

  function mount(ctx) {
    var sideHead = ctx.sideHead, sideBody = ctx.sideBody, stage = ctx.stage;
    var me = UI.session.state;

    var messages = [];   // 已加载的消息（时间正序）
    var seen = {};       // 已渲染的消息 ID，避免 REST 与 WS 重复
    var peers = [];
    var hasMore = true;
    var sending = false;
    var disposed = false;
    var mode = "text";   // text | alert | notice
    var ws = null;
    var retry = 0;
    var retryTimer = null;

    /* ---------- 骨架 ---------- */

    var statusEl = UI.el("span", "status", "连接中…");
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "运维频道"), UI.el("span", "grow"), statusEl);

    var noticeEl = UI.el("div", "chat-notice");
    noticeEl.hidden = true;
    var noticeText = UI.el("span", "cn-text", "");
    var noticeMeta = UI.el("span", "cn-meta", "");
    noticeEl.append(UI.el("span", "cn-label", "置顶公告"), noticeText, noticeMeta);

    var logEl = UI.el("div", "chat-log");
    var emptyEl = UI.el("div", "chat-empty", "还没有消息，先打个招呼吧。");

    var moreWrap = UI.el("div", "chat-more");
    var moreBtn = UI.el("button", "icon-btn", "加载更早的消息");
    moreWrap.append(moreBtn);
    moreWrap.hidden = true;

    var body = UI.el("div", "chat-body");
    body.append(noticeEl, logEl);

    /* 输入区 */
    var modeBar = UI.el("div", "chat-compose-tools");
    var textBtn = UI.el("button", "icon-btn chat-mode-btn active", "发言");
    var alertBtn = UI.el("button", "icon-btn chat-mode-btn danger", "告警");
    var noticeBtn = UI.el("button", "icon-btn chat-mode-btn", "公告");
    var botSel = null;
    var hint = UI.el("span", "chat-hint", "Enter 发送 · Shift+Enter 换行");

    if (me.canOperate) {
      modeBar.append(textBtn, alertBtn);
      botSel = UI.el("select", "input chat-botsel");
      botSel.hidden = true;
      botSel.append(UI.el("option", null, "不指定机器"));
      UI.api.bots().then(function (list) {
        if (disposed) return;
        (list || []).forEach(function (b) {
          var opt = UI.el("option", null, (b.name || b.id) + "（" + b.id + "）");
          opt.value = b.id;
          botSel.append(opt);
        });
      }).catch(function () { /* 机器列表拿不到时仍可发不带机器的告警 */ });
      modeBar.append(botSel);
    } else {
      modeBar.append(textBtn);
    }
    if (me.role >= 3) {
      modeBar.append(noticeBtn);
    }
    modeBar.append(UI.el("span", "grow"), hint);

    var input = document.createElement("textarea");
    input.className = "input chat-input";
    input.rows = 2;
    input.maxLength = MAX_LEN;
    input.placeholder = "说点什么…（输入 / 可以查看运维命令）";

    var sendBtn = UI.el("button", "primary-btn chat-send", "发送");
    var row = UI.el("div", "chat-row");
    row.append(input, sendBtn);
    var compose = UI.el("div", "chat-compose");
    compose.append(modeBar, row);

    stage.append(head, body, compose);

    /* ---------- 消息渲染 ---------- */

    function makeItem(m) {
      var isSystem = m.kind === "system";
      var item = UI.el("div", "chat-item" +
        (isSystem ? " system" : "") +
        (m.kind === "alert" ? " alert" : "") +
        (m.kind === "notice" ? " notice" : "") +
        (m.user_id && m.user_id === me.userID ? " mine" : ""));
      if (!isSystem) {
        item.append(UI.el("div", "chat-avatar", initial(m.display_name || m.username)));
      }

      var main = UI.el("div", "chat-main");
      var meta = UI.el("div", "chat-meta");
      if (isSystem) {
        meta.append(UI.el("span", "chat-name", "系统"));
      } else {
        meta.append(UI.el("span", "chat-name", m.display_name || m.username));
        meta.append(UI.el("span", "chat-tag role-" + (m.role || 1), m.role_name || "成员"));
      }
      if (m.kind === "alert") meta.append(UI.el("span", "chat-tag alert", "告警"));
      if (m.kind === "notice") meta.append(UI.el("span", "chat-tag notice", "公告"));
      if (m.bot_id) meta.append(UI.el("span", "chat-tag", "机器 " + m.bot_id));
      if (m.at) meta.append(UI.el("span", "chat-time", timeText(m.at)));

      // 撤回：本人随时可撤，管理员可撤任意一条
      if (m.id && !isSystem && (m.user_id === me.userID || me.role >= 3)) {
        var ops = UI.el("div", "chat-ops");
        var del = UI.el("button", "icon-btn", "撤回");
        del.title = "撤回这条消息";
        del.addEventListener("click", function () { remove(m.id, del); });
        ops.append(del);
        meta.append(ops);
      }

      main.append(meta, UI.el("div", "chat-text", m.body));
      item.append(main);
      return item;
    }

    function nearBottom() {
      return logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 80;
    }

    function scrollBottom() {
      logEl.scrollTop = logEl.scrollHeight;
    }

    function appendMessage(m, opts) {
      if (m.id) {
        if (seen[m.id]) return;
        seen[m.id] = true;
      }
      messages.push(m);
      if (emptyEl.parentNode) emptyEl.remove();
      var stick = nearBottom() || (m.user_id && m.user_id === me.userID) || m.kind === "alert";
      logEl.append(makeItem(m));
      if (!opts || opts.scroll !== false) {
        if (stick) scrollBottom();
      }
    }

    function renderAll(list) {
      logEl.textContent = "";
      logEl.append(moreWrap);
      seen = {};
      messages = [];
      if (!list || list.length === 0) {
        logEl.append(emptyEl);
        return;
      }
      list.forEach(function (m) {
        if (m.id) {
          if (seen[m.id]) return;
          seen[m.id] = true;
        }
        messages.push(m);
      });
      var frag = document.createDocumentFragment();
      messages.forEach(function (m) { frag.append(makeItem(m)); });
      logEl.append(frag);
      scrollBottom();
    }

    function setNotice(m) {
      // 公告条会出现/消失、改变日志区高度；原先贴着底部的话要跟着补回底部，
      // 否则最新一条消息会被输入框挡住半截。
      var stick = nearBottom();
      if (!m) {
        noticeEl.hidden = true;
      } else {
        noticeEl.hidden = false;
        noticeText.textContent = m.body;
        noticeMeta.textContent = (m.display_name || m.username || "管理员") + " · " + timeText(m.at);
      }
      if (stick) scrollBottom();
    }

    async function remove(id, btn) {
      btn.disabled = true;
      try {
        await UI.api.chatDelete(id);
        // WS 在线时由广播统一删除；断线状态下本地直接删，避免界面残留
        if (!ws || ws.readyState !== WebSocket.OPEN) {
          handleEvent({ type: "deleted", id: id });
        }
      } catch (e) {
        if (!disposed) setStatus("撤回失败: " + e.message, "bad");
        btn.disabled = false;
      }
    }

    /* ---------- 侧栏：成员与命令 ---------- */

    function renderSide() {
      sideBody.textContent = "";

      var card = UI.el("div", "chat-side-card");
      card.append(
        UI.el("div", "chat-side-name", "运维公共频道"),
        UI.el("div", "chat-side-desc",
          "所有已登录成员可见。告警需普通用户及以上，公告仅管理员；消息保存在数据库中。")
      );
      sideBody.append(card);

      sideBody.append(UI.el("div", "chat-side-title", "在线成员（" + peers.length + "）"));
      if (peers.length === 0) {
        sideBody.append(UI.el("div", "chat-side-empty", "暂无其他在线成员"));
      } else {
        peers.forEach(function (p) {
          var row = UI.el("div", "chat-member");
          var dot = UI.el("span", "dot" + (p.user_id === me.userID ? "" : " off"));
          var name = UI.el("span", "chat-member-name", p.display);
          if (p.conns > 1) name.textContent += " ×" + p.conns;
          row.append(dot, name, UI.el("span", "chat-member-role", p.role_name));
          if (p.user_id === me.userID) row.title = "这是你自己";
          sideBody.append(row);
        });
      }

      sideBody.append(UI.el("div", "chat-side-title", "快捷命令"));
      COMMANDS.forEach(function (c) {
        if (c.needOperate && !me.canOperate) return;
        if (c.minRole && me.role < c.minRole) return;
        var row = UI.el("div", "chat-cmd");
        row.append(UI.el("code", null, c.cmd), UI.el("span", "desc", c.desc));
        row.title = "点击填入输入框：" + c.cmd;
        UI.clickable(row, function () {
          input.value = c.arg ? c.cmd + " " : c.cmd;
          input.focus();
        });
        sideBody.append(row);
      });
    }

    sideHead.append(UI.el("span", "title", "频道"), UI.el("span", "grow"));

    /* ---------- 发送与模式 ---------- */

    function setMode(next) {
      mode = next;
      textBtn.classList.toggle("active", mode === "text");
      alertBtn.classList.toggle("active", mode === "alert");
      noticeBtn.classList.toggle("active", mode === "notice");
      if (botSel) botSel.hidden = mode !== "alert";
      if (mode === "alert") {
        input.placeholder = "描述告警现象，例如：/alert @" + "机器ID 磁盘使用率 98%";
      } else if (mode === "notice") {
        input.placeholder = "公告内容会置顶展示给所有人";
      } else {
        input.placeholder = "说点什么…（输入 / 可以查看运维命令）";
      }
      input.focus();
    }

    function setStatus(text, cls) {
      statusEl.textContent = text;
      statusEl.className = "status" + (cls ? " " + cls : "");
    }

    async function send() {
      var text = input.value.trim();
      if (!text || sending) return;
      sending = true;
      sendBtn.disabled = true;
      var botID = mode === "alert" && botSel ? botSel.value : "";
      try {
        var res = await UI.api.chatSend(mode, text, botID);
        input.value = "";
        (res.messages || []).forEach(function (m) { appendMessage(m); });
        if (mode !== "text") setMode("text");
        input.focus();
      } catch (e) {
        if (!disposed) setStatus("发送失败: " + e.message, "bad");
      } finally {
        sending = false;
        sendBtn.disabled = false;
      }
    }

    /* ---------- 历史与实时通道 ---------- */

    async function loadLatest() {
      var res;
      try {
        res = await UI.api.chatMessages(0, PAGE);
      } catch (e) {
        if (!disposed) setStatus("读取消息失败: " + e.message, "bad");
        return;
      }
      if (disposed) return;
      var list = (res && res.messages) || [];
      hasMore = list.length >= PAGE;
      moreWrap.hidden = !hasMore;
      renderAll(list);
      // 最新公告：从已加载消息里找，避免额外请求
      var notice = null;
      for (var i = list.length - 1; i >= 0; i--) {
        if (list[i].kind === "notice") { notice = list[i]; break; }
      }
      setNotice(notice);
    }

    async function loadMore() {
      if (!hasMore || messages.length === 0) return;
      moreBtn.disabled = true;
      var before = messages[0].id;
      var res;
      try {
        res = await UI.api.chatMessages(before, PAGE);
      } catch (e) {
        if (!disposed) setStatus("加载更早消息失败: " + e.message, "bad");
        moreBtn.disabled = false;
        return;
      }
      if (disposed) return;
      var list = (res && res.messages) || [];
      hasMore = list.length >= PAGE;
      moreWrap.hidden = !hasMore;
      moreBtn.disabled = false;
      if (list.length === 0) return;

      var prevHeight = logEl.scrollHeight;
      messages = list.concat(messages);
      var anchor = moreWrap.nextSibling;
      var frag = document.createDocumentFragment();
      list.forEach(function (m) {
        if (m.id) {
          if (seen[m.id]) return;
          seen[m.id] = true;
        }
        frag.append(makeItem(m));
      });
      logEl.insertBefore(frag, anchor);
      // 保持视觉位置不跳：补上新增内容的高度
      logEl.scrollTop += logEl.scrollHeight - prevHeight;
    }

    function handleEvent(ev) {
      switch (ev.type) {
        case "hello":
          peers = ev.users || [];
          renderSide();
          if (ev.notice) setNotice(ev.notice);
          break;
        case "presence":
          peers = ev.users || [];
          renderSide();
          break;
        case "message":
          if (ev.message) {
            appendMessage(ev.message);
            if (ev.message.kind === "notice") setNotice(ev.message);
          }
          break;
        case "deleted":
          if (ev.id) {
            messages = messages.filter(function (m) { return m.id !== ev.id; });
            delete seen[ev.id];
            // 重新渲染成本很低（一页最多 50 条），比给每个节点打 ID 标记更简单
            var keepScroll = logEl.scrollTop;
            renderAll(messages);
            logEl.scrollTop = keepScroll;
            if (messages.length === 0 && !emptyEl.parentNode) logEl.append(emptyEl);
            var notice = null;
            for (var i = messages.length - 1; i >= 0; i--) {
              if (messages[i].kind === "notice") { notice = messages[i]; break; }
            }
            setNotice(notice);
          }
          break;
        case "bye":
          setStatus("登录状态已失效，请重新登录", "bad");
          if (ws) ws.close();
          break;
      }
    }

    function connect() {
      if (disposed) return;
      setStatus("连接中…", "");
      var proto = location.protocol === "https:" ? "wss:" : "ws:";
      ws = new WebSocket(proto + "//" + location.host + "/api/chat/ws");
      ws.onopen = function () {
        retry = 0;
        if (!disposed) setStatus("实时已连接", "ok");
      };
      ws.onmessage = function (e) {
        if (disposed) return;
        var ev = null;
        try { ev = JSON.parse(e.data); } catch (err) { return; }
        handleEvent(ev);
      };
      ws.onclose = function () {
        ws = null;
        if (disposed) return;
        setStatus("实时连接断开，正在重连…", "bad");
        var wait = Math.min(1000 * Math.pow(2, retry++), 8000);
        retryTimer = setTimeout(connect, wait);
      };
      ws.onerror = function () {
        try { ws.close(); } catch (e) { /* 忽略：onclose 会处理重连 */ }
      };
    }

    /* ---------- 事件绑定 ---------- */

    moreBtn.addEventListener("click", loadMore);
    sendBtn.addEventListener("click", send);
    textBtn.addEventListener("click", function () { setMode("text"); });
    alertBtn.addEventListener("click", function () { setMode("alert"); });
    noticeBtn.addEventListener("click", function () { setMode("notice"); });
    input.addEventListener("keydown", function (e) {
      if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        send();
      }
    });

    /* ---------- 启动 ---------- */

    renderSide();
    setMode("text");
    loadLatest();
    connect();

    return function dispose() {
      disposed = true;
      if (retryTimer) clearTimeout(retryTimer);
      if (ws) {
        try { ws.close(); } catch (e) { /* 忽略 */ }
      }
    };
  }

  UI.registerPanel({
    id: "chat",
    name: "聊天室",
    icon: "chat",
    order: 10,
    mount: mount,
  });
})();
