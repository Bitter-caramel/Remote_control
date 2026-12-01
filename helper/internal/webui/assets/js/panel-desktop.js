/* 远程桌面：为「机器」页选中的那台机器实时传递画面（JPEG 帧）+ 声音 + 键鼠操控。
   画面走 WebSocket 二进制帧（首字节 0x01），声音同样（0x02），
   控制消息走 JSON；键鼠注入用「操控权」独占，避免多人抢鼠标。
   机器由外壳（nav.js + shell.js）选择，本面板只管当前这台。 */
(function () {
  "use strict";

  var UI = window.UI;

  /* 画质预设：宽度 / 帧率 / JPEG 质量（高度由被控端按屏幕比例换算） */
  var PRESETS = [
    { label: "流畅", width: 960, fps: 10, quality: 60 },
    { label: "均衡", width: 1280, fps: 15, quality: 70 },
    { label: "高清", width: 1600, fps: 20, quality: 78 },
  ];

  /* 浏览器 KeyboardEvent.code → Windows 虚拟键码（VK） */
  var VK = {
    Escape: 0x1b, Tab: 0x09, CapsLock: 0x14, Space: 0x20, Enter: 0x0d,
    Backspace: 0x08, Delete: 0x2e, Insert: 0x2d, Home: 0x24, End: 0x23,
    PageUp: 0x21, PageDown: 0x22,
    ArrowLeft: 0x25, ArrowUp: 0x26, ArrowRight: 0x27, ArrowDown: 0x28,
    ShiftLeft: 0xa0, ShiftRight: 0xa1, ControlLeft: 0xa2, ControlRight: 0xa3,
    AltLeft: 0xa4, AltRight: 0xa5, MetaLeft: 0x5b, MetaRight: 0x5c,
    ContextMenu: 0x5d, NumLock: 0x90, ScrollLock: 0x91, Pause: 0x13,
    PrintScreen: 0x2c,
    Minus: 0xbd, Equal: 0xbb, BracketLeft: 0xdb, BracketRight: 0xdd,
    Backslash: 0xdc, Semicolon: 0xba, Quote: 0xde, Backquote: 0xc0,
    Comma: 0xbc, Period: 0xbe, Slash: 0xbf, IntlBackslash: 0xe2,
    NumpadMultiply: 0x6a, NumpadAdd: 0x6b, NumpadSubtract: 0x6d,
    NumpadDecimal: 0x6e, NumpadDivide: 0x6f, NumpadEnter: 0x0d,
  };
  for (var i = 0; i < 26; i++) VK["Key" + String.fromCharCode(65 + i)] = 0x41 + i;
  for (var d = 0; d < 10; d++) {
    VK["Digit" + d] = 0x30 + d;
    VK["Numpad" + d] = 0x60 + d;
  }
  for (var f = 1; f <= 12; f++) VK["F" + f] = 0x6f + f;

  /* 需要 KEYEVENTF_EXTENDEDKEY 的键 */
  var EXTENDED = {
    ArrowLeft: 1, ArrowUp: 1, ArrowRight: 1, ArrowDown: 1,
    Insert: 1, Delete: 1, Home: 1, End: 1, PageUp: 1, PageDown: 1,
    NumpadDivide: 1, NumpadEnter: 1, ControlRight: 1, AltRight: 1,
    NumLock: 1, PrintScreen: 1, ContextMenu: 1,
  };

  /* AudioWorklet：环形缓冲播放 PCM，欠载时输出静音（不卡画面） */
  var WORKLET_CODE = [
    "class RDPlayer extends AudioWorkletProcessor {",
    "  constructor(options) {",
    "    super();",
    "    var ch = (options && options.processorOptions && options.processorOptions.channels) || 2;",
    "    this.ch = ch;",
    "    this.ring = [];",
    "    this.offset = 0;",
    "    this.maxFrames = 24000;",
    "    var self = this;",
    "    this.port.onmessage = function (e) {",
    "      var data = e.data;",
    "      if (!data || !data.length) return;",
    "      self.ring.push(data);",
    "      var frames = 0;",
    "      for (var i = 0; i < self.ring.length; i++) frames += self.ring[i].length / self.ch;",
    "      while (frames > self.maxFrames && self.ring.length > 1) {",
    "        var drop = self.ring.shift();",
    "        frames -= drop.length / self.ch;",
    "      }",
    "    };",
    "  }",
    "  process(inputs, outputs) {",
    "    var out = outputs[0];",
    "    var frames = out[0].length;",
    "    var written = 0;",
    "    while (written < frames && this.ring.length) {",
    "      var chunk = this.ring[0];",
    "      var availFrames = (chunk.length - this.offset) / this.ch;",
    "      var need = frames - written;",
    "      var n = Math.min(availFrames, need);",
    "      for (var i = 0; i < n; i++) {",
    "        for (var c = 0; c < this.ch && c < out.length; c++) {",
    "          out[c][written + i] = chunk[this.offset + i * this.ch + c];",
    "        }",
    "      }",
    "      written += n;",
    "      this.offset += n * this.ch;",
    "      if (this.offset >= chunk.length) { this.ring.shift(); this.offset = 0; }",
    "    }",
    "    return true;",
    "  }",
    "}",
    "registerProcessor('rd-player', RDPlayer);",
  ].join("\n");

  function mount(ctx) {
    var stage = ctx.stage;
    var currentBotID = UI.nav.bot();

    var ws = null;
    var disposed = false;

    var canOperate = false;
    var selfControl = false;
    var holderName = "";
    var imgW = 0, imgH = 0;

    var decoding = false;
    var pendingBlob = null;

    var remoteRate = 48000;
    var audioCtx = null, audioNode = null;
    var audioOn = false;

    var downButtons = {};
    var downKeys = {};
    var movePending = null;
    var moveRaf = 0;

    /* 虚拟指针：只有被控端是触屏系统（画面里没有系统指针）时才启用，
       否则会和被控机自己画的指针同时出现两个。 */
    var fakeCursor = false;
    var cursorInside = false;   // 鼠标是否在画面区内
    var lastPointer = null;     // 最近一次鼠标位置（取得操控那一刻用它落点）

    /* ---------- 主区 ---------- */

    var statusEl = UI.el("span", "status", "未选择机器");
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "远程桌面"), UI.el("span", "grow"), statusEl);

    var toolbar = UI.el("div", "rd-toolbar");
    var presetSel = document.createElement("select");
    presetSel.className = "input rd-select";
    PRESETS.forEach(function (p, idx) {
      var opt = document.createElement("option");
      opt.value = String(idx);
      opt.textContent = p.label + "（" + p.width + "px / " + p.fps + "fps）";
      if (idx === 1) opt.selected = true;
      presetSel.append(opt);
    });

    var audioBtn = UI.el("button", "icon-btn", "声音：关");
    audioBtn.title = "开关被控机的声音";
    var ctrlBtn = UI.el("button", "icon-btn", "取得操控");
    ctrlBtn.title = "取得后鼠标与键盘才会注入被控机（同一时刻只有一人持有）";
    var fsBtn = UI.el("button", "icon-btn", "全屏");
    fsBtn.title = "全屏查看远程画面（Esc 退出全屏）";
    var statEl = UI.el("span", "rd-stat", "");
    statEl.hidden = true; // 收到第一帧统计前不占位
    toolbar.append(
      UI.el("span", "rd-label", "画质"), presetSel,
      audioBtn, ctrlBtn, fsBtn,
      UI.el("span", "grow"), statEl
    );

    var view = UI.el("div", "rd-view");
    var canvas = document.createElement("canvas");
    canvas.className = "rd-canvas";
    canvas.tabIndex = 0;
    var overlay = UI.el("div", "rd-overlay");
    /* 触屏被控端（手机 / 平板）没有系统指针，操控时用这个虚拟指针标出落点 */
    var cursorEl = UI.el("div", "rd-cursor");
    cursorEl.hidden = true;
    view.append(canvas, overlay, cursorEl);

    /* 隐藏输入框：承接键盘与输入法（canvas 本身无法激活 IME）。
       不覆盖在画布上，避免挡住鼠标事件；点击画布时手动聚焦它。 */
    var ime = document.createElement("textarea");
    ime.className = "rd-ime";
    ime.setAttribute("autocomplete", "off");
    ime.setAttribute("autocorrect", "off");
    ime.setAttribute("autocapitalize", "off");
    ime.setAttribute("spellcheck", "false");
    document.body.append(ime);

    var body = UI.el("div", "stage-body");
    body.append(view);
    stage.append(head, toolbar, body);

    function setStatus(text, kind) {
      statusEl.textContent = text;
      statusEl.className = "status" + (kind ? " " + kind : "");
    }

    /* 浮层文案统一从这里走：连接中/出错/断开可能带一个动作按钮，
       直接改 textContent 会把上一次的按钮留在原地。 */
    function showOverlay(text, action) {
      overlay.hidden = false;
      overlay.textContent = "";
      overlay.classList.toggle("has-action", !!action);
      overlay.append(UI.el("div", null, text));
      if (action) {
        var btn = UI.el("button", "primary-btn", action.label);
        btn.addEventListener("click", function () { action.onClick(); });
        overlay.append(btn);
      }
    }

    function send(obj) {
      if (ws && ws.readyState === 1) ws.send(JSON.stringify(obj));
    }

    function sendInput(input) {
      if (!selfControl) return;
      send({ type: "input", input: input });
    }

    /* ---------- 画面 ---------- */

    /* 计算「实际图像显示区域」：canvas 用 object-fit: contain，
       点击坐标必须扣掉上下/左右的黑边，否则鼠标会点偏。 */
    function contentRect() {
      var rect = canvas.getBoundingClientRect();
      if (!imgW || !imgH || !rect.width || !rect.height) return rect;
      var scale = Math.min(rect.width / imgW, rect.height / imgH);
      var w = imgW * scale, h = imgH * scale;
      return {
        left: rect.left + (rect.width - w) / 2,
        top: rect.top + (rect.height - h) / 2,
        width: w,
        height: h,
      };
    }

    function toNorm(clientX, clientY) {
      var r = contentRect();
      if (!r.width || !r.height) return { x: 0, y: 0 };
      var x = (clientX - r.left) / r.width;
      var y = (clientY - r.top) / r.height;
      x = Math.max(0, Math.min(1, x));
      y = Math.max(0, Math.min(1, y));
      return { x: Math.round(x * 65535), y: Math.round(y * 65535) };
    }

    /* 虚拟指针落在「实际图像区域」内（夹掉黑边），
       保证看到的位置就是真正注入到被控端的坐标。 */
    function placeCursor(clientX, clientY) {
      var vr = view.getBoundingClientRect();
      var r = contentRect();
      var x = clientX, y = clientY;
      if (r.width && r.height) {
        x = Math.max(r.left, Math.min(r.left + r.width - 1, x));
        y = Math.max(r.top, Math.min(r.top + r.height - 1, y));
      }
      cursorEl.style.transform = "translate(" + (x - vr.left) + "px," + (y - vr.top) + "px)";
    }

    function refreshCursor() {
      var show = fakeCursor && selfControl && cursorInside && !!lastPointer;
      cursorEl.hidden = !show;
      if (show) placeCursor(lastPointer.x, lastPointer.y);
    }

    /* 被控端的 os 以 android / ios 开头即为触屏系统 */
    function needsFakeCursor() {
      var info = UI.nav.botInfo ? UI.nav.botInfo() : null;
      var os = info && info.os ? String(info.os).toLowerCase() : "";
      return os.indexOf("android") === 0 || os.indexOf("ios") === 0;
    }

    function drawBitmap(bitmap) {
      if (bitmap.width !== imgW || bitmap.height !== imgH) {
        canvas.width = bitmap.width;
        canvas.height = bitmap.height;
        imgW = bitmap.width;
        imgH = bitmap.height;
      }
      var g = canvas.getContext("2d");
      g.drawImage(bitmap, 0, 0);
      overlay.hidden = true;
    }

    /* 解码一张 JPEG。慢机器上解码跟不上时只保留最新一帧，避免越积越卡。 */
    function decodeFrame(blob) {
      if (decoding) {
        pendingBlob = blob;
        return;
      }
      decoding = true;

      function finish() {
        decoding = false;
        if (pendingBlob) {
          var next = pendingBlob;
          pendingBlob = null;
          decodeFrame(next);
        }
      }

      if (window.createImageBitmap) {
        createImageBitmap(blob).then(function (bmp) {
          if (disposed || !ws) { finish(); return; }
          drawBitmap(bmp);
          if (bmp.close) bmp.close();
          finish();
        }).catch(finish);
        return;
      }

      var url = URL.createObjectURL(blob);
      var img = new Image();
      img.onload = function () {
        if (!disposed && ws) drawBitmap(img);
        URL.revokeObjectURL(url);
        finish();
      };
      img.onerror = function () {
        URL.revokeObjectURL(url);
        finish();
      };
      img.src = url;
    }

    /* ---------- 声音 ---------- */

    async function ensureAudio() {
      if (!audioCtx) {
        var Ctor = window.AudioContext || window.webkitAudioContext;
        if (!Ctor || !Ctor.prototype.audioWorklet) {
          throw new Error("浏览器不支持 AudioWorklet");
        }
        try {
          audioCtx = new Ctor({ sampleRate: remoteRate || 48000 });
        } catch (e) {
          audioCtx = new Ctor(); // 个别浏览器不接受指定采样率
        }
        var url = URL.createObjectURL(new Blob([WORKLET_CODE], { type: "application/javascript" }));
        await audioCtx.audioWorklet.addModule(url);
        URL.revokeObjectURL(url);
        audioNode = new AudioWorkletNode(audioCtx, "rd-player", {
          numberOfInputs: 0,
          numberOfOutputs: 1,
          outputChannelCount: [2],
        });
        audioNode.connect(audioCtx.destination);
      }
      if (audioCtx.state === "suspended") await audioCtx.resume();
    }

    function playPCM(buf) {
      if (!audioOn || !audioNode) return;
      var i16 = new Int16Array(buf);
      if (!i16.length) return;
      var f32 = new Float32Array(i16.length);
      for (var k = 0; k < i16.length; k++) f32[k] = i16[k] / 32768;
      audioNode.port.postMessage(f32, [f32.buffer]);
    }

    /* 被控端实际采样率与 AudioContext 不一致时重建（例如 44100 设备），
       否则声音会整体变调。重建期间的音频包直接丢弃。 */
    async function rebuildAudio() {
      if (audioNode) {
        try { audioNode.disconnect(); } catch (e) { /* 忽略 */ }
        audioNode = null;
      }
      if (audioCtx) {
        try { await audioCtx.close(); } catch (e) { /* 忽略 */ }
        audioCtx = null;
      }
      try {
        await ensureAudio();
      } catch (e) {
        audioOn = false;
        audioBtn.textContent = "声音：关";
        setStatus("无法播放声音: " + (e.message || e), "bad");
      }
    }

    async function toggleAudio() {
      if (!ws) return;
      if (!audioOn) {
        try {
          await ensureAudio();
        } catch (e) {
          setStatus("无法播放声音: " + (e.message || e), "bad");
          return;
        }
        audioOn = true;
        audioBtn.textContent = "声音：开";
        send({ type: "audio", audio: true });
      } else {
        audioOn = false;
        audioBtn.textContent = "声音：关";
        send({ type: "audio", audio: false });
      }
    }

    /* ---------- 操控权 ---------- */

    function updateCtrlUI() {
      ctrlBtn.hidden = !canOperate;
      canvas.classList.toggle("controlling", selfControl);
      refreshCursor();
      if (selfControl) {
        ctrlBtn.textContent = "释放操控";
        setStatus(currentBotID + " · 你正在操控", "ok");
        return;
      }
      ctrlBtn.textContent = holderName ? "接管操控" : "取得操控";
      if (holderName) {
        setStatus(currentBotID + " · " + holderName + " 正在操控", null);
      } else if (currentBotID) {
        setStatus(currentBotID + " · 只读观看", null);
      }
    }

    /* 只清理本地按键追踪。被控端的按键释放由服务端在操控权变化 /
       最后一位观看者离开时下发 release 事件完成，避免「Ctrl 卡住」。 */
    function releaseLocalInput() {
      downButtons = {};
      downKeys = {};
      movePending = null;
    }

    /* ---------- WebSocket ---------- */

    function closeSocket() {
      if (!ws) return;
      ws.onclose = null;
      try { ws.close(); } catch (e) { /* 忽略 */ }
      ws = null;
    }

    function handleJSON(text) {
      var msg;
      try {
        msg = JSON.parse(text);
      } catch (e) {
        return;
      }
      switch (msg.type) {
        case "ready":
          canOperate = !!msg.can_operate;
          selfControl = !!msg.self;
          holderName = msg.holder || "";
          if (msg.width) { imgW = msg.width; imgH = msg.height || imgH; }
          updateCtrlUI();
          if (!selfControl) {
            setStatus(currentBotID + (holderName ? " · " + holderName + " 正在操控" : " · 只读观看"), null);
          }
          break;

        case "control":
          selfControl = !!msg.self;
          holderName = msg.holder || "";
          canOperate = !!msg.can_operate;
          if (!selfControl) releaseLocalInput();
          updateCtrlUI();
          if (selfControl) {
            canvas.focus();
            ime.focus();
          } else if (holderName) {
            setStatus(currentBotID + " · " + holderName + " 正在操控", null);
          }
          break;

        case "stats":
          if (msg.width) { imgW = msg.width; imgH = msg.height || imgH; }
          statEl.hidden = false;
          statEl.textContent = (msg.fps || 0) + " fps · " + (msg.kbps || 0) + " KB/s";
          break;

        case "audio":
          if (msg.sample_rate) {
            if (msg.sample_rate !== remoteRate && audioCtx) {
              remoteRate = msg.sample_rate;
              rebuildAudio();
            } else {
              remoteRate = msg.sample_rate;
            }
          }
          break;

        case "error":
          setStatus(msg.text || "远程桌面出错", "bad");
          showOverlay(msg.text || "远程桌面出错", {
            label: "重连",
            onClick: function () { connect(currentBotID); },
          });
          if (msg.text && msg.text.indexOf("声音") >= 0) {
            audioOn = false;
            audioBtn.textContent = "声音：关";
          }
          break;

        case "bye":
          setStatus(msg.text || "连接已结束", "bad");
          showOverlay(msg.text || "连接已结束");
          break;
      }
    }

    function connect(botID) {
      closeSocket();
      releaseLocalInput();
      selfControl = false;
      holderName = "";
      imgW = imgH = 0;
      fakeCursor = needsFakeCursor();
      cursorInside = false;
      lastPointer = null;
      refreshCursor();
      statEl.textContent = "";
      statEl.hidden = true;
      overlay.hidden = false;
      showOverlay("正在连接…");
      setStatus("连接中…", null);

      var proto = location.protocol === "https:" ? "wss://" : "ws://";
      var sock = new WebSocket(proto + location.host + "/api/rd/" + encodeURIComponent(botID));
      sock.binaryType = "arraybuffer";
      ws = sock;

      sock.onopen = function () {
        if (disposed || ws !== sock) return;
        setStatus(botID + " · 已连接，等待画面", "ok");
      };

      sock.onmessage = function (ev) {
        if (disposed || ws !== sock) return;
        if (typeof ev.data === "string") {
          handleJSON(ev.data);
          return;
        }
        var buf = ev.data;
        if (!buf || buf.byteLength < 2) return;
        var kind = new Uint8Array(buf, 0, 1)[0];
        if (kind === 1) {
          decodeFrame(new Blob([buf.slice(1)], { type: "image/jpeg" }));
        } else if (kind === 2) {
          playPCM(buf.slice(1));
        }
      };

      sock.onclose = function (ev) {
        if (disposed || ws !== sock) return;
        ws = null;
        selfControl = false;
        holderName = "";
        releaseLocalInput();
        overlay.hidden = false;
        /* 4001 = 服务端发现会话失效：回登录页，别让人对着「重连」反复点 */
        if (ev && ev.code === 4001) {
          updateCtrlUI();
          UI.session.expired();
          return;
        }
        /* 断线后不必回机器页重新点一遍：同一个机器直接重连即可 */
        showOverlay("与 " + currentBotID + " 的连接已断开。", {
          label: "重连",
          onClick: function () { connect(currentBotID); },
        });
        setStatus("连接已断开", "bad");
        updateCtrlUI();
      };
    }

    /* ---------- 鼠标 ---------- */

    canvas.addEventListener("mousedown", function (e) {
      e.preventDefault();
      canvas.focus();
      ime.focus();
      cursorEl.classList.add("down");
      if (!selfControl || e.button > 2) return;
      var p = toNorm(e.clientX, e.clientY);
      downButtons[e.button] = true;
      sendInput({ kind: "down", button: e.button, x: p.x, y: p.y });
    });

    function onWindowMouseUp(e) {
      cursorEl.classList.remove("down");
      if (!downButtons[e.button]) return;
      delete downButtons[e.button];
      var p = toNorm(e.clientX, e.clientY);
      sendInput({ kind: "up", button: e.button, x: p.x, y: p.y });
    }
    window.addEventListener("mouseup", onWindowMouseUp);

    canvas.addEventListener("mouseenter", function () {
      cursorInside = true;
      refreshCursor();
    });

    canvas.addEventListener("mouseleave", function () {
      cursorInside = false;
      refreshCursor();
    });

    canvas.addEventListener("mousemove", function (e) {
      lastPointer = { x: e.clientX, y: e.clientY };
      cursorInside = true;
      if (fakeCursor && selfControl) {
        cursorEl.hidden = false;
        placeCursor(e.clientX, e.clientY);
      }
      if (!selfControl) return;
      var p = toNorm(e.clientX, e.clientY);
      movePending = p;
      if (moveRaf) return;
      moveRaf = requestAnimationFrame(function () {
        moveRaf = 0;
        if (selfControl && movePending) {
          sendInput({ kind: "move", x: movePending.x, y: movePending.y });
        }
      });
    });

    canvas.addEventListener("wheel", function (e) {
      if (!selfControl) return;
      e.preventDefault();
      var delta = e.deltaY > 0 ? -120 : 120; // 向下滚 = 负
      sendInput({ kind: "wheel", delta: delta });
    }, { passive: false });

    canvas.addEventListener("contextmenu", function (e) { e.preventDefault(); });

    /* ---------- 键盘 ---------- */

    ime.addEventListener("keydown", function (e) {
      if (e.isComposing) return; // 输入法组字中，交给 composition 事件
      if (e.ctrlKey && e.altKey && (e.key === "Delete" || e.code === "Delete")) {
        setStatus("Ctrl+Alt+Del 无法远程注入，请在被控端本地按", "bad");
        e.preventDefault();
        return;
      }
      var printable = e.key.length === 1 && !e.ctrlKey && !e.altKey && !e.metaKey;
      if (printable) {
        return; // 由 input 事件按 Unicode 发送，绕过键盘布局差异
      }
      var vk = VK[e.code];
      if (vk === undefined) return;
      e.preventDefault();
      if (!selfControl) return;
      downKeys[e.code] = true;
      sendInput({ kind: "key", vk: vk, extended: !!EXTENDED[e.code], down: true });
    });

    ime.addEventListener("keyup", function (e) {
      var vk = VK[e.code];
      if (vk === undefined || !downKeys[e.code]) return;
      delete downKeys[e.code];
      if (!selfControl) return;
      sendInput({ kind: "key", vk: vk, extended: !!EXTENDED[e.code], down: false });
    });

    ime.addEventListener("input", function (e) {
      if (e.isComposing) return;
      var text = ime.value;
      ime.value = "";
      if (!text) return;
      sendInput({ kind: "text", text: text });
    });

    ime.addEventListener("compositionend", function (e) {
      if (e.data) sendInput({ kind: "text", text: e.data });
      ime.value = "";
    });

    /* Ctrl+V 由远端自行粘贴；阻止本地把剪贴板内容塞进隐藏输入框，
       否则会同时触发一次 text 注入，造成重复输入。 */
    ime.addEventListener("paste", function (e) { e.preventDefault(); });

    /* ---------- 工具栏动作 ---------- */

    presetSel.addEventListener("change", function () {
      var p = PRESETS[Number(presetSel.value)] || PRESETS[1];
      send({ type: "config", width: p.width, fps: p.fps, quality: p.quality });
    });

    audioBtn.addEventListener("click", toggleAudio);

    ctrlBtn.addEventListener("click", function () {
      if (!ws) return;
      if (selfControl) {
        send({ type: "control", action: "release" });
      } else {
        send({ type: "control", action: "take" });
      }
    });

    fsBtn.addEventListener("click", function () {
      if (document.fullscreenElement) {
        document.exitFullscreen();
      } else if (view.requestFullscreen) {
        view.requestFullscreen().catch(function () { /* 用户拒绝时忽略 */ });
      }
    });

    /* ---------- 连接当前机器 ---------- */

    if (currentBotID) {
      connect(currentBotID);
    } else {
      showOverlay("还没有选择机器。", {
        label: "打开机器列表",
        onClick: function () { location.hash = "#machines"; },
      });
      setStatus("未选择机器", null);
    }

    return function dispose() {
      disposed = true;
      closeSocket();
      releaseLocalInput();
      window.removeEventListener("mouseup", onWindowMouseUp);
      if (moveRaf) cancelAnimationFrame(moveRaf);
      ime.remove();
      if (audioCtx) {
        audioCtx.close().catch(function () { /* 忽略 */ });
        audioCtx = null;
        audioNode = null;
      }
    };
  }

  UI.registerPanel({
    id: "desktop",
    name: "远程桌面",
    icon: "desktop",
    desc: "画面与键鼠",
    order: 30,
    scope: "machine",
    minRole: 1,
    mount: mount,
  });
})();
