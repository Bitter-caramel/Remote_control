/* 机器信息：选中机器的概览与下一步入口。
   这是「机器」这一层的落地页——先看清这是什么机器、现在什么状态，
   再决定打开终端、远程桌面还是传文件。卡片按状态分区排布，不再是一张竖排长条。 */
(function () {
  "use strict";

  var UI = window.UI;

  function kv(label, value) {
    var line = UI.el("div", "kv");
    line.append(UI.el("span", "kv-key", label + "："), UI.el("span", "kv-val", value));
    return line;
  }

  function card(title) {
    var box = UI.el("section", "card");
    box.append(UI.el("div", "card-title", title));
    return box;
  }

  function mount(ctx) {
    var stage = ctx.stage;
    var botID = (ctx.bot && ctx.bot.id) || "";
    var disposed = false;

    var badge = UI.el("span", "badge", "在线");
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "机器信息"), UI.el("span", "grow"), badge);

    var body = UI.el("div", "stage-body form-body");
    var bento = UI.el("div", "bento");
    body.append(bento);
    stage.append(head, body);

    /* 概况 */
    var infoCard = card("概况");
    var kvGrid = UI.el("div", "kv-grid");
    infoCard.append(kvGrid);

    /* 当前状态 */
    var stateCard = card("当前状态");
    var stateNum = UI.el("div", "stat-num", "在线");
    var statRow = UI.el("div", "stat");
    var statLabel = UI.el("span", "stat-label", "");
    statRow.append(stateNum, statLabel);
    stateCard.append(statRow);
    var stateHint = UI.el("div", "tip", "");
    stateCard.append(stateHint);

    /* 下一步 */
    var nextCard = card("下一步");
    var acts = UI.el("div", "inline wrap");
    nextCard.append(acts);

    bento.append(infoCard, stateCard, nextCard);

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
    nextCard.append(UI.el("div", "tip",
      "终端用于命令行操作；远程桌面可看画面并操作键鼠；文件传输用于上传与下载。"));

    function render(b) {
      kvGrid.textContent = "";

      if (!b) {
        kvGrid.append(kv("机器", botID));
        stateNum.textContent = "离线";
        statLabel.textContent = "等待机器重新连接";
        stateHint.textContent = "它恢复后会重新出现在「机器」页面里。";
        setBadge("离线", "bad");
        return;
      }

      kvGrid.append(
        kv("名称", b.name || "（未命名）"),
        kv("botID", b.id),
        kv("系统", b.os || "未知"),
        kv("地址", b.addr || "-")
      );

      stateNum.textContent = String(b.ctx_count || 0);
      statLabel.textContent = "条操作上下文正在使用";
      stateHint.textContent = b.buffered
        ? "心跳进入缓存区，画面与终端可能已经断开，建议重新连接。"
        : "心跳正常，可以开始操作。";
      setBadge(b.buffered ? "心跳异常" : "在线", b.buffered ? "warn" : "");
    }

    /* 机器列表本来就由导航每 3 秒轮询一次，这里直接读它的结果，
       既不会让「在线」状态停在打开面板那一刻，也不用再打一次接口。 */
    function currentBot() {
      var list = (UI.nav && UI.nav.list()) || [];
      var hit = list.filter(function (b) { return b.id === botID; })[0];
      if (hit) return hit;
      /* 导航还没拿到数据时沿用挂载时的快照，避免闪一下「离线」 */
      if (list.length === 0 && ctx.bot && ctx.bot.id === botID) return ctx.bot;
      return null;
    }

    function sigOf(b) {
      if (!b) return "off";
      return [b.name, b.os, b.addr, b.buffered ? 1 : 0, b.ctx_count || 0].join("|");
    }

    function refresh() {
      var b = currentBot();
      var sig = sigOf(b);
      if (sig === lastSig) return;
      lastSig = sig;
      render(b);
    }

    var lastSig = sigOf(ctx.bot || null);
    render(ctx.bot || null);
    var timer = setInterval(function () { if (!disposed) refresh(); }, 3000);

    return function dispose() {
      disposed = true;
      clearInterval(timer);
    };
  }

  UI.registerPanel({
    id: "info",
    name: "机器信息",
    icon: "info",
    desc: "概况与状态",
    order: 10,
    scope: "machine",
    mount: mount,
  });
})();
