/* 运维聊天室：公共频道（类似微信群聊，但面向安全运维/普通运维）。
   形态：单频道 + 运维定制——告警卡片、管理员公告置顶、斜杠命令。

   数据流：
     - 历史用 REST 分页（向上翻页拿更早的消息）；
     - 实时来自 UI.chatFeed（它维护唯一一条 /api/chat/ws 连接，
       面板只是订阅者，切换面板不会断线，未读红点也由它统计）；
     - 发送走 REST，权限错误能拿到明确提示，而不是「消息凭空消失」；
     - 断线重连后用 ?after= 补齐断线期间漏掉的消息。 */
(function () {
  "use strict";

  var UI = window.UI;
  var PAGE = 50;
  var SEARCH_LIMIT = 200; // 搜索最多返回最近 200 条匹配
  var MAX_LEN = 2000;
  var MAX_FILE = 50 * 1024 * 1024; // 与服务端 chatFileMax 保持一致
  var GROUP_GAP = 5 * 60 * 1000; // 同一个人 5 分钟内的连续发言合并显示

  var COMMANDS = [
    { cmd: "/who", desc: "在线成员" },
    { cmd: "/online", desc: "在线机器" },
    { cmd: "/bots", desc: "机器概况" },
    { cmd: "/ctx", desc: "我的上下文" },
    { cmd: "/alert", desc: "发布告警", needOperate: true, arg: true },
    { cmd: "/notice", desc: "发布公告", minRole: 3, arg: true },
    { cmd: "/help", desc: "命令帮助" },
  ];

  function pad(n) { return n < 10 ? "0" + n : String(n); }

  function sameDay(a, b) {
    return a.getFullYear() === b.getFullYear() &&
      a.getMonth() === b.getMonth() &&
      a.getDate() === b.getDate();
  }

  function timeText(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) return "";
    var now = new Date();
    var hm = pad(d.getHours()) + ":" + pad(d.getMinutes());
    if (sameDay(d, now)) return hm;
    return (d.getMonth() + 1) + "-" + pad(d.getDate()) + " " + hm;
  }

  function dayText(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) return "";
    var now = new Date();
    if (sameDay(d, now)) return "今天";
    if (sameDay(d, new Date(now.getTime() - 86400000))) return "昨天";
    if (d.getFullYear() === now.getFullYear()) return (d.getMonth() + 1) + "月" + d.getDate() + "日";
    return d.getFullYear() + "年" + (d.getMonth() + 1) + "月" + d.getDate() + "日";
  }

  function clockText(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) return "";
    return pad(d.getHours()) + ":" + pad(d.getMinutes());
  }

  function initial(name) {
    var s = (name || "?").trim();
    return s ? s.slice(0, 1).toUpperCase() : "?";
  }

  function mount(ctx) {
    var sideHead = ctx.sideHead, sideBody = ctx.sideBody, stage = ctx.stage;
    var me = UI.session.state;

    var messages = [];   // 已加载的消息（时间正序）
    var seen = {};       // 已渲染的消息 ID，避免 REST 与 WS 重复
    var peers = [];
    var hasMore = true;
    var loaded = false;  // 首屏历史是否已加载（决定重连时是否补齐）
    var sending = false;
    var disposed = false;
    var mode = "text";   // text | alert | notice
    var readPos = UI.chatFeed.lastRead(); // 打开时的已读位置，用于标「以下为新消息」
    var tipTimer = null;
    var offEvent = null;   // 取消订阅实时事件
    var offStatus = null;  // 取消订阅连接状态
    var searching = false; // 搜索模式：消息区显示历史搜索结果

    /* ---------- 骨架 ---------- */

    var statusEl = UI.el("span", "status", "连接中…");
    var countEl = UI.el("span", "chat-head-count", "");
    var menuBtn = UI.el("button", "icon-btn chat-menu-btn", "⋯");
    menuBtn.title = "频道功能：搜索、快捷命令";
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "运维频道"), countEl, UI.el("span", "grow"), statusEl, menuBtn);

    var noticeEl = UI.el("div", "chat-notice");
    noticeEl.hidden = true;
    var noticeText = UI.el("span", "cn-text", "");
    var noticeMeta = UI.el("span", "cn-meta", "");
    noticeEl.append(UI.el("span", "cn-label", "置顶公告"), noticeText, noticeMeta);

    var logEl = UI.el("div", "chat-log");
    var emptyEl = UI.el("div", "chat-empty", "还没有消息，先打个招呼吧。");

    var jumpBtn = UI.el("button", "icon-btn chat-jump", "回到最新");
    jumpBtn.hidden = true;

    var moreWrap = UI.el("div", "chat-more");
    var moreBtn = UI.el("button", "icon-btn", "加载更早的消息");
    moreWrap.append(moreBtn);
    moreWrap.hidden = true;

    var body = UI.el("div", "chat-body");

    /* 拖拽发送的提示遮罩：拖文件进聊天区时出现，松开即上传 */
    var dropMask = UI.el("div", "chat-drop");
    dropMask.hidden = true;
    dropMask.append(UI.el("div", "chat-drop-text", "松开即可发送文件"));
    body.append(dropMask);

    /* 图片预览浮层：点缩略图看大图，可另存。
       原图与缩略图是同一个 URL，服务端标了 immutable 缓存，重复打开不再下载。 */
    var viewer = UI.el("div", "chat-viewer");
    viewer.hidden = true;
    var viewerBar = UI.el("div", "chat-viewer-bar");
    var viewerName = UI.el("span", "chat-viewer-name", "");
    var viewerSave = UI.el("a", "mini-btn", "下载原图");
    var viewerClose = UI.el("button", "icon-btn chat-viewer-close", "关闭");
    viewerBar.append(viewerName, UI.el("span", "grow"), viewerSave, viewerClose);
    var viewerImg = document.createElement("img");
    viewerImg.className = "chat-viewer-img";
    viewer.append(viewerBar, viewerImg);
    document.body.append(viewer);

    /* 搜索：默认收起，从右上角「⋯」里打开；回车在历史里找，
       结果直接替换消息区；搜索期间实时消息只在内存里累积，退出后一次性补齐。 */
    var searchBar = UI.el("div", "chat-searchbar");
    var searchInput = UI.el("input", "input");
    searchInput.placeholder = "搜索聊天记录，回车开始（Esc 退出）";
    searchInput.title = "在当前保留的聊天记录里按关键字搜索";
    var searchInfo = UI.el("span", "chat-search-info", "");
    var searchExit = UI.el("button", "icon-btn", "返回实时");
    searchExit.hidden = true;
    searchBar.append(searchInput, searchInfo, UI.el("span", "grow"), searchExit);
    searchBar.hidden = true;

    body.append(noticeEl, searchBar, logEl, jumpBtn);

    /* 输入区（微信式）：正文 + 发送在下面，类型与目标机器收在工具条里 */
    var tools = UI.el("div", "chat-compose-tools");
    var fileBtn = UI.el("button", "mini-btn chat-file-btn", "文件");
    fileBtn.title = "发送文件：图片可直接预览，其它文件下载后查看";
    var fileInput = document.createElement("input");
    fileInput.type = "file";
    fileInput.hidden = true;
    var uploadInfo = UI.el("span", "chat-upload", "");
    var cancelBtn = UI.el("button", "mini-btn chat-upload-cancel", "取消");
    cancelBtn.hidden = true;
    var modeSel = UI.el("select", "input chat-mode-sel");
    modeSel.title = "消息类型";
    var botSel = null;
    var hint = UI.el("span", "chat-hint", "Enter 发送 · Shift+Enter 换行");

    function addMode(value, label) {
      var opt = UI.el("option", null, label);
      opt.value = value;
      modeSel.append(opt);
      return opt;
    }

    addMode("text", "发言");
    if (me.canOperate) {
      addMode("alert", "告警");
      botSel = UI.el("select", "input chat-botsel");
      botSel.hidden = true;
      botSel.title = "告警指向的机器（可不指定）";
      botSel.append(UI.el("option", null, "不指定机器"));
      UI.api.bots().then(function (list) {
        if (disposed) return;
        (list || []).forEach(function (b) {
          var opt = UI.el("option", null, (b.name || b.id) + "（" + b.id + "）");
          opt.value = b.id;
          botSel.append(opt);
        });
      }).catch(function () { /* 机器列表拿不到时仍可发不带机器的告警 */ });
    }
    if (me.role >= 3) {
      addMode("notice", "公告");
    }
    tools.append(fileBtn, fileInput, modeSel);
    if (botSel) tools.append(botSel);
    tools.append(UI.el("span", "grow"), uploadInfo, cancelBtn, hint);

    var input = document.createElement("textarea");
    input.className = "input chat-input";
    input.rows = 2;
    input.maxLength = MAX_LEN;
    input.placeholder = "说点什么…（输入 / 可以查看运维命令）";

    var sendBtn = UI.el("button", "primary-btn chat-send", "发送");
    sendBtn.disabled = true; // 没输入内容时不可点，和微信一致

    function syncSend() {
      sendBtn.disabled = sending || !input.value.trim();
      // 输入框随内容长高（最多 140px），像微信一样不用手动拖
      input.style.height = "auto";
      input.style.height = Math.min(input.scrollHeight, 140) + "px";
    }

    var row = UI.el("div", "chat-row");
    row.append(input, sendBtn);

    var tipEl = UI.el("div", "chat-tip");
    tipEl.hidden = true;

    var compose = UI.el("div", "chat-compose");
    compose.append(row, tools, tipEl);

    stage.append(head, body, compose);

    /* ---------- 斜杠命令补全 ---------- */

    /* 输入 "/" 时在输入框上方列出可用命令：方向键选、Tab/Enter 补全、Esc 收起。
       命令清单与右侧「快捷命令」同源（COMMANDS），权限过滤也共用一份逻辑。 */
    function eligibleCommands() {
      return COMMANDS.filter(function (c) {
        if (c.needOperate && !me.canOperate) return false;
        if (c.minRole && me.role < c.minRole) return false;
        return true;
      });
    }

    var cmdBox = UI.el("div", "chat-cmds");
    cmdBox.hidden = true;
    compose.insertBefore(cmdBox, row);

    var cmdShown = [];
    var cmdPick = 0;

    function closeCmds() {
      cmdBox.hidden = true;
      cmdShown = [];
      cmdPick = 0;
    }

    function applyCommand(c) {
      input.value = c.arg ? c.cmd + " " : c.cmd;
      closeCmds();
      syncSend();
      var caret = input.value.length;
      input.setSelectionRange(caret, caret);
      input.focus();
    }

    function renderCmds() {
      var text = input.value;
      /* 只有「整串以 / 开头且还没打空格」时才提示，已经在写参数就不再打扰 */
      if (text.charAt(0) !== "/" || /\s/.test(text)) {
        closeCmds();
        return;
      }
      var prefix = text.toLowerCase();
      var hits = eligibleCommands().filter(function (c) {
        return c.cmd.indexOf(prefix) === 0;
      });
      if (hits.length === 0) {
        closeCmds();
        return;
      }
      if (cmdPick >= hits.length) cmdPick = 0;
      cmdShown = hits;

      cmdBox.textContent = "";
      hits.forEach(function (c, i) {
        var item = UI.el("div", "chat-cmd" + (i === cmdPick ? " active" : ""));
        item.append(UI.el("code", null, c.cmd), UI.el("span", "desc", c.desc));
        /* 用 mousedown：click 之前输入框会先失焦，列表可能已被收起 */
        item.addEventListener("mousedown", function (ev) {
          ev.preventDefault();
          applyCommand(c);
        });
        cmdBox.append(item);
      });
      cmdBox.hidden = false;
    }

    /* ---------- 提示与滚动 ---------- */

    function setStatus(text, cls) {
      statusEl.textContent = text;
      statusEl.className = "status" + (cls ? " " + cls : "");
    }

    // 错误提示独立于连接状态：连接断了和「这条消息没发出去」是两件事
    function showTip(msg, onRetry) {
      tipEl.textContent = "";
      tipEl.append(UI.el("span", null, msg));
      if (onRetry) {
        var retry = UI.el("button", "mini-btn", "重试");
        retry.addEventListener("click", function () {
          tipEl.hidden = true;
          onRetry();
        });
        tipEl.append(retry);
      }
      tipEl.hidden = false;
      if (tipTimer) clearTimeout(tipTimer);
      tipTimer = setTimeout(function () { tipEl.hidden = true; }, 6000);
    }

    function nearBottom() {
      return logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 80;
    }

    function scrollBottom() {
      logEl.scrollTop = logEl.scrollHeight;
      refreshJump();
    }

    // 「回到最新」：离底部较远时才出现，避免和正常滚动抢注意力
    function refreshJump() {
      if (searching) {
        jumpBtn.hidden = true; // 搜索结果不是实时消息，不提供「回到最新」
        return;
      }
      jumpBtn.hidden = logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 240;
    }

    /* 已读：面板开着且页面在前台时，看到哪条就算读到哪条；
       页面在后台时不算已读（否则切走就等于看过了），切回来再补。 */
    function markLoadedRead() {
      if (document.visibilityState !== "visible") return;
      var max = 0;
      for (var i = messages.length - 1; i >= 0; i--) {
        if (messages[i].id) { max = messages[i].id; break; }
      }
      if (max) UI.chatFeed.markRead(max);
    }

    function onVisibility() {
      if (!disposed) markLoadedRead();
    }

    /* ---------- 消息渲染（微信式：头像 + 气泡 + 时间分隔） ---------- */

    // 时间分隔：跨天显示日期+时刻，同一天间隔超过 5 分钟只显示时刻，
    // 连续发言之间不再逐条重复时间——这是微信群聊「简洁」的关键。
    function timeSeparator(prevAt, at) {
      if (!at) return null;
      var text = "";
      if (!prevAt) {
        text = dayText(at) + " " + clockText(at);
      } else {
        var cur = new Date(at), prev = new Date(prevAt);
        if (!sameDay(prev, cur)) {
          text = dayText(at) + " " + clockText(at);
        } else if (cur - prev >= GROUP_GAP) {
          text = clockText(at);
        }
      }
      if (!text) return null;
      var el = UI.el("div", "chat-time-sep");
      el.append(UI.el("span", null, text));
      return el;
    }

    /* 「@我」识别：显示名或登录名被 @ 都算；只影响展示，不改消息本身 */
    function mentionsMe(text) {
      if (!text) return false;
      var low = text.toLowerCase();
      return [me.displayName, me.username].some(function (n) {
        return !!n && low.indexOf("@" + n.toLowerCase()) !== -1;
      });
    }

    /* 正文拆成「普通文本 + 高亮片段」：只用 textNode/span，不拼 HTML */
    function bodyNode(text) {
      var frag = document.createDocumentFragment();
      var src = text || "";
      var lower = src.toLowerCase();
      var hits = [];
      [me.displayName, me.username].forEach(function (n) {
        if (!n) return;
        var needle = "@" + n.toLowerCase();
        var from = 0, at;
        while ((at = lower.indexOf(needle, from)) !== -1) {
          hits.push([at, at + needle.length]);
          from = at + needle.length;
        }
      });
      if (hits.length === 0) {
        frag.append(document.createTextNode(src));
        return frag;
      }
      hits.sort(function (a, b) { return a[0] - b[0]; });
      var pos = 0;
      hits.forEach(function (h) {
        if (h[0] < pos) return; // 两个名字互相包含时只保留前一处
        if (h[0] > pos) frag.append(document.createTextNode(src.slice(pos, h[0])));
        frag.append(UI.el("span", "chat-mention", src.slice(h[0], h[1])));
        pos = h[1];
      });
      if (pos < src.length) frag.append(document.createTextNode(src.slice(pos)));
      return frag;
    }

    // 「以下为新消息」：打开面板时记住上次读到哪，之前没看过的从这里往后排
    function newSep() {
      var el = UI.el("div", "chat-new-sep");
      el.append(UI.el("span", null, "以下为新消息"));
      return el;
    }

    /* ---------- 文件消息 ---------- */

    function fileURL(id) {
      return "/api/chat/files/" + encodeURIComponent(id);
    }

    function formatSize(n) {
      n = Number(n) || 0;
      if (n < 1024) return n + " B";
      var units = ["KB", "MB", "GB", "TB"];
      var v = n, i = -1;
      while (v >= 1024 && i < units.length - 1) {
        v /= 1024;
        i++;
      }
      return v.toFixed(1) + " " + units[i];
    }

    function isImageMessage(m) {
      return (m.file_mime || "").indexOf("image/") === 0;
    }

    function extText(name) {
      var hit = /\.([A-Za-z0-9]{1,5})$/.exec(name || "");
      return hit ? hit[1].toUpperCase() : "FILE";
    }

    /* 文件气泡：图片显示缩略图（点开预览大图），其它显示文件名卡片（点击下载）。
       只对图片内联预览——服务端也只对位图返回 inline，其它一律 attachment。 */
    function fileBody(m) {
      var name = m.file_name || m.body || "文件";
      if (!m.file_id) return UI.el("div", "chat-file-gone", "文件已失效");
      var url = fileURL(m.file_id);

      if (isImageMessage(m)) {
        var wrap = UI.el("div", "chat-thumb-wrap");
        var img = document.createElement("img");
        img.className = "chat-thumb";
        img.src = url;
        img.alt = name;
        img.loading = "lazy"; // 历史页里的图片不必一起下载
        img.title = "点击预览 " + name;
        wrap.append(img, UI.el("div", "chat-thumb-name", name));
        UI.clickable(wrap, function () { openViewer(m); });
        return wrap;
      }

      var a = document.createElement("a");
      a.className = "chat-file-card";
      a.href = url;
      a.download = name; // 同源且服务端也是 attachment，双保险
      a.title = "下载 " + name;
      a.addEventListener("click", function (ev) { downloadFile(m, ev); });
      a.append(UI.el("span", "chat-file-ext", extText(name)));
      var info = UI.el("span", "chat-file-info");
      info.append(UI.el("span", "chat-file-name", name),
        UI.el("span", "chat-file-size", formatSize(m.file_size)));
      a.append(info, UI.el("span", "chat-file-dl", "下载"));
      return a;
    }

    function openViewer(m) {
      viewerName.textContent = (m.file_name || "图片") + " · " + formatSize(m.file_size);
      viewerSave.href = fileURL(m.file_id);
      viewerSave.download = m.file_name || "图片";
      viewerImg.src = fileURL(m.file_id);
      viewerImg.alt = m.file_name || "图片";
      viewer.hidden = false;
    }

    function closeViewer() {
      if (viewer.hidden) return;
      viewer.hidden = true;
      viewerImg.removeAttribute("src"); // 释放大图解码内存；浏览器缓存不受影响
    }

    viewer.addEventListener("click", function (e) {
      if (e.target === viewer) closeViewer(); // 点空白处关闭
    });
    viewerClose.addEventListener("click", closeViewer);

    /* 下载前先探测一次：文件被清理或网络断了时给一句提示，
       而不是把浏览器带到一段 JSON 错误页上。探测通过再交给浏览器原生下载。 */
    async function downloadFile(m, ev) {
      ev.preventDefault();
      var url = fileURL(m.file_id);
      try {
        var res = await fetch(url, { method: "HEAD", cache: "no-store" });
        if (res.status === 401) {
          UI.session.expired();
          return;
        }
        if (!res.ok) {
          var msg = "HTTP " + res.status;
          try {
            var data = await res.json();
            if (data && data.error) msg = data.error;
          } catch (e) { /* 非 JSON 的错误页就用状态码 */ }
          showTip("下载失败：" + msg);
          return;
        }
      } catch (e) {
        showTip("下载失败：网络异常，请检查连接");
        return;
      }
      var a = document.createElement("a");
      a.href = url;
      a.download = m.file_name || "文件";
      document.body.append(a);
      a.click();
      a.remove();
    }

    function makeItem(m, prev) {
      if (m.kind === "system") {
        var sys = UI.el("div", "chat-item system");
        sys.append(UI.el("div", "chat-system-text", m.body));
        return sys;
      }

      var mine = !!(m.user_id && m.user_id === me.userID);
      // 连续发言：只有对方才需要隐藏昵称（自己的昵称本来就不显示）
      var compact = !mine && prev && prev.user_id === m.user_id &&
        prev.kind === "text" && m.kind === "text" &&
        (new Date(m.at) - new Date(prev.at)) < GROUP_GAP;

      var atMe = !mine && mentionsMe(m.body);
      var item = UI.el("div", "chat-item" +
        (compact ? " compact" : "") +
        (m.kind === "alert" ? " alert" : "") +
        (m.kind === "notice" ? " notice" : "") +
        (mine ? " mine" : ""));
      item.append(UI.el("div", "chat-avatar", initial(m.display_name || m.username)));

      var main = UI.el("div", "chat-main");

      // 昵称 + 角色 + 消息类型标签：自己的普通发言不显示，保持右侧干净
      var head = UI.el("div", "chat-head");
      if (!mine && !compact) {
        head.append(UI.el("span", "chat-name", m.display_name || m.username));
        head.append(UI.el("span", "chat-tag role-" + (m.role || 1), m.role_name || "成员"));
      }
      if (m.kind === "alert") head.append(UI.el("span", "chat-tag alert", "告警"));
      if (m.kind === "notice") head.append(UI.el("span", "chat-tag notice", "公告"));
      if (m.bot_id) head.append(UI.el("span", "chat-tag", "机器 " + m.bot_id));
      if (atMe) head.append(UI.el("span", "chat-tag at", "@你"));
      if (head.children.length > 0) main.append(head);

      var bubble = UI.el("div", "chat-bubble" + (atMe ? " at-me" : "") +
        (m.kind === "file" ? " file" : ""));
      if (m.kind === "file") {
        bubble.append(fileBody(m));
      } else {
        var textEl = UI.el("div", "chat-text");
        textEl.append(bodyNode(m.body));
        bubble.append(textEl);
      }
      bubble.title = timeText(m.at);
      main.append(bubble);

      // 撤回：本人随时可撤，管理员可撤任意一条；平时收起，悬停才出现
      if (m.id && (m.user_id === me.userID || me.role >= 3)) {
        var ops = UI.el("div", "chat-ops");
        var del = UI.el("button", "chat-recall", "撤回");
        del.title = "撤回这条消息";
        del.addEventListener("click", function () { remove(m.id, del); });
        ops.append(del);
        main.append(ops);
      }

      item.append(main);
      return item;
    }

    function appendMessage(m, opts) {
      if (m.id) {
        if (seen[m.id]) return;
        seen[m.id] = true;
      }
      var prev = messages.length ? messages[messages.length - 1] : null;
      var stick = nearBottom() || (m.user_id && m.user_id === me.userID) || m.kind === "alert";
      messages.push(m);
      if (searching) return; // 搜索期间只累积，不打乱结果列表
      if (emptyEl.parentNode) emptyEl.remove();

      var sep = timeSeparator(prev && prev.at, m.at);
      if (sep) logEl.append(sep);
      logEl.append(makeItem(m, prev));

      if (!opts || opts.scroll !== false) {
        if (stick) scrollBottom();
      }
      refreshJump();
      markLoadedRead();
    }

    function renderAll(list) {
      logEl.textContent = "";
      logEl.append(moreWrap);
      seen = {};
      messages = [];
      if (!list || list.length === 0) {
        logEl.append(emptyEl);
        refreshJump();
        return;
      }
      var frag = document.createDocumentFragment();
      var prev = null;
      var newMarked = false;
      list.forEach(function (m) {
        if (m.id) {
          if (seen[m.id]) return;
          seen[m.id] = true;
        }
        // 只在第一次进入时标一次；之后新来的消息本来就是实时看到的
        if (!newMarked && readPos && m.id && m.id > readPos) {
          frag.append(newSep());
          newMarked = true;
        }
        messages.push(m);
        var sep = timeSeparator(prev && prev.at, m.at);
        if (sep) frag.append(sep);
        frag.append(makeItem(m, prev));
        prev = m;
      });
      logEl.append(frag);
      scrollBottom();
      markLoadedRead();
    }

    /* ---------- 搜索聊天记录 ---------- */

    function renderSearch(list) {
      logEl.textContent = "";
      if (!list || list.length === 0) {
        logEl.append(UI.el("div", "chat-empty", "没有匹配的消息，换个关键字试试。"));
        return;
      }
      var frag = document.createDocumentFragment();
      var prev = null;
      list.forEach(function (m) {
        var sep = timeSeparator(prev && prev.at, m.at);
        if (sep) frag.append(sep);
        frag.append(makeItem(m, prev));
        prev = m;
      });
      logEl.append(frag);
      logEl.scrollTop = 0; // 结果按时间正序，从最早的一条看起
    }

    async function doSearch() {
      var kw = searchInput.value.trim();
      if (!kw) {
        exitSearch();
        return;
      }
      searching = true;
      searchExit.hidden = false;
      jumpBtn.hidden = true;
      searchInfo.className = "chat-search-info";
      searchInfo.textContent = "搜索中…";
      var res;
      try {
        res = await UI.api.chatMessages({ q: kw, limit: SEARCH_LIMIT });
      } catch (e) {
        if (disposed || !searching) return;
        searchInfo.className = "chat-search-info bad";
        searchInfo.textContent = "搜索失败：" + e.message;
        return;
      }
      if (disposed || !searching) return;
      var list = (res && res.messages) || [];
      searchInfo.className = "chat-search-info";
      searchInfo.textContent = "找到 " + list.length + " 条" +
        (list.length >= SEARCH_LIMIT ? "（只显示最近 " + SEARCH_LIMIT + " 条）" : "");
      renderSearch(list);
    }

    /* 退出搜索：消息区回到实时列表，把搜索期间累积的新消息一并补上 */
    function exitSearch() {
      if (!searching && !searchInput.value) return;
      searching = false;
      searchInput.value = "";
      searchExit.hidden = true;
      searchInfo.textContent = "";
      renderAll(messages);
    }

    searchInput.addEventListener("keydown", function (e) {
      if (e.key === "Enter") {
        e.preventDefault();
        doSearch();
      } else if (e.key === "Escape") {
        e.preventDefault();
        toggleSearch(false);
      }
    });
    searchExit.addEventListener("click", exitSearch);

    function setNotice(m) {
      // 公告条出现/消失会改变日志区高度；原先贴着底部的话要补回底部，
      // 否则最新一条消息会被输入框挡住半截。
      var stick = nearBottom();
      if (!m) {
        noticeEl.hidden = true;
      } else {
        noticeEl.hidden = false;
        noticeText.textContent = m.body;
        noticeMeta.textContent = (m.display_name || m.username || "管理员") + " · " + timeText(m.at);
      }
      if (stick) scrollBottom();
    }

    // 公告可能被撤回：重新问一次服务端，回退到上一条或直接隐藏
    function refreshNotice() {
      UI.api.chatNotice().then(function (res) {
        if (!disposed) setNotice(res && res.notice);
      }).catch(function () { /* 公告读不到不影响聊天 */ });
    }

    async function remove(id, btn) {
      btn.disabled = true;
      try {
        var res = await UI.api.chatDelete(id);
        // 实时通道在线时由广播统一处理；断线状态下本地补删 + 补系统提示，避免界面残留
        if (!UI.chatFeed.isOpen()) {
          handleEvent({ type: "deleted", id: id });
          if (res && res.message) appendMessage(res.message);
        }
      } catch (e) {
        if (!disposed) showTip("撤回失败：" + e.message);
        btn.disabled = false;
      }
    }

    /* ---------- 侧栏：成员与命令 ---------- */

    /* 点在线成员把「@名字」插到光标处：比手打准确，也提示了这个用法 */
    function mention(name) {
      if (!name) return;
      var pos = input.selectionStart === undefined ? input.value.length : input.selectionStart;
      var before = input.value.slice(0, pos);
      var after = input.value.slice(pos);
      var text = (before && !/\s$/.test(before) ? " " : "") + "@" + name + " ";
      input.value = before + text + after;
      var caret = before.length + text.length;
      input.setSelectionRange(caret, caret);
      syncSend();
      input.focus();
    }

    function renderSide() {
      sideBody.textContent = "";
      countEl.textContent = peers.length > 0 ? peers.length + " 人在线" : "";

      var card = UI.el("div", "chat-side-card");
      card.append(
        UI.el("div", "chat-side-name", "运维公共频道"),
        UI.el("div", "chat-side-desc",
          "所有已登录成员可见；消息保存在数据库中。")
      );
      sideBody.append(card);

      sideBody.append(UI.el("div", "chat-side-title", "在线成员（" + peers.length + "）"));
      if (peers.length === 0) {
        sideBody.append(UI.el("div", "chat-side-empty", "暂无其他在线成员"));
      } else {
        peers.forEach(function (p) {
          var row = UI.el("div", "chat-member");
          row.append(UI.el("div", "chat-member-avatar", initial(p.display)));
          var info = UI.el("div", "chat-member-info");
          var name = UI.el("div", "chat-member-name", p.display);
          if (p.conns > 1) name.textContent += " ×" + p.conns;
          info.append(name, UI.el("div", "chat-member-role", p.role_name));
          row.append(info);
          if (p.user_id === me.userID) {
            row.title = "这是你自己";
          } else {
            row.title = "点击 @ " + p.display;
            UI.clickable(row, function () { mention(p.display); });
          }
          sideBody.append(row);
        });
      }
    }

    sideHead.append(UI.el("span", "title", "频道"), UI.el("span", "grow"));

    /* ---------- 发送与模式 ---------- */

    function setMode(next) {
      mode = next;
      modeSel.value = mode;
      if (botSel) botSel.hidden = mode !== "alert";
      if (mode === "alert") {
        input.placeholder = "描述告警现象，例如：磁盘使用率 98%，影响订单服务";
      } else if (mode === "notice") {
        input.placeholder = "公告内容会置顶展示给所有人";
      } else {
        input.placeholder = "说点什么…（输入 / 查看运维命令）";
      }
      input.focus();
    }

    async function send() {
      var text = input.value.trim();
      if (!text || sending) return;
      sending = true;
      syncSend();
      var botID = mode === "alert" && botSel ? botSel.value : "";
      try {
        var res = await UI.api.chatSend(mode, text, botID);
        input.value = "";
        (res.messages || []).forEach(function (m) { appendMessage(m); });
        if (mode !== "text") setMode("text");
        input.focus();
      } catch (e) {
        /* 输入框内容保留，用户可以直接点提示里的「重试」 */
        if (!disposed) showTip("发送失败：" + e.message, send);
      } finally {
        sending = false;
        syncSend();
      }
    }

    /* ---------- 发送文件（选择 / 粘贴 / 拖拽） ---------- */

    var uploadQueue = []; // 待上传文件：多选或一次拖入多个时依次上传
    var uploadReq = null; // 当前上传请求，可取消
    var uploading = false;

    // 单个文件超限时只提示并跳过，不影响同一批里的其它文件
    function enqueueFiles(files) {
      Array.prototype.forEach.call(files || [], function (f) {
        if (!f) return;
        if (f.size > MAX_FILE) {
          showTip("跳过「" + (f.name || "文件") + "」：文件过大（最大 50MB）");
          return;
        }
        uploadQueue.push(f);
      });
      pumpUpload();
    }

    function pumpUpload() {
      if (uploading || uploadQueue.length === 0) return;
      uploadCurrent(uploadQueue.shift());
    }

    /* 上传走 XHR：能显示进度、能取消。成功后服务端会广播同一条消息，
       在线时由 WS 收到，离线时用响应里的消息补进来，appendMessage 按 ID 去重。 */
    async function uploadCurrent(file) {
      uploading = true;
      fileBtn.disabled = true;
      cancelBtn.hidden = false;
      uploadInfo.textContent = "正在上传 " + file.name + "…";
      var canceled = false;
      var req = UI.api.chatUpload(file, function (loaded, total) {
        if (disposed || !total) return;
        uploadInfo.textContent = "正在上传 " + file.name + " " +
          Math.floor(loaded * 100 / total) + "%";
      });
      uploadReq = req;
      try {
        var res = await req;
        if (disposed) return;
        ((res && res.messages) || []).forEach(function (m) { appendMessage(m); });
      } catch (e) {
        canceled = !!(e && e.canceled);
        uploadQueue = []; // 取消或失败都清空排队，避免用户误以为还会继续传
        if (disposed) return;
        if (canceled) {
          showTip("已取消上传「" + file.name + "」");
        } else {
          showTip("上传失败：" + e.message, function () { uploadCurrent(file); });
        }
      } finally {
        uploadReq = null;
        uploading = false;
        if (!canceled && !disposed) pumpUpload();
        if (!disposed) {
          fileBtn.disabled = false;
          cancelBtn.hidden = true;
          uploadInfo.textContent = "";
        }
      }
    }

    cancelBtn.addEventListener("click", function () {
      if (uploadReq && uploadReq.abort) uploadReq.abort();
    });

    fileBtn.addEventListener("click", function () { fileInput.click(); });
    fileInput.addEventListener("change", function () {
      enqueueFiles(fileInput.files);
      fileInput.value = ""; // 允许连续选同一个文件
    });

    /* 粘贴截图直接发送：剪贴板里有文件时不再把内容贴进输入框 */
    input.addEventListener("paste", function (e) {
      var dt = e.clipboardData;
      if (!dt) return;
      var files = Array.prototype.slice.call(dt.files || []);
      if (files.length === 0 && dt.items) {
        for (var i = 0; i < dt.items.length; i++) {
          if (dt.items[i].kind !== "file") continue;
          var f = dt.items[i].getAsFile();
          if (f) files.push(f);
        }
      }
      if (files.length === 0) return;
      e.preventDefault();
      enqueueFiles(files);
    });

    /* 拖拽文件到聊天区：整个面板都拦下默认行为，避免浏览器直接打开文件；
       遮罩只盖消息区，提示更聚焦。dragenter/leave 会在子元素间反复触发，用计数抵消。 */
    var dragDepth = 0;

    function hasFileDrag(e) {
      var dt = e.dataTransfer;
      if (!dt || !dt.types) return false;
      for (var i = 0; i < dt.types.length; i++) {
        if (dt.types[i] === "Files") return true;
      }
      return false;
    }

    function hideDropMask() {
      dragDepth = 0;
      dropMask.hidden = true;
    }

    stage.addEventListener("dragenter", function (e) {
      if (!hasFileDrag(e)) return;
      e.preventDefault();
      dragDepth++;
      dropMask.hidden = false;
    });
    stage.addEventListener("dragover", function (e) {
      if (!hasFileDrag(e)) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = "copy";
      dropMask.hidden = false;
    });
    stage.addEventListener("dragleave", function (e) {
      if (!hasFileDrag(e)) return;
      dragDepth = Math.max(0, dragDepth - 1);
      if (dragDepth === 0) hideDropMask();
    });
    stage.addEventListener("drop", function (e) {
      if (!hasFileDrag(e)) return;
      e.preventDefault();
      hideDropMask();
      enqueueFiles(e.dataTransfer.files);
    });

    /* ---------- 历史与实时通道 ---------- */

    async function loadLatest() {
      var res;
      try {
        res = await UI.api.chatMessages({ limit: PAGE });
      } catch (e) {
        if (!disposed) {
          setStatus("读取消息失败", "bad");
          showTip(e.message);
        }
        return;
      }
      if (disposed) return;
      var list = (res && res.messages) || [];
      hasMore = list.length >= PAGE;
      moreWrap.hidden = !hasMore;
      // 请求期间实时推送可能已经插入了更新的消息：合并进来，别被历史整页覆盖
      var maxID = list.length ? list[list.length - 1].id : 0;
      messages.forEach(function (m) {
        if (!m.id || m.id > maxID) list.push(m);
      });
      renderAll(list);
      loaded = true;
      // 首屏的消息接口顺带返回最新公告，不再单独请求
      setNotice(res && res.notice);
    }

    async function loadMore() {
      if (!hasMore || messages.length === 0) return;
      var first = messages[0];
      if (!first || !first.id) return;
      moreBtn.disabled = true;
      var res;
      try {
        res = await UI.api.chatMessages({ before: first.id, limit: PAGE });
      } catch (e) {
        if (!disposed) showTip("加载更早消息失败：" + e.message);
        moreBtn.disabled = false;
        return;
      }
      if (disposed) return;
      var list = (res && res.messages) || [];
      hasMore = list.length >= PAGE;
      moreWrap.hidden = !hasMore;
      moreBtn.disabled = false;
      if (list.length === 0) return;

      var prevHeight = logEl.scrollHeight;
      var oldFirst = messages[0];
      var oldHead = moreWrap.nextSibling;
      messages = list.concat(messages);
      var anchor = moreWrap.nextSibling;
      var frag = document.createDocumentFragment();
      var prev = null;
      list.forEach(function (m) {
        if (m.id) {
          if (seen[m.id]) return;
          seen[m.id] = true;
        }
        var sep = timeSeparator(prev && prev.at, m.at);
        if (sep) frag.append(sep);
        frag.append(makeItem(m, prev));
        prev = m;
      });
      logEl.insertBefore(frag, anchor);
      // 拼接处同一天且间隔不足 5 分钟时，旧页首的时间分隔线会重复，去掉旧的那条
      if (prev && oldFirst && oldHead && oldHead.classList.contains("chat-time-sep") &&
          sameDay(new Date(prev.at), new Date(oldFirst.at)) &&
          new Date(oldFirst.at) - new Date(prev.at) < GROUP_GAP) {
        oldHead.remove();
      }
      // 保持视觉位置不跳：补上新增内容的高度
      logEl.scrollTop += logEl.scrollHeight - prevHeight;
      refreshJump();
    }

    // 断线重连补齐：只拉「比最后一条更新」的消息，避免整页重渲染导致位置跳动
    async function catchUp() {
      if (!loaded) return;
      var last = 0;
      for (var i = messages.length - 1; i >= 0; i--) {
        if (messages[i].id) { last = messages[i].id; break; }
      }
      if (!last) return;
      try {
        var res = await UI.api.chatMessages({ after: last, limit: PAGE });
        var list = (res && res.messages) || [];
        list.forEach(function (m) { appendMessage(m); });
        if (list.length >= PAGE) catchUp();
      } catch (e) {
        // 下一次重连或用户刷新会再补，这里不打扰
      }
    }

    function handleEvent(ev) {
      switch (ev.type) {
        case "hello":
          peers = ev.users || [];
          renderSide();
          if (ev.notice) setNotice(ev.notice);
          break;
        case "presence":
          peers = ev.users || [];
          renderSide();
          break;
        case "message":
          if (ev.message) {
            appendMessage(ev.message);
            if (ev.message.kind === "notice") setNotice(ev.message);
          }
          break;
        case "deleted":
          if (ev.id) {
            messages = messages.filter(function (m) { return m.id !== ev.id; });
            delete seen[ev.id];
            // 重新渲染成本很低（一页最多 50 条），比给每个节点打 ID 标记更简单
            var keepScroll = logEl.scrollTop;
            renderAll(messages);
            logEl.scrollTop = keepScroll;
            refreshJump();
            refreshNotice();
          }
          break;
        case "bye":
          setStatus("登录状态已失效，请重新登录", "bad");
          break;
      }
    }

    /* 连接状态由 UI.chatFeed 统一维护；面板只把它翻译成头上的文字。
       重连成功时补拉漏掉的消息（连接在面板打开前就已建立的情况下不需要）。 */
    function applyStatus(next) {
      if (disposed) return;
      if (next === "open") {
        setStatus("实时已连接", "ok");
        catchUp();
      } else if (next === "connecting") {
        setStatus("连接中…", "");
      } else if (next === "bad") {
        setStatus("登录状态已失效，请重新登录", "bad");
      } else {
        setStatus("实时连接断开，正在重连…", "bad");
      }
    }

    /* ---------- 右上角「⋯」：会话相关的功能都收在这里 ---------- */

    var menu = null;

    function closeMenu() {
      if (!menu) return;
      menu.remove();
      menu = null;
    }

    function toggleSearch(show) {
      var next = show === undefined ? searchBar.hidden : show;
      searchBar.hidden = !next;
      if (next) {
        searchInput.focus();
        return;
      }
      exitSearch();
      searchInput.blur();
    }

    function toggleMenu() {
      if (menu) {
        closeMenu();
        return;
      }
      var pop = UI.el("div", "machine-pop chat-menu");
      function item(label, sub, fn) {
        var row = UI.el("div", "machine-pop-item");
        row.append(UI.el("div", "machine-pop-name", label), UI.el("div", "machine-pop-sub", sub));
        UI.clickable(row, function () {
          closeMenu();
          fn();
        });
        pop.append(row);
      }
      item("搜索聊天记录", "按关键字查历史消息", function () { toggleSearch(true); });
      item("快捷命令", "输入 / 查看可用的运维命令", function () {
        input.value = "/";
        syncSend();
        input.focus();
        renderCmds();
      });
      item("回到最新", "跳到最新一条消息", function () {
        if (!searchBar.hidden) toggleSearch(false);
        else scrollBottom();
      });
      document.body.append(pop);
      var r = menuBtn.getBoundingClientRect();
      var left = Math.min(r.right - pop.offsetWidth, window.innerWidth - pop.offsetWidth - 8);
      pop.style.left = Math.max(8, left) + "px";
      pop.style.top = r.bottom + 6 + "px";
      menu = pop;
    }

    menuBtn.addEventListener("click", function (ev) {
      ev.stopPropagation(); // 别让下面的「点空白关闭」立刻把它关掉
      toggleMenu();
    });
    function onDocClick(e) {
      if (!menu || menu.contains(e.target)) return;
      closeMenu();
    }
    function onDocKey(e) {
      if (e.key !== "Escape") return;
      closeViewer();
      closeMenu();
    }
    document.addEventListener("click", onDocClick);
    document.addEventListener("keydown", onDocKey);

    /* ---------- 事件绑定 ---------- */

    moreBtn.addEventListener("click", loadMore);
    sendBtn.addEventListener("click", send);
    jumpBtn.addEventListener("click", scrollBottom);
    modeSel.addEventListener("change", function () { setMode(modeSel.value); });
    input.addEventListener("keydown", function (e) {
      /* 命令列表开着时优先用它：上下选、Tab/Enter 补全、Esc 收起 */
      if (!cmdBox.hidden) {
        if (e.key === "ArrowDown" || e.key === "ArrowUp") {
          e.preventDefault();
          var n = cmdShown.length;
          cmdPick = (cmdPick + (e.key === "ArrowDown" ? 1 : n - 1)) % n;
          renderCmds();
          return;
        }
        if ((e.key === "Enter" || e.key === "Tab") && !e.isComposing) {
          e.preventDefault();
          if (cmdShown[cmdPick]) applyCommand(cmdShown[cmdPick]);
          return;
        }
        if (e.key === "Escape") {
          e.preventDefault();
          closeCmds();
          return;
        }
      }
      if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
        e.preventDefault();
        send();
      }
    });
    input.addEventListener("input", function () {
      cmdPick = 0;
      renderCmds();
      syncSend();
    });
    logEl.addEventListener("scroll", refreshJump);

    /* ---------- 启动 ---------- */

    peers = UI.chatFeed.peers();
    renderSide();
    setMode("text");
    loadLatest();

    offEvent = UI.chatFeed.onEvent(handleEvent);
    offStatus = UI.chatFeed.onStatus(applyStatus);
    applyStatus(UI.chatFeed.status());
    document.addEventListener("visibilitychange", onVisibility);

    return function dispose() {
      disposed = true;
      uploadQueue = [];
      if (uploadReq && uploadReq.abort) uploadReq.abort();
      if (tipTimer) clearTimeout(tipTimer);
      if (offEvent) offEvent();
      if (offStatus) offStatus();
      document.removeEventListener("visibilitychange", onVisibility);
      document.removeEventListener("click", onDocClick);
      document.removeEventListener("keydown", onDocKey);
      closeMenu();
      closeViewer();
      viewer.remove();
    };
  }

  UI.registerPanel({
    id: "chat",
    name: "聊天室",
    icon: "chat",
    order: 10,
    mount: mount,
  });
})();
