// Applies the saved theme before first paint. An external file, not an inline script, so the
// server's Content-Security-Policy can stay strict.
;(function () {
  var t = "system"
  try {
    t = localStorage.getItem("pitlane-theme") || "system"
  } catch (e) {}
  var dark = t === "dark" || (t === "system" && window.matchMedia("(prefers-color-scheme: dark)").matches)
  document.documentElement.classList.toggle("dark", dark)
  document.documentElement.style.colorScheme = dark ? "dark" : "light"
})()
