/* 文件传输：把本机文件送到选中的机器，或从它取回文件。
   表单实现与底部「控制台」里的文件传输是同一份（tool-file.js），
   这里只是把它提到「机器操作」这一层，用户不必先打开终端才找得到。 */
(function () {
  "use strict";

  var UI = window.UI;

  function mount(ctx) {
    var stage = ctx.stage;
    var bot = ctx.bot || {};
    var label = bot.name ? bot.name + "（" + bot.id + "）" : (bot.id || "");

    var head = UI.el("div", "stage-head");
    head.append(
      UI.el("span", "title", "文件传输"),
      UI.el("span", "grow"),
      UI.el("span", "status", label)
    );

    var body = UI.el("div", "stage-body form-body");
    var col = UI.el("div", "form-col");
    body.append(col);
    stage.append(head, body);

    if (!UI.session.state.canOperate) {
      col.append(UI.el("div", "section", "当前身份是只读观察者，不能传输文件。"));
      return function dispose() { /* 无表单，无清理 */ };
    }

    var sec = UI.section("传输");
    col.append(sec);
    var d = UI.fileTool.mount(sec, { botID: bot.id, botName: bot.name, os: bot.os });
    return function dispose() {
      if (d) d();
    };
  }

  UI.registerPanel({
    id: "files",
    name: "文件传输",
    icon: "files",
    desc: "上传与下载",
    order: 40,
    scope: "machine",
    minRole: 2,
    mount: mount,
  });
})();
