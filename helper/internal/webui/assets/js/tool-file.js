/* 控制台「文件传输」工具：投放文件到被控端 / 从被控端下载文件。
   通过 UI.console.registerTool 挂进每用户每 bot 的控制台（panel-console.js）。
   权限由后端把关：观察者（只读）会被 403 拒绝。

   状态保留：控制台收起/切面板会卸载工具再重挂，表单状态放在本模块级的
   cached 里跨挂载保留，重新挂载时恢复（input[type=file] 的 files 无法程序
   化写回，所以已选文件用 File 对象本身缓存，投放时以缓存为准）。 */
(function () {
  "use strict";
  var UI = window.UI;

  /* 跨挂载保留的表单状态 */
  var cached = { file: null, destPath: "", getPath: "" };

  function mount(sec, cur) {
    var botID = cur.botID;

    // ---------- 投放 ----------
    var putBlock = UI.el("div", "drop-zone");
    var fileInput = UI.el("input", "input");
    fileInput.type = "file";
    var fileLabel = UI.el("span", "tip", "未选择文件");
    fileInput.addEventListener("change", function () {
      cached.file = (fileInput.files && fileInput.files[0]) || null;
      fileLabel.textContent = cached.file ? "已选：" + cached.file.name : "未选择文件";
    });
    var clearBtn = UI.el("button", "icon-btn", "清除");
    clearBtn.title = "取消已选文件";
    clearBtn.addEventListener("click", function () {
      cached.file = null;
      fileInput.value = "";
      fileLabel.textContent = "未选择文件";
      putStatus.textContent = "";
    });
    var fileRow = UI.el("div", "inline");
    fileRow.append(fileInput, clearBtn);

    var pathInput = UI.el("input", "input");
    pathInput.placeholder = "目标路径（留空则落到 received/ 目录）";
    pathInput.addEventListener("input", function () { cached.destPath = pathInput.value; });
    var putBtn = UI.el("button", "primary-btn", "投放文件");
    var putStatus = UI.el("div", "tip");

    putBlock.append(fileRow, fileLabel, pathInput, putBtn, putStatus);

    /* 支持把文件直接拖进来：文件多的时候比点「选择文件」快得多 */
    ["dragenter", "dragover"].forEach(function (ev) {
      putBlock.addEventListener(ev, function (e) {
        e.preventDefault();
        putBlock.classList.add("dragging");
      });
    });
    ["dragleave", "drop"].forEach(function (ev) {
      putBlock.addEventListener(ev, function (e) {
        e.preventDefault();
        putBlock.classList.remove("dragging");
      });
    });
    putBlock.addEventListener("drop", function (e) {
      var f = e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0];
      if (!f) return;
      cached.file = f;
      fileLabel.textContent = "已选：" + f.name;
      putStatus.textContent = "";
    });

    // ---------- 下载 ----------
    var getBlock = UI.el("div", null);
    var getInput = UI.el("input", "input");
    getInput.placeholder = "被控端文件路径";
    getInput.addEventListener("input", function () { cached.getPath = getInput.value; });
    var getBtn = UI.el("button", "primary-btn", "下载文件");
    var getStatus = UI.el("div", "tip");

    getBlock.append(getInput, getBtn, getStatus);

    sec.append(
      UI.el("div", "tip", "投放：把本机文件发送到被控端，也可以直接把文件拖进虚线框。"),
      putBlock,
      UI.el("hr", null),
      UI.el("div", "tip", "下载：输入被控端文件路径后拉回本机。"),
      getBlock
    );

    /* 恢复上次挂载留下的状态 */
    pathInput.value = cached.destPath;
    getInput.value = cached.getPath;
    fileLabel.textContent = cached.file ? "已选：" + cached.file.name : "未选择文件";

    putBtn.addEventListener("click", function () {
      // 重挂载后 input.files 是空的，以缓存里的 File 对象为准
      var f = cached.file || (fileInput.files && fileInput.files[0]);
      if (!f) {
        putStatus.textContent = "请先选择文件";
        return;
      }
      var path = pathInput.value.trim();
      var url = "/api/bots/" + encodeURIComponent(botID) + "/file?name=" +
        encodeURIComponent(f.name) +
        (path ? "&path=" + encodeURIComponent(path) : "");

      putBtn.disabled = true;
      putStatus.textContent = "上传中 0%";
      var xhr = new XMLHttpRequest();
      xhr.open("POST", url);
      xhr.upload.onprogress = function (e) {
        if (e.lengthComputable) {
          putStatus.textContent = "上传中 " + Math.round((e.loaded / e.total) * 100) + "%";
        }
      };
      xhr.onload = function () {
        putBtn.disabled = false;
        if (xhr.status === 401) {
          UI.session.expired();
          return;
        }
        var data = null;
        try { data = JSON.parse(xhr.responseText); } catch (e) { /* ignore */ }
        if (xhr.status >= 200 && xhr.status < 300) {
          putStatus.textContent = "投放完成 → " + (data && data.path ? data.path : "");
        } else {
          putStatus.textContent = "投放失败：" + ((data && data.error) || ("HTTP " + xhr.status)) +
            "（可直接再次点击投放重试）";
        }
      };
      xhr.onerror = function () {
        putBtn.disabled = false;
        putStatus.textContent = "投放失败：网络错误";
      };
      xhr.send(f);
    });

    getBtn.addEventListener("click", async function () {
      var path = getInput.value.trim();
      if (!path) {
        getStatus.textContent = "请输入被控端文件路径";
        return;
      }
      var url = "/api/bots/" + encodeURIComponent(botID) + "/file?path=" + encodeURIComponent(path);

      getBtn.disabled = true;
      getStatus.textContent = "下载中…";
      try {
        /* 不用 <a href> 直连：会话失效时后端返回的是 401 JSON，
           浏览器会把它当文件存成 error.json，看上去像下载成功了。 */
        var resp = await fetch(url, { cache: "no-store" });
        if (resp.status === 401) {
          UI.session.expired();
          getStatus.textContent = "登录状态已失效，请重新登录";
          return;
        }
        if (!resp.ok) {
          var reason = "";
          try {
            var d = await resp.json();
            reason = d && d.error;
          } catch (e) {
            /* 不是 JSON 就用状态码 */
          }
          getStatus.textContent = "下载失败：" + (reason || "HTTP " + resp.status);
          return;
        }
        var blob = await resp.blob();
        var name = path.split(/[\\/]/).pop() || "download";
        var href = URL.createObjectURL(blob);
        var a = document.createElement("a");
        a.href = href;
        a.download = name;
        document.body.appendChild(a);
        a.click();
        a.remove();
        setTimeout(function () { URL.revokeObjectURL(href); }, 10000);
        getStatus.textContent = "已开始下载：" + name;
      } catch (e) {
        getStatus.textContent = "下载失败：" + e.message;
      } finally {
        getBtn.disabled = false;
      }
    });

    return function dispose() {
      putBtn.disabled = false;
      /* 不清空 cached：下次挂载继续沿用；DOM 会被外壳丢弃，无需手动清 */
    };
  }

  /* 同一份表单既服务于底部「控制台」，也服务于机器操作里的「文件传输」 */
  UI.fileTool = { mount: mount };

  UI.console.registerTool({
    id: "file",
    name: "文件传输",
    order: 10,
    applies: function () {
      return true; // 投放/下载与机器类型无关
    },
    mount: mount,
  });
})();
