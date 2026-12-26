// Tomato Live web app script: small progressive enhancements only.
// Pages work with JavaScript disabled; this file adds the niceties.

(function () {
  "use strict";

  // htmx: let the browser report invalid forms and focus the first
  // invalid input (htmx disables that by default).
  document.addEventListener("DOMContentLoaded", function () {
    if (window.htmx) {
      window.htmx.config.reportValidityOfForms = true;
    }

    // focus the error summary after a failed server-side validation
    var summary = document.getElementById("error-summary");
    if (summary) {
      summary.focus({ preventScroll: false });
    }

    // password show/hide toggles, announced through aria-pressed
    var toggles = document.querySelectorAll("[data-toggle-password]");
    toggles.forEach(function (button) {
      var inputId = button.getAttribute("data-toggle-password");
      var input = document.getElementById(inputId);
      if (!input) {
        return;
      }
      button.addEventListener("click", function () {
        var show = input.type === "password";
        input.type = show ? "text" : "password";
        button.textContent = show ? "Hide" : "Show";
        button.setAttribute("aria-pressed", show ? "true" : "false");
      });
    });
  });
})();
