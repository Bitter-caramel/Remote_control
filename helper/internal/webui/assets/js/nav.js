/* 第一列导航：当前身份可见的机器列表。
   机器是「操作」的载体——选中哪台，第三列就列出这台机器能做什么。
   选中状态集中在这里维护，面板通过 UI.nav.bot() / botInfo() 读取，
   于是「切机器」与「切操作」互不干扰，也不必每个面板各自再维护一份机器列表。

   只做最后一道门禁的展示：/api/bots 已按机器等级过滤，这里不再判断角色。 */
(function () {
  "use strict";

  var UI = window.UI;
  var POLL_MS = 3000;

  var headEl = document.getElementById("mac-head");
  var bodyEl = document.getElementById("mac-body");

  var bots = [];
  var current = "";
  var want = ""; // 首次加载时要优先选中的机器（?bot= 指定）
  var rendered = null; // 上次渲染的列表签名：没变化就不重建 DOM，避免每轮轮询都闪一下
  var listeners = [];
  var started = false;
  var timer = null;
  var statusEl = null;

  function list() { return bots.slice(); }

  function bot() { return current; }

  function botInfo() {
    for (var i = 0; i < bots.length; i++) {
      if (bots[i].id === current) return bots[i];
    }
    return null;
  }

  /* 通知订阅者。source 区分「用户主动点选」与「首次自动选中」：
     前者意味着用户想开始操作这台机器，后者只表示默认值就位。 */
  function emit(source) {
    listeners.slice().forEach(function (cb) {
      try {
        cb(current, source);
      } catch (e) {
        /* 单个订阅者出错不影响其它 */
      }
    });
  }

  function onChange(cb) {
    if (typeof cb !== "function") return function () {};
    listeners.push(cb);
    return function () {
      var i = listeners.indexOf(cb);
      if (i >= 0) listeners.splice(i, 1);
    };
  }

  function select(id) {
    if (current !== id) {
      current = id;
      render();
    }
    /* 点同一台机器也通知：等同于「重连这台机器」 */
    emit("user");
  }

  function setStatus(text, bad) {
    if (!statusEl) return;
    statusEl.textContent = text || "";
    statusEl.className = "status" + (bad ? " bad" : "");
  }

  /* 列表签名：机器的名字/系统/心跳状态/上下文数量任一变化才需要重绘 */
  function signature() {
    return bots.map(function (b) {
      return [b.id, b.name || "", b.os || "", b.buffered ? 1 : 0, b.ctx_count || 0].join("|");
    }).join(";");
  }

  /* 系统串（如 "windows/amd64 (10.0.26200)"）在列表里太长，
     只留平台名，完整信息放进 tooltip */
  function osShort(os) {
    if (!os) return "未知系统";
    var name = os.split(/[/ ]/)[0];
    if (!name) return os;
    return name.charAt(0).toUpperCase() + name.slice(1);
  }

  function render() {
    rendered = signature();
    bodyEl.textContent = "";
    if (bots.length === 0) {
      bodyEl.append(UI.empty({
        icon: "server",
        title: "没有机器在线",
        hint: "在被控机上运行 user.exe 接入后，它会出现在这里。",
      }));
      setStatus("0 台在线", false);
      return;
    }

    /* 选中但已掉线的机器：列表里已经没有它，补一条灰色占位行，
       否则用户想重连都找不到入口 */
    if (current && !botInfo()) {
      var off = UI.el("div", "row active offline");
      off.append(UI.el("span", "dot off"));
      var offMain = UI.el("div", "row-main");
      offMain.append(
        UI.el("div", "row-title", current + "（已离线）"),
        UI.el("div", "row-sub", "点击重试")
      );
      off.append(offMain);
      off.title = current + "\n该机器当前不在线，点击可重新挂载当前操作";
      UI.clickable(off, function () { select(current); });
      bodyEl.append(off);
    }

    bots.forEach(function (b) {
      var row = UI.el("div", "row" + (b.id === current ? " active" : ""));
      row.append(UI.el("span", "dot" + (b.buffered ? " warn" : "")));
      var main = UI.el("div", "row-main");
      var sub = b.id + " · " + osShort(b.os);
      if (b.ctx_count > 0) sub += " · " + b.ctx_count + " 条上下文";
      main.append(
        UI.el("div", "row-title", b.name || b.id),
        UI.el("div", "row-sub", sub)
      );
      row.append(main);
      row.title = (b.name ? b.name + "（" + b.id + "）" : b.id) +
        "\n" + (b.os || "未知系统") +
        (b.addr ? "\n" + b.addr : "") +
        (b.buffered ? "\n疑似掉线（心跳缓存区）" : "");
      UI.clickable(row, function () { select(b.id); });
      bodyEl.append(row);
    });

    if (current && !botInfo()) {
      setStatus("已离线", true);
    } else {
      setStatus(bots.length + " 台在线", false);
    }
  }

  async function refresh() {
    var got;
    try {
      got = await UI.api.bots();
    } catch (e) {
      setStatus("读取失败", true);
      return;
    }
    bots = got || [];

    /* 首次加载：URL 指定的机器优先，否则第一台 */
    if (!current && bots.length > 0) {
      var pick = null;
      if (want) {
        pick = bots.filter(function (b) { return b.id === want; })[0] || null;
      }
      current = pick ? pick.id : bots[0].id;
      render();
      emit("auto");
      return;
    }
    if (signature() !== rendered) render();
  }

  function start() {
    if (started) return;
    started = true;

    var params = new URLSearchParams(location.search);
    want = params.get("bot") || "";

    var refreshBtn = UI.el("button", "icon-btn", "刷新");
    refreshBtn.title = "重新拉取机器列表";
    refreshBtn.addEventListener("click", function () { refresh(); });

    statusEl = UI.el("span", "status", "");
    headEl.append(UI.el("span", "title", "机器"), UI.el("span", "grow"), statusEl, refreshBtn);

    bodyEl.append(UI.el("div", "empty-state", "加载中…"));
    refresh();
    timer = setInterval(function () { refresh(); }, POLL_MS);
  }

  window.UI.nav = {
    start: start,
    list: list,
    bot: bot,
    botInfo: botInfo,
    select: select,
    onChange: onChange,
    refresh: refresh,
  };
})();
