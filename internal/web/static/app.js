(function () {
  "use strict";

  function initLogin() {
    var form = document.getElementById("login-form");
    if (!form) {
      return;
    }
    var input = form.querySelector('input[name="password"]');
    var submit = document.getElementById("login-submit");
    var errorBox = document.getElementById("login-error");
    var statusBox = document.getElementById("login-status");
    if (!input || !submit) {
      return;
    }
    var pending = false;

    function showError(message) {
      if (!errorBox) {
        return;
      }
      errorBox.textContent = message || "";
      errorBox.hidden = !message;
    }

    function updateButton() {
      submit.disabled = pending || input.value.length === 0;
      submit.textContent = pending ? "验证中…" : "进入管理台 →";
      form.setAttribute("aria-busy", pending ? "true" : "false");
    }

    // A server-rendered error after a native POST never leaves the rejected
    // value in the field.
    if (errorBox && !errorBox.hidden) {
      input.value = "";
    }

    function handleFailure(response, html) {
      var doc = new DOMParser().parseFromString(html, "text/html");
      var serverError = doc.querySelector(".error");
      var serverCsrf = doc.querySelector('input[name="csrf_token"]');
      if (serverCsrf && form.elements.csrf_token) {
        form.elements.csrf_token.value = serverCsrf.value;
      }
      var message = serverError && serverError.textContent ? serverError.textContent.trim() : "";
      input.value = "";
      if (response.status === 401) {
        showError(message || "管理凭据不正确，请重新输入。");
      } else if (response.status === 429) {
        var retry = response.headers.get("Retry-After");
        var base = message || "尝试次数过多，请稍后重试。";
        if (retry && base.indexOf("秒后重试") === -1) {
          base += " 请在 " + retry + " 秒后重试。";
        }
        showError(base);
      } else if (response.status === 403) {
        showError("请求被拒绝，请刷新页面后重试。");
      } else {
        showError(message || "验证未完成，请重试。");
      }
    }

    input.addEventListener("input", updateButton);

    form.addEventListener("submit", function (event) {
      if (pending) {
        event.preventDefault();
        return;
      }
      if (input.value.length === 0) {
        event.preventDefault();
        updateButton();
        return;
      }
      if (!window.fetch || !window.URLSearchParams || !window.FormData) {
        pending = true;
        updateButton();
        return;
      }
      event.preventDefault();
      pending = true;
      showError("");
      if (statusBox) {
        statusBox.hidden = false;
      }
      updateButton();

      var params = new URLSearchParams();
      params.set("csrf_token", form.elements.csrf_token.value);
      params.set("password", input.value);
      fetch(form.getAttribute("action") || "/login", {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "text/html",
          "Content-Type": "application/x-www-form-urlencoded"
        },
        body: params.toString(),
        redirect: "follow"
      }).then(function (response) {
        if (response.redirected || response.ok) {
          window.location.assign("/");
          return null;
        }
        return response.text().then(function (html) {
          handleFailure(response, html);
        });
      }).catch(function () {
        showError("无法连接管理服务，请确认本机服务正在运行后重试。");
      }).then(function () {
        pending = false;
        if (statusBox) {
          statusBox.hidden = true;
        }
        updateButton();
      });
    });

    updateButton();
  }

  function initRefresh() {
    var refresh = document.getElementById("refresh");
    if (refresh) {
      refresh.addEventListener("click", function () {
        window.location.reload();
      });
    }
  }

  initLogin();
  initRefresh();
})();