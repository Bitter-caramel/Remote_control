/* 设置：每个人自己的选项。
   只处理「我」这一层：显示名、登录口令、默认可看，以及本机界面偏好。
   别人的账号与权限属于管理范畴，留在「用户」「机器」面板，不在这里重复。

   界面偏好存在浏览器 localStorage（见 UI.prefs），不随账号走、也不上传：
   同一台电脑换个账号登录仍是同一套界面习惯。 */
(function () {
  "use strict";

  var UI = window.UI;

  function mount(ctx) {
    var stage = ctx.stage, sideHead = ctx.sideHead, sideBody = ctx.sideBody;
    var me = UI.session.state;
    var disposed = false;

    var statusEl = UI.el("span", "status", "");
    var head = UI.el("div", "stage-head");
    head.append(UI.el("span", "title", "设置"), UI.el("span", "grow"), statusEl);

    var body = UI.el("div", "stage-body form-body");
    stage.append(head, body);

    sideHead.append(UI.el("span", "title", "设置"), UI.el("span", "grow"));
    var note = UI.el("div", "side-note");
    note.append(
      UI.el("div", "side-note-title", "只改自己"),
      UI.el("div", "side-note-text",
        "账号角色由管理员在「用户」面板调整；机器的可见等级在「机器」面板调整。")
    );
    sideBody.append(note);

    function setStatus(text, bad) {
      statusEl.textContent = text || "";
      statusEl.className = "status" + (bad ? " bad" : "");
    }

    function setMsg(box, text, bad) {
      box.textContent = text || "";
      box.className = "tip" + (bad ? " bad" : "");
    }

    /* ---------- 账号 ---------- */

    var accSec = UI.section("账号");
    accSec.append(
      UI.el("div", "kv", "账号：" + me.username),
      UI.el("div", "kv", "角色：" + UI.session.roleName(me.role))
    );

    var nameInput = UI.el("input", "input");
    nameInput.value = me.displayName || "";
    nameInput.maxLength = 24;
    nameInput.placeholder = "别人在聊天室与在线成员里看到的名字";

    var nameBtn = UI.el("button", "primary-btn", "保存");
    var nameMsg = UI.el("div", "tip");
    var nameRow = UI.el("div", "inline");
    nameRow.append(nameInput, nameBtn);

    nameBtn.addEventListener("click", async function () {
      if (nameBtn.disabled) return;
      nameBtn.disabled = true;
      setMsg(nameMsg, "");
      try {
        var res = await UI.api.setProfile(nameInput.value.trim());
        if (disposed) return;
        UI.session.applyUser(res);
        setStatus("显示名已更新");
        setMsg(nameMsg, "已保存，正在刷新页面…");
        /* 顶部与聊天室里的名字在启动时就已经画好，刷新一次最省事也最一致 */
        setTimeout(function () { location.reload(); }, 600);
      } catch (e) {
        setMsg(nameMsg, e.message, true);
      } finally {
        nameBtn.disabled = false;
      }
    });

    accSec.append(UI.field("显示名", nameInput), nameRow, nameMsg);
    body.append(accSec);

    /* ---------- 登录口令 ---------- */

    var pwSec = UI.section("登录口令");
    var oldPw = UI.el("input", "input");
    oldPw.type = "password";
    oldPw.autocomplete = "current-password";
    var newPw = UI.el("input", "input");
    newPw.type = "password";
    newPw.autocomplete = "new-password";
    var newPw2 = UI.el("input", "input");
    newPw2.type = "password";
    newPw2.autocomplete = "new-password";

    var pwBtn = UI.el("button", "primary-btn", "修改口令");
    var pwMsg = UI.el("div", "tip");

    pwBtn.addEventListener("click", async function () {
      if (pwBtn.disabled) return;
      setMsg(pwMsg, "");
      if (!oldPw.value) {
        setMsg(pwMsg, "请输入当前口令", true);
        return;
      }
      if (newPw.value.length < 6) {
        setMsg(pwMsg, "新口令至少 6 位", true);
        return;
      }
      if (newPw.value !== newPw2.value) {
        setMsg(pwMsg, "两次输入的新口令不一致", true);
        return;
      }
      pwBtn.disabled = true;
      try {
        var res = await UI.api.changePassword(oldPw.value, newPw.value);
        if (disposed) return;
        setStatus("口令已更新");
        setMsg(pwMsg, (res && res.message) || "口令已更新，请重新登录");
        setTimeout(function () { location.reload(); }, 1200);
      } catch (e) {
        setMsg(pwMsg, e.message, true);
      } finally {
        pwBtn.disabled = false;
      }
    });

    pwSec.append(
      UI.field("当前口令", oldPw),
      UI.field("新口令", newPw),
      UI.field("确认新口令", newPw2),
      pwBtn,
      UI.el("div", "tip", "口令至少 6 位。修改成功后，这个账号在所有设备上的登录都会立即失效。"),
      pwMsg
    );
    body.append(pwSec);

    /* ---------- 可见性 ---------- */

    var visSec = UI.section("可见性");
    var watchRow = UI.el("label", "field");
    var watchBox = UI.el("input");
    watchBox.type = "checkbox";
    watchBox.disabled = true; // 等 /api/me 回来再放开，避免误导
    watchRow.append(watchBox, UI.el("span", null, "默认可看：我名下的操作上下文对所有人开放只读"));
    var visMsg = UI.el("div", "tip");
    visSec.append(watchRow, visMsg);
    visSec.append(UI.el("div", "tip",
      "只是「默认」：某个上下文单独收回授权后，即使开着这里也不会再被看到。"));

    watchBox.addEventListener("change", async function () {
      setMsg(visMsg, "");
      watchBox.disabled = true;
      try {
        await UI.api.setWatchDefault(watchBox.checked);
        if (disposed) return;
        setStatus(watchBox.checked ? "已开启默认可看" : "已关闭默认可看");
        setMsg(visMsg, "已保存");
      } catch (e) {
        watchBox.checked = !watchBox.checked; // 保存失败就回到原状态
        setMsg(visMsg, e.message, true);
      } finally {
        watchBox.disabled = false;
      }
    });

    body.append(visSec);

    /* ---------- 界面（本机） ---------- */

    var uiSec = UI.section("界面（仅本机）");

    var startSel = UI.el("select", "input");
    var follow = UI.el("option", null, "跟随上次打开的面板");
    follow.value = "";
    startSel.append(follow);
    UI.allPanels().forEach(function (p) {
      if (p.minRole && !UI.session.can(p.minRole)) return;
      var opt = UI.el("option", null, p.name + (p.scope === "machine" ? "（机器）" : ""));
      opt.value = p.id;
      startSel.append(opt);
    });
    startSel.value = UI.prefs.get("startPanel", "") || "";
    var uiMsg = UI.el("div", "tip");
    startSel.addEventListener("change", function () {
      UI.prefs.set("startPanel", startSel.value);
      setMsg(uiMsg, "已保存，下次打开控制台生效");
    });

    var badgeRow = UI.el("label", "field");
    var badgeBox = UI.el("input");
    badgeBox.type = "checkbox";
    badgeBox.checked = UI.prefs.get("chatBadge", true) !== false;
    badgeRow.append(badgeBox, UI.el("span", null, "聊天室有未读消息时在左侧显示红点"));
    badgeBox.addEventListener("change", function () {
      UI.prefs.set("chatBadge", badgeBox.checked);
      if (UI.chatFeed && UI.chatFeed.repaint) UI.chatFeed.repaint();
      setMsg(uiMsg, "已保存");
    });

    uiSec.append(UI.field("打开控制台时", startSel), badgeRow, uiMsg);
    uiSec.append(UI.el("div", "tip", "这些偏好只存在当前浏览器，不会同步到其它设备。"));
    body.append(uiSec);

    /* 默认可看的当前值以服务端为准（刷新过、或多设备改过都可能不同） */
    UI.api.me().then(function (u) {
      if (disposed) return;
      UI.session.applyUser(u);
      watchBox.checked = !!u.watch_default;
      watchBox.disabled = false;
    }).catch(function () {
      if (!disposed) setMsg(visMsg, "读取可见性设置失败，请刷新页面重试", true);
    });

    return function dispose() {
      disposed = true;
    };
  }

  UI.registerPanel({
    id: "settings",
    name: "设置",
    icon: "settings",
    order: 100,
    mount: mount,
  });
})();
