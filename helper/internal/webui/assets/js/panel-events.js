/* 播报面板：占用 / 排队 / 释放的历史记录。
   只有点进这个面板才会拉取（GET /api/events），不做常驻推送，
   因此对带宽与性能几乎没有影响。可见范围与机器列表一致：服务端按机器等级过滤。 */
(function () {
  "use strict";

  var UI = window.UI;
  var REFRESH_MS = 5000;
  var LIMIT = 300;

  var KIND_TEXT = { occupy: "接入", release: "离开" };

  function pad(n) { return n < 10 ? "0" + n : String(n); }

  function timeText(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) return "--:--:--";
    return pad(d.getHours()) + ":" + pad(d.getMinutes()) + ":" + pad(d.getSeconds());
  }

  function mount(ctx) {
    var sideHead = ctx.sideHead, sideBody = ctx.sideBody, stage = ctx.stage;

    var events = [];
    var filter = ""; // "" = 全部
    var disposed = false;
    var sideSig = null; // 左列签名：来源与条数没变就不重建
    var listSig = null; // 列表签名：数据没变就不重建（保住滚动位置）
    var paused = false; // 暂停自动刷新
    var lastLoaded = "";

    var statusEl = UI.el("span", "status", "");
    var titleEl = UI.el("span", "title", "播报");
    var head = UI.el("div", "stage-head");
    head.append(titleEl, UI.el("span", "grow"), statusEl);

    var listEl = UI.el("div", "event-list");
    var body = UI.el("div", "stage-body");
    body.append(listEl);
    stage.append(head, body);

    var refreshBtn = UI.el("button", "icon-btn", "刷新");
    refreshBtn.title = "立即拉取一次（暂停时也可用）";
    refreshBtn.addEventListener("click", function () { load(true); });
    var pauseBtn = UI.el("button", "icon-btn", "暂停");
    pauseBtn.title = "暂停自动刷新，方便对着记录核对";
    sideHead.append(UI.el("span", "title", "播报"), UI.el("span", "grow"), pauseBtn, refreshBtn);

    /* 暂停只停轮询，不影响手动刷新：翻记录时列表不会自己往上跳 */
    function setPaused(next) {
      paused = next;
      pauseBtn.textContent = paused ? "继续" : "暂停";
      pauseBtn.classList.toggle("active", paused);
      paintStatus();
      if (!paused) load(true);
    }

    function paintStatus() {
      if (paused) {
        statusEl.textContent = "已暂停" + (lastLoaded ? " · 最后更新 " + lastLoaded : "");
        statusEl.className = "status warn";
      } else if (lastLoaded) {
        statusEl.textContent = "更新于 " + lastLoaded;
        statusEl.className = "status";
      }
    }

    pauseBtn.addEventListener("click", function () { setPaused(!paused); });

    /* 左列：全部 + 从已拉取事件里派生的机器（不再请求 /api/bots，
       这样已下线机器的历史记录依然可以筛选） */
    function renderSide() {
      var seen = {};
      var bots = [];
      events.forEach(function (ev) {
        if (seen[ev.bot_id]) return;
        seen[ev.bot_id] = true;
        bots.push({ id: ev.bot_id, name: ev.bot_name && ev.bot_name !== "-" ? ev.bot_name : ev.bot_id });
      });
      bots.sort(function (a, b) { return a.id < b.id ? -1 : 1; });

      var sig = filter + ";" + events.length + ";" + bots.map(function (b) {
        return b.id + "|" + b.name;
      }).join(";");
      if (sig === sideSig) return;
      sideSig = sig;

      sideBody.textContent = "";

      var all = UI.el("div", "row" + (filter === "" ? " active" : ""));
      var allMain = UI.el("div", "row-main");
      allMain.append(
        UI.el("div", "row-title", "全部"),
        UI.el("div", "row-sub", events.length + " 条记录")
      );
      all.append(allMain);
      UI.clickable(all, function () { filter = ""; renderSide(); renderList(); });
      sideBody.append(all);

      bots.forEach(function (b) {
        var row = UI.el("div", "row" + (filter === b.id ? " active" : ""));
        var main = UI.el("div", "row-main");
        var n = events.filter(function (e) { return e.bot_id === b.id; }).length;
        main.append(UI.el("div", "row-title", b.name), UI.el("div", "row-sub", b.id + " · " + n + " 条"));
        row.append(main);
        UI.clickable(row, function () { filter = b.id; renderSide(); renderList(); });
        sideBody.append(row);
      });
    }

    function renderList() {
      var shown = filter ? events.filter(function (e) { return e.bot_id === filter; }) : events;
      var sig = filter + ";" + shown.map(function (ev) {
        return [ev.time, ev.kind, ev.bot_id, ev.actor, ev.detail].join("|");
      }).join(";");
      if (sig === listSig) return;
      listSig = sig;

      /* 新记录插在顶部：记下用户当前读到哪，重建后按高度差补回去 */
      var oldTop = listEl.scrollTop;
      var oldHeight = listEl.scrollHeight;
      var atTop = oldTop <= 8;

      listEl.textContent = "";
      if (shown.length === 0) {
        listEl.append(UI.empty({
          icon: "events",
          title: filter ? "这台机器还没有播报" : "暂无播报记录",
          hint: "有人接入或释放机器时，这里会留下一条记录。",
        }));
        return;
      }
      shown.forEach(function (ev) {
        var item = UI.el("div", "event-item");
        var kind = ev.kind || "occupy";
        var bot = ev.bot_name && ev.bot_name !== "-" ? ev.bot_name + "(" + ev.bot_id + ")" : ev.bot_id;
        item.append(
          UI.el("span", "ev-time", timeText(ev.time)),
          UI.el("span", "ev-kind " + kind, KIND_TEXT[kind] || kind),
          UI.el("span", "ev-main", (ev.actor || "未知") + " · " + (ev.detail || "") + " · " + bot)
        );
        listEl.append(item);
      });
      listEl.scrollTop = atTop ? 0 : Math.max(0, oldTop + (listEl.scrollHeight - oldHeight));
    }

    async function load(force) {
      if (paused && !force) return;
      try {
        events = (await UI.api.events(LIMIT)) || [];
      } catch (e) {
        if (disposed) return;
        statusEl.textContent = "读取失败：" + e.message;
        statusEl.className = "status bad";
        return;
      }
      if (disposed) return;
      lastLoaded = new Date().toLocaleTimeString();
      paintStatus();
      renderSide();
      renderList();
    }

    load();
    var timer = setInterval(function () { if (!disposed && !paused) load(); }, REFRESH_MS);

    return function dispose() {
      disposed = true;
      clearInterval(timer);
    };
  }

  UI.registerPanel({
    id: "events",
    name: "播报",
    icon: "events",
    order: 30,
    mount: mount,
  });
})();
