/* 机器信息：选中机器的概览与下一步入口。
   这是「机器」这一层的落地页——先看清这是什么机器、现在什么状态，
   再决定打开终端、远程桌面还是传文件。 */
(function () {
  "use strict";

  var UI = window.UI;

  function row(label, value) {
    var line = UI.el("div", "kv");
    line.append(UI.el("span", "kv-key", label + "："), UI.el("span", "kv-val", value));
    return line;
  }

  function mount(ctx) {
    var stage = ctx.stage;
    var botID = (ctx.bot && ctx.bot.id) || "";
    var disposed = false;

    var badge = UI.el("span", "badge", "在线");
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "机器信息"), UI.el("span", "grow"), badge);

    var body = UI.el("div", "stage-body form-body");
    var cols = UI.el("div", "form-cols");
    body.append(cols);
    stage.append(head, body);

    var card = UI.section("概况");
    var lines = UI.el("div");
    card.append(lines);

    var nextCard = UI.section("下一步");
    var acts = UI.el("div", "inline wrap");
    nextCard.append(acts);
    nextCard.append(UI.el("div", "tip",
      "终端用于命令行操作；远程桌面可看画面并操作键鼠；文件传输用于上传与下载。"));

    cols.append(card, nextCard);

    function setBadge(text, kind) {
      badge.textContent = text;
      badge.className = "badge" + (kind ? " " + kind : "");
    }

    /* 快捷入口按当前角色实际能看到的面板生成，避免点了跳到别处 */
    var first = true;
    UI.allPanels().forEach(function (p) {
      if (p.scope !== "machine" || p.id === "info") return;
      if (p.minRole && !UI.session.can(p.minRole)) return;
      var btn = UI.el("button", first ? "primary-btn" : "icon-btn", p.name);
      first = false;
      btn.title = p.desc || p.name;
      btn.addEventListener("click", function () { location.hash = "#" + p.id; });
      acts.append(btn);
    });

    function render(b) {
      lines.textContent = "";
      if (!b) {
        lines.append(row("机器", botID));
        lines.append(UI.el("div", "tip bad", "该机器当前不在线，等待它重新连接。"));
        setBadge("离线", "bad");
        return;
      }
      lines.append(row("名称", b.name || "（未命名）"));
      lines.append(row("botID", b.id));
      lines.append(row("系统", b.os || "未知"));
      lines.append(row("地址", b.addr || "-"));
      lines.append(row("状态", b.buffered ? "疑似掉线（心跳缓存区）" : "在线"));
      lines.append(row("操作上下文", (b.ctx_count || 0) + " 条"));
      setBadge(b.buffered ? "心跳异常" : "在线", b.buffered ? "warn" : "");
    }

    async function load() {
      var list;
      try {
        list = await UI.api.bots();
      } catch (e) {
        if (disposed) return;
        setBadge("读取失败", "bad");
        badge.title = e.message;
        return;
      }
      if (disposed) return;
      render((list || []).filter(function (b) { return b.id === botID; })[0] || null);
    }

    render(ctx.bot || null);
    load();

    return function dispose() {
      disposed = true;
    };
  }

  UI.registerPanel({
    id: "info",
    name: "机器信息",
    icon: "●",
    desc: "概况与状态",
    order: 10,
    scope: "machine",
    mount: mount,
  });
})();
