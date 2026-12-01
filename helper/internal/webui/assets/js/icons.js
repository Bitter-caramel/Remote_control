/* 内联 SVG 图标集。
   原来用字符（≡ ◎ ↻ ☺ ▣）当图标，在不同字体与缩放下粗细、基线都不一致，
   是界面显得「不像成品」的主要原因，所以统一成 24×24 描边图标。
   用法：UI.icon("term") → 一个 svg 元素；面板注册表的 icon 字段填这里的键名。 */
(function () {
  "use strict";

  var UI = window.UI;
  var NS = "http://www.w3.org/2000/svg";

  var PATHS = {
    /* 全局功能 */
    logs: '<path d="M4 6h16M4 12h16M4 18h10"/>',
    events: '<path d="M12 3.5a6 6 0 0 0-6 6v3.2L4 17h16l-2-4.3V9.5a6 6 0 0 0-6-6Z"/><path d="M10 20a2 2 0 0 0 4 0"/>',
    replay: '<path d="M3.5 12a8.5 8.5 0 1 0 2.6-6.1"/><path d="M3 4.2v4.6h4.6"/><path d="M12 8.2V12l2.8 1.8"/>',
    audit: '<path d="M6.5 3.5h8L18 7v13.5H6.5z"/><path d="M14 3.5V7h3.5"/><path d="M9 11h6M9 14h6M9 17h3.5"/>',
    users: '<circle cx="9" cy="8" r="3.2"/><path d="M3.4 19.2a5.6 5.6 0 0 1 11.2 0"/><path d="M16.4 6.2a3 3 0 0 1 0 5.6"/><path d="M17.8 14.4a5 5 0 0 1 3 4.8"/>',
    server: '<rect x="3" y="4.5" width="18" height="6.5" rx="2"/><rect x="3" y="13" width="18" height="6.5" rx="2"/><path d="M7 7.75h.01M7 16.25h.01"/>',
    chat: '<path d="M20.4 11.6a7.4 7.4 0 0 1-7.4 7.4H7.2L4 21.5v-6.9a7.4 7.4 0 0 1 7.4-7.4h1.6a7.4 7.4 0 0 1 7.4 4.4Z"/><path d="M8.4 11.4h7.2M8.4 14.4h4.6"/>',
    settings: '<circle cx="12" cy="12" r="3.1"/><path d="M19.4 14.2a1.6 1.6 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.6 1.6 0 0 0-1.8-.3 1.6 1.6 0 0 0-1 1.5V20a2 2 0 1 1-4 0v-.1a1.6 1.6 0 0 0-1-1.5 1.6 1.6 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.6 1.6 0 0 0 .3-1.8 1.6 1.6 0 0 0-1.5-1H4a2 2 0 1 1 0-4h.1a1.6 1.6 0 0 0 1.5-1 1.6 1.6 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.6 1.6 0 0 0 1.8.3H10a1.6 1.6 0 0 0 1-1.5V4a2 2 0 1 1 4 0v.1a1.6 1.6 0 0 0 1 1.5 1.6 1.6 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.6 1.6 0 0 0-.3 1.8V10a1.6 1.6 0 0 0 1.5 1H20a2 2 0 1 1 0 4h-.1a1.6 1.6 0 0 0-1.5 1Z"/>',

    /* 机器操作 */
    info: '<circle cx="12" cy="12" r="8.5"/><path d="M12 11v5.5M12 8.2h.01"/>',
    term: '<rect x="3" y="4" width="18" height="16" rx="2.4"/><path d="M7.2 9.4 10.4 12l-3.2 2.6M12.6 15h4"/>',
    desktop: '<rect x="3" y="4.4" width="18" height="12" rx="2.2"/><path d="M9 20.2h6M12 16.4v3.8"/>',
    files: '<path d="M12 4v9.6"/><path d="M8.4 10 12 13.6 15.6 10"/><path d="M4.6 16.6v3.2h14.8v-3.2"/>',

    /* 通用 */
    refresh: '<path d="M20 12a8 8 0 1 1-2.6-5.9"/><path d="M20 4.4v4.4h-4.4"/>',
    chevron: '<path d="M8 10l4 4 4-4"/>',
    dot: '<circle cx="12" cy="12" r="3"/>',
    empty: '<path d="M4 8.5 12 4l8 4.5v7L12 20l-8-4.5v-7Z"/><path d="M4 8.5 12 13l8-4.5M12 13v7"/>',
    lock: '<rect x="4.5" y="10.5" width="15" height="9.5" rx="2"/><path d="M8.2 10.5V8a3.8 3.8 0 0 1 7.6 0v2.5"/>',
    /* 手机底栏的「操作」抽屉开关 */
    panel: '<rect x="3.5" y="4.5" width="17" height="15" rx="2"/><path d="M9.2 4.5v15"/>',
  };

  /* 生成图标元素；未知名字退化成小圆点，避免出现空白洞 */
  function icon(name) {
    var svg = document.createElementNS(NS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("class", "icon");
    svg.setAttribute("aria-hidden", "true");
    svg.innerHTML = PATHS[name] || PATHS.dot;
    return svg;
  }

  function hasIcon(name) {
    return Object.prototype.hasOwnProperty.call(PATHS, name);
  }

  UI.icon = icon;
  UI.hasIcon = hasIcon;
})();
