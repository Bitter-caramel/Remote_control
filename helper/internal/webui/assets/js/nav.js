/* 机器数据：当前身份可见的机器列表与「当前机器」。

   只做数据与轮询，不画界面——机器列表本身是一个独立页面（panel-machines.js）。
   操作面板（信息 / 终端 / 桌面 / 文件）通过 UI.nav.bot() / botInfo() 读取当前机器，
   因此「切机器」与「切操作」是两件事，面板不需要各自维护一份机器列表。

   只做最后一道门禁的展示：/api/bots 已按机器等级过滤，这里不再判断角色。 */
(function () {
  "use strict";

  var UI = window.UI;
  var POLL_MS = 3000;

  var bots = [];
  var current = "";
  var want = ""; // 首次加载时要优先选中的机器（?bot= 指定）
  var lastSig = ""; // 上次列表签名：没变化就不通知订阅者
  var listeners = [];
  var listListeners = [];
  var started = false;
  var timer = null;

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

  function emitList() {
    listListeners.slice().forEach(function (cb) {
      try {
        cb();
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

  /* 列表内容变化（上线 / 下线 / 心跳状态 / 上下文数量）。
     机器页面订阅它重绘；操作面板不需要，它们沿用的是刷新时的快照。 */
  function onList(cb) {
    if (typeof cb !== "function") return function () {};
    listListeners.push(cb);
    return function () {
      var i = listListeners.indexOf(cb);
      if (i >= 0) listListeners.splice(i, 1);
    };
  }

  /* silent 表示「只改选中，不通知外壳重新挂载」：
     机器页面是先挑机器、再改哈希跳到操作面板，
     这时外壳由 hashchange 负责切换，不需要额外的挂载动作。 */
  function select(id, opts) {
    var silent = !!(opts && opts.silent);
    if (current !== id) current = id;
    if (!silent) emit("user");
  }

  /* 列表签名：名字/系统/地址/心跳状态/上下文数量任一变化都算变化 */
  function signature() {
    return bots.map(function (b) {
      return [b.id, b.name || "", b.os || "", b.addr || "", b.buffered ? 1 : 0, b.ctx_count || 0].join("|");
    }).join(";");
  }

  async function refresh() {
    var got;
    try {
      got = await UI.api.bots();
    } catch (e) {
      return; // 网络抖动时保留上一份列表，下一次轮询再试
    }
    bots = got || [];

    /* 首次加载：URL 指定的机器优先，否则第一台 */
    if (!current && bots.length > 0) {
      var pick = want ? bots.filter(function (b) { return b.id === want; })[0] : null;
      current = pick ? pick.id : bots[0].id;
      lastSig = signature();
      emitList();
      emit("auto");
      return;
    }
    var sig = signature();
    if (sig !== lastSig) {
      lastSig = sig;
      emitList();
    }
  }

  function start() {
    if (started) return;
    started = true;

    var params = new URLSearchParams(location.search);
    want = params.get("bot") || "";

    refresh();
    timer = setInterval(refresh, POLL_MS);
  }

  window.UI.nav = {
    start: start,
    list: list,
    bot: bot,
    botInfo: botInfo,
    select: select,
    onChange: onChange,
    onList: onList,
    refresh: refresh,
  };
})();
