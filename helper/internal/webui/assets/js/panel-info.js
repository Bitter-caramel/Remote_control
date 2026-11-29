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

    /* 我的上下文：这台机器上你自己打开的会话。
       入口按钮在左侧操作列里已经有了一份，这里不再重复摆一排，
       改成展示只有这个页面才看得到的信息。 */
    var ctxCard = card("我的上下文");
    var ctxBody = UI.el("div");
    ctxBody.append(UI.el("div", "tip", "读取中…"));
    var ctxFoot = UI.el("div", "inline wrap");
    var ctxReload = UI.el("button", "icon-btn", "刷新");
    var ctxOpenBtn = UI.el("button", "icon-btn", "打开终端");
    ctxOpenBtn.title = "为这台机器新建一个操作上下文";
    ctxOpenBtn.addEventListener("click", function () { location.hash = "#term"; });
    ctxFoot.append(ctxReload, ctxOpenBtn);
    ctxCard.append(ctxBody, ctxFoot);

    bento.append(infoCard, stateCard, ctxCard);

    function setBadge(text, kind) {
      badge.textContent = text;
      badge.className = "badge" + (kind ? " " + kind : "");
    }

    function timeShort(iso) {
      var d = new Date(iso);
      if (isNaN(d.getTime())) return "--:--";
      var h = d.getHours(), m = d.getMinutes();
      return (h < 10 ? "0" + h : h) + ":" + (m < 10 ? "0" + m : m);
    }

    async function loadContexts() {
      ctxReload.disabled = true;
      try {
        var all = (await UI.api.myContexts()) || [];
        if (disposed) return;
        var mine = all.filter(function (c) { return c.bot_id === botID; });
        ctxBody.textContent = "";
        if (mine.length === 0) {
          ctxBody.append(UI.el("div", "tip", "还没有你打开的上下文。点「打开终端」即可创建一个。"));
          return;
        }
        mine.forEach(function (c) {
          var meta = ["创建于 " + timeShort(c.created_at)];
          if (c.subs) meta.push(c.subs + " 人接入");
          if (c.input_name) meta.push("输入：" + c.input_name);
          if (!c.online) meta.push("机器离线");
          ctxBody.append(kv(c.title || c.cwd || "未命名上下文", meta.join(" · ")));
        });
      } catch (e) {
        if (disposed) return;
        ctxBody.textContent = "";
        ctxBody.append(UI.el("div", "tip bad", "读取上下文失败：" + e.message));
      } finally {
        if (!disposed) ctxReload.disabled = false;
      }
    }
    ctxReload.addEventListener("click", loadContexts);
    loadContexts();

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
