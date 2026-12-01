/* 控制台外壳：只负责骨架与切换，不认识任何具体功能。
   骨架按「功能 → 机器 → 操作」组织：
     第一列 rail      全局功能（机器、日志、播报、聊天室、管理）
     第二列 #side     当前功能自己的列表；机器类功能这里放「这台机器能做什么」
     主区 #stage      按所选功能渲染
   机器不再常驻一列：它自己是一个页面（#machines），选好机器后再进
   信息 / 终端 / 桌面 / 文件；因此看日志、聊天时不会被机器列表挤占宽度。
   面板由注册表提供——面板即功能是唯一事实来源；按当前角色过滤。
   机器类面板（scope: "machine"）在切换机器时按新机器重新挂载，因此
   面板只管「当前这台机器」，不必再各自画一份机器列表。 */
(function () {
  "use strict";

  var UI = window.UI;

  var rail = document.getElementById("rail");
  var side = document.getElementById("side");
  var sideHead = document.getElementById("side-head");
  var sideBody = document.getElementById("side-body");
  var stage = document.getElementById("stage");

  /* ---------- 窄屏抽屉 ----------
     手机宽度放不下「导航 + 列表 + 主区」三列，第二列改为覆盖式抽屉：
     由底部导航的「操作」按钮滑出，选完自动收起。宽屏下按钮被 CSS 藏掉，
     body 上的 side-open 也没有任何样式，因此桌面行为完全不变。 */
  var sideToggle = null;

  function narrow() {
    return window.matchMedia("(max-width: 640px)").matches;
  }

  function setSideOpen(on) {
    var open = !!on;
    document.body.classList.toggle("side-open", open);
    if (!sideToggle) return;
    sideToggle.classList.toggle("active", open);
    sideToggle.setAttribute("aria-expanded", open ? "true" : "false");
  }

  /* 第二列没有内容时（设置这类没有列表的功能）抽屉无从打开，按钮也藏起来 */
  function syncSideToggle() {
    if (!sideToggle) return;
    var empty = !sideHead.textContent.trim() && sideBody.children.length === 0;
    sideToggle.hidden = empty;
    if (empty) setSideOpen(false);
  }

  var started = false;
  var buttons = {};
  var dispose = null;
  var activeID = null;
  var lastMachineID = null; // 最近一次打开的机器类操作：点机器时回到它

  function visible(scope) {
    return UI.allPanels().filter(function (p) {
      return (p.scope || "global") === scope;
    }).filter(function (p) {
      return !p.minRole || UI.session.can(p.minRole);
    });
  }

  function machinePanels() { return visible("machine"); }
  function globalPanels() { return visible("global"); }

  function panelByID(id) {
    var all = machinePanels().concat(globalPanels());
    return all.filter(function (p) { return p.id === id; })[0] || null;
  }

  function isMachinePanel(id) {
    var p = panelByID(id);
    return !!p && (p.scope || "global") === "machine";
  }

  function teardown() {
    if (dispose) {
      try {
        dispose();
      } catch (e) {
        /* 面板清理失败不应阻塞切换 */
      }
      dispose = null;
    }
  }

  /* 把「选中机器」这一层的信息同步给底部面板等功能：
     它不依赖终端上下文，因此即使没接入终端，控制台也知道在为哪台机器服务。 */
  function publishMachineCtx() {
    if (!UI.ctx) return;
    var id = UI.nav ? UI.nav.bot() : "";
    if (!id) {
      UI.ctx.set(null);
      return;
    }
    var info = UI.nav.botInfo();
    UI.ctx.set({
      botID: id,
      botName: info ? info.name : "",
      os: info ? info.os : "",
      ctxID: "",
      mode: "",
      role: "",
      ownerName: "",
    });
  }

  /* 面板图标：注册表里写图标键名（见 icons.js），没有就退化成字符 */
  function panelIcon(name, cls) {
    var box = UI.el("span", cls);
    if (UI.icon && UI.hasIcon(name)) box.append(UI.icon(name));
    else box.textContent = name || "·";
    return box;
  }

  /* 导航角标：功能自己决定要不要提示未读，外壳只负责画数字。
     badges 记「面板 ID → {n, hot, title}」；面板可能比外壳先上报，
     所以先把状态存下来，按钮建好时再补画。 */
  var badges = {};

  function paintBadge(id) {
    var btn = buttons[id];
    if (!btn) return;
    var box = btn.querySelector(".rail-badge");
    if (!box) return;
    var st = badges[id];
    var on = !!(st && st.n > 0);
    box.hidden = !on;
    if (!on) {
      if (btn.dataset.name) btn.title = btn.dataset.name;
      return;
    }
    box.textContent = st.n > 99 ? "99+" : String(st.n);
    box.classList.toggle("hot", !!st.hot);
    btn.title = btn.dataset.name + " · " + (st.title || st.n + " 条未读");
  }

  /* ---------- 就地切换机器 ----------
     机器页也能换机器，但多机运维时「终端 → 切换 → 机器页 → 终端」太啰嗦；
     操作列头的「切换」直接弹一个列表，换完仍在当前操作里。 */
  var switcher = null;

  function closeSwitcher() {
    if (!switcher) return;
    switcher.remove();
    switcher = null;
  }

  function openSwitcher(anchor) {
    if (switcher) {
      closeSwitcher(); // 再点一次 = 收起
      return;
    }
    var list = UI.nav ? UI.nav.list() : [];
    var curID = UI.nav ? UI.nav.bot() : "";

    var pop = UI.el("div", "machine-pop");
    list.forEach(function (b) {
      var row = UI.el("div", "machine-pop-item" + (b.id === curID ? " active" : ""));
      row.append(
        UI.el("div", "machine-pop-name", b.name || b.id),
        UI.el("div", "machine-pop-sub", b.id + (b.buffered ? " · 心跳异常" : " · 在线"))
      );
      UI.clickable(row, function () {
        closeSwitcher();
        if (b.id === curID) return;
        /* 非 silent：外壳收到 user 事件后会用新机器重挂当前这个操作面板 */
        UI.nav.select(b.id);
      });
      pop.append(row);
    });
    if (list.length === 0) {
      pop.append(UI.el("div", "machine-pop-empty", "没有机器在线。"));
    }
    var all = UI.el("button", "icon-btn machine-pop-all", "打开机器列表…");
    all.addEventListener("click", function () {
      closeSwitcher();
      location.hash = "#machines";
    });
    pop.append(all);

    document.body.append(pop);
    var r = anchor.getBoundingClientRect();
    var left = Math.min(r.left, window.innerWidth - pop.offsetWidth - 8);
    pop.style.left = Math.max(8, left) + "px";
    pop.style.top = r.bottom + 6 + "px";
    switcher = pop;
  }

  /* 点空白处或按 Esc 收起 */
  document.addEventListener("click", function (e) {
    if (!switcher || switcher.contains(e.target)) return;
    closeSwitcher();
  });
  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape") {
      closeSwitcher();
      setSideOpen(false);
    }
  });

  /* 抽屉里点中一行就收起：手机宽度一次只看一边，选完立刻回到主区 */
  sideBody.addEventListener("click", function (e) {
    if (!document.body.classList.contains("side-open")) return;
    if (e.target.closest && e.target.closest(".row, .op")) setSideOpen(false);
  });

  window.addEventListener("resize", function () {
    if (!narrow()) setSideOpen(false);
  });

  /* 第三列：这台机器能做什么 */
  function renderOps(activePanelID) {
    sideHead.textContent = "";
    sideBody.textContent = "";

    var id = UI.nav ? UI.nav.bot() : "";
    var info = UI.nav ? UI.nav.botInfo() : null;
    var head = UI.el("span", "title", info && info.name ? info.name : (id || "操作"));
    head.title = id
      ? "当前机器：" + (info && info.name ? info.name + "（" + id + "）" : id)
      : "尚未选择机器";
    var switchBtn = UI.el("button", "icon-btn", "切换");
    switchBtn.title = "就地换一台机器，当前操作不变";
    switchBtn.addEventListener("click", function (ev) {
      ev.stopPropagation(); // 别让「点空白关闭」立刻把它关掉
      openSwitcher(switchBtn);
    });
    sideHead.append(head, UI.el("span", "grow"));
    if (id && !info) sideHead.append(UI.el("span", "off-badge", "离线"));
    sideHead.append(switchBtn);

    var box = UI.el("div", "ops");
    machinePanels().forEach(function (p) {
      var row = UI.el("div", "op" + (p.id === activePanelID ? " active" : ""));
      row.append(panelIcon(p.icon, "op-ico"));
      var main = UI.el("div", "op-main");
      main.append(UI.el("div", "op-name", p.name));
      if (p.desc) main.append(UI.el("div", "op-desc", p.desc));
      row.append(main);
      row.title = p.name + (p.desc ? " · " + p.desc : "");
      UI.clickable(row, function () { activate(p.id); });
      box.append(row);
    });
    sideBody.append(box);
  }

  function activate(id, force) {
    var panel = panelByID(id) || machinePanels()[0] || globalPanels()[0];
    if (!panel) return;
    if (!force && activeID === panel.id) return;

    closeSwitcher();
    setSideOpen(false);
    teardown();
    activeID = panel.id;
    if (panel.scope === "machine") lastMachineID = panel.id;

    Object.keys(buttons).forEach(function (k) {
      buttons[k].classList.toggle("active", k === panel.id);
    });
    /* 手机底栏放不下所有功能（可横向滚动）：把当前功能滚进可视区 */
    if (narrow() && buttons[panel.id]) {
      buttons[panel.id].scrollIntoView({ block: "nearest", inline: "nearest" });
    }
    if (location.hash.slice(1) !== panel.id) {
      history.replaceState(null, "", "#" + panel.id);
    }
    if (UI.dock) UI.dock.setVisible(panel.scope === "machine");

    stage.textContent = "";

    if (panel.scope === "machine") {
      renderOps(panel.id);
      publishMachineCtx();
      var cur = UI.nav ? UI.nav.botInfo() : null;
      document.title = panel.name + (cur ? " · " + (cur.name || cur.id) : "") + " · RemoteAssist";
      if (!UI.nav || !UI.nav.bot()) {
        stage.append(UI.empty({
          icon: "server",
          title: "还没有选择机器",
          hint: "在左侧「机器」里挑一台机器，再选择要做的操作。",
          action: "打开机器列表",
          onAction: function () { location.hash = "#machines"; },
        }));
        return;
      }
      if (!cur) {
        stage.append(UI.empty({
          icon: "server",
          title: UI.nav.bot() + " 当前不在线",
          hint: "它重新上线后会出现在机器列表里；也可以直接选另一台机器。",
        }));
        return;
      }
      dispose = panel.mount({ stage: stage, bot: cur }) || null;
      return;
    }

    /* 全局功能：第二列交回面板自己（日志来源、账号列表等） */
    sideHead.textContent = "";
    sideBody.textContent = "";
    document.title = panel.name + " · RemoteAssist";
    if (UI.ctx) UI.ctx.set(null);
    dispose = panel.mount({ sideHead: sideHead, sideBody: sideBody, stage: stage }) || null;
  }

  /* 机器变化：机器类操作原地换机器；在全局功能里点机器则回到上次的机器操作 */
  function onBotChange(id, source) {
    if (!started) return;
    if (isMachinePanel(activeID)) {
      activate(activeID, true);
      return;
    }
    if (source === "user") {
      var first = machinePanels()[0];
      activate(lastMachineID || (first && first.id), true);
    }
  }

  window.addEventListener("hashchange", function () {
    if (started) activate(location.hash.slice(1));
  });

  /* 返回 false 表示外壳已在运行（登录态失效后重新登录的场景：
     旧面板与旧数据都还挂在页面上，调用方应整体刷新而不是重复构建）。 */
  UI.startShell = function () {
    if (started) return false;
    started = true;

    rail.append(UI.el("div", "brand", "RA"));

    /* 窄屏抽屉的开关按钮：放在导航条首位（宽屏由 CSS 隐藏） */
    sideToggle = UI.el("button", "rail-item rail-side-toggle");
    sideToggle.append(panelIcon("panel", "ico"), UI.el("span", "rail-label", "操作"));
    sideToggle.title = "打开操作 / 列表";
    sideToggle.setAttribute("aria-expanded", "false");
    sideToggle.addEventListener("click", function () {
      setSideOpen(!document.body.classList.contains("side-open"));
    });
    rail.append(sideToggle);

    /* 抽屉打开时盖住主区，点遮罩关掉 */
    var scrim = UI.el("div", "side-scrim");
    scrim.addEventListener("click", function () { setSideOpen(false); });
    document.getElementById("app").append(scrim);

    /* 面板往往异步填充第二列，用观察者同步开关的可见性 */
    if (window.MutationObserver) {
      new MutationObserver(syncSideToggle).observe(side, {
        childList: true,
        subtree: true,
        characterData: true,
      });
    }
    syncSideToggle();

    globalPanels().forEach(function (panel) {
      var btn = UI.el("button", "rail-item");
      btn.dataset.name = panel.name;
      var badge = UI.el("span", "rail-badge");
      badge.hidden = true;
      btn.append(panelIcon(panel.icon, "ico"), badge, UI.el("span", "rail-label", panel.name));
      btn.title = panel.name;
      btn.addEventListener("click", function () { activate(panel.id); });
      buttons[panel.id] = btn;
      rail.append(btn);
      paintBadge(panel.id);
    });

    /* 底部：当前身份 + 退出登录 */
    var me = UI.session.state;
    var foot = UI.el("div", "rail-foot");
    var userBtn = UI.el("button", "rail-item");
    userBtn.append(panelIcon("dot", "ico"), UI.el("span", "rail-label", UI.session.roleName(me.role)));
    userBtn.title = me.displayName + "（" + me.username + "）· " +
      UI.session.roleName(me.role) + "\n点击退出登录";
    userBtn.addEventListener("click", function () { UI.session.logout(); });
    foot.append(userBtn);
    rail.append(foot);

    /* 底部面板（自身也有注册表，外壳同样不认识具体标签） */
    if (UI.dock) UI.dock.start();

    /* 机器列表先启动：它一拿到数据就会通知外壳挂载当前操作 */
    if (UI.nav) {
      UI.nav.onChange(onBotChange);
      UI.nav.start();
    }

    /* 通知不依赖面板的功能（如聊天实时通道）可以开始工作了 */
    document.dispatchEvent(new CustomEvent("ra:ready"));

    /* 打开时落到哪：地址里的 #面板 优先，其次是「设置」里保存的默认面板，
       都没有就从机器页面开始——先挑机器，再选要做什么 */
    var first = machinePanels()[0] || globalPanels()[0];
    var def = panelByID("machines") ? "machines" : (first && first.id);
    var start = location.hash.slice(1) || UI.prefs.get("startPanel", "") || def;
    activate(start);
    return true;
  };

  /* 导航角标 API：面板按自己的 ID 上报数字，不关心外壳怎么画；
     传 0（或 clear）即清除。hot 用于「有人@我」这类更强的提醒。 */
  UI.badge = {
    set: function (panelID, n, opts) {
      var o = opts || {};
      var count = Math.max(0, Math.floor(Number(n) || 0));
      if (count > 0) badges[panelID] = { n: count, hot: !!o.hot, title: o.title || "" };
      else delete badges[panelID];
      paintBadge(panelID);
    },
    clear: function (panelID) {
      UI.badge.set(panelID, 0);
    },
  };

  UI.session.boot();
})();
