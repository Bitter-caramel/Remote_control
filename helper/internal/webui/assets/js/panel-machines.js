/* 机器：所有可操作机器的入口页面。

   以前机器列表是常驻的一整列，进了日志、聊天室、设置也甩不掉，
   既占宽度又跟当前在做的事无关；现在它自己是一个页面：
   先在这里挑机器，再选要做的操作（信息 / 终端 / 桌面 / 文件）。

   数据来自 UI.nav（它负责轮询 /api/bots），本页面只负责画卡片。 */
(function () {
  "use strict";

  var UI = window.UI;

  function osShort(os) {
    if (!os) return "未知系统";
    var name = os.split(/[/ ]/)[0];
    if (!name) return os;
    return name.charAt(0).toUpperCase() + name.slice(1);
  }

  /* 打开某台机器的某个操作面板。
     silent 选中 + 改哈希：外壳由 hashchange 统一挂载，
     不会先按旧机器挂一次、再按新机器挂一次。 */
  function open(botID, panelID) {
    UI.nav.select(botID, { silent: true });
    location.hash = "#" + panelID;
  }

  function mount(ctx) {
    var stage = ctx.stage, sideHead = ctx.sideHead, sideBody = ctx.sideBody;

    var statusEl = UI.el("span", "status", "");
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "机器"), UI.el("span", "grow"), statusEl);

    var grid = UI.el("div", "machine-grid");
    var body = UI.el("div", "stage-body machine-body");
    body.append(grid);

    /* 机器一多，扫卡片就不现实了：输入即过滤，Esc 清空 */
    var toolbar = UI.el("div", "stage-toolbar");
    var searchInput = UI.el("input", "input");
    searchInput.placeholder = "搜索机器名 / botID / 系统 / 地址（Esc 清空）";
    searchInput.title = "输入即过滤";
    var searchTimer = null;
    var keyword = "";
    toolbar.append(searchInput, UI.el("span", "grow"));

    stage.append(head, toolbar, body);

    var refreshBtn = UI.el("button", "icon-btn", "刷新");
    refreshBtn.title = "重新拉取机器列表";
    refreshBtn.addEventListener("click", function () { UI.nav.refresh(); });
    sideHead.append(UI.el("span", "title", "概览"), UI.el("span", "grow"), refreshBtn);

    var summary = UI.el("div", "side-note");
    var hint = UI.el("div", "side-note");
    hint.append(
      UI.el("div", "side-note-title", "看不到某台机器？"),
      UI.el("div", "side-note-text",
        "机器是否可见由它的等级决定，管理员可在「机器」管理面板里调整。")
    );
    sideBody.append(summary, hint);

    /* 这台机器能做什么：与左侧「操作」列同源，按角色过滤 */
    function ops() {
      return UI.allPanels().filter(function (p) {
        return p.scope === "machine";
      }).filter(function (p) {
        return !p.minRole || UI.session.can(p.minRole);
      });
    }

    function card(b) {
      var isCur = !!UI.nav && UI.nav.bot() === b.id;
      var box = UI.el("div",
        "machine-card" + (b.buffered ? " weak" : "") + (isCur ? " current" : ""));
      var top = UI.el("div", "machine-top");
      var name = UI.el("div", "machine-name", b.name || b.id);
      name.title = b.name ? b.name + "（" + b.id + "）" : b.id;
      top.append(UI.el("span", "dot" + (b.buffered ? " warn" : "")), name);
      if (isCur) top.append(UI.el("span", "badge", "当前"));
      top.append(
        UI.el("span", "grow"),
        UI.el("span", "badge" + (b.buffered ? " warn" : ""), b.buffered ? "心跳异常" : "在线")
      );
      box.append(top);

      box.append(UI.el("div", "machine-meta", b.id + " · " + osShort(b.os)));
      if (b.addr) box.append(UI.el("div", "machine-meta", b.addr));
      if (b.ctx_count > 0) box.append(UI.el("div", "machine-meta", b.ctx_count + " 条操作上下文"));

      var acts = UI.el("div", "machine-acts");
      ops().forEach(function (p) {
        var btn = UI.el("button", "icon-btn", p.name);
        btn.title = p.desc || p.name;
        btn.addEventListener("click", function (ev) {
          ev.stopPropagation();
          open(b.id, p.id);
        });
        acts.append(btn);
      });
      box.append(acts);
      box.title = "点击查看机器信息";
      /* 卡片整体可点（鼠标捷径）；键盘用户走下面那排按钮 */
      box.addEventListener("click", function () { open(b.id, "info"); });
      return box;
    }

    function render() {
      var all = UI.nav ? UI.nav.list() : [];
      var needle = keyword.toLowerCase();
      var list = keyword ? all.filter(function (b) {
        var hay = [b.name || "", b.id, b.os || "", b.addr || ""].join(" ").toLowerCase();
        return hay.indexOf(needle) !== -1;
      }) : all;
      var weak = all.filter(function (b) { return b.buffered; }).length;
      var ctxs = all.reduce(function (n, b) { return n + (b.ctx_count || 0); }, 0);

      statusEl.textContent = keyword
        ? "匹配 " + list.length + " / " + all.length + " 台"
        : all.length + " 台在线";
      statusEl.className = "status";

      summary.textContent = "";
      summary.append(
        UI.el("div", "side-note-title", "当前可见"),
        UI.el("div", "side-note-text",
          all.length + " 台机器 · 弱网 " + weak + " 台 · 活跃上下文 " + ctxs + " 条")
      );

      grid.textContent = "";
      if (all.length === 0) {
        grid.append(UI.empty({
          icon: "server",
          title: "没有机器在线",
          hint: "在被控机上运行 user.exe 接入后，它会出现在这里。",
        }));
        return;
      }
      if (list.length === 0) {
        grid.append(UI.empty({
          icon: "server",
          title: "没有匹配的机器",
          hint: "换个机器名、botID 或系统名试试；Esc 可清空搜索。",
        }));
        return;
      }
      list.forEach(function (b) { grid.append(card(b)); });
    }

    render();
    var off = UI.nav ? UI.nav.onList(render) : function () {};

    searchInput.addEventListener("input", function () {
      clearTimeout(searchTimer);
      searchTimer = setTimeout(function () {
        keyword = searchInput.value.trim();
        render();
      }, 120);
    });
    searchInput.addEventListener("keydown", function (e) {
      if (e.key !== "Escape") return;
      e.preventDefault();
      searchInput.value = "";
      keyword = "";
      render();
    });

    return function dispose() {
      off();
      clearTimeout(searchTimer);
    };
  }

  UI.registerPanel({
    id: "machines",
    name: "机器",
    icon: "server",
    order: 5,
    mount: mount,
  });
})();
