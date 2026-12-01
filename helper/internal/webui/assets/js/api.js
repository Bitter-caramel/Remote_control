/* 后端接口封装与通用小工具。
   所有 /api/* 都要求已登录：收到 401 时交给 session.js 弹回登录页。 */
(function () {
  "use strict";

  /* 请求超时：断网或后端卡死时不能让界面一直转圈 */
  var TIMEOUT_MS = 20000;

  /* 断网横幅：任意一次请求出现网络错误就亮，任意一次请求成功就灭。
     浏览器断网时只会抛英文的 Failed to fetch，直接显示等于没说。 */
  var offline = false;
  function setOffline(bad) {
    if (offline === bad) return;
    offline = bad;
    var bar = document.getElementById("net-banner");
    if (!bar) {
      bar = el("div", "net-banner");
      bar.id = "net-banner";
      bar.textContent = "与服务器断开连接，正在自动重试…";
      document.body.append(bar);
    }
    bar.hidden = !bad;
  }

  async function request(method, url, body) {
    const opts = { method: method, cache: "no-store", headers: {} };
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }

    const ctrl = new AbortController();
    const timer = setTimeout(function () { ctrl.abort(); }, TIMEOUT_MS);
    let resp = null;
    let text = "";
    try {
      opts.signal = ctrl.signal;
      resp = await fetch(url, opts);
      text = await resp.text();
    } catch (e) {
      setOffline(true);
      throw new Error(e && e.name === "AbortError"
        ? "请求超时，服务器没有响应"
        : "无法连接服务器，请检查网络");
    } finally {
      clearTimeout(timer);
    }
    setOffline(false);

    if (resp.status === 401) {
      window.UI.session.expired();
      throw new Error("登录状态已失效");
    }

    let data = null;
    if (text) {
      try {
        data = JSON.parse(text);
      } catch (e) {
        data = null;
      }
    }
    if (!resp.ok) {
      throw new Error((data && data.error) || "HTTP " + resp.status);
    }
    return data;
  }

  const api = {
    /* 登录态 */
    me: () => request("GET", "/api/me"),
    login: (username, password) => request("POST", "/api/login", { username, password }),
    logout: () => request("POST", "/api/logout"),

    /* 在线机器列表（服务端已按角色过滤） */
    bots: () => request("GET", "/api/bots"),
    /* 日志：kind = program | bots | bot（bot 需带 id） */
    logs: (kind, id) =>
      request("GET", "/api/logs?kind=" + encodeURIComponent(kind) +
        (id ? "&id=" + encodeURIComponent(id) : "")),

    /* 接入/接续/释放的播报历史（服务端已按机器等级过滤） */
    events: (limit) =>
      request("GET", "/api/events" + (limit ? "?limit=" + encodeURIComponent(limit) : "")),

    /* 操作上下文 */
    ctxList: (botID) =>
      request("GET", "/api/bots/" + encodeURIComponent(botID) + "/ctx"),
    ctxOpen: (botID) =>
      request("POST", "/api/bots/" + encodeURIComponent(botID) + "/ctx", {}),
    ctxRequest: (ctxID, mode) =>
      request("POST", "/api/ctx/" + encodeURIComponent(ctxID) + "/request", { mode: mode }),
    ctxRequests: () => request("GET", "/api/ctx/requests"),
    ctxAnswer: (id, accept) =>
      request("POST", "/api/ctx/requests/" + encodeURIComponent(id) + "/answer", { accept: !!accept }),
    ctxGrants: () => request("GET", "/api/ctx/grants"),
    ctxRevoke: (id) =>
      request("POST", "/api/ctx/grants/" + encodeURIComponent(id) + "/revoke", {}),
    setWatchDefault: (on) => request("POST", "/api/me/watch-default", { on: !!on }),
    /* 我拥有的全部上下文（跨机器，含离线机器） */
    myContexts: () => request("GET", "/api/me/contexts"),
    /* 自己的资料与口令（设置面板） */
    setProfile: (displayName) =>
      request("POST", "/api/me/profile", { display_name: displayName }),
    changePassword: (oldPassword, newPassword) =>
      request("POST", "/api/me/password", { old_password: oldPassword, new_password: newPassword }),

    /* 命令历史回放保留策略（管理员） */
    replaySettings: () => request("GET", "/api/replay/settings"),
    setReplaySettings: (cfg) => request("POST", "/api/replay/settings", cfg),

    /* 公共运维聊天室 */
    chatMessages: (opts) => {
      const p = opts || {};
      const q = ["limit=" + (p.limit || 50)];
      if (p.before) q.push("before=" + encodeURIComponent(p.before));
      if (p.after) q.push("after=" + encodeURIComponent(p.after));
      if (p.q) q.push("q=" + encodeURIComponent(p.q));
      return request("GET", "/api/chat/messages?" + q.join("&"));
    },
    chatNotice: () => request("GET", "/api/chat/notice"),
    chatSend: (kind, text, botID) =>
      request("POST", "/api/chat/send", { kind: kind || "text", text: text, bot_id: botID || "" }),
    chatDelete: (id) =>
      request("DELETE", "/api/chat/messages/" + encodeURIComponent(id)),
    /* 聊天室文件：multipart 上传。用 XHR 而不是 fetch，是为了拿到上传进度、
       也为了能中途取消（返回的 Promise 带 abort()）。取消时 reject 的错误带 canceled=true，
       调用方据此区分「用户取消」和「真失败」。
       上传成功后返回 {messages:[文件消息]}，与 WS 广播的是同一条（前端按 ID 去重）。 */
    chatUpload: (file, onProgress) => {
      var xhr = new XMLHttpRequest();
      xhr.open("POST", "/api/chat/upload");
      xhr.responseType = "text";
      if (xhr.upload && onProgress) {
        xhr.upload.onprogress = function (e) {
          if (e.lengthComputable) onProgress(e.loaded, e.total);
        };
      }
      var promise = new Promise(function (resolve, reject) {
        xhr.onload = function () {
          var data = null;
          try { data = JSON.parse(xhr.responseText); } catch (e) { data = null; }
          if (xhr.status === 401) {
            window.UI.session.expired();
            reject(new Error("登录状态已失效"));
            return;
          }
          if (xhr.status < 200 || xhr.status >= 300) {
            reject(new Error((data && data.error) || "HTTP " + xhr.status));
            return;
          }
          resolve(data);
        };
        xhr.onerror = function () {
          reject(new Error("无法连接服务器，请检查网络"));
        };
        xhr.onabort = function () {
          var err = new Error("已取消上传");
          err.canceled = true;
          reject(err);
        };
        var fd = new FormData();
        fd.append("file", file, file.name);
        xhr.send(fd);
      });
      promise.abort = function () {
        try { xhr.abort(); } catch (e) { /* 已经结束则忽略 */ }
      };
      return promise;
    },

    /* 机器管理（管理员） */
    botsAll: () => request("GET", "/api/bots/all"),
    setBotMinRole: (id, minRole) =>
      request("POST", "/api/bots/" + encodeURIComponent(id) + "/min-role", { min_role: minRole }),
    setBotNote: (id, note) =>
      request("POST", "/api/bots/" + encodeURIComponent(id) + "/note", { note: note }),
    /* 重置机器的接入令牌：那台机器下次上线会重新绑定（config.json 丢失时用） */
    resetBotToken: (id) =>
      request("POST", "/api/bots/" + encodeURIComponent(id) + "/token-reset", {}),

    /* 账号管理（管理员） */
    users: () => request("GET", "/api/users"),
    createUser: (user) => request("POST", "/api/users", user),
    setUserRole: (id, role) => request("POST", "/api/users/" + id + "/role", { role: role }),
    setUserPassword: (id, password) =>
      request("POST", "/api/users/" + id + "/password", { password: password || "" }),
    setUserDisabled: (id, disabled) =>
      request("POST", "/api/users/" + id + "/disabled", { disabled: disabled }),
    deleteUser: (id) => request("DELETE", "/api/users/" + id),

    /* 审计日志（管理员）：最近 N 条，分类与关键字过滤在前端做 */
    audit: (limit) =>
      request("GET", "/api/audit" + (limit ? "?limit=" + encodeURIComponent(limit) : "")),
  };

  /* 角色档位，与服务端 store 包保持一致 */
  const ROLES = [
    { value: 1, label: "观察者" },
    { value: 2, label: "普通用户" },
    { value: 3, label: "管理员" },
  ];

  /* 文本 → base64（终端按键以 UTF-8 字节传输） */
  function b64encode(str) {
    const bytes = new TextEncoder().encode(str);
    let bin = "";
    for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
    return btoa(bin);
  }

  /* base64 → 字节数组（终端输出可能是任意字节，不能按字符串处理） */
  function b64decode(b64) {
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }

  function el(tag, cls, text) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  /* 角色下拉框（账号管理与机器等级共用） */
  function roleSelect(value) {
    const sel = el("select", "input");
    ROLES.forEach(function (r) {
      const opt = el("option", null, r.label);
      opt.value = String(r.value);
      if (r.value === value) opt.selected = true;
      sel.append(opt);
    });
    return sel;
  }

  /* 一行表单：标签 + 控件 */
  function field(label, control) {
    const wrap = el("label", "field");
    wrap.append(el("span", null, label), control);
    return wrap;
  }

  /* 主区里的一段表单区块 */
  function section(title) {
    const box = el("div", "section");
    box.append(el("div", "section-title", title));
    return box;
  }

  /* 让任意元素可点击且键盘可达（列表行用：Tab 能停、回车/空格能触发）。
     行是 div 而不是 button，是因为行内还要放按钮/徽标，button 不能嵌套 button。 */
  function clickable(node, fn) {
    node.tabIndex = 0;
    node.setAttribute("role", "button");
    node.addEventListener("click", fn);
    node.addEventListener("keydown", function (e) {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        fn(e);
      }
    });
    return node;
  }

  /* 空状态：图标 + 一句结论 + 一句下一步怎么做（+ 可选按钮）。
     只有「暂无数据」四个字是没人愿意看的，所以统一走这里。 */
  function empty(opts) {
    const box = el("div", "empty-state");
    const o = opts || {};
    if (window.UI.icon && o.icon) {
      const ico = el("div", "empty-ico");
      ico.append(window.UI.icon(o.icon));
      box.append(ico);
    }
    if (o.title) box.append(el("div", "empty-title", o.title));
    if (o.hint) box.append(el("div", "empty-hint", o.hint));
    if (o.action) {
      const btn = el("button", "icon-btn empty-act", o.action);
      btn.addEventListener("click", o.onAction || function () {});
      box.append(btn);
    }
    return box;
  }

  /* 本机界面偏好：只存浏览器，不涉及账号权限，也不会上传。
     统一放在一个 JSON 里，避免 localStorage 被十几个零散 key 塞满。 */
  var PREFS_KEY = "ra.prefs";

  function readPrefs() {
    try {
      var raw = localStorage.getItem(PREFS_KEY);
      return raw ? JSON.parse(raw) || {} : {};
    } catch (e) {
      return {};
    }
  }

  var prefs = {
    get: function (key, dflt) {
      var obj = readPrefs();
      return obj[key] === undefined ? dflt : obj[key];
    },
    set: function (key, val) {
      try {
        var obj = readPrefs();
        obj[key] = val;
        localStorage.setItem(PREFS_KEY, JSON.stringify(obj));
      } catch (e) {
        /* 隐私模式下写不进去：本次会话内不生效，不打断用户操作 */
      }
    },
  };

  /* 时间 / 体积 / 头像首字母的公共格式化。
     以前聊天、播报、用户管理、机器管理、回放各写了一份 pad / timeText / fmtTime / fmtBytes，
     文案还略有出入；统一放这里，面板直接调 UI.fmt.xxx。 */
  function pad2(n) { return n < 10 ? "0" + n : String(n); }

  function toDate(v) {
    var d = v instanceof Date ? v : new Date(v);
    return isNaN(d.getTime()) ? null : d;
  }

  function sameDay(a, b) {
    return a.getFullYear() === b.getFullYear() &&
      a.getMonth() === b.getMonth() &&
      a.getDate() === b.getDate();
  }

  var fmt = {
    pad2: pad2,
    sameDay: function (a, b) {
      if (!(a instanceof Date)) a = toDate(a);
      if (!(b instanceof Date)) b = new Date();
      if (!a || !b) return false;
      return sameDay(a, b);
    },
    /* 时:分 */
    hm: function (v) {
      var d = toDate(v);
      return d ? pad2(d.getHours()) + ":" + pad2(d.getMinutes()) : "--:--";
    },
    /* 时:分:秒（播报面板用） */
    hms: function (v) {
      var d = toDate(v);
      if (!d) return "--:--:--";
      return pad2(d.getHours()) + ":" + pad2(d.getMinutes()) + ":" + pad2(d.getSeconds());
    },
    /* 今天只给时:分，其它日子补「月-日」 */
    short: function (v) {
      var d = toDate(v);
      if (!d) return "";
      var now = new Date();
      var hm = pad2(d.getHours()) + ":" + pad2(d.getMinutes());
      if (sameDay(d, now)) return hm;
      return (d.getMonth() + 1) + "-" + pad2(d.getDate()) + " " + hm;
    },
    /* 今天 / 昨天 / 8月9日 / 2024年8月9日（聊天记录的时间分隔） */
    day: function (v) {
      var d = toDate(v);
      if (!d) return "";
      var now = new Date();
      if (sameDay(d, now)) return "今天";
      if (sameDay(d, new Date(now.getTime() - 86400000))) return "昨天";
      if (d.getFullYear() === now.getFullYear()) return (d.getMonth() + 1) + "月" + d.getDate() + "日";
      return d.getFullYear() + "年" + (d.getMonth() + 1) + "月" + d.getDate() + "日";
    },
    /* 管理面板里的完整时间；空值或明显无效时用 empty（默认「—」） */
    dateTime: function (v, empty) {
      var d = toDate(v);
      var tail = empty === undefined ? "—" : empty;
      if (!d || d.getFullYear() < 2000) return tail;
      return d.toLocaleString();
    },
    /* 字节数 → 512 B / 1.2 MB */
    size: function (n) {
      n = Number(n) || 0;
      if (n < 1024) return n + " B";
      var units = ["KB", "MB", "GB", "TB"];
      var v = n, i = -1;
      while (v >= 1024 && i < units.length - 1) {
        v /= 1024;
        i++;
      }
      return v.toFixed(1) + " " + units[i];
    },
    /* 显示名首字母（头像） */
    initial: function (name) {
      var s = (name || "?").trim();
      return s ? s.slice(0, 1).toUpperCase() : "?";
    },
  };

  window.UI = window.UI || {};
  window.UI.api = api;
  window.UI.prefs = prefs;
  window.UI.fmt = fmt;
  window.UI.ROLES = ROLES;
  window.UI.b64encode = b64encode;
  window.UI.b64decode = b64decode;
  window.UI.el = el;
  window.UI.roleSelect = roleSelect;
  window.UI.field = field;
  window.UI.section = section;
  window.UI.clickable = clickable;
  window.UI.empty = empty;
})();
