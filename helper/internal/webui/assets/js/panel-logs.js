/* 日志面板：第二列选择日志来源，主区直接显示内容。
   数据来自 /api/logs，对应 DOS 面板里的 log 命令族。

   排查线上问题的两个基本需求：看得住（暂停自动刷新）、找得到（关键字过滤）。
   两者都不改变数据本身，只影响这里的显示。 */
(function () {
  "use strict";

  var UI = window.UI;
  var REFRESH_MS = 5000;
  var FILTER_DEBOUNCE_MS = 120;

  function mount(ctx) {
    var sideHead = ctx.sideHead, sideBody = ctx.sideBody, stage = ctx.stage;

    var entries = [];
    var current = null;
    var disposed = false;
    var sideSig = "";      // 左列签名：来源没变就不重建，避免每轮刷新把列表闪一下
    var textSig = null;    // 上次渲染的文本：没变就不重写，保住滚动位置
    var loadedOnce = false; // 首次显示直接滚到底
    var triedNav = false;   // 直接停在 #logs 时补拉一次机器列表
    var rawText = "";       // 服务端原文：过滤与暂停都以它为准
    var keyword = "";       // 过滤关键字（空 = 全部）
    var shownLines = 0;
    var totalLines = 0;
    var lastLoaded = "";    // 最近一次成功拉取的时间
    var paused = false;

    var statusEl = UI.el("span", "status", "");
    var titleEl = UI.el("span", "title", "日志");
    var head = UI.el("div", "stage-head");
    head.append(titleEl, UI.el("span", "grow"), statusEl);

    /* 工具条：过滤 + 暂停。刷新仍放在左列，和「切换来源」是一组动作 */
    var toolbar = UI.el("div", "log-toolbar");
    var filterInput = UI.el("input", "input log-filter");
    filterInput.placeholder = "过滤关键字（Esc 清空）";
    filterInput.title = "只显示包含该关键字的行，不区分大小写";
    var filterTimer = null;
    var pauseBtn = UI.el("button", "icon-btn", "暂停");
    pauseBtn.title = "暂停自动刷新，方便逐行看";
    toolbar.append(filterInput, UI.el("span", "grow"), pauseBtn);

    var view = UI.el("pre", "log-view", "");
    var body = UI.el("div", "stage-body");
    body.append(view);
    stage.append(head, toolbar, body);

    var refreshBtn = UI.el("button", "icon-btn", "刷新");
    refreshBtn.title = "立即拉取一次（暂停时也可用）";
    refreshBtn.addEventListener("click", function () { load(true); });
    sideHead.append(UI.el("span", "title", "日志"), UI.el("span", "grow"), refreshBtn);

    /* ---------- 状态栏 ---------- */

    function paintStatus() {
      var parts = [];
      if (paused) parts.push("已暂停");
      else if (lastLoaded) parts.push("更新于 " + lastLoaded);
      else parts.push("读取中…");
      if (keyword) parts.push("匹配 " + shownLines + " / " + totalLines + " 行");
      statusEl.textContent = parts.join(" · ");
      statusEl.className = "status" + (paused ? " warn" : "");
    }

    /* ---------- 显示 ---------- */

    /* 日志是追加写的：默认跟到底，但用户往上翻看历史时不能把他拽回底部 */
    function atBottom() {
      return view.scrollHeight - view.scrollTop - view.clientHeight < 8;
    }

    /* 按关键字过滤出要显示的行；没有关键字就是原文 */
    function compose() {
      var lines = rawText ? rawText.split("\n") : [];
      totalLines = lines.length;
      if (!keyword) {
        shownLines = lines.length;
        return rawText || "（暂无内容）";
      }
      var needle = keyword.toLowerCase();
      var hit = lines.filter(function (l) { return l.toLowerCase().indexOf(needle) !== -1; });
      shownLines = hit.length;
      if (hit.length === 0) return "（没有匹配「" + keyword + "」的行）";
      return hit.join("\n");
    }

    function paint(follow, keepTop) {
      var text = compose();
      if (text !== textSig) {
        textSig = text;
        view.textContent = text;
        view.scrollTop = follow ? view.scrollHeight : keepTop;
      }
      paintStatus();
    }

    /* ---------- 左列来源 ---------- */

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
      load(true);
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

    /* ---------- 拉取 ---------- */

    async function load(force) {
      if (!current) return;
      if (paused && !force) return;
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
        rawText = data.text || "";
        loadedOnce = true;
        lastLoaded = new Date().toLocaleTimeString();
        paint(follow, keepTop);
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

    /* ---------- 交互 ---------- */

    pauseBtn.addEventListener("click", function () {
      paused = !paused;
      pauseBtn.textContent = paused ? "继续" : "暂停";
      pauseBtn.classList.toggle("active", paused);
      if (!paused) load(true); // 继续时立刻补上暂停期间的增量
      paintStatus();
    });

    filterInput.addEventListener("input", function () {
      clearTimeout(filterTimer);
      filterTimer = setTimeout(function () {
        keyword = filterInput.value.trim();
        /* 过滤后通常想看最新的匹配，直接跟到底 */
        paint(true, 0);
      }, FILTER_DEBOUNCE_MS);
    });
    filterInput.addEventListener("keydown", function (e) {
      if (e.key !== "Escape") return;
      e.preventDefault();
      filterInput.value = "";
      keyword = "";
      paint(true, 0);
    });

    paintStatus();
    tick();
    var timer = setInterval(function () { if (!disposed) tick(); }, REFRESH_MS);

    return function dispose() {
      disposed = true;
      clearInterval(timer);
      clearTimeout(filterTimer);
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
