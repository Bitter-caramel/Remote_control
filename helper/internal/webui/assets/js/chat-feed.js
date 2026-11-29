/* 聊天实时通道与未读统计（面板之外的公共能力）。

   为什么单独一层：聊天室面板只有被点开时才挂载，但「别人@我」必须
   在其它面板（终端、日志、管理）也能提醒；如果连接和计数都写在面板里，
   离开聊天室就什么都收不到。于是：
     - 整个页面只维持一条 /api/chat/ws 连接（服务端在线成员按连接数聚合，
       多开一条会把自己显示成「×2」）；
     - 面板挂载时订阅事件、卸载时退订，连接本身不中断；
     - 未读与「最后已读消息 ID」记录在这里，通过 UI.badge 反映到左侧导航。

   已读位置按账号存在 localStorage（只影响本浏览器），换账号不会串。 */
(function () {
  "use strict";

  var UI = window.UI;
  var READ_KEY = "ra.chat.read."; // 每个账号的已读位置（最后一条看过的消息 ID）
  var SYNC_PAGE = 200;           // 补齐未读时每页条数（服务端上限 200）
  var SYNC_MAX = 1000;           // 一次最多补这么多，离线很久时不至于刷爆

  var listeners = [];
  var statusFns = [];
  var started = false;
  var stopped = false;   // 登录态失效后不再重连
  var ws = null;
  var retry = 0;
  var retryTimer = null;
  var status = "closed"; // closed | connecting | open | bad
  var peerList = [];
  var latestNotice = null;
  var lastRead = 0;
  var unread = 0;
  var hot = false;       // 未读里是否有 @我
  var countedUpTo = 0;   // 已计过数的最新消息 ID（WS 与补齐会重复看到同一条，用高水位去重）
  var synced = false;
  var syncing = false;

  function state() {
    return (UI.session && UI.session.state) || { userID: 0, role: 0, displayName: "", username: "" };
  }

  function readKey() { return READ_KEY + (state().userID || 0); }

  function loadRead() {
    lastRead = 0;
    try {
      var v = parseInt(localStorage.getItem(readKey()), 10);
      if (!isNaN(v) && v > 0) lastRead = v;
    } catch (e) {
      /* 隐私模式禁用 localStorage：当作没读过，只是不跨刷新保存 */
    }
  }

  function saveRead(id) {
    try { localStorage.setItem(readKey(), String(id)); } catch (e) { /* 忽略 */ }
  }

  /* 我的名字（显示名与登录名都算被点名，和群里喊人一致） */
  function myNames() {
    var s = state();
    var out = [];
    if (s.displayName) out.push(s.displayName);
    if (s.username) out.push(s.username);
    return out;
  }

  function mentionsMe(text) {
    if (!text) return false;
    var low = String(text).toLowerCase();
    return myNames().some(function (n) {
      return low.indexOf("@" + n.toLowerCase()) !== -1;
    });
  }

  function paintBadge() {
    if (!UI.badge) return;
    /* 「设置」里可以关掉红点；关掉只是不提示，未读仍然照常计数 */
    UI.badge.set("chat", UI.prefs.get("chatBadge", true) !== false ? unread : 0, {
      hot: hot,
      title: hot ? "有人@你" : "",
    });
  }

  // 只统计别人发的新消息；撤回留痕这类系统提示不算，红点只提示真内容
  function countUnread(m) {
    if (!m || !m.id) return;
    if (m.kind === "system") return;
    if (m.user_id && m.user_id === state().userID) return;
    if (m.id <= lastRead || m.id <= countedUpTo) return;
    countedUpTo = m.id;
    unread++;
    if (mentionsMe(m.body)) hot = true;
  }

  /* 面板看到消息后回报已读位置；比已读更旧的 ID 不会把位置倒退 */
  function markRead(id) {
    var n = parseInt(id, 10) || 0;
    if (n > lastRead) {
      lastRead = n;
      saveRead(n);
    }
    if (n > countedUpTo) countedUpTo = n;
    if (unread !== 0 || hot) {
      unread = 0;
      hot = false;
      paintBadge();
    }
  }

  /* 补算未读：刷新页面、重连后都要把「已读位置之后」的消息扫一遍。
     第一次使用（没有已读记录）时把最新一条当作基线，不把历史全算未读。 */
  async function syncUnread() {
    if (synced || syncing) return;
    syncing = true;
    try {
      if (!lastRead) {
        var base = await UI.api.chatMessages({ limit: 1 });
        var rows = (base && base.messages) || [];
        if (rows.length) {
          lastRead = rows[rows.length - 1].id || 0;
          if (lastRead) saveRead(lastRead);
        }
        synced = true;
        return;
      }
      var after = lastRead;
      var scanned = 0;
      while (scanned < SYNC_MAX) {
        var page = await UI.api.chatMessages({ after: after, limit: SYNC_PAGE });
        var list = (page && page.messages) || [];
        if (list.length === 0) break;
        list.forEach(countUnread);
        after = list[list.length - 1].id || after;
        scanned += list.length;
        if (list.length < SYNC_PAGE) break;
      }
      synced = true;
      paintBadge();
    } catch (e) {
      /* 读不到（断网/服务重启）就等下次重连再补 */
    } finally {
      syncing = false;
    }
  }

  function emit(ev) {
    listeners.slice().forEach(function (fn) {
      try {
        fn(ev);
      } catch (e) {
        /* 单个订阅者出错不影响其它人 */
      }
    });
  }

  function setStatus(next) {
    if (status === next) return;
    status = next;
    statusFns.slice().forEach(function (fn) {
      try {
        fn(next);
      } catch (e) { /* 忽略 */ }
    });
  }

  function handle(ev) {
    switch (ev.type) {
      case "hello":
        peerList = ev.users || [];
        if (ev.notice) latestNotice = ev.notice;
        break;
      case "presence":
        peerList = ev.users || [];
        break;
      case "message":
        if (ev.message) {
          if (ev.message.kind === "notice") latestNotice = ev.message;
          // 先计数再广播：面板若正开着，会在事件里立刻回报已读，数字不会闪
          countUnread(ev.message);
          paintBadge();
        }
        break;
      case "bye":
        stopped = true;
        setStatus("bad");
        if (ws) {
          try { ws.close(); } catch (e) { /* 忽略 */ }
        }
        break;
    }
    emit(ev);
  }

  function connect() {
    if (stopped || !state().role) return;
    setStatus("connecting");
    var proto = location.protocol === "https:" ? "wss:" : "ws:";
    ws = new WebSocket(proto + "//" + location.host + "/api/chat/ws");
    ws.onopen = function () {
      if (stopped) return;
      retry = 0;
      setStatus("open");
      syncUnread();
    };
    ws.onmessage = function (e) {
      if (stopped) return;
      var ev = null;
      try { ev = JSON.parse(e.data); } catch (err) { return; }
      handle(ev);
    };
    ws.onclose = function (ev) {
      ws = null;
      if (stopped) return;
      /* 4001 = 服务端发现会话失效：停止重连，直接回登录页 */
      if (ev && ev.code === 4001) {
        stopped = true;
        if (window.UI && window.UI.session) window.UI.session.expired();
        return;
      }
      setStatus("closed");
      var wait = Math.min(1000 * Math.pow(2, retry++), 8000);
      retryTimer = setTimeout(connect, wait);
    };
    ws.onerror = function () {
      try { ws.close(); } catch (e) { /* onclose 会处理重连 */ }
    };
  }

  function start() {
    if (started || !state().role) return;
    started = true;
    loadRead();
    syncUnread(); // 不等连接建立：离线也能先算出未读
    connect();
  }

  function onEvent(fn) {
    listeners.push(fn);
    return function off() {
      listeners = listeners.filter(function (x) { return x !== fn; });
    };
  }

  function onStatus(fn) {
    statusFns.push(fn);
    return function off() {
      statusFns = statusFns.filter(function (x) { return x !== fn; });
    };
  }

  window.UI.chatFeed = {
    start: start,
    status: function () { return status; },
    isOpen: function () { return !!ws && ws.readyState === WebSocket.OPEN; },
    peers: function () { return peerList.slice(); },
    notice: function () { return latestNotice; },
    lastRead: function () { return lastRead; },
    onEvent: onEvent,
    onStatus: onStatus,
    markRead: markRead,
    repaint: paintBadge, // 设置里改了「红点开关」后立刻重画
  };

  /* 同一账号在另一个标签页里读了消息：这里跟着清零，避免这个标签页一直亮着红点 */
  window.addEventListener("storage", function (e) {
    if (!started || e.key !== readKey()) return;
    var v = parseInt(e.newValue, 10) || 0;
    if (v <= lastRead) return;
    lastRead = v;
    if (unread || hot) {
      unread = 0;
      hot = false;
      paintBadge();
    }
  });

  /* 外壳启动完成后再连：此时登录态已就绪，页面不会再被登录卡片挡住 */
  document.addEventListener("ra:ready", start);
})();
