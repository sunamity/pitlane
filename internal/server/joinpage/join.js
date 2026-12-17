// The join page: the code (and an optional budget) come from the URL fragment, which the
// browser never sends to a server; the page puts them into the install command for each system.
(function () {
  "use strict";
  var d = document.body.dataset;
  var server = d.server, join = d.join, pin = d.pin || "";
  var params = new URLSearchParams(location.hash.slice(1));
  var code = params.get("code") || "";
  var tok = /^[A-Za-z0-9._:\/-]+$/;
  if (!/^plj_[A-Za-z0-9_-]+$/.test(code)) {
    document.getElementById("missing").hidden = false;
    document.getElementById("body").hidden = true;
    return;
  }
  if (d.direct === "true") {
    document.getElementById("keys-on").hidden = true;
  } else if (d.keys !== "true") {
    document.getElementById("keys-on").hidden = true;
    document.getElementById("keys-off").hidden = false;
  }
  var args = [];
  ["cpus", "memory", "name"].forEach(function (k) {
    var v = params.get(k);
    if (v && tok.test(v)) args.push("--" + k, v);
  });
  params.getAll("label").forEach(function (v) {
    if (tok.test(v)) args.push("--label", v);
  });
  var sq = function (s) { return "'" + s.replace(/'/g, "'\\''") + "'"; };
  var pq = function (s) { return "'" + s.replace(/'/g, "''") + "'"; };
  var shArgs = args.length ? " " + args.join(" ") : "";
  var sh = "curl -fsSL " + sq(join + "/join/install.sh") + " | PITLANE_JOIN_CODE=" + sq(code) +
    " PITLANE_JOIN_URL=" + sq(join) + " sh -s -- --server " + sq(server) + (pin ? " --pin " + sq(pin) : "") + shArgs;
  // Windows PowerShell 5.1 may default to TLS 1.0, which tunnels refuse: add TLS 1.2 (3072).
  var ps = "[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072; " +
    "$env:PITLANE_SERVER=" + pq(server) + "; $env:PITLANE_JOIN_URL=" + pq(join) +
    "; $env:PITLANE_JOIN_CODE=" + pq(code) + ";" +
    (pin ? " $env:PITLANE_SERVER_PIN=" + pq(pin) + ";" : "") +
    (args.length ? " $env:PITLANE_INSTALL_ARGS=" + pq(args.join(" ")) + ";" : "") +
    " irm " + pq(join + "/join/install.ps1") + " | iex";
  document.getElementById("cmd-windows").textContent = ps;
  // On a Mac also the menu bar app: its owner section pauses and sets working hours.
  document.getElementById("cmd-mac").textContent = sh + " --app";
  document.getElementById("cmd-linux").textContent = sh;

  var tabs = document.querySelectorAll("nav button");
  var show = function (os) {
    tabs.forEach(function (b) { b.setAttribute("aria-selected", String(b.dataset.os === os)); });
    document.querySelectorAll("section[data-for]").forEach(function (s) { s.hidden = s.dataset.for !== os; });
  };
  tabs.forEach(function (b) { b.addEventListener("click", function () { show(b.dataset.os); }); });
  var ua = navigator.userAgent;
  show(/Windows/.test(ua) ? "windows" : /Mac OS X|Macintosh/.test(ua) ? "mac" : /Linux/.test(ua) ? "linux" : "windows");

  document.querySelectorAll("[data-copy]").forEach(function (b) {
    b.addEventListener("click", function () {
      var text = document.getElementById(b.dataset.copy).textContent;
      navigator.clipboard.writeText(text).then(function () {
        b.textContent = "Copied";
        setTimeout(function () { b.textContent = "Copy"; }, 1500);
      });
    });
  });
})();
