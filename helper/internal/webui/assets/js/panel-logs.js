/* 日志面板：第二列选择日志来源，主区直接显示内容。
   数据来自 /api/logs，对应 DOS 面板里的 log 命令族。 */
(function () {
  "use strict";

  var UI = window.UI;
  var REFRESH_MS = 5000;

  function mount(ctx) {
    var sideHead = ctx.sideHead, sideBody = ctx.sideBody, stage = ctx.stage;

    var entries = [];
    var current = null;
    var disposed = false;
    var sideSig = "";      // 左列签名：来源没变就不重建，避免每轮刷新把列表闪一下
    var textSig = null;    // 正文上次的文本：没变就不重写，保住滚动位置
    var loadedOnce = false; // 首次显示直接滚到底
    var triedNav = false;   // 直接停在 #logs 时补拉一次机器列表

    var statusEl = UI.el("span", "status", "");
    var titleEl = UI.el("span", "title", "日志");
    var head = UI.el("div", "stage-head");
    head.append(titleEl, UI.el("span", "grow"), statusEl);

    var view = UI.el("pre", "log-view", "");
    var body = UI.el("div", "stage-body");
    body.append(view);
    stage.append(head, body);

    var refreshBtn = UI.el("button", "icon-btn", "刷新");
    refreshBtn.addEventListener("click", function () { load(); });
    sideHead.append(UI.el("span", "title", "日志"), UI.el("span", "grow"), refreshBtn);

    /* 日志是追加写的：默认跟到底，但用户往上翻看历史时不能把他拽回底部 */
    function atBottom() {
      return view.scrollHeight - view.scrollTop - view.clientHeight < 8;
    }

    function renderSide() {
      /* 签名带上当前选中项：只切来源时列表内容没变，但高亮要跟着动 */
      var sig = (current ? current.key : "") + ";" + entries.map(function (it) {
        return [it.key, it.label, it.sub].join("|");
      }).join(";");
      if (sig === sideSig) return;
      sideSig = sig;

      sideBody.textContent = "";
      entries.forEach(function (it) {
        var row = UI.el("div", "row" + (current && it.key === current.key ? " active" : ""));
        var main = UI.el("div", "row-main");
        main.append(UI.el("div", "row-title", it.label), UI.el("div", "row-sub", it.sub));
        row.append(main);
        row.title = it.label + (it.sub ? " · " + it.sub : "");
        UI.clickable(row, function () { pick(it); });
        sideBody.append(row);
      });
    }

    function pick(it) {
      current = it;
      titleEl.textContent = it.label;
      renderSide();
      loadedOnce = false; // 换来源等同首次打开：直接到底
      load();
    }

    async function buildEntries() {
      var list = [{ key: "program", label: "程序日志", sub: "program.log", kind: "program" },
                  { key: "bots", label: "机器连接记录", sub: "bots.log", kind: "bots" }];
      /* 机器来源直接复用导航已经拿到的列表：本面板每 5 秒刷新一次，
         没必要再单独打一次 /api/bots */
      var bots = UI.nav ? UI.nav.list() : [];
      if (bots.length === 0 && !triedNav && UI.nav) {
        triedNav = true;
        try {
          await UI.nav.refresh();
          bots = UI.nav.list();
        } catch (e) {
          /* 取不到就只显示前两类日志 */
        }
      }
      (bots || []).forEach(function (b) {
        list.push({
          key: "bot:" + b.id,
          label: b.name || b.id,
          sub: "终端录像 · " + b.id,
          kind: "bot",
          id: b.id,
        });
      });
      if (disposed) return;

      entries = list;
      var still = current && entries.filter(function (it) { return it.key === current.key; })[0];
      if (still) {
        current = still;
      } else {
        current = entries[0];
        titleEl.textContent = current.label;
        textSig = null;
        loadedOnce = false;
      }
      renderSide();
    }

    async function load() {
      if (!current) return;
      var follow = !loadedOnce || atBottom();
      var keepTop = view.scrollTop;
      try {
        var data = await UI.api.logs(current.kind, current.id);
        if (disposed) return;
        if (data.error) {
          view.textContent = "读取失败：" + data.error;
          textSig = null;
          statusEl.textContent = "读取失败";
          statusEl.className = "status bad";
          return;
        }
        var text = data.text || "（暂无内容）";
        if (text !== textSig) {
          textSig = text;
          view.textContent = text;
          view.scrollTop = follow ? view.scrollHeight : keepTop;
        }
        loadedOnce = true;
        statusEl.textContent = "更新于 " + new Date().toLocaleTimeString();
        statusEl.className = "status";
      } catch (e) {
        if (disposed) return;
        statusEl.textContent = "读取失败：" + e.message;
        statusEl.className = "status bad";
      }
    }

    async function tick() {
      await buildEntries();
      await load();
    }

    tick();
    var timer = setInterval(function () { if (!disposed) tick(); }, REFRESH_MS);

    return function dispose() {
      disposed = true;
      clearInterval(timer);
    };
  }

  UI.registerPanel({
    id: "logs",
    name: "日志",
    icon: "logs",
    order: 20,
    mount: mount,
  });
})();
