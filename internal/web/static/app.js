(function () {
  "use strict";

  function setShellInert(shell, inert) {
    if (!shell) {
      return;
    }
    if (inert) {
      if (typeof shell.setAttribute === "function") {
        shell.setAttribute("inert", "");
      } else {
        shell.inert = true;
      }
    } else if (typeof shell.removeAttribute === "function") {
      shell.removeAttribute("inert");
    } else {
      shell.inert = false;
    }
  }

  function isDialogOpen(dialog) {
    if (!dialog) {
      return false;
    }
    if (typeof dialog.open === "boolean") {
      return dialog.open;
    }
    return !!(dialog.hasAttribute && dialog.hasAttribute("open"));
  }

  function nodeInside(node, root) {
    var current = node;
    while (current) {
      if (current === root) {
        return true;
      }
      current = current.parentNode;
    }
    return false;
  }

  function trapDrawerFocus(event, drawer, dialogOpen, focusableIds) {
    if (!event || event.key !== "Tab" || !drawer || drawer.hidden || dialogOpen) {
      return false;
    }
    var focusables = [];
    for (var i = 0; i < focusableIds.length; i++) {
      var el = document.getElementById(focusableIds[i]);
      if (!el || el.disabled || el.hidden) {
        continue;
      }
      if (el.getAttribute && el.getAttribute("aria-hidden") === "true") {
        continue;
      }
      focusables.push(el);
    }
    if (focusables.length === 0) {
      return false;
    }
    var active = typeof document !== "undefined" ? document.activeElement : null;
    var target = event.target;
    var activeInside = active ? nodeInside(active, drawer) : false;
    var targetIsOutside = !target || target === document || target === document.body || !nodeInside(target, drawer);
    function indexOf(el) {
      for (var j = 0; j < focusables.length; j++) {
        if (focusables[j] === el) {
          return j;
        }
      }
      return -1;
    }
    var index = -1;
    if (!targetIsOutside) {
      index = indexOf(active);
      if (index < 0) {
        index = indexOf(target);
      }
    } else if (!target && activeInside) {
      index = indexOf(active);
    }
    var last = focusables.length - 1;
    if (event.preventDefault) {
      event.preventDefault();
    }
    var next;
    if (index < 0) {
      next = event.shiftKey ? focusables[last] : focusables[0];
    } else if (event.shiftKey) {
      next = focusables[index <= 0 ? last : index - 1];
    } else {
      next = focusables[index >= last ? 0 : index + 1];
    }
    if (next && next.focus) {
      next.focus();
    }
    return true;
  }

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

  function initOverview() {
    var list = document.querySelector("[data-cli-list]");
    if (!list) {
      return;
    }
    var rows = list.querySelectorAll(".cli-row");
    var refresh = document.getElementById("refresh");
    var redirecting = false;

    function showLoading(row) {
      var version = row.querySelector(".cli-version");
      var path = row.querySelector(".cli-path");
      var status = row.querySelector(".cli-status");
      var retry = row.querySelector(".cli-retry");
      row.setAttribute("data-cli-state", "loading");
      row.setAttribute("aria-busy", "true");
      if (version) {
        version.textContent = "检测中…";
      }
      if (path) {
        path.textContent = "—";
      }
      if (status) {
        status.textContent = "检测中";
        status.className = "cli-status end muted";
      }
      if (retry) {
        retry.hidden = true;
      }
    }

    function showResult(row, info) {
      var version = row.querySelector(".cli-version");
      var path = row.querySelector(".cli-path");
      var status = row.querySelector(".cli-status");
      var retry = row.querySelector(".cli-retry");
      var available = !!(info && info.available);
      var missing = !!(info && info.status === "未安装");
      row.setAttribute("data-cli-state", available ? "ready" : (missing ? "missing" : "failed"));
      row.setAttribute("aria-busy", "false");
      if (version) {
        version.textContent = info && info.version ? info.version : (missing ? "未安装" : "未知");
      }
      if (path) {
        path.textContent = info && info.path ? info.path : "—";
      }
      if (status) {
        status.textContent = info && info.status ? info.status : "检测失败";
        status.className = "cli-status end " + (available ? "ok" : (missing ? "muted" : "risk"));
      }
      if (retry) {
        retry.hidden = available || missing;
      }
    }

    function showFailure(row) {
      showResult(row, { available: false, version: "未知", path: "", status: "检测失败" });
    }

    function loadRow(row) {
      var name = row.getAttribute("data-cli-name");
      showLoading(row);
      if (!window.fetch || !window.encodeURIComponent) {
        showFailure(row);
        return;
      }
      fetch("/api/overview/cli/" + window.encodeURIComponent(name), {
        credentials: "same-origin",
        headers: { "Accept": "application/json" }
      }).then(function (response) {
        if (response.status === 401) {
          if (!redirecting) {
            redirecting = true;
            window.location.assign("/");
          }
          return null;
        }
        if (!response.ok) {
          throw new Error("probe failed");
        }
        return response.json();
      }).then(function (info) {
        if (info) {
          showResult(row, info);
        }
      }).catch(function () {
        if (!redirecting) {
          showFailure(row);
        }
      });
    }

    rows.forEach(function (row) {
      var retry = row.querySelector(".cli-retry");
      if (retry) {
        retry.addEventListener("click", function () {
          loadRow(row);
        });
      }
      if (row.getAttribute("data-cli-state") === "missing") {
        showResult(row, { available: false, version: "未安装", path: "", status: "未安装" });
        return;
      }
      loadRow(row);
    });
    if (refresh) {
      refresh.addEventListener("click", function () {
        rows.forEach(function (row) {
          loadRow(row);
        });
      });
    }
  }

  function initMultica() {
    var page = document.getElementById("multica-page");
    if (!page) {
      return;
    }
    var csrfMeta = document.querySelector('meta[name="csrf-token"]');
    var csrf = csrfMeta ? csrfMeta.getAttribute("content") : "";
    var form = document.getElementById("connection-form");
    var targetInput = document.getElementById("multica-target");
    var patInput = document.getElementById("multica-pat");
    var previewBox = document.getElementById("connection-preview");
    var connectionError = document.getElementById("connection-error");
    var drawer = document.getElementById("multica-edit-drawer");
    var shell = typeof document.querySelector === "function" ? document.querySelector(".shell") : null;
    var scrim = document.getElementById("multica-edit-scrim");
    var openEditButton = document.getElementById("open-multica-edit");
    var closeEditButton = document.getElementById("multica-edit-close");
    var unsavedDialog = document.getElementById("unsaved-dialog");
    var unsavedContinue = document.getElementById("unsaved-continue");
    var unsavedDiscard = document.getElementById("unsaved-discard");
    var loginButton = document.getElementById("open-login");
    var loginPrimary = document.getElementById("open-login-primary");
    var loginProgress = document.getElementById("login-progress");
    var loginRetryActions = document.getElementById("login-retry-actions");
    var retryLogin = document.getElementById("retry-login");
    var retryWorkspace = document.getElementById("retry-workspace");
    var retryDaemon = document.getElementById("retry-daemon");
    var loginEditConnection = document.getElementById("login-edit-connection");
    var openMore = document.getElementById("open-more");
    var moreMenu = document.getElementById("more-menu");
    var restartEffective = document.getElementById("restart-effective");
    var inheritedRestore = document.getElementById("inherited-restore");
    var inheritedEdit = document.getElementById("inherited-edit");
    var actionError = document.getElementById("action-error");
    var actionStatus = document.getElementById("action-status");
    var confirmDialog = document.getElementById("confirm-dialog");
    var confirmTitle = document.getElementById("confirm-title");
    var confirmBody = document.getElementById("confirm-body");
    var confirmWarning = document.getElementById("confirm-warning");
    var confirmCheckWrap = document.getElementById("confirm-check-wrap");
    var confirmCheck = document.getElementById("confirm-check");
    var confirmOk = document.getElementById("confirm-ok");
    var confirmCancel = document.getElementById("confirm-cancel");
    var dirty = false;
    var confirmRound = null;
    var confirmRoundSeq = 0;
    var confirmFlowSeq = 0;
    var activeConfirmFlow = 0;
    var confirmFlowBusy = false;
    var pageLeaving = false;
    var POST_TIMEOUT_MS = 10000;
    var GET_TIMEOUT_MS = 10000;

    function setText(id, text) {
      var el = document.getElementById(id);
      if (el) {
        el.textContent = text || "";
      }
    }

    function showBox(el, message) {
      if (!el) {
        return;
      }
      el.textContent = message || "";
      el.hidden = !message;
    }

    function showPreviewMessage(message, warning) {
      if (!previewBox) {
        return;
      }
      previewBox.textContent = message || "";
      previewBox.hidden = !message;
      if (previewBox.setAttribute) {
        previewBox.setAttribute("class", warning ? "warn" : "notice");
      }
    }

    function responseUnreadableError() {
      var err = new Error("response body unreadable");
      err.responseUnreadable = true;
      return err;
    }

    function responseBody(response) {
      try {
        return Promise.resolve(response.json());
      } catch (err) {
        return Promise.reject(err);
      }
    }

    function responseUnknownMessage(detail) {
      return (detail || "响应无法读取") + "，结果未知；操作可能已执行，请刷新页面确认当前状态，不要重复提交。";
    }

    function postJSON(path, body, timeoutMs) {
      var limit = typeof timeoutMs === "number" ? timeoutMs : POST_TIMEOUT_MS;
      return new Promise(function (resolve, reject) {
        var settled = false;
        var AbortCtor = (window && window.AbortController) || (typeof AbortController !== "undefined" ? AbortController : null);
        var controller = AbortCtor ? new AbortCtor() : null;
        var timer = window.setTimeout(function () {
          if (settled) {
            return;
          }
          settled = true;
          var timeoutError = new Error("request timed out");
          timeoutError.requestTimedOut = true;
          reject(timeoutError);
          if (controller) {
            try {
              controller.abort();
            } catch (e) {}
          }
        }, limit);
        function finishResolve(result) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          resolve(result);
        }
        function finishReject(err) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          reject(err || new Error("request failed"));
        }
        var options = {
          method: "POST",
          credentials: "same-origin",
          headers: {
            "Accept": "application/json",
            "Content-Type": "application/json",
            "X-CSRF-Token": csrf
          },
          body: JSON.stringify(body || {})
        };
        if (controller) {
          options.signal = controller.signal;
        }
        var request;
        try {
          request = fetch(path, options);
        } catch (e) {
          finishReject(e);
          return;
        }
        Promise.resolve(request).then(function (response) {
          if (response.status === 401) {
            finishResolve({ ok: false, status: 401, data: {} });
            window.location.assign("/");
            return;
          }
          return responseBody(response).then(function (data) {
            finishResolve({ ok: response.ok, status: response.status, data: data || {} });
          }, function () {
            if (response.ok) {
              finishReject(responseUnreadableError());
              return;
            }
            finishResolve({ ok: false, status: response.status, data: {} });
          });
        }).catch(function (err) {
          finishReject(err);
        });
      });
    }

    function getJSON(path, timeoutMs) {
      var limit = typeof timeoutMs === "number" ? timeoutMs : GET_TIMEOUT_MS;
      return new Promise(function (resolve, reject) {
        var settled = false;
        var AbortCtor = (window && window.AbortController) || (typeof AbortController !== "undefined" ? AbortController : null);
        var controller = AbortCtor ? new AbortCtor() : null;
        var timer = window.setTimeout(function () {
          if (settled) {
            return;
          }
          settled = true;
          var timeoutError = new Error("request timed out");
          timeoutError.requestTimedOut = true;
          reject(timeoutError);
          if (controller) {
            try {
              controller.abort();
            } catch (e) {}
          }
        }, limit);
        function finishResolve(result) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          resolve(result);
        }
        function finishReject(err) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          reject(err || new Error("request failed"));
        }
        var options = {
          credentials: "same-origin",
          headers: { "Accept": "application/json" }
        };
        if (controller) {
          options.signal = controller.signal;
        }
        var request;
        try {
          request = fetch(path, options);
        } catch (e) {
          finishReject(e);
          return;
        }
        Promise.resolve(request).then(function (response) {
          if (response.status === 401) {
            finishResolve({ ok: false, status: 401, data: {} });
            window.location.assign("/");
            return;
          }
          return responseBody(response).then(function (data) {
            finishResolve({ ok: response.ok, status: response.status, data: data || {} });
          }, function () {
            if (response.ok) {
              finishReject(responseUnreadableError());
              return;
            }
            finishResolve({ ok: false, status: response.status, data: {} });
          });
        }).catch(function (err) {
          finishReject(err);
        });
      });
    }

    function setDirty(value) {
      dirty = !!value;
      if (form) {
        form.setAttribute("data-dirty", dirty ? "true" : "false");
      }
    }

    if (loginButton && loginButton.disabled) {
      loginButton.setAttribute("data-version-disabled", "1");
    }

    var previewTimer = null;
    var previewRequestSeq = 0;
    var previewInputSeq = 0;
    var previewState = {
      revision: 0,
      value: targetInput ? targetInput.value : "",
      status: "idle"
    };

    function previewMatchesCurrentInput() {
      if (!targetInput) {
        return true;
      }
      return previewState.revision === previewInputSeq &&
        previewState.value === targetInput.value &&
        (previewState.status === "pending" || previewState.status === "done");
    }

    function requestPreview(revision, requestedTarget) {
      var seq = ++previewRequestSeq;
      postJSON("/api/multica/connection/preview", { target: requestedTarget }).then(function (res) {
        if (seq !== previewRequestSeq || revision !== previewInputSeq || !targetInput || targetInput.value !== requestedTarget) {
          return;
        }
        previewState = { revision: revision, value: requestedTarget, status: "done" };
        if (!res.ok) {
          showPreviewMessage(res.data.error || "预览失败", true);
          return;
        }
        if (res.data.error) {
          showPreviewMessage(res.data.error, true);
          return;
        }
        var text = "规范化后：" + res.data.normalized_after;
        if (res.data.address_changed) {
          text += "（地址已变化：原 " + res.data.normalized_before + "；需要重新输入 PAT，旧 PAT 不会发送到新目标）";
        }
        if (res.data.requires_pat) {
          text += " · 需要 PAT";
        }
        showPreviewMessage(text, false);
      }).catch(function (err) {
        if (seq !== previewRequestSeq || revision !== previewInputSeq || !targetInput || targetInput.value !== requestedTarget) {
          return;
        }
        previewState = { revision: revision, value: requestedTarget, status: "done" };
        showPreviewMessage(requestFailureMessage(err), true);
      });
    }

    function refreshPreview() {
      if (!targetInput) {
        return;
      }
      if (previewMatchesCurrentInput()) {
        return;
      }
      previewInputSeq++;
      previewRequestSeq++;
      if (previewTimer) {
        window.clearTimeout(previewTimer);
        previewTimer = null;
      }
      var requestedTarget = targetInput.value;
      previewState = { revision: previewInputSeq, value: requestedTarget, status: "idle" };
      showPreviewMessage("", false);
      if (!requestedTarget) {
        previewState.status = "done";
        return;
      }
      previewState.status = "pending";
      requestPreview(previewInputSeq, requestedTarget);
    }

    function schedulePreview() {
      if (!targetInput) {
        return;
      }
      // Input changes invalidate the old request and text immediately; the
      // debounce only delays sending the new request.
      previewInputSeq++;
      previewRequestSeq++;
      if (previewTimer) {
        window.clearTimeout(previewTimer);
        previewTimer = null;
      }
      var requestedTarget = targetInput.value;
      previewState = { revision: previewInputSeq, value: requestedTarget, status: "idle" };
      showPreviewMessage("", false);
      if (!targetInput.value) {
        previewState.status = "done";
        return;
      }
      previewState.status = "pending";
      var revision = previewInputSeq;
      previewTimer = window.setTimeout(function () {
        previewTimer = null;
        if (revision !== previewInputSeq || !targetInput || targetInput.value !== requestedTarget) {
          return;
        }
        requestPreview(revision, requestedTarget);
      }, 250);
    }

    function clearConnError() {
      showBox(connectionError, "");
    }

    function submitConnection() {
      previewInputSeq++;
      previewRequestSeq++;
      if (previewTimer) {
        window.clearTimeout(previewTimer);
        previewTimer = null;
      }
      previewState = {
        revision: previewInputSeq,
        value: targetInput ? targetInput.value : "",
        status: "idle"
      };
      showPreviewMessage("", false);
      clearConnError();
      var patValue = patInput ? patInput.value : "";
      return postJSON("/api/multica/connection/save", {
        target: targetInput ? targetInput.value : "",
        pat: patValue
      }).then(function (res) {
        if (patInput) {
          patInput.value = "";
        }
        if (!res.ok) {
          showBox(connectionError, res.data.error || "保存失败");
          return false;
        }
        setDirty(false);
        window.location.reload();
        return true;
      }).catch(function (err) {
        showBox(connectionError, executionUncertainMessage(err));
        return false;
      });
    }

    if (form) {
      [targetInput, patInput].forEach(function (input) {
        if (!input) {
          return;
        }
        input.addEventListener("input", function () {
          setDirty(true);
          clearConnError();
        });
      });
      if (targetInput) {
        targetInput.addEventListener("input", schedulePreview);
        targetInput.addEventListener("change", refreshPreview);
      }
      form.addEventListener("submit", function (event) {
        event.preventDefault();
        if (!dirty) {
          return;
        }
        submitConnection();
      });
    }
    var discardButton = document.getElementById("connection-discard");
    var initialTarget = targetInput ? targetInput.value : "";
    var drawerOpener = null;

    function resetConnDraft() {
      if (targetInput) {
        targetInput.value = initialTarget;
      }
      if (patInput) {
        patInput.value = "";
      }
      setDirty(false);
      clearConnError();
      showPreviewMessage("", false);
      if (previewTimer) {
        window.clearTimeout(previewTimer);
        previewTimer = null;
      }
      previewInputSeq++;
      previewRequestSeq++;
      previewState = { revision: previewInputSeq, value: initialTarget, status: "idle" };
    }

    function unsavedDialogVisible() {
      if (!unsavedDialog) {
        return false;
      }
      if (typeof unsavedDialog.open === "boolean") {
        return unsavedDialog.open;
      }
      return !!(unsavedDialog.hasAttribute && unsavedDialog.hasAttribute("open"));
    }

    function closeUnsavedDialog() {
      if (!unsavedDialog) {
        return;
      }
      if (unsavedDialogVisible()) {
        if (unsavedDialog.close) {
          try {
            unsavedDialog.close();
          } catch (e) {}
        } else if (unsavedDialog.removeAttribute) {
          unsavedDialog.removeAttribute("open");
        }
      }
    }

    function openUnsavedDialog() {
      if (!unsavedDialog || unsavedDialogVisible()) {
        return;
      }
      try {
        if (unsavedDialog.showModal) {
          unsavedDialog.showModal();
        } else {
          unsavedDialog.setAttribute("open", "");
        }
        if (unsavedContinue && unsavedContinue.focus) {
          unsavedContinue.focus();
        }
      } catch (e) {}
    }

    function closeConnDrawer() {
      if (!drawer) {
        return;
      }
      cancelOpenConfirm();
      drawer.hidden = true;
      if (scrim) {
        scrim.hidden = true;
      }
      setShellInert(shell, false);
      resetConnDraft();
      var opener = drawerOpener || openEditButton;
      drawerOpener = null;
      if (opener && opener.focus) {
        opener.focus();
      }
    }

    function requestCloseConnDrawer() {
      if (!drawer || drawer.hidden) {
        return;
      }
      if (dirty) {
        openUnsavedDialog();
        return;
      }
      closeConnDrawer();
    }

    function openConnDrawer() {
      if (!drawer) {
        return;
      }
      var active = document.activeElement;
      drawerOpener = (active && active !== document.body && active.focus) ? active : (openEditButton || null);
      resetConnDraft();
      drawer.hidden = false;
      if (scrim) {
        scrim.hidden = false;
      }
      setShellInert(shell, true);
      if (targetInput && targetInput.focus) {
        targetInput.focus();
      } else if (closeEditButton && closeEditButton.focus) {
        closeEditButton.focus();
      }
    }

    if (openEditButton) {
      openEditButton.addEventListener("click", openConnDrawer);
    }
    if (closeEditButton) {
      closeEditButton.addEventListener("click", requestCloseConnDrawer);
    }
    if (discardButton) {
      discardButton.addEventListener("click", requestCloseConnDrawer);
    }
    if (scrim) {
      scrim.addEventListener("click", requestCloseConnDrawer);
    }
    if (unsavedContinue) {
      unsavedContinue.addEventListener("click", function () {
        closeUnsavedDialog();
        if (targetInput && targetInput.focus) {
          targetInput.focus();
        }
      });
    }
    if (unsavedDiscard) {
      unsavedDiscard.addEventListener("click", function () {
        closeUnsavedDialog();
        closeConnDrawer();
      });
    }
    if (unsavedDialog) {
      unsavedDialog.addEventListener("cancel", function (event) {
        if (event && event.preventDefault) {
          event.preventDefault();
        }
        closeUnsavedDialog();
        if (targetInput && targetInput.focus) {
          targetInput.focus();
        }
      });
    }
    window.addEventListener("keydown", function (event) {
      if (!event) {
        return;
      }
      if (event.key === "Tab") {
        if (confirmRound || confirmDialogVisible()) {
          return;
        }
        trapDrawerFocus(event, drawer, unsavedDialogVisible(), [
          "multica-edit-close", "multica-target", "multica-pat", "connection-discard", "connection-save"
        ]);
        return;
      }
      if (event.key !== "Escape") {
        return;
      }
      if (confirmRound || confirmDialogVisible()) {
        return;
      }
      if (unsavedDialogVisible()) {
        if (event.preventDefault) {
          event.preventDefault();
        }
        closeUnsavedDialog();
        if (targetInput && targetInput.focus) {
          targetInput.focus();
        }
        return;
      }
      if (moreMenu && !moreMenu.hidden) {
        if (event.preventDefault) {
          event.preventDefault();
        }
        closeMoreMenu();
        return;
      }
      if (!drawer || drawer.hidden) {
        return;
      }
      if (event.preventDefault) {
        event.preventDefault();
      }
      requestCloseConnDrawer();
    });

    function pageLeavingNow() {
      if (pageLeaving) {
        return true;
      }
      if (!document.body || !document.documentElement) {
        return true;
      }
      if (typeof document.readyState === "string" && document.readyState === "unloading") {
        return true;
      }
      if (confirmDialog && typeof confirmDialog.isConnected === "boolean" && !confirmDialog.isConnected) {
        return true;
      }
      return false;
    }

    function confirmDialogVisible() {
      if (!confirmDialog) {
        return false;
      }
      if (typeof confirmDialog.open === "boolean") {
        return confirmDialog.open;
      }
      return !!(confirmDialog.hasAttribute && confirmDialog.hasAttribute("open"));
    }

    function beginConfirmFlow() {
      if (confirmFlowBusy || confirmRound || pageLeavingNow()) {
        return 0;
      }
      confirmFlowBusy = true;
      activeConfirmFlow = ++confirmFlowSeq;
      return activeConfirmFlow;
    }

    function confirmFlowActive(flow) {
      return !!flow && confirmFlowBusy && activeConfirmFlow === flow && !pageLeavingNow();
    }

    function endConfirmFlow(flow) {
      if (flow && (activeConfirmFlow !== flow || !confirmFlowBusy)) {
        return;
      }
      confirmFlowBusy = false;
      activeConfirmFlow = 0;
    }

    function confirmDisplayFailure() {
      var err = new Error("确认框无法显示，请重试。");
      err.confirmDisplayFailed = true;
      return err;
    }

    function closeConfirmDialog() {
      if (!confirmDialog) {
        return;
      }
      if (confirmDialog.close && confirmDialogVisible()) {
        try {
          confirmDialog.close();
          return;
        } catch (e) {}
      }
      if (confirmDialog.removeAttribute) {
        confirmDialog.removeAttribute("open");
      }
    }

    function openConfirm(options) {
      if (confirmRound || pageLeavingNow()) {
        return Promise.reject(confirmDisplayFailure());
      }
      if (!confirmDialog || !confirmTitle || !confirmBody || !confirmWarning || !confirmCheckWrap || !confirmCheck || !confirmOk || !confirmCancel) {
        return Promise.reject(confirmDisplayFailure());
      }
      if (confirmDialogVisible()) {
        return Promise.reject(confirmDisplayFailure());
      }
      var round = {
        id: ++confirmRoundSeq,
        token: options.token || "",
        settled: false,
        visible: false,
        resolve: null
      };
      confirmRound = round;
      return new Promise(function (resolve, reject) {
        round.resolve = resolve;
        try {
          confirmTitle.textContent = options.title || "请确认";
          confirmBody.textContent = "";
          (options.lines || []).forEach(function (line) {
            var p = document.createElement("p");
            p.textContent = line;
            confirmBody.appendChild(p);
          });
          confirmWarning.textContent = options.warning || "";
          confirmWarning.hidden = !options.warning;
          confirmCheckWrap.hidden = !options.checkbox;
          confirmCheck.checked = false;
          confirmCheck.disabled = !!(options.checkbox && options.checkboxDisabled);
          if (options.checkbox) {
            confirmCheckWrap.lastChild.textContent = " " + options.checkbox;
          }
          confirmOk.disabled = !!(options.checkbox && options.checkboxDisabled && options.checkboxRequired);
          if (confirmDialog.showModal) {
            confirmDialog.showModal();
          } else {
            confirmDialog.setAttribute("open", "");
          }
          if (!confirmDialogVisible()) {
            throw new Error("dialog did not open");
          }
          if (confirmCancel && confirmCancel.focus) {
            confirmCancel.focus();
          }
          round.visible = true;
        } catch (e) {
          if (confirmRound === round) {
            confirmRound = null;
          }
          if (confirmDialogVisible()) {
            closeConfirmDialog();
          }
          reject(confirmDisplayFailure());
        }
      });
    }

    function finishConfirm(round, value, fromCloseEvent) {
      if (!round || round.settled || confirmRound !== round) {
        return false;
      }
      round.settled = true;
      confirmRound = null;
      if (fromCloseEvent) {
        if (confirmDialog && confirmDialog.removeAttribute) {
          confirmDialog.removeAttribute("open");
        }
      } else {
        closeConfirmDialog();
      }
      if (round.resolve) {
        round.resolve(value);
      }
      return true;
    }
    function cancelOpenConfirm() {
      if (confirmRound) {
        finishConfirm(confirmRound, { ok: false, checked: false }, false);
      }
    }
    if (confirmDialog) {
      confirmDialog.addEventListener("cancel", function (event) {
        event.preventDefault();
        finishConfirm(confirmRound, { ok: false, checked: false }, false);
      });
      confirmDialog.addEventListener("close", function () {
        if (!confirmRound || confirmRound.settled) {
          return;
        }
        // A close event from an earlier round can arrive after the next round
        // has opened. While the current dialog is visible, it belongs to the
        // visible round and must not cancel it.
        if (confirmDialogVisible()) {
          return;
        }
        finishConfirm(confirmRound, { ok: false, checked: false }, true);
      });
    }
    if (confirmCancel) {
      confirmCancel.addEventListener("click", function () {
        finishConfirm(confirmRound, { ok: false, checked: false }, false);
      });
    }
    if (confirmOk) {
      confirmOk.addEventListener("click", function () {
        finishConfirm(confirmRound, { ok: true, checked: confirmCheck.checked }, false);
      });
    }

    function confirmTokenErrorBox(errorBox) {
      return errorBox || actionError;
    }

    function cancelToken(token, errorBox, flow) {
      if (!token) {
        return Promise.resolve("cancelled");
      }
      var box = confirmTokenErrorBox(errorBox);
      return postJSON("/api/multica/confirm/cancel", { confirm_token: token }).then(function (res) {
        if (flow && !confirmFlowActive(flow)) {
          return "inactive";
        }
        if (res.ok && res.data.cancelled === true) {
          return "cancelled";
        }
        if (res.ok && (res.data.expired === true || res.data.status === "expired")) {
          showBox(box, "确认已失效，请重新发起并确认。");
          return "expired";
        }
        showBox(box, res.data.error || "确认令牌注销失败，请刷新页面后重新发起操作。");
        return "failed";
      }).catch(function (err) {
        if (flow && !confirmFlowActive(flow)) {
          return "inactive";
        }
        if (err && err.requestTimedOut) {
          showBox(box, "确认令牌注销请求超时，注销失败；请刷新页面后重新发起操作。");
        } else if (err && err.responseUnreadable) {
          showBox(box, responseUnknownMessage("响应无法读取"));
        } else {
          showBox(box, "无法连接管理服务，确认令牌注销失败。");
        }
        return "failed";
      });
    }

    function confirmWithToken(options, token, errorBox, flow) {
      options.token = token;
      return openConfirm(options).catch(function (err) {
        if (err && err.confirmDisplayFailed) {
          return cancelToken(token, errorBox, flow).then(function (cancelled) {
            if (flow && !confirmFlowActive(flow)) {
              throw err;
            }
            if (cancelled === "expired") {
              err.confirmErrorShown = true;
            } else if (cancelled !== "cancelled" && cancelled !== "inactive") {
              err.confirmErrorShown = true;
              showBox(confirmTokenErrorBox(errorBox), "确认框未显示，确认令牌注销失败；请刷新页面后重新发起操作。");
            }
            throw err;
          });
        }
        throw err;
      });
    }

    function handleConfirmFlowError(errorBox, err) {
      if (err && err.confirmErrorShown) {
        return;
      }
      if (err && err.confirmDisplayFailed) {
        showBox(errorBox, "无法显示确认框，请重试。");
        return;
      }
      showBox(errorBox, "无法连接管理服务，请重试。");
    }

    function executionUncertainMessage(err) {
      if (err && err.requestTimedOut) {
        return "执行请求超时，结果未知；操作可能已执行，请刷新页面确认实际状态，不要重复提交。";
      }
      if (err && err.responseUnreadable) {
        return responseUnknownMessage("响应无法读取");
      }
      return "连接中断，结果未知；操作可能已执行，请刷新页面确认当前状态，不要重复提交。";
    }

    function requestFailureMessage(err) {
      if (err && err.responseUnreadable) {
        return responseUnknownMessage("响应无法读取");
      }
      return "无法连接管理服务，请重试。";
    }

    function confirmRequestErrorMessage(err) {
      if (err && err.responseUnreadable) {
        return responseUnknownMessage("响应无法读取");
      }
      return "无法连接管理服务，请重试。";
    }

    function hasConfirmToken(data) {
      return !!data && typeof data.confirm_token === "string" && data.confirm_token.length > 0;
    }

    function failUnknownResponse(errorBox, flow, detail) {
      showBox(errorBox, responseUnknownMessage(detail));
      endConfirmFlow(flow);
    }

    function formatDaemonFailure(data, fallback) {
      data = data || {};
      var failure = data.failure || {};
      if (failure.class) {
        return failure.class + "：" + (data.error || failure.reason || fallback);
      }
      if (data.error) {
        return data.error;
      }
      return failure.reason || fallback;
    }

    var validatedOperationStatuses = ["running", "success", "failed", "conflict"];

    function isTerminalOperationStatus(status) {
      return status === "success" || status === "failed" || status === "conflict";
    }

    function isValidOperationStep(step) {
      if (!step || typeof step !== "object" || Array.isArray(step)) {
        return false;
      }
      if (typeof step.step !== "number" || !isFinite(step.step) || Math.floor(step.step) !== step.step) {
        return false;
      }
      if (typeof step.name !== "string" || typeof step.status !== "string" || !step.status) {
        return false;
      }
      if (typeof step.detail !== "undefined" && typeof step.detail !== "string") {
        return false;
      }
      if (typeof step.failure !== "undefined" && step.failure !== null) {
        if (typeof step.failure !== "object" || Array.isArray(step.failure)) {
          return false;
        }
        if (typeof step.failure.class !== "string" || typeof step.failure.reason !== "string" || typeof step.failure.next_step !== "string") {
          return false;
        }
      }
      return true;
    }

    function isValidOperation(op, expectedId) {
      if (!op || typeof op !== "object" || Array.isArray(op)) {
        return false;
      }
      if (typeof op.id !== "string" || op.id !== expectedId) {
        return false;
      }
      if (validatedOperationStatuses.indexOf(op.status) === -1) {
        return false;
      }
      if (!Array.isArray(op.steps)) {
        return false;
      }
      for (var i = 0; i < op.steps.length; i++) {
        if (!isValidOperationStep(op.steps[i])) {
          return false;
        }
      }
      if (typeof op.message !== "undefined" && typeof op.message !== "string") {
        return false;
      }
      return true;
    }

    function setButtonVisible(button, visible) {
      if (!button) {
        return;
      }
      button.hidden = !visible;
      if (!visible && button.setAttribute) {
        button.setAttribute("hidden", "");
      } else if (visible && button.removeAttribute) {
        button.removeAttribute("hidden");
      }
    }

    function pageReadOnly() {
      return !!(page.getAttribute && page.getAttribute("data-readonly") === "true");
    }

    function updateLoginRetryActions(op) {
      if (!loginRetryActions) {
        return;
      }
      if (pageReadOnly()) {
        setButtonVisible(retryLogin, false);
        setButtonVisible(loginEditConnection, false);
        setButtonVisible(retryWorkspace, false);
        setButtonVisible(retryDaemon, false);
        loginRetryActions.hidden = true;
        if (loginRetryActions.setAttribute) {
          loginRetryActions.setAttribute("hidden", "");
        }
        return;
      }
      var failed = {};
      var step1Failure = null;
      (op.steps || []).forEach(function (step) {
        if (step.status === "failed") {
          failed[step.step] = true;
          if (step.step === 1 && step.failure) {
            step1Failure = step.failure;
          }
        }
      });
      var rejected = !!(step1Failure && (step1Failure.class === "凭据被拒" || step1Failure.class === "目标未获核准"));
      var canRetryLogin = !!failed[1] && !rejected;
      var needEdit = !!failed[1] && rejected;
      var canRetryWorkspace = !!failed[2];
      var canRetryDaemon = !!failed[3];
      setButtonVisible(retryLogin, canRetryLogin);
      setButtonVisible(loginEditConnection, needEdit);
      setButtonVisible(retryWorkspace, canRetryWorkspace);
      setButtonVisible(retryDaemon, canRetryDaemon);
      var any = canRetryLogin || needEdit || canRetryWorkspace || canRetryDaemon;
      loginRetryActions.hidden = !any;
      if (any && loginRetryActions.removeAttribute) {
        loginRetryActions.removeAttribute("hidden");
      } else if (!any && loginRetryActions.setAttribute) {
        loginRetryActions.setAttribute("hidden", "");
      }
    }

    function renderOperation(op) {
      var list = document.getElementById("step-list");
      var empty = document.getElementById("login-empty");
      if (loginProgress) {
        loginProgress.hidden = false;
        if (loginProgress.removeAttribute) {
          loginProgress.removeAttribute("hidden");
        }
      }
      if (!list) {
        return;
      }
      list.textContent = "";
      if (empty) {
        empty.hidden = true;
      }
      (op.steps || []).forEach(function (step) {
        var li = document.createElement("li");
        var label = step.step + ". " + step.name + "：" + step.status;
        if (step.detail) {
          label += " — " + step.detail;
        }
        if (step.failure && step.failure.class) {
          label += " [" + step.failure.class + "] " + (step.failure.reason || "") + " " + (step.failure.next_step || "");
        }
        li.textContent = label;
        list.appendChild(li);
      });
      if (op.message) {
        showBox(actionStatus, op.message);
      } else {
        showBox(actionStatus, "");
      }
      updateLoginRetryActions(op);
    }

    function pollOperation(id, alreadyDone) {
      var attempts = 0;
      var maxAttempts = 1200;
      function stopWithConnectionError() {
        showBox(actionError, "连接错误：无法获取操作结果，已达到重试上限；已保留当前显示的结果，请稍后手动刷新。");
      }
      function tick() {
        attempts++;
        getJSON("/api/multica/operations/" + encodeURIComponent(id)).then(function (res) {
          if (!res || res.status === 401) {
            return;
          }
          if (res.status === 404) {
            showBox(actionStatus, "操作已失效");
            return;
          }
          if (!res.ok) {
            if (attempts < maxAttempts) {
              window.setTimeout(tick, 1000);
              return;
            }
            stopWithConnectionError();
            return;
          }
          var op = res.data;
          if (!isValidOperation(op, id)) {
            throw responseUnreadableError();
          }
          renderOperation(op);
          if (op.status === "running") {
            if (attempts < maxAttempts) {
              window.setTimeout(tick, 500);
              return;
            }
            showBox(actionError, "操作仍在进行，已达到轮询上限；已保留当前显示的结果，请稍后手动刷新。");
            return;
          }
          if (!isTerminalOperationStatus(op.status)) {
            throw responseUnreadableError();
          }
          if (op.status === "success" && alreadyDone && loginProgress) {
            loginProgress.hidden = true;
            if (loginProgress.setAttribute) {
              loginProgress.setAttribute("hidden", "");
            }
          }
          // Reload once so status/card reflect the completed operation; the
          // random operation ID stays in the URL (never persisted storage).
          // A failed operation also reloads once (done=1) so the page renders
          // its inline retry actions without reloading in a loop.
          if (!alreadyDone && window.history && window.history.replaceState) {
            window.history.replaceState(null, "", "/multica?op=" + encodeURIComponent(id) + "&done=1");
            window.setTimeout(function () { window.location.reload(); }, 600);
          }
        }).catch(function () {
          if (attempts < maxAttempts) {
            window.setTimeout(tick, 1000);
            return;
          }
          stopWithConnectionError();
        });
      }
      tick();
    }

    var pageParams = window.URLSearchParams ? new window.URLSearchParams(window.location.search) : null;
    var storedOp = pageParams ? (pageParams.get("op") || "") : "";
    var opDoneParam = pageParams ? (pageParams.get("done") === "1") : false;
    if (storedOp) {
      pollOperation(storedOp, opDoneParam);
    }

    function showLoginConfirm(flow, preview, token, interrupt, onlyStep1) {
      var lines = [
        "目标：" + (preview.target || ""),
        "profile：" + (preview.profile || ""),
        "凭据来源：" + (preview.credential_source || ""),
        "影响：" + (preview.impact || "")
      ];
      var canInterrupt = !interrupt && preview.daemon_running;
      var warning = "";
      if (canInterrupt) {
        warning = "daemon 正在运行。不勾选下方选项时保留旧 daemon，登录后进入待重启；勾选则中断并重新启动。";
      } else if (interrupt) {
        warning = "将中断并重新启动正在运行的 daemon。";
      }
      return confirmWithToken({
        title: interrupt ? "确认中断 daemon 并登录" : "确认登录",
        lines: lines,
        warning: warning,
        checkbox: canInterrupt ? "同时中断并重启 daemon（不勾选则登录后进入待重启）" : ""
      }, token, actionError, flow).then(function (choice) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        if (!choice.ok) {
          return cancelToken(token, actionError, flow).then(function () {
            endConfirmFlow(flow);
          });
        }
        if (canInterrupt && choice.checked) {
          return cancelToken(token, actionError, flow).then(function () {
            if (!confirmFlowActive(flow)) {
              return;
            }
            return postJSON("/api/multica/login/confirm", { interrupt_daemon: true, only_step1: !!onlyStep1 }).then(function (again) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              if (!again.ok) {
                showBox(actionError, again.data.error || "无法确认中断 daemon。");
                endConfirmFlow(flow);
                return;
              }
              if (!hasConfirmToken(again.data)) {
                failUnknownResponse(actionError, flow, "响应缺少必要字段");
                return;
              }
              // 重新申请的令牌必须用最新预览重新展示并再次确认。
              return showLoginConfirm(flow, again.data.preview || {}, again.data.confirm_token, true, onlyStep1);
            }, function (err) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              showBox(actionError, confirmRequestErrorMessage(err));
              endConfirmFlow(flow);
            });
          });
        }
        return startLoginWithToken(flow, token, interrupt, onlyStep1);
      });
    }

    function startLoginConfirm(onlyStep1) {
      var flow = beginConfirmFlow();
      if (!flow) {
        return;
      }
      showBox(actionError, "");
      postJSON("/api/multica/login/confirm", { interrupt_daemon: false, only_step1: !!onlyStep1 }).then(function (res) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        if (!res.ok) {
          showBox(actionError, res.data.error || "无法发起登录确认。");
          endConfirmFlow(flow);
          return;
        }
        if (!hasConfirmToken(res.data)) {
          failUnknownResponse(actionError, flow, "响应缺少必要字段");
          return;
        }
        return showLoginConfirm(flow, res.data.preview || {}, res.data.confirm_token, false, onlyStep1);
      }, function (err) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        showBox(actionError, confirmRequestErrorMessage(err));
        endConfirmFlow(flow);
      }).catch(function (err) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        handleConfirmFlowError(actionError, err);
        endConfirmFlow(flow);
      });
    }

    function startLoginWithToken(flow, token, interrupt, onlyStep1) {
      showBox(actionError, "");
      return postJSON("/api/multica/login", {
        confirm_token: token,
        interrupt_daemon: !!interrupt,
        only_step1: !!onlyStep1
      }).then(function (startRes) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        if (!startRes.ok) {
          showBox(actionError, startRes.data.error || "登录未启动。");
          endConfirmFlow(flow);
          return;
        }
        var operationId = startRes.data ? startRes.data.operation_id : "";
        if (typeof operationId !== "string" || operationId.length === 0) {
          failUnknownResponse(actionError, flow, "响应缺少必要字段");
          return;
        }
        var op = startRes.data.operation;
        if (window.history && window.history.replaceState) {
          window.history.replaceState(null, "", "/multica?op=" + encodeURIComponent(operationId));
        }
        if (op) {
          renderOperation(op);
        }
        pollOperation(operationId, false);
        endConfirmFlow(flow);
      }, function (err) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        showBox(actionError, executionUncertainMessage(err));
        endConfirmFlow(flow);
      });
    }

    function triggerLogin() {
      closeMoreMenu();
      startLoginConfirm(false);
    }
    if (loginButton) {
      loginButton.addEventListener("click", triggerLogin);
    }
    if (loginPrimary) {
      loginPrimary.addEventListener("click", triggerLogin);
    }
    if (retryLogin) {
      retryLogin.addEventListener("click", function () {
        showBox(actionError, "");
        startLoginConfirm(false);
      });
    }
    if (loginEditConnection) {
      loginEditConnection.addEventListener("click", function () {
        openConnDrawer();
      });
    }

    function executeClear(flow, token, removeLogin) {
      return postJSON("/api/multica/connection/clear", {
        confirm_token: token,
        remove_profile_login: !!removeLogin
      }).then(function (done) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        if (!done.ok) {
          showBox(actionError, done.data.error || "清除失败。");
          endConfirmFlow(flow);
          return;
        }
        endConfirmFlow(flow);
        window.location.reload();
      }, function (err) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        showBox(actionError, executionUncertainMessage(err));
        endConfirmFlow(flow);
      });
    }

    function showClearConfirm(flow, preview, token, removeLogin, allowCheckbox) {
      var lines = [
        "受影响 profile：" + ((preview.profiles || []).join("、") || "无"),
        "profile 登录：" + (preview.profile_login ? "已配置" : "未配置"),
        preview.daemon_impact || "",
        preview.external_copies || ""
      ];
      if (removeLogin) {
        lines.push("将同时删除 profile 登录（仅当仍匹配 Web 下发版本）。");
      }
      return confirmWithToken({
        title: removeLogin ? "确认清除凭据并删除 profile 登录" : "确认清除凭据",
        lines: lines,
        warning: "清除后进入“已停用”；清除凭据不会停止后台服务或正在运行的 daemon。",
        checkbox: allowCheckbox ? "同时删除 profile 登录（仅当仍匹配 Web 下发版本）" : "",
        checkboxDisabled: allowCheckbox && !preview.profile_matches_web
      }, token, actionError, flow).then(function (choice) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        if (!choice.ok) {
          return cancelToken(token, actionError, flow).then(function () {
            endConfirmFlow(flow);
          });
        }
        if (allowCheckbox && choice.checked) {
          return cancelToken(token, actionError, flow).then(function () {
            if (!confirmFlowActive(flow)) {
              return;
            }
            return postJSON("/api/multica/connection/clear/confirm", { remove_profile_login: true }).then(function (again) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              if (!again.ok) {
                showBox(actionError, again.data.error || "无法确认清除。");
                endConfirmFlow(flow);
                return;
              }
              if (!hasConfirmToken(again.data)) {
                failUnknownResponse(actionError, flow, "响应缺少必要字段");
                return;
              }
              // 重新申请的令牌必须用最新预览重新展示并再次确认。
              return showClearConfirm(flow, again.data.preview || {}, again.data.confirm_token, true, false);
            }, function (err) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              showBox(actionError, confirmRequestErrorMessage(err));
              endConfirmFlow(flow);
            });
          });
        }
        return executeClear(flow, token, removeLogin);
      });
    }

    var openClear = document.getElementById("open-clear");
    if (openClear) {
      openClear.addEventListener("click", function () {
        closeMoreMenu();
        var flow = beginConfirmFlow();
        if (!flow) {
          return;
        }
        showBox(actionError, "");
        postJSON("/api/multica/connection/clear/confirm", { remove_profile_login: false }).then(function (res) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          if (!res.ok) {
            showBox(actionError, res.data.error || "无法读取清除预览。");
            endConfirmFlow(flow);
            return;
          }
          if (!hasConfirmToken(res.data)) {
            failUnknownResponse(actionError, flow, "响应缺少必要字段");
            return;
          }
          return showClearConfirm(flow, res.data.preview || {}, res.data.confirm_token, false, true);
        }, function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          showBox(actionError, confirmRequestErrorMessage(err));
          endConfirmFlow(flow);
        }).catch(function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          handleConfirmFlowError(actionError, err);
          endConfirmFlow(flow);
        });
      });
    }

    var openRestore = document.getElementById("open-restore");
    if (openRestore) {
      openRestore.addEventListener("click", function () {
        closeMoreMenu();
        var flow = beginConfirmFlow();
        if (!flow) {
          return;
        }
        showBox(actionError, "");
        postJSON("/api/multica/connection/restore/confirm", {}).then(function (confirmRes) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          if (!confirmRes.ok) {
            showBox(actionError, confirmRes.data.error || "无法确认恢复。");
            endConfirmFlow(flow);
            return;
          }
          if (!hasConfirmToken(confirmRes.data)) {
            failUnknownResponse(actionError, flow, "响应缺少必要字段");
            return;
          }
          var token = confirmRes.data.confirm_token;
          return confirmWithToken({
            title: "确认恢复外部配置",
            lines: [confirmRes.data.message || "恢复后 Multica 回到继承模式，旧入口重新可用；Web 保存的连接记录将被移除。"],
            warning: "此操作需要再次确认。"
          }, token, actionError, flow).then(function (choice) {
            if (!confirmFlowActive(flow)) {
              return;
            }
            if (!choice.ok) {
              return cancelToken(token, actionError, flow).then(function () {
                endConfirmFlow(flow);
              });
            }
            return postJSON("/api/multica/connection/restore", { confirm_token: token }).then(function (done) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              if (!done.ok) {
                showBox(actionError, done.data.error || "恢复失败。");
                endConfirmFlow(flow);
                return;
              }
              endConfirmFlow(flow);
              window.location.reload();
            }, function (err) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              showBox(actionError, executionUncertainMessage(err));
              endConfirmFlow(flow);
            });
          });
        }, function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          showBox(actionError, confirmRequestErrorMessage(err));
          endConfirmFlow(flow);
        }).catch(function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          handleConfirmFlowError(actionError, err);
          endConfirmFlow(flow);
        });
      });
    }

    var workspaceError = document.getElementById("workspace-error");
    var workspaceQuery = document.getElementById("workspace-query");
    var workspaceOverviewEmpty = document.getElementById("workspace-overview-empty");
    function markWorkspaceQueryFailed() {
      if (workspaceQuery) {
        workspaceQuery.textContent = "重新查询";
      }
      if (workspaceOverviewEmpty) {
        workspaceOverviewEmpty.textContent = "工作区查询失败，可点击「重新查询」重试。";
      }
    }
    if (workspaceQuery) {
      workspaceQuery.addEventListener("click", function () {
        showBox(workspaceError, "");
        postJSON("/api/multica/workspaces/query", {}).then(function (res) {
          if (!res.ok) {
            markWorkspaceQueryFailed();
            showBox(workspaceError, res.data.error || "工作区查询失败。");
            return;
          }
          if (res.data.failure) {
            markWorkspaceQueryFailed();
            showBox(workspaceError, (res.data.failure.class || "") + "：" + (res.data.failure.reason || "") + " " + (res.data.failure.next_step || ""));
            return;
          }
          window.setTimeout(function () { window.location.reload(); }, 300);
        }).catch(function (err) {
          markWorkspaceQueryFailed();
          showBox(workspaceError, requestFailureMessage(err));
        });
      });
    }
    var workspaceChange = document.getElementById("workspace-change");
    if (workspaceChange) {
      workspaceChange.addEventListener("click", function () {
        showBox(workspaceError, "");
        var select = document.getElementById("workspace-select");
        var value = select ? select.value : "";
        if (!value) {
          showBox(workspaceError, "请选择工作区。");
          return;
        }
        var flow = beginConfirmFlow();
        if (!flow) {
          return;
        }
        postJSON("/api/multica/workspaces/preview", { workspace: value }).then(function (res) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          if (!res.ok) {
            showBox(workspaceError, res.data.error || "无法预览工作区更改。");
            endConfirmFlow(flow);
            return;
          }
          if (!hasConfirmToken(res.data)) {
            failUnknownResponse(workspaceError, flow, "响应缺少必要字段");
            return;
          }
          var preview = res.data;
          var token = preview.confirm_token;
          return confirmWithToken({
            title: "确认更改默认工作区",
            lines: ["原工作区：" + (preview.old || "未设置"), "新工作区：" + (preview.new || value), "确认后生效。"],
            warning: preview.changed ? "默认工作区将发生变化。" : ""
          }, token, workspaceError, flow).then(function (choice) {
            if (!confirmFlowActive(flow)) {
              return;
            }
            if (!choice.ok) {
              return cancelToken(token, workspaceError, flow).then(function () {
                endConfirmFlow(flow);
              });
            }
            return postJSON("/api/multica/workspaces/change", { workspace: value, confirm_token: token }).then(function (done) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              if (!done.ok) {
                showBox(workspaceError, done.data.error || "工作区更改失败。");
                endConfirmFlow(flow);
                return;
              }
              endConfirmFlow(flow);
              window.location.reload();
            }, function (err) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              showBox(workspaceError, executionUncertainMessage(err));
              endConfirmFlow(flow);
            });
          });
        }, function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          showBox(workspaceError, confirmRequestErrorMessage(err));
          endConfirmFlow(flow);
        }).catch(function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          handleConfirmFlowError(workspaceError, err);
          endConfirmFlow(flow);
        });
      });
    }

    if (retryWorkspace) {
      retryWorkspace.addEventListener("click", function () {
        showBox(actionError, "");
        postJSON("/api/multica/workspaces/query", {}).then(function (res) {
          if (!res.ok) {
            markWorkspaceQueryFailed();
            showBox(actionError, res.data.error || "工作区查询失败。");
            return;
          }
          if (res.data.failure) {
            markWorkspaceQueryFailed();
            showBox(actionError, (res.data.failure.class || "") + "：" + (res.data.failure.reason || "") + " " + (res.data.failure.next_step || ""));
            return;
          }
          window.location.reload();
        }).catch(function (err) {
          markWorkspaceQueryFailed();
          showBox(actionError, requestFailureMessage(err));
        });
      });
    }

    var daemonError = document.getElementById("daemon-error");
    var daemonStart = document.getElementById("daemon-start");
    if (daemonStart) {
      daemonStart.addEventListener("click", function () {
        showBox(daemonError, "");
        postJSON("/api/multica/daemon/start", {}).then(function (res) {
          if (!res.ok) {
            showBox(daemonError, formatDaemonFailure(res.data, "daemon 启动失败"));
            return;
          }
          window.location.reload();
        }, function (err) {
          showBox(daemonError, executionUncertainMessage(err));
        });
      });
    }
    function daemonConfirmedAction(preparePath, actionPath) {
      return function () {
        var flow = beginConfirmFlow();
        if (!flow) {
          return;
        }
        showBox(daemonError, "");
        postJSON(preparePath, {}).then(function (prep) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          if (!prep.ok) {
            showBox(daemonError, prep.data.error || "无法准备 daemon 操作确认。");
            endConfirmFlow(flow);
            return;
          }
          if (!hasConfirmToken(prep.data)) {
            failUnknownResponse(daemonError, flow, "响应缺少必要字段");
            return;
          }
          var token = prep.data.confirm_token;
          return confirmWithToken({
            title: "确认 daemon 操作",
            lines: [prep.data.impact || ""],
            warning: "默认取消；需要一次性确认令牌才能执行。"
          }, token, daemonError, flow).then(function (choice) {
            if (!confirmFlowActive(flow)) {
              return;
            }
            if (!choice.ok) {
              return cancelToken(token, daemonError, flow).then(function () {
                endConfirmFlow(flow);
              });
            }
            return postJSON(actionPath, { confirm_token: token }).then(function (res) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              if (!res.ok) {
                showBox(daemonError, formatDaemonFailure(res.data, "daemon 操作失败"));
                endConfirmFlow(flow);
                return;
              }
              endConfirmFlow(flow);
              window.location.reload();
            }, function (err) {
              if (!confirmFlowActive(flow)) {
                return;
              }
              showBox(daemonError, executionUncertainMessage(err));
              endConfirmFlow(flow);
            });
          });
        }, function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          showBox(daemonError, confirmRequestErrorMessage(err));
          endConfirmFlow(flow);
        }).catch(function (err) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          handleConfirmFlowError(daemonError, err);
          endConfirmFlow(flow);
        });
      };
    }
    var daemonStopAction = daemonConfirmedAction("/api/multica/daemon/stop/prepare", "/api/multica/daemon/stop");
    var daemonRestartAction = daemonConfirmedAction("/api/multica/daemon/restart/prepare", "/api/multica/daemon/restart");
    var daemonStop = document.getElementById("daemon-stop");
    if (daemonStop) {
      daemonStop.addEventListener("click", function () {
        closeMoreMenu();
        daemonStopAction();
      });
    }
    var daemonRestart = document.getElementById("daemon-restart");
    if (daemonRestart) {
      daemonRestart.addEventListener("click", function () {
        closeMoreMenu();
        daemonRestartAction();
      });
    }
    if (restartEffective) {
      restartEffective.addEventListener("click", daemonRestartAction);
    }
    if (daemonStart) {
      daemonStart.addEventListener("click", function () {
        closeMoreMenu();
      });
    }
    var cleanupRetry = document.getElementById("cleanup-retry");
    if (cleanupRetry) {
      cleanupRetry.addEventListener("click", function () {
        var cleanupError = document.getElementById("cleanup-error");
        showBox(cleanupError, "");
        postJSON("/api/multica/connection/cleanup/retry", {}).then(function (res) {
          if (!res.ok) {
            showBox(cleanupError, res.data.error || "profile 清理未完成，请检查后重试。");
            return;
          }
          window.location.reload();
        }, function (err) {
          showBox(cleanupError, executionUncertainMessage(err));
        });
      });
    }
    if (retryDaemon) {
      retryDaemon.addEventListener("click", function () {
        showBox(actionError, "");
        postJSON("/api/multica/daemon/start", {}).then(function (res) {
          if (!res.ok) {
            showBox(actionError, formatDaemonFailure(res.data, "daemon 启动失败"));
            return;
          }
          window.location.reload();
        }, function (err) {
          showBox(actionError, executionUncertainMessage(err));
        });
      });
    }

    var deviceNameView = document.getElementById("device-name-view");
    var deviceNameEdit = document.getElementById("device-name-edit");
    var deviceNameForm = document.getElementById("device-name-form");
    var deviceNameInput = document.getElementById("device-name-input");
    var deviceNameCancel = document.getElementById("device-name-cancel");
    var deviceNameError = document.getElementById("device-name-error");

    function setElementHidden(el, hidden) {
      if (!el) {
        return;
      }
      el.hidden = !!hidden;
      if (hidden && el.setAttribute) {
        el.setAttribute("hidden", "");
      } else if (!hidden && el.removeAttribute) {
        el.removeAttribute("hidden");
      }
    }

    function closeDeviceNameEdit() {
      setElementHidden(deviceNameForm, true);
      setElementHidden(deviceNameView, false);
      showBox(deviceNameError, "");
      if (deviceNameForm && deviceNameInput) {
        deviceNameInput.value = deviceNameForm.getAttribute("data-current") || "";
      }
      if (deviceNameEdit && deviceNameEdit.focus) {
        deviceNameEdit.focus();
      }
    }

    function openDeviceNameEdit() {
      if (!deviceNameForm || !deviceNameInput) {
        return;
      }
      showBox(deviceNameError, "");
      deviceNameInput.value = deviceNameForm.getAttribute("data-current") || "";
      setElementHidden(deviceNameView, true);
      setElementHidden(deviceNameForm, false);
      if (deviceNameInput.focus) {
        deviceNameInput.focus();
      }
    }

    function submitDeviceNameEdit() {
      if (!deviceNameInput) {
        return;
      }
      var value = deviceNameInput.value;
      showBox(deviceNameError, "");
      if (!value.trim()) {
        showBox(deviceNameError, "请输入设备名称。");
        return;
      }
      var flow = beginConfirmFlow();
      if (!flow) {
        return;
      }
      postJSON("/api/multica/device-name/preview", { name: value }).then(function (res) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        if (!res.ok) {
          showBox(deviceNameError, res.data.error || "无法预览设备名称修改。");
          endConfirmFlow(flow);
          return;
        }
        if (!hasConfirmToken(res.data)) {
          failUnknownResponse(deviceNameError, flow, "响应缺少必要字段");
          return;
        }
        var preview = res.data;
        var token = preview.confirm_token;
        var lines = ["原设备名称：" + (preview.old || "未设置"), "新设备名称：" + (preview.new || value)];
        if (preview.impact && !preview.restart_required) {
          lines.push(preview.impact);
        }
        return confirmWithToken({
          title: "确认修改设备名称",
          lines: lines,
          warning: preview.restart_required ? (preview.impact || "保存后将重启 daemon，正在运行的任务可能中断。") : ""
        }, token, deviceNameError, flow).then(function (choice) {
          if (!confirmFlowActive(flow)) {
            return;
          }
          if (!choice.ok) {
            return cancelToken(token, deviceNameError, flow).then(function () {
              endConfirmFlow(flow);
            });
          }
          return postJSON("/api/multica/device-name/save", { name: value, confirm_token: token }).then(function (done) {
            if (!confirmFlowActive(flow)) {
              return;
            }
            if (!done.ok) {
              showBox(deviceNameError, done.data.error || "设备名称修改失败。");
              endConfirmFlow(flow);
              if (done.data && done.data.saved) {
                window.setTimeout(function () {
                  window.location.reload();
                }, 1200);
              }
              return;
            }
            endConfirmFlow(flow);
            window.location.reload();
          }, function (err) {
            if (!confirmFlowActive(flow)) {
              return;
            }
            showBox(deviceNameError, executionUncertainMessage(err));
            endConfirmFlow(flow);
          });
        });
      }, function (err) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        showBox(deviceNameError, confirmRequestErrorMessage(err));
        endConfirmFlow(flow);
      }).catch(function (err) {
        if (!confirmFlowActive(flow)) {
          return;
        }
        handleConfirmFlowError(deviceNameError, err);
        endConfirmFlow(flow);
      });
    }

    if (deviceNameEdit) {
      deviceNameEdit.addEventListener("click", openDeviceNameEdit);
    }
    if (deviceNameCancel) {
      deviceNameCancel.addEventListener("click", closeDeviceNameEdit);
    }
    if (deviceNameForm) {
      deviceNameForm.addEventListener("submit", function (event) {
        if (event && event.preventDefault) {
          event.preventDefault();
        }
        submitDeviceNameEdit();
      });
    }
    if (deviceNameInput) {
      deviceNameInput.addEventListener("keydown", function (event) {
        if (event && event.key === "Escape") {
          if (event.preventDefault) {
            event.preventDefault();
          }
          closeDeviceNameEdit();
        }
      });
    }

    function closeMoreMenu() {
      if (!moreMenu || !openMore) {
        return;
      }
      moreMenu.hidden = true;
      if (moreMenu.setAttribute) {
        moreMenu.setAttribute("hidden", "");
      }
      openMore.setAttribute("aria-expanded", "false");
    }
    function toggleMoreMenu() {
      if (!moreMenu || !openMore) {
        return;
      }
      var opening = !!moreMenu.hidden;
      if (opening) {
        moreMenu.hidden = false;
        if (moreMenu.removeAttribute) {
          moreMenu.removeAttribute("hidden");
        }
        openMore.setAttribute("aria-expanded", "true");
      } else {
        closeMoreMenu();
      }
    }
    if (openMore && moreMenu) {
      openMore.addEventListener("click", function (event) {
        if (event && event.stopPropagation) {
          event.stopPropagation();
        }
        toggleMoreMenu();
      });
      if (document.addEventListener) {
        document.addEventListener("click", function (event) {
          if (moreMenu.hidden) {
            return;
          }
          var target = event ? event.target : null;
          if (target === openMore || (moreMenu.contains && moreMenu.contains(target))) {
            return;
          }
          closeMoreMenu();
        });
      }
    }
    if (inheritedRestore && openRestore) {
      inheritedRestore.addEventListener("click", function () {
        openRestore.click();
      });
    }
    if (inheritedEdit) {
      inheritedEdit.addEventListener("click", openConnDrawer);
    }

    window.addEventListener("pagehide", function () {
      pageLeaving = true;
      if (confirmRound) {
        finishConfirm(confirmRound, { ok: false, checked: false }, false);
      } else if (confirmDialog && confirmDialogVisible()) {
        closeConfirmDialog();
      }
      confirmFlowBusy = false;
      activeConfirmFlow = 0;
    });
    window.addEventListener("pageshow", function () {
      pageLeaving = false;
      if (confirmRound) {
        finishConfirm(confirmRound, { ok: false, checked: false }, false);
      }
      if (confirmDialog && confirmDialogVisible()) {
        closeConfirmDialog();
      }
    });

    var cliDrawer = document.getElementById("cli-drawer");
    var openCLIManage = document.getElementById("open-cli-manage");
    if (cliDrawer && openCLIManage) {
      var cliState = {
        view: null, phase: "idle", token: "", preview: null, busy: false,
        pollTimer: 0, pollOp: "", changed: false, op: null, pendingError: ""
      };
      function cliEl(id) { return document.getElementById(id); }
      function cliText(id, text) {
        var node = cliEl(id);
        if (node) { node.textContent = text || ""; }
      }
      function cliHidden(id, hidden) {
        var node = cliEl(id);
        if (!node) { return; }
        node.hidden = !!hidden;
        if (hidden && node.setAttribute) { node.setAttribute("hidden", ""); }
        else if (!hidden && node.removeAttribute) { node.removeAttribute("hidden"); }
      }
      function cliError(msg) {
        var node = cliEl("cli-error");
        if (!node) { return; }
        node.textContent = msg || "";
        node.hidden = !msg;
      }
      function cliClearPoll() {
        if (cliState.pollTimer) {
          window.clearTimeout(cliState.pollTimer);
          cliState.pollTimer = 0;
        }
      }
      function cliStopTimer() { cliClearPoll(); }
      function cliNotice(tone, title, body) {
        var box = cliEl("cli-notice");
        if (!box) { return; }
        box.className = "cli-notice " + (tone || "");
        cliText("cli-notice-title", title);
        cliText("cli-notice-body", body);
        box.hidden = false;
      }
      function cliSetButtons(primaryLabel, primaryEnabled, secondaryLabel, restartVisible) {
        var primary = cliEl("cli-primary");
        var secondary = cliEl("cli-secondary");
        var restart = cliEl("cli-restart");
        if (primary) {
          if (primaryLabel) {
            primary.hidden = false;
            primary.textContent = primaryLabel;
            primary.disabled = !primaryEnabled;
          } else {
            primary.hidden = true;
            primary.disabled = true;
          }
        }
        if (secondary) {
          secondary.hidden = !secondaryLabel;
          secondary.textContent = secondaryLabel || "关闭";
        }
        if (restart) {
          restart.hidden = !restartVisible;
          restart.disabled = !restartVisible;
        }
      }
      function cliDaemonText(running, version, known) {
        if (!running) { return "未运行"; }
        if (!known) { return "运行中 · 待核实"; }
        return "运行中 · " + (version || "");
      }
      function cliApplySummary(view) {
        var isContainer = !!view.container;
        var currentText = "—";
        var badgeText = "";
        if (isContainer) {
          currentText = view.current_version || "—";
          badgeText = "由镜像提供";
        } else if (view.current_state === "missing") {
          currentText = "未安装";
        } else if (view.current_state === "verified") {
          currentText = view.current_version || "—";
          badgeText = "已验证";
        } else if (view.current_state === "unverified") {
          currentText = view.current_version || "—";
          badgeText = "未验证";
        } else if (view.current_version) {
          currentText = view.current_version;
          badgeText = "待核实";
        } else {
          currentText = "待核实";
        }
        cliText("cli-current-version", currentText);
        cliText("cli-current-badge", badgeText);
        var daemonDot = cliEl("cli-daemon-dot");
        if (daemonDot) { daemonDot.className = "dot " + (view.daemon_running ? "ok" : "warn"); }
        cliText("cli-daemon-version", cliDaemonText(!!view.daemon_running, view.daemon_version, !!view.daemon_version_known));
        cliText("cli-effective-path", isContainer ? (view.effective_path || "—") : (view.effective_path || (view.current_state === "missing" ? "未找到" : "—")));
        cliText("cli-source-label", view.source_label || "—");
        cliText("cli-install-path", view.install_path || "—");
        cliText("cli-management-label", view.management_label || "—");
        var installRow = cliEl("cli-install-path");
        if (installRow && installRow.parentElement) { installRow.parentElement.hidden = isContainer; }
        var manageRow = cliEl("cli-management-label");
        if (manageRow && manageRow.parentElement) { manageRow.parentElement.hidden = !isContainer; }
        cliText("cli-recommended-heading", isContainer ? "部署方式" : "推荐版本");
        cliHidden("cli-version-row", isContainer);
        cliHidden("cli-version-note", isContainer);
        cliText("cli-recommended-version", view.recommended || "—");
        cliText("cli-action-label", view.action_label || "");
        return isContainer;
      }
      function cliViewNeedsRestart(view) {
        if (!view || !view.daemon_running) { return false; }
        if (typeof view.daemon_needs_restart === "boolean") { return view.daemon_needs_restart; }
        if (!view.current_version) { return false; }
        return !view.daemon_version_known || view.daemon_version !== view.current_version;
      }
      function cliPendingRestartBody(view) {
        var installed = "v" + (view.current_version || "—");
        var known = !!view.daemon_version_known && !!view.daemon_version;
        var running = known ? "v" + view.daemon_version : "原版本";
        if (view.daemon_owned) {
          if (known) {
            return "已安装 CLI 为 " + installed + "，后台服务仍运行 " + running + "。请在任务结束后重启，以免中断正在运行的任务。";
          }
          return "已安装 CLI 为 " + installed + "，后台服务版本待核实。请在任务结束后重启，使新版本生效。";
        }
        if (known) {
          return "已安装 CLI 为 " + installed + "，外部服务仍运行 " + running + "；请由原入口重启，管理台不会停止或接管它。";
        }
        return "已安装 CLI 为 " + installed + "，外部服务版本待核实；请由原入口重启，管理台不会停止或接管它。";
      }
      function cliRenderView(view) {
        cliState.view = view;
        cliState.phase = "idle";
        cliState.token = "";
        cliState.preview = null;
        cliHidden("cli-confirm", true);
        cliHidden("cli-progress", true);
        cliHidden("cli-result", true);
        cliHidden("cli-restart", true);
        var isContainer = cliApplySummary(view);
        if (isContainer) {
          cliNotice("info", "容器部署 · CLI 由镜像提供", "请在宿主机准备离线材料，然后重建镜像与容器。");
          cliSetButtons("", false, "关闭", false);
          return;
        }
        var needsRestart = cliViewNeedsRestart(view);
        var code = view.disabled_code || "";
        if (needsRestart) {
          cliNotice("warn", "后台服务待重启生效", cliPendingRestartBody(view));
        } else if (code === "lock" || code === "readonly" || code === "recovery" || code === "busy") {
          cliNotice("warn", "当前只读 · 操作占用", view.disabled_reason || "请等待其他操作结束，再重新检测。");
        } else if (code === "path_conflict") {
          cliNotice("warn", "当前调用路径与安装位置不一致", "请检查 MULTICA_CLI_PATH 或 PATH 优先级。调整后重新检测，外部文件不会被覆盖。");
        } else if (code === "probe_failed") {
          cliNotice("warn", "无法确认当前版本", view.disabled_reason || "请核查文件与执行权限后重新检测。");
        } else if (view.current_state === "missing") {
          var missingBody = view.source === "offline"
            ? "将使用已配置的离线安装包，校验失败时不会联网。安装不需要 PAT，也不会自动登录。"
            : "将从 GitHub Releases 下载并校验安装包。安装不需要 PAT，也不会自动登录。";
          cliNotice("info", "尚未安装 Multica CLI", missingBody);
        } else if (view.action === "upgrade") {
          var upgradeBody = "下一步可查看备份方式和对后台服务的影响。确认升级后才会写入文件。";
          if (view.current_unverified) { upgradeBody = "当前版本未验证，升级后将切换到已验证版本。" + upgradeBody; }
          cliNotice("info", "有可用的已验证版本", upgradeBody);
        } else if (code === "up_to_date") {
          cliNotice("ok", "当前版本已通过验证", "无需升级。可通过「重新检测」核对本机版本。");
        } else if (code === "no_downgrade") {
          cliNotice("warn", "当前版本高于已验证清单", "不自动降级。待兼容清单更新后，选择「重新检测」。");
        } else {
          cliNotice("warn", "暂不可执行", view.disabled_reason || "请重新检测本机状态。");
        }
        if (view.operation_id) {
          cliHidden("cli-notice", true);
          cliLoadOperation(view.operation_id);
          return;
        }
        var restartVisible = needsRestart && !!view.daemon_owned;
        if (view.allowed && (view.action === "install" || view.action === "upgrade")) {
          var primaryLabel = view.action === "install"
            ? "安装 v" + view.recommended
            : "升级至 v" + view.recommended;
          cliSetButtons(primaryLabel, true, "取消", restartVisible);
        } else {
          cliSetButtons("", false, "关闭", restartVisible);
        }
      }
      function cliLoadVersions(keepError) {
        if (!keepError) {
          cliState.pendingError = "";
          cliError("");
        }
        cliClearPoll();
        getJSON("/api/multica/cli/versions", 30000).then(function (res) {
          if (!res.ok) {
            cliError((res.data && res.data.error) || "无法读取 CLI 状态，请稍后重试。");
            return;
          }
          cliRenderView(res.data || {});
          if (keepError && cliState.pendingError) {
            cliError(cliState.pendingError);
            cliState.pendingError = "";
          }
        }, function () {
          cliError("无法连接管理服务，请重试。");
        });
      }
      function cliRefreshSummaryAfterOperation() {
        getJSON("/api/multica/cli/versions", 30000).then(function (res) {
          if (!res.ok) { return; }
          var view = res.data || {};
          cliApplySummary(view);
          cliState.view = view;
        }, function () {});
      }
      function cliImpactList(impacts) {
        var list = cliEl("cli-impacts");
        if (!list) { return; }
        list.textContent = "";
        (impacts || []).forEach(function (text) {
          var li = document.createElement("li");
          li.textContent = text;
          list.appendChild(li);
        });
      }
      function cliRenderConfirm(preview, token) {
        cliState.phase = "confirm";
        cliState.preview = preview;
        cliState.token = token || "";
        cliClearPoll();
        cliError("");
        cliHidden("cli-notice", true);
        cliHidden("cli-progress", true);
        cliHidden("cli-result", true);
        cliHidden("cli-restart", true);
        cliHidden("cli-confirm", false);
        var install = preview.action === "install";
        cliText("cli-confirm-title", install ? "确认安装 Multica CLI" : "确认升级 Multica CLI");
        cliText("cli-confirm-current", preview.current_version || "未安装");
        cliText("cli-confirm-daemon", cliDaemonText(!!preview.daemon_running, preview.daemon_version, !!preview.daemon_version_known));
        cliText("cli-confirm-effective", preview.effective_path || "未找到");
        cliText("cli-confirm-source", preview.source_label || "—");
        cliText("cli-confirm-install", preview.install_path || "—");
        cliText("cli-confirm-from", preview.current_version || "未安装");
        cliText("cli-confirm-to", preview.version || "—");
        cliText("cli-impact-heading", install ? "安装影响" : "升级影响");
        cliImpactList(preview.impacts);
        var warn = cliEl("cli-confirm-warning");
        if (warn) {
          warn.textContent = preview.warning || "";
          warn.hidden = !preview.warning;
          warn.className = "cli-warn" + (install ? " info" : "");
        }
        var consentWrap = cliEl("cli-consent-wrap");
        var consent = cliEl("cli-consent");
        if (consentWrap && consent) {
          consentWrap.hidden = !preview.backup_required;
          consent.checked = !!preview.backup_consent;
          consent.disabled = false;
        }
        var canConfirm = !!token && (!preview.backup_required || !!preview.backup_consent);
        cliSetButtons(install ? "确认安装至 v" + preview.version : "确认升级至 v" + preview.version, canConfirm, "返回", false);
      }
      function cliStartPrepare(consent) {
        if (cliState.busy || !cliState.view) { return; }
        cliState.busy = true;
        cliError("");
        var primary = cliEl("cli-primary");
        if (primary) { primary.disabled = true; }
        var action = cliState.view.action;
        var version = cliState.view.recommended;
        postJSON("/api/multica/cli/prepare", {
          action: action,
          version: version,
          backup_consent: !!consent
        }, 60000).then(function (res) {
          cliState.busy = false;
          if (!res.ok) {
            var prepareMsg = (res.data && res.data.error) || "无法准备版本变更，请重新检测。";
            cliState.pendingError = prepareMsg;
            cliError(prepareMsg);
            if (res.status === 409) {
              cliLoadVersions(true);
            } else if (cliState.view) {
              cliRenderView(cliState.view);
              cliError(prepareMsg);
            }
            return;
          }
          var preview = res.data.preview || {};
          var token = res.data.confirm_token || "";
          cliRenderConfirm(preview, token);
          if (preview.backup_required && !preview.backup_consent) {
            cliSetButtons(preview.action === "install" ? "确认安装至 v" + preview.version : "确认升级至 v" + preview.version, false, "返回", false);
          }
        }, function (err) {
          cliState.busy = false;
          var prepareMsg = err && err.requestTimedOut ? "准备变更超时，请重新检测后再试。" : "无法连接管理服务，请重试。";
          cliError(prepareMsg);
          if (cliState.view) { cliRenderView(cliState.view); }
          cliError(prepareMsg);
        });
      }
      function cliSubmitInstall() {
        if (cliState.busy || !cliState.token) { return; }
        cliState.busy = true;
        cliError("");
        var primary = cliEl("cli-primary");
        if (primary) { primary.disabled = true; }
        var token = cliState.token;
        var preview = cliState.preview || {};
        postJSON("/api/multica/cli/install", { confirm_token: token }, 30000).then(function (res) {
          cliState.busy = false;
          if (res.ok && res.data && res.data.operation_id) {
            cliState.token = "";
            cliRenderOperation(res.data.operation || { id: res.data.operation_id, status: "running", steps: [] }, preview);
            cliPollOperation(res.data.operation_id, preview);
            return;
          }
          cliState.token = "";
          var submitMsg = (res.data && res.data.error) || "提交失败，请重新检测后重试。";
          cliState.pendingError = submitMsg;
          cliError(submitMsg);
          if (cliState.view) {
            cliRenderView(cliState.view);
            cliError(submitMsg);
          }
          cliLoadVersions(true);
        }, function () {
          cliState.busy = false;
          cliState.token = "";
          var submitMsg = "无法确认操作结果；操作可能已执行。正在重新检测状态，请勿重复提交。";
          cliState.pendingError = submitMsg;
          cliError(submitMsg);
          cliLoadVersions(true);
        });
      }
      function cliStepStateLabel(status) {
        switch (status) {
          case "running": return "进行中";
          case "success": return "已完成";
          case "failed": return "失败";
          case "skipped": return "未执行";
          default: return "等待";
        }
      }
      function cliRenderResult(op, preview) {
        var res = op.cli || {};
        var ok = op.status === "success" && res.ok !== false;
        var box = cliEl("cli-result-box");
        if (box) { box.className = "cli-notice " + (ok ? "ok" : "err"); }
        var action = res.action || (preview && preview.action) || "";
        if (ok) {
          cliText("cli-result-title", action === "install" ? "CLI 已安装至 v" + (res.version || "") : "CLI 已升级至 v" + (res.version || ""));
          var body = "已核对实际调用路径，版本验证通过。";
          if (res.backup) { body += " 原文件已备份。"; }
          cliText("cli-result-body", body);
        } else {
          cliText("cli-result-title", res.recovery_required ? "恢复未完成，已阻止写入" : (res.rolled_back && res.rollback_ok ? "升级失败 · 已恢复原版本" : "升级失败"));
          var detail = res.error || op.message || "操作未完成，请重新检测后再试。";
          if (res.backup) { detail += " 备份位置：" + res.backup; }
          if (res.recovery_required) { detail += " 请按备份位置人工恢复文件，然后重启管理服务。"; }
          cliText("cli-result-body", detail);
        }
        var daemonBox = cliEl("cli-result-daemon");
        var daemonTitle = "";
        var daemonBody = "";
        var daemonTone = "warn";
        if (ok) {
          if (res.daemon_running && res.daemon_needs_restart) {
            daemonTitle = "后台服务待重启生效";
            if (res.daemon_owned) {
              daemonBody = "服务仍在运行原版本。重启可能中断任务，请在任务结束后重启。";
            } else {
              daemonBody = "外部服务未自动重启；请由原入口重启，管理台不会停止或接管它。";
            }
          } else if (!res.daemon_running) {
            daemonTone = "info";
            daemonTitle = "后台服务保持停止";
            daemonBody = "验证通过后，可按原流程登录并启动服务。";
          }
        }
        if (daemonBox) {
          if (daemonTitle) {
            daemonBox.className = "cli-notice " + daemonTone;
            cliText("cli-result-daemon-title", daemonTitle);
            cliText("cli-result-daemon-body", daemonBody);
            daemonBox.hidden = false;
          } else {
            daemonBox.hidden = true;
          }
        }
        var showRestart = ok && res.daemon_running && res.daemon_needs_restart && res.daemon_owned;
        cliSetButtons("重新检测", true, ok ? "稍后" : "关闭", showRestart);
      }
      function cliRenderOperation(op, preview) {
        cliState.op = op;
        cliState.phase = "progress";
        cliClearPoll();
        cliError("");
        cliHidden("cli-notice", true);
        cliHidden("cli-confirm", true);
        cliHidden("cli-result", true);
        cliHidden("cli-progress", false);
        var cli = op.cli || {};
        var from = cli.previous_version || (preview && preview.current_version) || "";
        var to = cli.version || (preview && preview.version) || "";
        if (from || to) {
          cliText("cli-progress-range", (from || "未安装") + " → " + (to || "—"));
        } else {
          cliText("cli-progress-range", "");
        }
        var steps = op.steps || [];
        var keys = ["prepare", "verify", "switch", "verify_effective"];
        var list = cliEl("cli-steps");
        if (list) {
          var items = list.querySelectorAll("li");
          for (var i = 0; i < items.length; i++) {
            var key = keys[i];
            var item = items[i];
            var step = null;
            for (var j = 0; j < steps.length; j++) {
              if (steps[j] && steps[j].step === i + 1) { step = steps[j]; break; }
            }
            var status = step ? step.status : "pending";
            item.className = status === "running" ? "is-running" : (status === "success" ? "is-success" : (status === "failed" ? "is-failed" : ""));
            var stateNode = item.querySelector(".cli-step-state");
            if (stateNode) { stateNode.textContent = cliStepStateLabel(status); }
            var detailNode = item.querySelector(".cli-step-detail");
            if (detailNode) {
              var text = step && step.detail ? step.detail : "";
              if (step && step.failure && step.failure.next_step && status === "failed") {
                text = text + " " + step.failure.next_step;
              }
              detailNode.textContent = text;
            }
          }
        }
        cliText("cli-progress-detail", op.message || "");
        var terminal = op.status === "success" || op.status === "failed" || op.status === "conflict";
        if (!terminal) {
          cliSetButtons("", false, "关闭", false);
          return;
        }
        cliHidden("cli-progress", true);
        cliHidden("cli-result", false);
        cliRenderResult(op, preview);
        if (op.status === "success") {
          cliState.changed = true;
          cliRefreshSummaryAfterOperation();
        }
      }
      function cliPollOperation(opId, preview) {
        cliClearPoll();
        var attempts = 0;
        function tick() {
          attempts++;
          getJSON("/api/multica/operations/" + encodeURIComponent(opId), 15000).then(function (res) {
            if (!cliDrawer.open) { return; }
            if (res.status === 404) {
              cliError("操作记录已失效，请重新检测。");
              return;
            }
            if (!res.ok) {
              if (attempts < 120) { cliState.pollTimer = window.setTimeout(tick, 1000); }
              else { cliError("无法获取操作结果，请稍后重新检测。"); }
              return;
            }
            var op = res.data || {};
            cliRenderOperation(op, preview);
            if (op.status === "running" && attempts < 1200) {
              cliState.pollTimer = window.setTimeout(tick, 500);
            }
          }, function () {
            if (!cliDrawer.open) { return; }
            if (attempts < 120) { cliState.pollTimer = window.setTimeout(tick, 1000); }
            else { cliError("连接错误：无法获取操作结果，请稍后重新检测。"); }
          });
        }
        tick();
      }
      function cliLoadOperation(opId) {
        cliState.phase = "progress";
        cliHidden("cli-notice", true);
        cliHidden("cli-confirm", true);
        cliHidden("cli-result", true);
        cliHidden("cli-progress", false);
        cliSetButtons("", false, "关闭", false);
        getJSON("/api/multica/operations/" + encodeURIComponent(opId), 15000).then(function (res) {
          if (res.status === 404) {
            cliError("操作记录已失效，请重新检测。");
            cliLoadVersions();
            return;
          }
          if (!res.ok) {
            cliError("无法获取操作结果，请稍后重新检测。");
            return;
          }
          var op = res.data || {};
          cliRenderOperation(op, null);
          if (op.status === "running") {
            cliPollOperation(opId, null);
          }
        }, function () {
          cliError("无法连接管理服务，请重试。");
        });
      }
      function cliCloseDrawer() {
        cliClearPoll();
        if (typeof cliDrawer.close === "function") {
          if (cliDrawer.open) { cliDrawer.close(); }
        }
      }
      function cliOnDrawerClosed() {
        cliClearPoll();
        var stillRunning = cliState.op && cliState.op.status === "running";
        if (cliState.changed && !stillRunning) {
          cliState.changed = false;
          window.location.reload();
        }
      }
      openCLIManage.addEventListener("click", function () {
        cliState.view = null;
        cliState.phase = "idle";
        cliState.token = "";
        cliState.preview = null;
        cliState.changed = false;
        cliState.pendingError = "";
        cliError("");
        if (typeof cliDrawer.showModal === "function") {
          if (!cliDrawer.open) { cliDrawer.showModal(); }
        }
        cliLoadVersions();
      });
      var cliCloseBtn = cliEl("cli-drawer-close");
      if (cliCloseBtn) { cliCloseBtn.addEventListener("click", cliCloseDrawer); }
      var cliRecheck = cliEl("cli-recheck");
      if (cliRecheck) {
        cliRecheck.addEventListener("click", function () {
          if (cliState.phase === "progress" && cliState.op && cliState.op.status === "running") {
            cliError("操作仍在进行，请稍候查看进度。");
            return;
          }
          cliError("");
          cliLoadVersions();
        });
      }
      var cliSecondary = cliEl("cli-secondary");
      if (cliSecondary) {
        cliSecondary.addEventListener("click", function () {
          if (cliState.phase === "confirm") {
            cliState.token = "";
            cliError("");
            cliLoadVersions();
            return;
          }
          cliCloseDrawer();
        });
      }
      var cliPrimary = cliEl("cli-primary");
      if (cliPrimary) {
        cliPrimary.addEventListener("click", function () {
          if (cliState.busy) { return; }
          if (cliState.phase === "confirm") {
            cliSubmitInstall();
          } else if (cliState.phase === "idle" && cliState.view) {
            cliStartPrepare(false);
          } else {
            cliError("");
            cliLoadVersions();
          }
        });
      }
      var cliConsent = cliEl("cli-consent");
      if (cliConsent) {
        cliConsent.addEventListener("change", function () {
          if (cliState.busy) { return; }
          if (cliConsent.checked) {
            cliStartPrepare(true);
          } else {
            cliState.token = "";
            var primary = cliEl("cli-primary");
            if (primary) { primary.disabled = true; }
          }
        });
      }
      var cliRestart = cliEl("cli-restart");
      if (cliRestart) {
        cliRestart.addEventListener("click", function () {
          cliState.changed = false;
          cliCloseDrawer();
          if (typeof daemonRestartAction === "function") {
            daemonRestartAction();
          }
        });
      }
      if (cliDrawer.addEventListener) {
        cliDrawer.addEventListener("close", cliOnDrawerClosed);
      }
    }

    // Leaving with unsaved edits uses the same save/discard prompt.
    window.addEventListener("beforeunload", function (event) {
      if (dirty) {
        event.preventDefault();
        event.returnValue = "";
      }
    });
  }


  function startupPollNow() {
    if (window && window.Date && typeof window.Date.now === "function") {
      return window.Date.now();
    }
    if (typeof Date !== "undefined" && typeof Date.now === "function") {
      return Date.now();
    }
    return 0;
  }

  var startupPollMaxAttempts = 150;
  var startupPollMaxDurationMs = 300000;
  var startupPollMaxConsecutiveFailures = 3;

  function startupPollFetch() {
    var timeoutMs = 10000;
    return new Promise(function (resolve, reject) {
      if (typeof fetch !== "function") {
        reject(new Error("fetch unavailable"));
        return;
      }
      var AbortCtor = (window && window.AbortController) || (typeof AbortController !== "undefined" ? AbortController : null);
      var controller = AbortCtor ? new AbortCtor() : null;
      var settled = false;
      var timer = window.setTimeout(function () {
        if (settled) {
          return;
        }
        settled = true;
        var timeoutError = new Error("startup poll timed out");
        timeoutError.startupPollTimedOut = true;
        if (controller) {
          try {
            controller.abort();
          } catch (e) {}
        }
        reject(timeoutError);
      }, timeoutMs);
      function finish(callback) {
        if (settled) {
          return;
        }
        settled = true;
        window.clearTimeout(timer);
        callback();
      }
      var options = {
        method: "GET",
        credentials: "same-origin",
        headers: { "Accept": "application/json" }
      };
      if (controller) {
        options.signal = controller.signal;
      }
      fetch("/api/magpie/startup-render", options).then(function (response) {
        if (settled) {
          return;
        }
        if (response && response.status === 401) {
          finish(function () {
            resolve({ status: 401, ok: false, data: null });
          });
          return;
        }
        if (!response || !response.ok) {
          finish(function () {
            resolve({ status: response ? response.status : 0, ok: false, data: null });
          });
          return;
        }
        response.json().then(function (data) {
          finish(function () {
            resolve({ status: response.status, ok: true, data: data || {} });
          });
        }, function () {
          finish(function () {
            reject(new Error("response body unreadable"));
          });
        });
      }, function (err) {
        finish(function () {
          reject(err || new Error("request failed"));
        });
      });
    });
  }

  function initOverviewMagpie() {
    var card = document.getElementById("magpie-card");
    if (!card) {
      return;
    }
    var csrfMeta = document.querySelector('meta[name="csrf-token"]');
    var csrf = csrfMeta ? csrfMeta.getAttribute("content") : "";
    var pending = false;
    var redirecting = false;
    var pollTimer = null;
    var pollGeneration = 0;

    function startupBox() {
      return document.getElementById("overview-magpie-startup");
    }

    function startupStatus(data) {
      if (data && data.startup_render && data.startup_render.status) {
        return data.startup_render.status;
      }
      if (data && data.view && data.view.startup_render && data.view.startup_render.status) {
        return data.view.startup_render.status;
      }
      return "";
    }

    function applyCardData(data) {
      if (!data) {
        return;
      }
      if (typeof data.card_html === "string" && data.card_html) {
        card.innerHTML = data.card_html;
      }
      if (data.view && data.view.status && data.view.status.state) {
        card.setAttribute("data-magpie-state", data.view.status.state);
      }
    }

    function stopStartupPolling() {
      pollGeneration += 1;
      if (pollTimer) {
        window.clearTimeout(pollTimer);
        pollTimer = null;
      }
    }

    function showStartupPollNotice(message, authExpired) {
      var box = startupBox();
      if (!box) {
        return;
      }
      box.textContent = "";
      if (authExpired) {
        box.setAttribute("data-overview-magpie-startup", "failed");
      }
      var wrap = document.createElement("div");
      wrap.className = authExpired ? "error" : "warn";
      wrap.setAttribute("role", authExpired ? "alert" : "status");
      var line = document.createElement("p");
      line.textContent = message;
      wrap.appendChild(line);
      box.appendChild(wrap);
    }

    function startStartupPolling() {
      stopStartupPolling();
      var generation = pollGeneration;
      var attempts = 0;
      var consecutiveFailures = 0;
      var startedAt = startupPollNow();
      function currentStatus() {
        var status = startupBox() ? startupBox().getAttribute("data-overview-magpie-startup") : "";
        return status || "";
      }
      function limitReached() {
        return attempts >= startupPollMaxAttempts || startupPollNow() - startedAt >= startupPollMaxDurationMs;
      }
      function showCapNotice() {
        stopStartupPolling();
        showStartupPollNotice("仍在配置中，页面已停止自动刷新，请稍后刷新页面。", false);
      }
      function schedule() {
        if (generation !== pollGeneration) {
          return;
        }
        if (limitReached()) {
          showCapNotice();
          return;
        }
        pollTimer = window.setTimeout(tick, 2000);
      }
      function pollFailed() {
        if (generation !== pollGeneration) {
          return;
        }
        consecutiveFailures += 1;
        if (consecutiveFailures >= startupPollMaxConsecutiveFailures) {
          stopStartupPolling();
          showLocalFailure("无法连接管理服务，请重试。", true);
          return;
        }
        schedule();
      }
      function tick() {
        pollTimer = null;
        if (generation !== pollGeneration) {
          return;
        }
        if (attempts >= startupPollMaxAttempts || startupPollNow() - startedAt > startupPollMaxDurationMs) {
          showCapNotice();
          return;
        }
        attempts += 1;
        startupPollFetch().then(function (result) {
          if (generation !== pollGeneration) {
            return;
          }
          if (!result || result.status === 401) {
            stopStartupPolling();
            showStartupPollNotice("登录已失效，已停止自动刷新；请重新登录后查看结果。", true);
            return;
          }
          if (!result.ok) {
            pollFailed();
            return;
          }
          consecutiveFailures = 0;
          var data = result.data || {};
          applyCardData(data);
          var status = startupStatus(data) || currentStatus();
          if (status && status !== "running") {
            return;
          }
          schedule();
        }).catch(function () {
          pollFailed();
        });
      }
      schedule();
    }

    function showLocalFailure(message, retryable) {
      var box = startupBox();
      if (!box) {
        return;
      }
      box.textContent = "";
      box.setAttribute("data-overview-magpie-startup", "failed");
      var wrap = document.createElement("div");
      wrap.className = "error";
      wrap.setAttribute("role", "alert");
      var line = document.createElement("p");
      line.textContent = message || "启动自动配置失败，请重试。";
      wrap.appendChild(line);
      if (retryable) {
        var retry = document.createElement("button");
        retry.type = "button";
        retry.className = "btn sm";
        retry.textContent = "重试";
        retry.setAttribute("data-overview-magpie-retry", "startup");
        wrap.appendChild(retry);
      }
      box.appendChild(wrap);
    }

    function runRetry() {
      if (pending) {
        return;
      }
      pending = true;
      stopStartupPolling();
      var timedOut = false;
      var box = startupBox();
      if (box) {
        box.setAttribute("data-overview-magpie-startup", "running");
        box.textContent = "";
        var progress = document.createElement("p");
        progress.className = "muted";
        progress.textContent = "正在重试启动自动配置…";
        box.appendChild(progress);
      }
      if (typeof fetch !== "function") {
        showLocalFailure("无法连接管理服务，请重试。", true);
        pending = false;
        return;
      }
      var controller = window.AbortController ? new window.AbortController() : null;
      var timer = window.setTimeout(function () {
        if (timedOut) {
          return;
        }
        timedOut = true;
        if (controller) {
          try {
            controller.abort();
          } catch (e) {}
        }
        pending = false;
        startStartupPolling();
      }, 20000);
      var options = {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "Content-Type": "application/json",
          "X-CSRF-Token": csrf
        },
        body: "{}"
      };
      if (controller) {
        options.signal = controller.signal;
      }
      fetch("/api/magpie/startup-render/retry", options).then(function (response) {
        if (timedOut) {
          return null;
        }
        if (response.status === 401) {
          if (!redirecting) {
            redirecting = true;
            window.location.assign("/");
          }
          return null;
        }
        if (!response.ok) {
          return response.json().then(function (data) {
            return { failed: true, status: response.status, data: data || {} };
          }, function () {
            return { failed: true, status: response.status, data: {} };
          });
        }
        return response.json().then(function (data) {
          return { failed: false, data: data || {} };
        }, function () {
          return { failed: true, data: { error: "响应无法读取，请重试。" } };
        });
      }).then(function (result) {
        window.clearTimeout(timer);
        if (timedOut || !result) {
          return;
        }
        if (result.failed) {
          if (result.status === 409 && result.data && result.data.error === "另一个操作正在进行，请稍后重试。") {
            if (box) {
              box.setAttribute("data-overview-magpie-startup", "running");
            }
            startStartupPolling();
            return;
          }
          showLocalFailure(result.data.error || "启动自动配置重试失败，请重试。", true);
          return;
        }
        if (typeof result.data.card_html === "string" && result.data.card_html) {
          applyCardData(result.data);
          var status = startupStatus(result.data);
          if (status === "running") {
            startStartupPolling();
          }
          return;
        }
        showLocalFailure("启动自动配置重试失败，请重试。", true);
      }).catch(function () {
        window.clearTimeout(timer);
        if (timedOut) {
          return;
        }
        showLocalFailure("无法连接管理服务，请重试。", true);
      }).then(function () {
        pending = false;
      });
    }

    card.addEventListener("click", function (event) {
      var target = event.target;
      while (target && target !== card) {
        if (target.getAttribute && target.getAttribute("data-overview-magpie-retry") === "startup") {
          runRetry();
          return;
        }
        target = target.parentNode;
      }
    });
    window.addEventListener("pagehide", function () {
      stopStartupPolling();
    });
    window.addEventListener("pageshow", function (event) {
      if (!event || !event.persisted) {
        return;
      }
      var box = startupBox();
      if (box && box.getAttribute("data-overview-magpie-startup") === "running") {
        startStartupPolling();
      }
    });
    var initialBox = startupBox();
    if (initialBox && initialBox.getAttribute("data-overview-magpie-startup") === "running") {
      startStartupPolling();
    }
  }

  function initMagpie() {
    var page = document.getElementById("magpie-page");
    if (!page) {
      return;
    }
    var csrfMeta = document.querySelector('meta[name="csrf-token"]');
    var csrf = csrfMeta ? csrfMeta.getAttribute("content") : "";
    var form = document.getElementById("magpie-connection-form");
    var targetInput = document.getElementById("magpie-target");
    var keyInput = document.getElementById("magpie-key");
    var normalizedTarget = document.getElementById("magpie-normalized-target");
    var previewBox = document.getElementById("magpie-preview");
    var connectionError = document.getElementById("magpie-connection-error");
    var actionError = document.getElementById("magpie-action-error");
    var queryButton = document.getElementById("magpie-query-button");
    var keyState = document.getElementById("magpie-key-state");
    var keySource = document.getElementById("magpie-key-source");
    var keySourceBadge = document.getElementById("magpie-key-source-badge");
    var queryResult = document.getElementById("magpie-query-result");
    var modelsResult = document.getElementById("magpie-models-result");
    var mcpDirectory = document.getElementById("magpie-mcp-directory");
    var mcpHub = document.getElementById("magpie-mcp-hub");
    var mcpQueryTime = document.getElementById("magpie-mcp-query-time");
    var mcpFootnote = document.getElementById("magpie-mcp-footnote");
    var mcpDirectoryPending = false;
    var mcpHubPending = false;
    var mcpRequestEpoch = 0;
    var statusBody = document.getElementById("magpie-status-body");
    var drawer = document.getElementById("magpie-edit-drawer");
    var shell = typeof document.querySelector === "function" ? document.querySelector(".shell") : null;
    var scrim = document.getElementById("magpie-edit-scrim");
    var openEditButton = document.getElementById("open-magpie-edit");
    var closeEditButton = document.getElementById("magpie-edit-close");
    var cancelEditButton = document.getElementById("magpie-edit-cancel");
    var unsavedDialog = document.getElementById("unsaved-dialog");
    var unsavedContinue = document.getElementById("unsaved-continue");
    var unsavedDiscard = document.getElementById("unsaved-discard");
    var searchInput = document.getElementById("magpie-model-search");
    var searchEmpty = document.getElementById("magpie-model-search-empty");
    var titleLine = document.getElementById("magpie-title-line");
    var statusTitleSource = document.getElementById("magpie-status-title-src");
    var gatewayVersion = document.getElementById("magpie-gateway-version");
    var clearButton = document.getElementById("magpie-clear");
    var restoreButton = document.getElementById("magpie-restore");
    var confirmDialog = document.getElementById("magpie-confirm-dialog");
    var confirmBody = document.getElementById("magpie-confirm-body");
    var confirmCancel = document.getElementById("magpie-confirm-cancel");
    var confirmOk = document.getElementById("magpie-confirm-ok");
    var confirmResolve = null;
    var queryPending = false;
    var modelsPending = false;
    var refreshPending = false;
    var savePending = false;
    var actionPending = false;
    var startupPending = false;
    var startupPollTimer = null;
    var startupPollGeneration = 0;
    var redirecting = false;
    var dirty = false;
    var drawerEpoch = 0;
    var initialTarget = targetInput ? targetInput.value : "";
    var initialNormalized = normalizedTarget ? normalizedTarget.textContent : "";
    var initialPageTarget = page.getAttribute("data-target");
    if (initialPageTarget === null || typeof initialPageTarget === "undefined") {
      initialPageTarget = initialNormalized;
    }

    function setDirty(value) {
      dirty = !!value;
      if (form) {
        form.setAttribute("data-dirty", dirty ? "true" : "false");
      }
    }

    function showBox(element, message) {
      if (!element) {
        return;
      }
      element.textContent = message || "";
      element.hidden = !message;
    }

    function responseUnreadableError() {
      var err = new Error("response body unreadable");
      err.responseUnreadable = true;
      return err;
    }

    function requestJSON(path, body, timeoutMs) {
      var limit = typeof timeoutMs === "number" ? timeoutMs : 15000;
      return new Promise(function (resolve, reject) {
        var settled = false;
        var AbortCtor = (window && window.AbortController) || (typeof AbortController !== "undefined" ? AbortController : null);
        var controller = AbortCtor ? new AbortCtor() : null;
        var timer = window.setTimeout(function () {
          if (settled) {
            return;
          }
          settled = true;
          var timeoutError = new Error("request timed out");
          timeoutError.requestTimedOut = true;
          reject(timeoutError);
          if (controller) {
            try {
              controller.abort();
            } catch (e) {}
          }
        }, limit);
        function finishResolve(result) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          resolve(result);
        }
        function finishReject(err) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          reject(err || new Error("request failed"));
        }
        var options = {
          method: "POST",
          credentials: "same-origin",
          headers: {
            "Accept": "application/json",
            "Content-Type": "application/json",
            "X-CSRF-Token": csrf
          },
          body: JSON.stringify(body || {})
        };
        if (controller) {
          options.signal = controller.signal;
        }
        fetch(path, options).then(function (response) {
          if (response.status === 401) {
            if (!redirecting) {
              redirecting = true;
              window.location.assign("/");
            }
            finishResolve({ status: 401, ok: false, redirect: true, data: null });
            return null;
          }
          return response.json().then(function (data) {
            finishResolve({ status: response.status, ok: response.ok, data: data || {} });
          }, function () {
            throw responseUnreadableError();
          });
        }).catch(function (err) {
          finishReject(err);
        });
      });
    }

    function askConfirm(message) {
      if (!confirmDialog || !confirmBody || confirmResolve) {
        return Promise.resolve(false);
      }
      confirmBody.textContent = "";
      var line = document.createElement("p");
      line.textContent = message || "";
      confirmBody.appendChild(line);
      return new Promise(function (resolve) {
        confirmResolve = resolve;
        try {
          if (confirmDialog.showModal) {
            confirmDialog.showModal();
          } else {
            confirmDialog.setAttribute("open", "");
          }
          if (confirmCancel && confirmCancel.focus) {
            confirmCancel.focus();
          }
        } catch (e) {
          confirmResolve = null;
          if (confirmDialog.open && confirmDialog.close) {
            try {
              confirmDialog.close();
            } catch (closeErr) {}
          }
          resolve(false);
        }
      });
    }

    function closeConfirm(ok) {
      var resolve = confirmResolve;
      confirmResolve = null;
      if (confirmDialog) {
        if (confirmDialog.open && confirmDialog.close) {
          try {
            confirmDialog.close();
          } catch (e) {}
        } else if (confirmDialog.removeAttribute) {
          confirmDialog.removeAttribute("open");
        }
      }
      if (resolve) {
        resolve(!!ok);
      }
    }

    if (confirmDialog) {
      confirmDialog.addEventListener("cancel", function (event) {
        event.preventDefault();
        closeConfirm(false);
      });
      confirmDialog.addEventListener("close", function () {
        if (confirmResolve) {
          closeConfirm(false);
        }
      });
    }
    if (confirmCancel) {
      confirmCancel.addEventListener("click", function () {
        closeConfirm(false);
      });
    }
    if (confirmOk) {
      confirmOk.addEventListener("click", function () {
        closeConfirm(true);
      });
    }

    function cancelConfirmToken(token) {
      if (!token) {
        return Promise.resolve();
      }
      return requestJSON("/api/magpie/confirm/cancel", { confirm_token: token }, 10000).then(function () {}, function () {});
    }

    function firstLineError(data, fallback) {
      if (!data) {
        return fallback;
      }
      var message = data.error || fallback;
      if (data.suggestion) {
        message += " 建议填写：" + data.suggestion;
      }
      return message;
    }

    function updateNormalized(preview) {
      if (preview && preview.target_valid && preview.normalized_after) {
        if (normalizedTarget) {
          normalizedTarget.textContent = preview.normalized_after;
        }
        page.setAttribute("data-target", preview.normalized_after);
      }
    }

    function nodeContent(node) {
      if (!node) {
        return "";
      }
      if (node.innerHTML) {
        return node.innerHTML;
      }
      return node.textContent || "";
    }

    function syncQueryMeta() {
      if (!queryResult || typeof queryResult.querySelector !== "function") {
        return;
      }
      var titleSource = queryResult.querySelector(".magpie-title-src");
      if (titleLine) {
        if (titleSource) {
          titleLine.innerHTML = nodeContent(titleSource);
        } else if (statusTitleSource) {
          titleLine.innerHTML = nodeContent(statusTitleSource);
        }
      }
      if (gatewayVersion) {
        var versionSource = queryResult.querySelector(".magpie-gateway-version-src");
        var version = "";
        if (versionSource) {
          version = String(versionSource.textContent || versionSource.innerHTML || "").trim();
        }
        gatewayVersion.textContent = version || "尚未查询";
      }
    }

    function resetQueryPresentation() {
      if (titleLine && statusTitleSource) {
        titleLine.innerHTML = nodeContent(statusTitleSource);
      }
      if (gatewayVersion) {
        gatewayVersion.textContent = "查询失败";
      }
    }

    function drawerSaveContextCurrent(epoch, target, key) {
      if (!drawer || drawer.hidden || drawerEpoch !== epoch) {
        return false;
      }
      var currentTarget = targetInput ? targetInput.value.trim() : "";
      var currentKey = keyInput ? keyInput.value : "";
      return currentTarget === target && currentKey === key;
    }

    function applyModelFilter() {
      if (!modelsResult) {
        return;
      }
      var query = searchInput && searchInput.value ? String(searchInput.value).trim().toLowerCase() : "";
      var rows = [];
      if (typeof modelsResult.querySelectorAll === "function") {
        rows = modelsResult.querySelectorAll("[data-magpie-model-row]");
      }
      var visible = 0;
      for (var i = 0; i < rows.length; i++) {
        var row = rows[i];
        var text = row && row.textContent ? String(row.textContent).toLowerCase() : "";
        var match = !query || text.indexOf(query) !== -1;
        if (row) {
          row.hidden = !match;
        }
        if (match) {
          visible++;
        }
      }
      if (searchEmpty) {
        searchEmpty.hidden = !(query && rows.length > 0 && visible === 0);
      }
    }

    function applyConnectionView(view) {
      if (!view) {
        return;
      }
      var state = view.status && view.status.state ? String(view.status.state) : "";
      if (typeof view.key_configured === "boolean") {
        if (keyState) {
          keyState.textContent = view.key_configured ? "已配置" : "未配置";
        }
        if (keySource) {
          var sourceLabel = typeof view.key_source === "string" ? view.key_source : "";
          if (view.key_configured && sourceLabel) {
            keySource.textContent = "（" + sourceLabel + "）";
            keySource.hidden = false;
          } else {
            keySource.textContent = "";
            keySource.hidden = true;
          }
        }
      }
      if (keySourceBadge) {
        if (typeof view.key_source === "string") {
          keySourceBadge.textContent = view.key_source || "未配置";
        }
        if (state) {
          var tone = "";
          if (state === "takeover" || state === "inherited") {
            tone = " ok";
          } else if (state === "manual_recovery" || state === "disabled") {
            tone = " warn";
          }
          keySourceBadge.className = "badge" + tone;
        }
      }
      if (state && statusBody) {
        statusBody.setAttribute("data-status-state", state);
      }
    }

    function updateRefreshButton() {
      if (!queryButton) {
        return;
      }
      var pending = refreshPending || queryPending || modelsPending || mcpDirectoryPending || mcpHubPending;
      queryButton.disabled = pending;
      queryButton.textContent = pending ? "刷新中…" : "刷新";
    }

    function applyResult(data, kind) {
      if (!data) {
        return;
      }
      if (typeof data.status_html === "string" && statusBody) {
        statusBody.innerHTML = data.status_html;
        statusBody.hidden = data.status_html.replace(/\s+/g, "") === "";
      }
      if (statusBody && (Object.prototype.hasOwnProperty.call(data, "startup_render") || (data.view && Object.prototype.hasOwnProperty.call(data.view, "startup_render")))) {
        var startupRender = data.startup_render || (data.view && data.view.startup_render) || null;
        statusBody.setAttribute("data-startup-render-status", startupRender && startupRender.status ? startupRender.status : "");
      }
      if (kind === "query" && typeof data.query_html === "string" && queryResult) {
        queryResult.innerHTML = data.query_html;
        syncQueryMeta();
      }
      if (kind === "models" && typeof data.models_html === "string" && modelsResult) {
        modelsResult.innerHTML = data.models_html;
        applyModelFilter();
      }
      applyConnectionView(data.view);
      if (data.view && data.view.status && data.view.status.state) {
        page.setAttribute("data-magpie-state", data.view.status.state);
      }
      if (data.view && typeof data.view.target === "string" && data.view.target) {
        page.setAttribute("data-target", data.view.target);
        if (normalizedTarget) {
          normalizedTarget.textContent = data.view.target;
        }
      }
    }

    function startupStatus(data) {
      if (data && data.startup_render && data.startup_render.status) {
        return data.startup_render.status;
      }
      if (data && data.view && data.view.startup_render && data.view.startup_render.status) {
        return data.view.startup_render.status;
      }
      if (statusBody) {
        return statusBody.getAttribute("data-startup-render-status") || "";
      }
      return "";
    }

    function stopStartupPolling() {
      startupPollGeneration += 1;
      if (startupPollTimer) {
        window.clearTimeout(startupPollTimer);
        startupPollTimer = null;
      }
    }

    function showStartupPollNotice(message, authExpired) {
      if (!statusBody) {
        return;
      }
      if (authExpired) {
        statusBody.setAttribute("data-startup-render-status", "failed");
      }
      statusBody.hidden = false;
      statusBody.textContent = "";
      var wrap = document.createElement("div");
      wrap.className = authExpired ? "error" : "warn";
      wrap.setAttribute("role", authExpired ? "alert" : "status");
      var line = document.createElement("p");
      line.textContent = message;
      wrap.appendChild(line);
      statusBody.appendChild(wrap);
    }

    function startStartupPolling() {
      stopStartupPolling();
      var generation = startupPollGeneration;
      var attempts = 0;
      var consecutiveFailures = 0;
      var startedAt = startupPollNow();
      function limitReached() {
        return attempts >= startupPollMaxAttempts || startupPollNow() - startedAt >= startupPollMaxDurationMs;
      }
      function showCapNotice() {
        stopStartupPolling();
        showStartupPollNotice("仍在配置中，页面已停止自动刷新，请稍后刷新页面。", false);
      }
      function schedule() {
        if (generation !== startupPollGeneration) {
          return;
        }
        if (limitReached()) {
          showCapNotice();
          return;
        }
        startupPollTimer = window.setTimeout(tick, 2000);
      }
      function pollFailed() {
        if (generation !== startupPollGeneration) {
          return;
        }
        consecutiveFailures += 1;
        if (consecutiveFailures >= startupPollMaxConsecutiveFailures) {
          stopStartupPolling();
          if (statusBody) {
            statusBody.setAttribute("data-startup-render-status", "failed");
          }
          localResultError(statusBody, "无法连接管理服务，请重试。", "startup");
          return;
        }
        schedule();
      }
      function tick() {
        startupPollTimer = null;
        if (generation !== startupPollGeneration) {
          return;
        }
        if (attempts >= startupPollMaxAttempts || startupPollNow() - startedAt > startupPollMaxDurationMs) {
          showCapNotice();
          return;
        }
        attempts += 1;
        startupPollFetch().then(function (result) {
          if (generation !== startupPollGeneration) {
            return;
          }
          if (!result || result.status === 401) {
            stopStartupPolling();
            showStartupPollNotice("登录已失效，已停止自动刷新；请重新登录后查看结果。", true);
            return;
          }
          if (!result.ok) {
            pollFailed();
            return;
          }
          consecutiveFailures = 0;
          var data = result.data || {};
          if (typeof data.status_html === "string") {
            applyResult(data);
          }
          var status = startupStatus(data);
          if (status && status !== "running") {
            return;
          }
          schedule();
        }).catch(function () {
          pollFailed();
        });
      }
      schedule();
    }

    function setResultProgress(container, text) {
      if (!container) {
        return;
      }
      if (container === statusBody) {
        container.hidden = false;
      }
      container.textContent = "";
      var line = document.createElement("p");
      line.className = "muted";
      line.textContent = text;
      container.appendChild(line);
    }

    function localResultError(container, message, retryKind) {
      if (!container) {
        return;
      }
      if (container === statusBody) {
        container.hidden = false;
      }
      container.textContent = "";
      if (container === modelsResult && searchEmpty) {
        searchEmpty.hidden = true;
      }
      var box = document.createElement("div");
      box.className = "error";
      box.setAttribute("role", "alert");
      var line = document.createElement("p");
      line.textContent = message || "操作失败，请重试。";
      box.appendChild(line);
      var retry = document.createElement("button");
      retry.type = "button";
      retry.className = "btn sm";
      retry.textContent = "重试";
      retry.setAttribute("data-magpie-retry", retryKind);
      box.appendChild(retry);
      container.appendChild(box);
    }

    function runQuery() {
      if (queryPending) {
        return;
      }
      queryPending = true;
      updateRefreshButton();
      setResultProgress(queryResult, "正在查询密钥…");
      return requestJSON("/api/magpie/key/query", {}, 20000).then(function (res) {
        if (!res || res.redirect) {
          return;
        }
        if (!res.ok || !res.data || typeof res.data.query_html !== "string") {
          localResultError(queryResult, firstLineError(res.data, "查询失败，请重试。"), "query");
          resetQueryPresentation();
          return;
        }
        applyResult(res.data, "query");
        if (startupStatus(res.data) === "running") {
          startStartupPolling();
        }
      }).catch(function (err) {
        localResultError(queryResult, err && err.requestTimedOut ? "查询超时，请重试。" : "无法连接管理服务，请重试。", "query");
        resetQueryPresentation();
      }).then(function () {
        queryPending = false;
        updateRefreshButton();
      });
    }

    function runModels() {
      if (modelsPending) {
        return;
      }
      modelsPending = true;
      updateRefreshButton();
      setResultProgress(modelsResult, "正在刷新模型目录…");
      if (searchEmpty) {
        searchEmpty.hidden = true;
      }
      return requestJSON("/api/magpie/models/refresh", {}, 20000).then(function (res) {
        if (!res || res.redirect) {
          return;
        }
        if (!res.ok || !res.data || typeof res.data.models_html !== "string") {
          localResultError(modelsResult, firstLineError(res.data, "刷新失败，请重试。"), "models");
          return;
        }
        applyResult(res.data, "models");
        if (startupStatus(res.data) === "running") {
          startStartupPolling();
        }
      }).catch(function (err) {
        localResultError(modelsResult, err && err.requestTimedOut ? "刷新超时，请重试。" : "无法连接管理服务，请重试。", "models");
      }).then(function () {
        modelsPending = false;
        updateRefreshButton();
      });
    }

    function mcpConfiguredForRefresh() {
      var body = document.getElementById("magpie-mcp-body");
      return !!(body && body.getAttribute("data-mcp-configured") === "true");
    }

    function runRefresh() {
      if (refreshPending) {
        return;
      }
      refreshPending = true;
      updateRefreshButton();
      var jobs = [runQuery(), runModels()];
      if (mcpConfiguredForRefresh()) {
        jobs.push(runMCP("directory"));
        jobs.push(runMCP("hub"));
      }
      return Promise.all(jobs).then(function () {
        refreshPending = false;
        updateRefreshButton();
      }, function () {
        refreshPending = false;
        updateRefreshButton();
      });
    }

    function mcpHasResultFromView(view) {
      return !!(view && (view.mcp_directory || view.mcp_directory_failure || view.mcp_hub || view.mcp_hub_failure));
    }

    function showMCPLoading(kind) {
      var container = kind === "directory" ? mcpDirectory : mcpHub;
      if (!container) {
        return;
      }
      if (kind === "directory") {
        container.innerHTML = '<section class="mcp-section" aria-labelledby="magpie-mcp-directory-title"><h3 id="magpie-mcp-directory-title" tabindex="-1">服务目录</h3><p class="muted mcp-loading" role="status" aria-live="polite">正在查询服务目录...</p></section>';
      } else {
        container.innerHTML = '<section class="mcp-hub" aria-labelledby="magpie-mcp-hub-title"><div class="mcp-hub-head"><h3 id="magpie-mcp-hub-title" tabindex="-1">Hub</h3><p class="muted mcp-loading" role="status" aria-live="polite">正在查询 Hub...</p></div></section>';
      }
    }

    function clearMCPResults() {
      if (mcpDirectory) {
        mcpDirectory.textContent = "";
      }
      if (mcpHub) {
        mcpHub.textContent = "";
      }
      if (mcpQueryTime) {
        mcpQueryTime.textContent = "目录查询时间";
        mcpQueryTime.hidden = true;
      }
      if (mcpFootnote) {
        mcpFootnote.hidden = true;
      }
      page.setAttribute("data-mcp-directory-status", "none");
      page.setAttribute("data-mcp-hub-status", "none");
    }

    function localMCPError(kind, message) {
      var container = kind === "directory" ? mcpDirectory : mcpHub;
      if (!container) {
        return;
      }
      container.textContent = "";
      var section = document.createElement("section");
      section.className = kind === "directory" ? "mcp-section" : "mcp-hub";
      var heading = document.createElement("h3");
      heading.id = kind === "directory" ? "magpie-mcp-directory-title" : "magpie-mcp-hub-title";
      heading.setAttribute("tabindex", "-1");
      heading.textContent = kind === "directory" ? "服务目录" : "Hub";
      section.appendChild(heading);
      var box = document.createElement("div");
      box.className = "error mcp-failure";
      box.setAttribute("role", "alert");
      var line = document.createElement("p");
      line.className = "mcp-failure-line";
      line.textContent = message || "查询失败，请重试。";
      box.appendChild(line);
      var retry = document.createElement("button");
      retry.type = "button";
      retry.className = "btn sm";
      retry.textContent = "重试";
      retry.setAttribute("data-magpie-retry", kind === "directory" ? "mcp-directory" : "mcp-hub");
      retry.setAttribute("aria-label", kind === "directory" ? "重试服务目录查询" : "重试 Hub 查询");
      box.appendChild(retry);
      section.appendChild(box);
      container.appendChild(section);
      if (mcpFootnote) {
        mcpFootnote.hidden = false;
      }
    }

    function applyMCPResult(data, kind) {
      if (!data) {
        return;
      }
      if (kind === "directory" && typeof data.directory_html === "string" && mcpDirectory) {
        mcpDirectory.innerHTML = data.directory_html;
      }
      if (kind === "hub" && typeof data.hub_html === "string" && mcpHub) {
        mcpHub.innerHTML = data.hub_html;
      }
      if (kind === "directory" && mcpQueryTime) {
        var queryTime = typeof data.query_time === "string" ? data.query_time : "";
        if (queryTime) {
          mcpQueryTime.textContent = "目录查询时间 " + queryTime;
          mcpQueryTime.hidden = false;
        } else {
          mcpQueryTime.textContent = "目录查询时间";
          mcpQueryTime.hidden = true;
        }
      }
      if (mcpFootnote) {
        mcpFootnote.hidden = !mcpHasResultFromView(data.view);
      }
      applyConnectionView(data.view);
      if (data.view && data.view.status && data.view.status.state) {
        page.setAttribute("data-magpie-state", data.view.status.state);
      }
    }

    function mcpHeadingId(kind) {
      if (kind === "hub") {
        return document.getElementById("magpie-mcp-hub-title") ? "magpie-mcp-hub-title" : "magpie-mcp-title";
      }
      if (document.getElementById("magpie-mcp-directory-title")) {
        return "magpie-mcp-directory-title";
      }
      if (document.getElementById("magpie-mcp-builtin-title")) {
        return "magpie-mcp-builtin-title";
      }
      return "magpie-mcp-title";
    }

    function runMCP(kind, button) {
      if (kind === "directory" ? mcpDirectoryPending : mcpHubPending) {
        return Promise.resolve();
      }
      if (kind === "directory") {
        mcpDirectoryPending = true;
      } else {
        mcpHubPending = true;
      }
      updateRefreshButton();
      var epoch = mcpRequestEpoch;
      var hadFocus = !!(button && document.activeElement === button);
      if (button) {
        button.disabled = true;
        button.textContent = "重试中…";
      } else {
        showMCPLoading(kind);
      }
      var path = kind === "directory" ? "/api/magpie/mcp/directory" : "/api/magpie/mcp/hub";
      var htmlKey = kind + "_html";
      return requestJSON(path, {}, 20000).then(function (res) {
        if (!res || res.redirect || epoch !== mcpRequestEpoch) {
          return;
        }
        if (!res.ok || !res.data || typeof res.data[htmlKey] !== "string") {
          localMCPError(kind, firstLineError(res.data, "查询失败，请重试。"));
          return;
        }
        applyMCPResult(res.data, kind);
      }).catch(function (err) {
        if (epoch !== mcpRequestEpoch) {
          return;
        }
        localMCPError(kind, err && err.requestTimedOut ? "查询超时，请稍后重试。" : "无法连接管理服务，请重试。");
      }).then(function () {
        if (kind === "directory") {
          mcpDirectoryPending = false;
        } else {
          mcpHubPending = false;
        }
        updateRefreshButton();
        if (hadFocus && epoch === mcpRequestEpoch) {
          var heading = document.getElementById(mcpHeadingId(kind));
          if (heading && heading.focus) {
            heading.focus();
          }
        }
      });
    }

    function runStartupRetry(button) {
      if (startupPending) {
        return;
      }
      startupPending = true;
      stopStartupPolling();
      if (button) {
        button.disabled = true;
        button.textContent = "重试中…";
      }
      if (statusBody) {
        statusBody.hidden = false;
        statusBody.setAttribute("data-startup-render-status", "running");
      }
      setResultProgress(statusBody, "正在重试启动自动配置…");
      requestJSON("/api/magpie/startup-render/retry", {}, 20000).then(function (res) {
        if (!res || res.redirect) {
          return;
        }
        if (res.status === 409 && res.data && res.data.error === "另一个操作正在进行，请稍后重试。") {
          if (statusBody) {
            statusBody.hidden = false;
            statusBody.setAttribute("data-startup-render-status", "running");
          }
          startStartupPolling();
          return;
        }
        if (!res.ok || !res.data || typeof res.data.status_html !== "string") {
          if (statusBody) {
            statusBody.setAttribute("data-startup-render-status", "failed");
          }
          localResultError(statusBody, firstLineError(res.data, "启动自动配置重试失败，请重试。"), "startup");
          return;
        }
        applyResult(res.data);
        if (startupStatus(res.data) === "running") {
          startStartupPolling();
        }
      }).catch(function (err) {
        if (err && err.requestTimedOut) {
          startStartupPolling();
          return;
        }
        if (statusBody) {
          statusBody.setAttribute("data-startup-render-status", "failed");
        }
        localResultError(statusBody, "无法连接管理服务，请重试。", "startup");
      }).then(function () {
        startupPending = false;
        if (button) {
          button.disabled = false;
          button.textContent = "重试";
        }
      });
    }

    function submitSave() {
      if (savePending) {
        return;
      }
      showBox(connectionError, "");
      showBox(previewBox, "");
      var target = targetInput ? targetInput.value.trim() : "";
      var key = keyInput ? keyInput.value : "";
      var startEpoch = drawerEpoch;
      var saveButton = document.getElementById("magpie-save");
      savePending = true;
      if (saveButton) {
        saveButton.disabled = true;
      }
      requestJSON("/api/magpie/connection/preview", { target: target }, 15000).then(function (res) {
        if (!res || res.redirect) {
          return null;
        }
        var data = res.data || {};
        var token = data.confirm_token || "";
        if (!drawerSaveContextCurrent(startEpoch, target, key)) {
          return cancelConfirmToken(token).then(function () {
            return null;
          });
        }
        if (!res.ok) {
          showBox(connectionError, firstLineError(data, "无法校验服务根地址，请重试。"));
          return null;
        }
        var preview = data;
        if (!preview.target_valid) {
          showBox(connectionError, firstLineError(preview, "服务根地址无效。"));
          return null;
        }
        updateNormalized(preview);
        if (preview.address_changed) {
          if (!key.trim()) {
            showBox(connectionError, "地址已变化，请重新输入密钥；旧密钥不会发送到新目标。");
            return cancelConfirmToken(token).then(function () {
              return null;
            });
          }
          var message = preview.message || "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。";
          return askConfirm(message).then(function (ok) {
            if (!drawerSaveContextCurrent(startEpoch, target, key)) {
              return cancelConfirmToken(token).then(function () {
                return null;
              });
            }
            if (!ok) {
              return cancelConfirmToken(token).then(function () {
                return null;
              });
            }
            return { token: token };
          });
        }
        return { token: token };
      }).then(function (confirmed) {
        if (!confirmed) {
          return null;
        }
        if (!drawerSaveContextCurrent(startEpoch, target, key)) {
          return null;
        }
        mcpRequestEpoch += 1;
        clearMCPResults();
        return requestJSON("/api/magpie/connection/save", { target: target, api_key: key, confirm_token: confirmed.token }, 15000).then(function (saveRes) {
          if (!saveRes || saveRes.redirect) {
            return;
          }
          if (!saveRes.ok) {
            showBox(connectionError, firstLineError(saveRes.data, "保存 Magpie 连接失败，请重试。"));
            return;
          }
          if (keyInput) {
            keyInput.value = "";
          }
          setDirty(false);
          window.location.reload();
        });
      }).catch(function (err) {
        showBox(connectionError, err && err.requestTimedOut ? "请求超时，请重试。" : "无法连接管理服务，请重试。");
      }).then(function () {
        savePending = false;
        if (saveButton) {
          saveButton.disabled = false;
        }
      });
    }

    function runConnectionAction(confirmPath, actionPath) {
      if (actionPending) {
        return;
      }
      actionPending = true;
      showBox(actionError, "");
      showBox(previewBox, "");
      var buttons = [clearButton, restoreButton];
      buttons.forEach(function (button) {
        if (button) {
          button.disabled = true;
        }
      });
      requestJSON(confirmPath, {}, 15000).then(function (res) {
        if (!res || res.redirect) {
          return null;
        }
        if (!res.ok) {
          showBox(actionError, firstLineError(res.data, "无法准备确认，请重试。"));
          return null;
        }
        var token = res.data.confirm_token || "";
        return askConfirm(res.data.message || "").then(function (ok) {
          if (!ok) {
            return cancelConfirmToken(token).then(function () {
              return null;
            });
          }
          mcpRequestEpoch += 1;
          clearMCPResults();
          return requestJSON(actionPath, { confirm_token: token }, 15000).then(function (actionRes) {
            if (!actionRes || actionRes.redirect) {
              return;
            }
            if (!actionRes.ok) {
              showBox(actionError, firstLineError(actionRes.data, "操作失败，请重试。"));
              return;
            }
            window.location.reload();
          });
        });
      }).catch(function (err) {
        showBox(actionError, err && err.requestTimedOut ? "请求超时，请重试。" : "无法连接管理服务，请重试。");
      }).then(function () {
        actionPending = false;
        buttons.forEach(function (button) {
          if (button) {
            button.disabled = false;
          }
        });
      });
    }

    function unsavedDialogVisible() {
      if (!unsavedDialog) {
        return false;
      }
      if (typeof unsavedDialog.open === "boolean") {
        return unsavedDialog.open;
      }
      return !!(unsavedDialog.hasAttribute && unsavedDialog.hasAttribute("open"));
    }

    function closeUnsavedDialog() {
      if (!unsavedDialog) {
        return;
      }
      if (unsavedDialogVisible()) {
        if (unsavedDialog.close) {
          try {
            unsavedDialog.close();
          } catch (e) {}
        } else if (unsavedDialog.removeAttribute) {
          unsavedDialog.removeAttribute("open");
        }
      }
    }

    function openUnsavedDialog() {
      if (!unsavedDialog || unsavedDialogVisible()) {
        return;
      }
      try {
        if (unsavedDialog.showModal) {
          unsavedDialog.showModal();
        } else {
          unsavedDialog.setAttribute("open", "");
        }
        if (unsavedContinue && unsavedContinue.focus) {
          unsavedContinue.focus();
        }
      } catch (e) {}
    }

    var drawerOpener = null;

    function resetDraft() {
      if (targetInput) {
        targetInput.value = initialTarget;
      }
      if (keyInput) {
        keyInput.value = "";
      }
      if (normalizedTarget) {
        normalizedTarget.textContent = initialNormalized;
      }
      if (initialPageTarget !== null && typeof initialPageTarget !== "undefined") {
        page.setAttribute("data-target", initialPageTarget);
      }
      showBox(previewBox, "");
      showBox(connectionError, "");
      setDirty(false);
    }

    function closeDrawer() {
      if (!drawer) {
        return;
      }
      closeConfirm(false);
      drawerEpoch += 1;
      drawer.hidden = true;
      if (scrim) {
        scrim.hidden = true;
      }
      setShellInert(shell, false);
      resetDraft();
      var opener = drawerOpener || openEditButton;
      drawerOpener = null;
      if (opener && opener.focus) {
        opener.focus();
      }
    }

    function requestCloseDrawer() {
      if (!drawer || drawer.hidden) {
        return;
      }
      if (dirty) {
        openUnsavedDialog();
        return;
      }
      closeDrawer();
    }

    function openDrawer() {
      if (!drawer) {
        return;
      }
      var active = document.activeElement;
      drawerOpener = (active && active !== document.body && active.focus) ? active : (openEditButton || null);
      resetDraft();
      drawer.hidden = false;
      if (scrim) {
        scrim.hidden = false;
      }
      setShellInert(shell, true);
      if (targetInput && targetInput.focus) {
        targetInput.focus();
      } else if (closeEditButton && closeEditButton.focus) {
        closeEditButton.focus();
      }
    }

    if (openEditButton) {
      openEditButton.addEventListener("click", openDrawer);
    }
    if (closeEditButton) {
      closeEditButton.addEventListener("click", requestCloseDrawer);
    }
    if (cancelEditButton) {
      cancelEditButton.addEventListener("click", requestCloseDrawer);
    }
    if (scrim) {
      scrim.addEventListener("click", requestCloseDrawer);
    }
    if (unsavedContinue) {
      unsavedContinue.addEventListener("click", function () {
        closeUnsavedDialog();
        if (targetInput && targetInput.focus) {
          targetInput.focus();
        }
      });
    }
    if (unsavedDiscard) {
      unsavedDiscard.addEventListener("click", function () {
        closeUnsavedDialog();
        closeDrawer();
      });
    }
    if (unsavedDialog) {
      unsavedDialog.addEventListener("cancel", function (event) {
        if (event && event.preventDefault) {
          event.preventDefault();
        }
        closeUnsavedDialog();
        if (targetInput && targetInput.focus) {
          targetInput.focus();
        }
      });
    }
    if (searchInput) {
      searchInput.addEventListener("input", applyModelFilter);
    }
    window.addEventListener("keydown", function (event) {
      if (!event) {
        return;
      }
      if (confirmResolve || isDialogOpen(confirmDialog)) {
        return;
      }
      if (event.key === "Tab") {
        trapDrawerFocus(event, drawer, unsavedDialogVisible(), [
          "magpie-edit-close", "magpie-target", "magpie-key", "magpie-edit-cancel", "magpie-save"
        ]);
        return;
      }
      if (event.key !== "Escape") {
        return;
      }
      if (unsavedDialogVisible()) {
        if (event.preventDefault) {
          event.preventDefault();
        }
        closeUnsavedDialog();
        if (targetInput && targetInput.focus) {
          targetInput.focus();
        }
        return;
      }
      if (!drawer || drawer.hidden) {
        return;
      }
      if (event.preventDefault) {
        event.preventDefault();
      }
      requestCloseDrawer();
    });

    if (form) {
      [targetInput, keyInput].forEach(function (input) {
        if (!input) {
          return;
        }
        input.addEventListener("input", function () {
          setDirty(true);
          showBox(connectionError, "");
        });
      });
      form.addEventListener("submit", function (event) {
        event.preventDefault();
        submitSave();
      });
    }
    if (queryButton) {
      queryButton.addEventListener("click", runRefresh);
      updateRefreshButton();
    }
    if (clearButton) {
      clearButton.addEventListener("click", function () {
        runConnectionAction("/api/magpie/connection/clear/confirm", "/api/magpie/connection/clear");
      });
    }
    if (restoreButton) {
      restoreButton.addEventListener("click", function () {
        runConnectionAction("/api/magpie/connection/restore/confirm", "/api/magpie/connection/restore");
      });
    }
    page.addEventListener("click", function (event) {
      var target = event.target;
      while (target && target !== page) {
        if (target.getAttribute) {
          var retry = target.getAttribute("data-magpie-retry");
          if (retry === "query") {
            runQuery();
            return;
          }
          if (retry === "models") {
            runModels();
            return;
          }
          if (retry === "mcp-directory") {
            runMCP("directory", target);
            return;
          }
          if (retry === "mcp-hub") {
            runMCP("hub", target);
            return;
          }
          if (retry === "startup") {
            runStartupRetry(target);
            return;
          }
        }
        target = target.parentNode;
      }
    });
    window.addEventListener("pagehide", function () {
      stopStartupPolling();
    });
    window.addEventListener("pageshow", function (event) {
      if (!event || !event.persisted) {
        return;
      }
      if (statusBody && statusBody.getAttribute("data-startup-render-status") === "running") {
        startStartupPolling();
      }
    });
    if (statusBody && statusBody.getAttribute("data-startup-render-status") === "running") {
      startStartupPolling();
    }
    if (page.getAttribute("data-auto-refresh") === "true") {
      var autoChain = Promise.resolve();
      var queryStatus = page.getAttribute("data-query-status") || "none";
      var modelsStatus = page.getAttribute("data-models-status") || "none";
      if (queryStatus === "none") {
        autoChain = autoChain.then(function () {
          return runQuery();
        });
      }
      if (modelsStatus === "none") {
        autoChain = autoChain.then(function () {
          return runModels();
        });
      }
      var mcpDirectoryStatus = page.getAttribute("data-mcp-directory-status") || "none";
      var mcpHubStatus = page.getAttribute("data-mcp-hub-status") || "none";
      if (mcpDirectoryStatus === "none" || mcpHubStatus === "none") {
        autoChain = autoChain.then(function () {
          var jobs = [];
          if (mcpDirectoryStatus === "none") {
            jobs.push(runMCP("directory"));
          }
          if (mcpHubStatus === "none") {
            jobs.push(runMCP("hub"));
          }
          return Promise.all(jobs);
        });
      }
    }
    // Leaving with unsaved edits uses the same save/discard prompt as Multica.
    window.addEventListener("beforeunload", function (event) {
      if (dirty) {
        event.preventDefault();
        event.returnValue = "";
      }
    });
  }

  function harnessCSRF() {
    var meta = typeof document.querySelector === "function" ? document.querySelector('meta[name="csrf-token"]') : null;
    return meta ? meta.getAttribute("content") || "" : "";
  }

  function harnessRequest(method, path, body, timeoutMs) {
    var limit = typeof timeoutMs === "number" ? timeoutMs : 30000;
    return new Promise(function (resolve, reject) {
      var settled = false;
      var AbortCtor = (window && window.AbortController) || (typeof AbortController !== "undefined" ? AbortController : null);
      var controller = AbortCtor ? new AbortCtor() : null;
      var timer = window.setTimeout(function () {
        if (settled) return;
        settled = true;
        var err = new Error("请求超时，请稍后重试。");
        err.timeout = true;
        reject(err);
        if (controller) { try { controller.abort(); } catch (e) {} }
      }, limit);
      function done(result) {
        if (settled) return;
        settled = true;
        window.clearTimeout(timer);
        resolve(result);
      }
      var headers = { "Accept": "application/json" };
      var options = { method: method || "GET", credentials: "same-origin", headers: headers };
      if (method === "POST") {
        headers["Content-Type"] = "application/json";
        headers["X-CSRF-Token"] = harnessCSRF();
        options.body = JSON.stringify(body || {});
      }
      if (controller) options.signal = controller.signal;
      var req;
      try { req = fetch(path, options); } catch (e) { reject(e); return; }
      Promise.resolve(req).then(function (response) {
        if (response.status === 401) {
          window.location.assign("/");
          done({ status: 401, ok: false, data: {} });
          return null;
        }
        var parser;
        try { parser = response.json(); } catch (e) { parser = Promise.reject(e); }
        return Promise.resolve(parser).then(function (data) {
          done({ status: response.status, ok: !!response.ok, data: data || {} });
        }, function () {
          done({ status: response.status, ok: !!response.ok, data: {} });
        });
      }).catch(function (err) {
        if (settled) return;
        settled = true;
        window.clearTimeout(timer);
        reject(err);
      });
    });
  }

  var HARNESS_TOOL_LABELS = { dsh: "DSH", codex: "Codex", claude: "Claude Code" };
  function harnessToolLabel(tool) { return HARNESS_TOOL_LABELS[tool] || tool || ""; }
  function clearElement(el) { if (el) el.textContent = ""; }
  function setElementHidden(el, hidden) { if (el) el.hidden = !!hidden; }
  function setElementText(el, text) { if (el) el.textContent = text == null ? "" : String(text); }
  function make(tag, cls, text) { var el = document.createElement(tag); if (cls) el.className = cls; if (text != null) el.textContent = String(text); return el; }
  function shortHarnessPath(path) {
    var text = path ? String(path) : "";
    var markers = ["/.claude.json", "/.claude/", "/.codex/", "/.dsh/", "/.claude", "/.codex", "/.dsh"];
    for (var i = 0; i < markers.length; i++) { var idx = text.indexOf(markers[i]); if (idx >= 0) return "~" + text.slice(idx); }
    return text;
  }
  function harnessToolIcon(tool, small) {
    var span = make("span", "harness-tool-icon" + (small ? " sm" : "") + " tool-" + (tool || "dsh"));
    var icon = tool === "dsh" ? "i-terminal" : (tool === "codex" ? "i-box" : "i-cpu");
    span.innerHTML = '<svg class="ico"><use href="#' + icon + '"></use></svg>';
    return span;
  }
  function harnessToolCell(tool) {
    var cell = make("span", "harness-tool-cell");
    cell.appendChild(harnessToolIcon(tool, true));
    cell.appendChild(make("span", "", harnessToolLabel(tool)));
    return cell;
  }
  function harnessFileKind(path) {
    var p = String(path || "");
    if (p.indexOf(".claude.json") >= 0) return "mcp";
    if (p.indexOf(".claude/settings.json") >= 0) return "claude-settings";
    if (p.indexOf(".claude") >= 0) return "claude";
    if (p.indexOf("models.json") >= 0) return "models";
    if (p.indexOf("cordis.patch.yml") >= 0) return "dsh-patch";
    if (/\.toml$/i.test(p)) return "codex-config";
    return "models";
  }
  function harnessFileCarriesModels(kind) {
    return kind === "models" || kind === "dsh-patch" || kind === "claude-settings" || kind === "claude";
  }
  function harnessPreviewScopeHint(contents) {
    var list = contents || [];
    var hasModels = list.indexOf("models") >= 0;
    var hasMCP = list.indexOf("mcp") >= 0;
    var hasProvider = list.indexOf("provider") >= 0;
    var included = "当前没有可比对的同步内容。";
    if (hasModels && hasMCP && !hasProvider) included = "模型与网关、MCP 均已纳入比对。";
    else if (hasModels && !hasMCP && !hasProvider) included = "模型与网关已纳入比对。";
    else if (!hasModels && hasMCP && !hasProvider) included = "MCP 已纳入比对。";
    else if (!hasModels && !hasMCP && hasProvider) included = "Codex provider 已纳入比对。";
    else {
      var parts = [];
      if (hasModels) parts.push("模型与网关");
      if (hasMCP) parts.push("MCP");
      if (hasProvider) parts.push("Codex provider");
      included = parts.join("、") + "已纳入比对。";
    }
    return included + "保留当前默认模型，同步模型和网关时自动将 Codex provider 切换为 Magpie。";
  }
  var HARNESS_AUTO_RESTORE_TOOLS = ["dsh", "codex"];
  function harnessAutoRestoreTools(targets) {
    var out = [];
    var list = targets || [];
    for (var i = 0; i < HARNESS_AUTO_RESTORE_TOOLS.length; i++) {
      if (list.indexOf(HARNESS_AUTO_RESTORE_TOOLS[i]) >= 0) out.push(HARNESS_AUTO_RESTORE_TOOLS[i]);
    }
    return out;
  }
  function harnessToolNameList(tools) {
    var names = [];
    for (var i = 0; i < (tools || []).length; i++) names.push(harnessToolLabel(tools[i]));
    if (names.length <= 1) return names.join("");
    if (names.length === 2) return names[0] + " 和 " + names[1];
    return names.slice(0, -1).join("、") + " 和 " + names[names.length - 1];
  }
  function harnessRecoverySentence(targets) {
    var auto = harnessAutoRestoreTools(targets);
    if (auto.length === 2) return "下次重建时将自动恢复 DSH 和 Codex；Claude Code 需手动同步。";
    if (auto.length === 1) {
      var missing = auto[0] === "dsh" ? "codex" : "dsh";
      return "下次重建时将自动恢复 " + harnessToolLabel(auto[0]) + "；" + harnessToolLabel(missing) + " 和 Claude Code 需手动同步。";
    }
    return "下次重建时不会自动恢复任何工具；DSH、Codex 和 Claude Code 均需手动同步。";
  }
  function sameHarnessToolSet(a, b) {
    a = a || []; b = b || [];
    if (a.length !== b.length) return false;
    for (var i = 0; i < a.length; i++) if (b.indexOf(a[i]) < 0) return false;
    return true;
  }
  function harnessClaudeWarningFiles(preview) {
    var out = [], seen = {};
    var targets = (preview && preview.targets) || [];
    for (var i = 0; i < targets.length; i++) {
      if (targets[i].tool !== "claude") continue;
      var files = targets[i].files || [];
      for (var j = 0; j < files.length; j++) {
        if (!files[j].changed) continue;
        var kind = harnessFileKind(files[j].path);
        var display = "", label = "";
        if (kind === "claude-settings") { display = "~/.claude/settings.json"; label = "网关密钥"; }
        else if (kind === "mcp") { display = "~/.claude.json"; label = "MCP 认证头"; }
        if (!display || seen[display]) continue;
        seen[display] = true;
        out.push({ path: display, label: label });
      }
    }
    return out;
  }
  function harnessDiffRowCounts(file) {
    var rows = (file && file.rows) || [];
    var modelsAdded = 0, modelsRemoved = 0, mcpRows = 0;
    for (var i = 0; i < rows.length; i++) {
      var label = String((rows[i] && rows[i].label) || "");
      var kind = String((rows[i] && rows[i].kind) || "");
      if (/^模型(?: |$)/.test(label)) {
        if (kind === "add") modelsAdded++;
        if (kind === "del") modelsRemoved++;
      }
      if (label.indexOf("MCP") === 0) mcpRows++;
    }
    return { modelsAdded: modelsAdded, modelsRemoved: modelsRemoved, mcpRows: mcpRows };
  }
  function harnessModelCount(preview) {
    var source = preview && preview.source;
    if (source && source.models_count) return Number(source.models_count) || 0;
    var total = 0;
    var targets = (preview && preview.targets) || [];
    for (var i = 0; i < targets.length; i++) {
      var files = (targets[i] && targets[i].files) || [];
      for (var j = 0; j < files.length; j++) {
        var f = files[j] || {};
        if (!harnessFileCarriesModels(harnessFileKind(f.path))) continue;
        var n = (f.added || 0) + (f.updated || 0) + (f.retained || 0) + (f.removed || 0);
        if (n > total) total = n;
      }
    }
    return total;
  }
  function harnessGateway(preview) {
    var source = preview && preview.source;
    return (source && (source.target || source.Target)) || "";
  }
  function harnessMCPSelectedCount(preview) {
    var sel = preview && preview.selection;
    if (!sel) return -1;
    var dynamic = Object.prototype.hasOwnProperty.call(sel, "mcp_mode") ||
      Object.prototype.hasOwnProperty.call(sel, "mcp_services") ||
      Object.prototype.hasOwnProperty.call(sel, "mcp_cleanup");
    if (!dynamic) return -1;
    return (sel.mcp_services || []).length;
  }
  function harnessAfterHeadline(file, preview) {
    var kind = harnessFileKind(file && file.path);
    if (kind === "mcp") {
      var mcpCount = harnessMCPSelectedCount(preview);
      var mcpLabel = (mcpCount >= 0 ? mcpCount : 4) + " 项 MCP";
      if (!file.existed) return "无配置 → " + mcpLabel;
      return mcpLabel;
    }
    if (!harnessFileCarriesModels(kind)) {
      return file.existed ? "更新配置内容" : "无配置 → 新建配置";
    }
    var models = harnessModelCount(preview);
    if (!models) return file.existed ? "已存在配置" : "无配置";
    var counts = harnessDiffRowCounts(file);
    if (!file.existed) return "无配置 → " + models + " 个模型";
    if (!counts.modelsAdded && !counts.modelsRemoved) return "更新配置内容";
    var oldModels = Math.max(0, models - counts.modelsAdded + counts.modelsRemoved);
    return oldModels + " 个模型 → " + models + " 个模型";
  }
  function harnessAfterDetail(file, preview) {
    var kind = harnessFileKind(file && file.path);
    var parts = [];
    if (kind === "mcp" && !file.existed) return "添加服务地址，写入明文认证头";
    if (kind === "claude-settings" && !file.existed) {
      var gw = harnessGateway(preview);
      return gw ? ("接入 " + gw + "，写入明文密钥") : "写入模型目录、网关地址与密钥";
    }
    if (file.added) parts.push("新增 " + file.added + " 项");
    if (file.updated) parts.push("更新 " + file.updated + " 项");
    if (file.removed) parts.push("删除 " + file.removed + " 项");
    if (file.generate_on_write) parts.push("写入时生成");
    return parts.length ? parts.join("，") : (file.note || "已与 Magpie 一致");
  }

  function initHarnessSync(page) {
    var root = document.getElementById("harness-sync-root");
    if (!root) return;
    var entryKind = root.getAttribute("data-entry-kind") || page.getAttribute("data-entry-kind");
    var loading = document.getElementById("harness-sync-loading");
    var errorBox = document.getElementById("harness-sync-error");
    var errorBoxText = document.getElementById("harness-sync-error-text");
    var errorRetry = document.getElementById("harness-sync-error-retry");
    if (entryKind && entryKind !== "form") {
      if (loading) loading.hidden = true;
      return;
    }
    function byId(id) { return document.getElementById(id); }
    var uncompared = byId("harness-sync-uncompared");
    var uncomparedList = byId("harness-sync-uncompared-list");
    var uncomparedRetry = byId("harness-sync-uncompared-retry");
    var pageTitle = byId("harness-sync-page-title");
    var sourceMeta = byId("harness-sync-source-meta");
    var panels = {
      preview: byId("harness-sync-step-preview"),
      confirm: byId("harness-sync-step-confirm"),
      result: byId("harness-sync-step-result")
    };
    var tabs = {};
    var tabNodes = root.querySelectorAll ? root.querySelectorAll("[data-harness-sync-step]") : [];
    for (var ti = 0; ti < tabNodes.length; ti++) tabs[tabNodes[ti].getAttribute("data-harness-sync-step")] = tabNodes[ti];
    var diffCard = byId("harness-sync-diff-card");
    var diffHead = byId("harness-sync-diff-head");
    var diffTableWrap = byId("harness-sync-diff-table-wrap");
    var diffBody = byId("harness-sync-diff-body");
    var diffCount = byId("harness-sync-diff-count");
    var previewSummary = byId("harness-sync-preview-summary");
    var previewWarning = byId("harness-sync-preview-warning");
    var previewHint = byId("harness-sync-preview-hint-text");
    var clean = byId("harness-sync-clean");
    var cleanTitle = byId("harness-sync-clean-title");
    var cleanIcon = byId("harness-sync-clean-icon");
    var cleanIconUse = byId("harness-sync-clean-icon-use");
    var unchangedWrap = byId("harness-sync-unchanged-wrap");
    var unchangedLabel = byId("harness-sync-unchanged-label");
    var unchangedCount = byId("harness-sync-unchanged-count");
    var unchangedList = byId("harness-sync-unchanged-list");
    var previewActions = byId("harness-sync-preview-actions");
    var previewBar = byId("harness-sync-preview-bar-text");
    var toConfirm = byId("harness-sync-to-confirm");
    var repreviewBtn = byId("harness-sync-repreview");
    var loadingTitle = byId("harness-sync-loading-title");
    var confirmStepSub = byId("harness-sync-step-confirm-sub");
    var resultStepSub = byId("harness-sync-step-result-sub");
    var scopeOpen = byId("harness-sync-scope-open");
    var scopeOpenClean = byId("harness-sync-scope-open-clean");
    var confirmSummary = byId("harness-sync-confirm-summary");
    var confirmFiles = byId("harness-sync-confirm-files");
    var claudeWarn = byId("harness-sync-claude-warning");
    var claudeWarnFiles = byId("harness-sync-claude-warning-files");
    var rebuildNoteText = byId("harness-sync-rebuild-note-text");
    var confirmError = byId("harness-sync-confirm-error");
    var confirmProgress = byId("harness-sync-confirm-progress");
    var confirmProgressText = byId("harness-sync-confirm-progress-text");
    var confirmSubmit = byId("harness-sync-confirm-submit");
    var backPreview = byId("harness-sync-back-preview");
    var resultBody = byId("harness-sync-result-body");
    var resultBadge = byId("harness-sync-result-badge");
    var resultSummary = byId("harness-sync-result-summary");
    var resultStats = byId("harness-sync-result-stats");
    var resultTime = byId("harness-sync-result-time");
    var resultBanner = byId("harness-sync-result-banner");
    var resultPartial = byId("harness-sync-result-partial");
    var resultNext = byId("harness-sync-result-next");
    var resultNextText = byId("harness-sync-result-next-text");
    var resultUnchanged = byId("harness-sync-result-unchanged");
    var resultUnchangedCount = byId("harness-sync-result-unchanged-count");
    var resultUnchangedList = byId("harness-sync-result-unchanged-list");
    var resultRetry = byId("harness-sync-result-retry");
    var resultAgain = byId("harness-sync-result-again");
    var scopeDialog = byId("harness-sync-scope-drawer");
    var scopeWarning = byId("harness-sync-scope-warning");
    var scopeWarningTitle = byId("harness-sync-scope-warning-title");
    var scopeWarningText = byId("harness-sync-scope-warning-text");
    var scopeSubtitle = byId("harness-sync-scope-subtitle");
    var scopeRestore = byId("harness-sync-scope-restore");
    var scopeError = byId("harness-sync-scope-error");
    var scopeSelected = byId("harness-sync-scope-selected");
    var scopeClose = byId("harness-sync-scope-close");
    var scopeCancel = byId("harness-sync-scope-cancel");
    var scopeApply = byId("harness-sync-scope-apply");
    var changeDefaultBox = byId("harness-sync-scope-change-default");
    var defaultModelSelect = byId("harness-sync-scope-default-model");
    var mcpPanel = byId("harness-sync-mcp-panel");
    var mcpRowMeta = byId("harness-sync-scope-mcp-meta");
    var mcpModeAllBtn = byId("harness-sync-mcp-mode-all");
    var mcpModeCustomBtn = byId("harness-sync-mcp-mode-custom");
    var mcpClearBtn = byId("harness-sync-mcp-clear");
    var mcpModeHint = byId("harness-sync-mcp-mode-hint");
    var mcpStatus = byId("harness-sync-mcp-status");
    var mcpFailureBox = byId("harness-sync-mcp-failure");
    var mcpFailureTitle = byId("harness-sync-mcp-failure-title");
    var mcpFailureText = byId("harness-sync-mcp-failure-text");
    var mcpRetryBtn = byId("harness-sync-mcp-retry");
    var mcpGroups = byId("harness-sync-mcp-groups");
    var mcpEmpty = byId("harness-sync-mcp-empty");
    var mcpStaleNote = byId("harness-sync-mcp-stale-note");
    var mcpExtraNote = byId("harness-sync-mcp-extra-note");
    var mcpStopped = byId("harness-sync-mcp-stopped");
    var mcpRestoreBtn = byId("harness-sync-mcp-restore");
    var cleanupCard = byId("harness-sync-cleanup-card");
    var cleanupDeleteCount = byId("harness-sync-cleanup-delete-count");
    var cleanupRetainCount = byId("harness-sync-cleanup-retain-count");
    var cleanupWarning = byId("harness-sync-cleanup-warning");
    var cleanupBody = byId("harness-sync-cleanup-body");
    var cleanupNote = byId("harness-sync-cleanup-note");
    var confirmScopeRow = byId("harness-sync-confirm-scope-row");
    var confirmScopeNames = byId("harness-sync-confirm-scope-names");
    var confirmCleanupCard = byId("harness-sync-confirm-cleanup");
    var confirmCleanupTitle = byId("harness-sync-confirm-cleanup-title");
    var confirmCleanupBody = byId("harness-sync-confirm-cleanup-body");
    var confirmRetainCard = byId("harness-sync-confirm-retain");
    var confirmRetainTitle = byId("harness-sync-confirm-retain-title");
    var confirmRetainText = byId("harness-sync-confirm-retain-text");
    var confirmBarText = byId("harness-sync-confirm-bar-text");
    var hasMCPUI = !!(mcpPanel || mcpGroups || mcpRowMeta || cleanupCard || confirmCleanupCard);
    var hasCleanupUI = !!(cleanupCard || cleanupBody);
    function toolLabel(tool) { return harnessToolLabel(tool); }
    function clear(el) { clearElement(el); }
    function setHidden(el, hidden) { setElementHidden(el, hidden); }
    function setText(el, text) { setElementText(el, text); }
    function shortPath(path) { return shortHarnessPath(path); }
    function showRootError(msg) {
      if (!errorBox) return;
      if (errorBoxText) errorBoxText.textContent = msg || "";
      else errorBox.textContent = msg || "";
      errorBox.hidden = !msg;
    }
    function setSkipSteps(skip) {
      if (confirmStepSub) confirmStepSub.hidden = !skip;
      if (resultStepSub) resultStepSub.hidden = !skip;
      if (tabs.confirm) {
        if (skip) tabs.confirm.setAttribute("aria-disabled", "true");
        else tabs.confirm.removeAttribute("aria-disabled");
      }
      if (tabs.result) {
        if (skip) tabs.result.setAttribute("aria-disabled", "true");
        else tabs.result.removeAttribute("aria-disabled");
      }
    }
    function setStep(step) {
      var order = ["preview", "confirm", "result"];
      var titles = { preview: "差异预览", confirm: "确认写入", result: "同步结果" };
      var stepIndex = order.indexOf(step);
      if (pageTitle) pageTitle.textContent = titles[step] || "同步配置";
      for (var name in panels) {
        if (!Object.prototype.hasOwnProperty.call(panels, name)) continue;
        setHidden(panels[name], name !== step);
        if (tabs[name]) {
          var idx = order.indexOf(name);
          if (name === step) { tabs[name].className = "on"; tabs[name].setAttribute("aria-current", "step"); }
          else if (stepIndex >= 0 && idx >= 0 && idx < stepIndex) { tabs[name].className = "done"; tabs[name].removeAttribute("aria-current"); }
          else { tabs[name].className = ""; tabs[name].removeAttribute("aria-current"); }
        }
      }
      if (loading) loading.hidden = true;
    }
    var state = {
      selection: { targets: [], contents: ["models", "mcp"], default_model: "", change_default_model: false, overwrite_unmanaged: false },
      preview: null,
      token: "",
      operationId: "",
      applying: false,
      confirmedTargets: [],
      confirmedContents: [],
      resultTargets: null,
      resultContents: null,
      resultSource: null,
      models: [],
      uncompared: [],
      unchangedFiles: [],
      busy: false,
      pollTimer: null,
      pollGeneration: 0,
      mcpScope: null,
      mcpDraft: { mode: "all", selected: [], order: [], touched: false, cleanup: [], restored: [] },
      mcpRefreshPending: false,
      mcpRefreshSeq: 0,
      mcpLoading: false,
      cleanupBusy: false,
      confirmedMCPMode: "",
      confirmedMCPServices: [],
      previewRequested: 0
    };
    if (root.getAttribute) {
      var scopeAttr = root.getAttribute("data-mcp-scope") || "";
      if (scopeAttr) {
        try { state.mcpScope = JSON.parse(scopeAttr); } catch (e) { state.mcpScope = null; }
      }
    }
    if (hasMCPUI && state.mcpScope) state.mcpDraft = mcpDraftFromScope(state.mcpScope);
    var modelOpts = defaultModelSelect ? defaultModelSelect.options || [] : [];
    for (var mi = 0; mi < modelOpts.length; mi++) {
      var mv = modelOpts[mi].value;
      if (mv) state.models.push(mv);
    }

    function scopeBoxes(attr) {
      var nodes = scopeDialog && scopeDialog.querySelectorAll ? scopeDialog.querySelectorAll("[" + attr + "]") : [];
      var list = [];
      for (var i = 0; i < nodes.length; i++) list.push(nodes[i]);
      return list;
    }
    var targetBoxes = scopeBoxes("data-harness-scope-target");
    var contentBoxes = scopeBoxes("data-harness-scope-content");
    function mcpContentBox() {
      for (var i = 0; i < contentBoxes.length; i++) if (contentBoxes[i].value === "mcp") return contentBoxes[i];
      return null;
    }
    function mcpScopeGroups() { return (state.mcpScope && state.mcpScope.groups) || []; }
    function mcpScopeOptions() {
      var out = [];
      var groups = mcpScopeGroups();
      for (var i = 0; i < groups.length; i++) {
        var options = (groups[i] && groups[i].options) || [];
        for (var j = 0; j < options.length; j++) {
          var option = options[j] || {};
          option._groupKey = groups[i].key || option.group || "";
          out.push(option);
        }
      }
      return out;
    }
    function mcpOptionKey(option) { return (option && (option.key || option.name)) || ""; }
    function mcpOptionName(option) { return (option && (option.name || option.key)) || ""; }
    function mcpEnabledOptionKeys() {
      var out = [];
      var options = mcpScopeOptions();
      for (var i = 0; i < options.length; i++) {
        if (options[i].disabled) continue;
        var key = mcpOptionKey(options[i]);
        if (key && out.indexOf(key) === -1) out.push(key);
      }
      return out;
    }
    function mcpDraftFromScope(scope) {
      var selected = [];
      var groups = (scope && scope.groups) || [];
      for (var i = 0; i < groups.length; i++) {
        var options = (groups[i] && groups[i].options) || [];
        for (var j = 0; j < options.length; j++) {
          var option = options[j] || {};
          if (!option.disabled && option.checked) {
            var key = mcpOptionKey(option);
            if (key && selected.indexOf(key) === -1) selected.push(key);
          }
        }
      }
      return {
        mode: (scope && scope.mode === "custom") ? "custom" : "all",
        selected: selected,
        restored: selected.slice(),
        touched: false,
        cleanup: []
      };
    }
    function mcpDraftFromSelection(sel) {
      if (!sel) return mcpDraftFromScope(state.mcpScope);
      var hasFields = Object.prototype.hasOwnProperty.call(sel, "mcp_mode") ||
        Object.prototype.hasOwnProperty.call(sel, "mcp_services") ||
        Object.prototype.hasOwnProperty.call(sel, "mcp_cleanup");
      if (!hasFields) return mcpDraftFromScope(state.mcpScope);
      var services = sel.mcp_services || [];
      var selected = [];
      for (var i = 0; i < services.length; i++) {
        var service = services[i];
        var name = typeof service === "string" ? service : (service && (service.name || service.key) || "");
        if (name && selected.indexOf(name) === -1) selected.push(name);
      }
      var cleanup = [];
      var list = sel.mcp_cleanup || [];
      for (var j = 0; j < list.length; j++) if (list[j] && cleanup.indexOf(list[j]) === -1) cleanup.push(list[j]);
      var mode = sel.mcp_mode === "all" ? "all" : "custom";
      if (!sel.mcp_mode && !cleanup.length && !services.length && state.mcpScope && state.mcpScope.mode === "all") mode = "all";
      return {
        mode: mode,
        selected: selected,
        restored: selected.slice(),
        touched: false,
        cleanup: cleanup
      };
    }
    function mcpSelectionSummary(sel) {
      if (!sel || !hasMCPUI) return "";
      var hasFields = sel.mcp_mode || sel.mcp_services || sel.mcp_cleanup;
      if (!hasFields) return "";
      var services = sel.mcp_services || [];
      var names = [];
      for (var i = 0; i < services.length; i++) {
        var service = services[i];
        if (typeof service === "string") names.push(service);
        else if (service) names.push(service.title || service.name || service.key || "");
      }
      var mode = sel.mcp_mode === "all" ? "全选" : "自选";
      var total = 0;
      if (state.mcpScope && state.mcpScope.total_count) total = state.mcpScope.total_count;
      else if (state.mcpScope) total = mcpEnabledOptionKeys().length;
      if (!total) total = services.length;
      var head = "MCP " + mode + " " + services.length + " / " + total;
      if (!services.length) return head;
      return head + " · " + names.join("、");
    }
    function mcpSelectionIsDynamic(sel) {
      if (!sel) return false;
      return Object.prototype.hasOwnProperty.call(sel, "mcp_mode") ||
        Object.prototype.hasOwnProperty.call(sel, "mcp_services") ||
        Object.prototype.hasOwnProperty.call(sel, "mcp_cleanup");
    }
    function mcpApplyFields(sel) {
      if (!hasMCPUI || !sel) return sel;
      var contents = sel.contents || [];
      var hasMCPContent = contents.indexOf("mcp") >= 0;
      var confirmedHadMCP = (state.confirmedContents || []).indexOf("mcp") >= 0 ||
        (state.confirmedMCPServices && state.confirmedMCPServices.length > 0) ||
        state.confirmedMCPMode !== "";
      if (!hasMCPContent && !confirmedHadMCP && !state.mcpDraft.touched) return sel;
      if (hasMCPContent) {
        sel.mcp_mode = state.mcpDraft.mode === "all" ? "all" : "custom";
        sel.mcp_services = sel.mcp_mode === "all" ? [] : state.mcpDraft.selected.slice();
      } else {
        sel.mcp_mode = "custom";
        sel.mcp_services = [];
      }
      sel.mcp_cleanup = (state.mcpDraft.cleanup || []).slice();
      return sel;
    }
    function readScope() {
      var targets = [];
      for (var i = 0; i < targetBoxes.length; i++) if (targetBoxes[i].checked) targets.push(targetBoxes[i].value);
      var contents = [];
      for (var j = 0; j < contentBoxes.length; j++) if (contentBoxes[j].checked) contents.push(contentBoxes[j].value);
      var changeDefault = !!(changeDefaultBox && changeDefaultBox.checked);
      var sel = {
        targets: targets,
        contents: contents,
        default_model: changeDefault && defaultModelSelect ? defaultModelSelect.value : "",
        change_default_model: changeDefault,
        overwrite_unmanaged: false
      };
      return mcpApplyFields(sel);
    }
    function writeScope(sel) {
      var targets = (sel && sel.targets) || [];
      var contents = (sel && sel.contents) || [];
      for (var i = 0; i < targetBoxes.length; i++) targetBoxes[i].checked = targets.indexOf(targetBoxes[i].value) >= 0;
      for (var j = 0; j < contentBoxes.length; j++) contentBoxes[j].checked = contents.indexOf(contentBoxes[j].value) >= 0;
      var changeDefault = !!(sel && sel.change_default_model);
      if (changeDefaultBox) changeDefaultBox.checked = changeDefault;
      if (defaultModelSelect) {
        defaultModelSelect.disabled = !changeDefault;
        if (sel && sel.default_model) defaultModelSelect.value = sel.default_model;
      }
      if (hasMCPUI && sel && (mcpSelectionIsDynamic(sel) || (state.mcpScope && state.mcpScope.groups))) {
        if (mcpSelectionIsDynamic(sel)) {
          var draft = mcpDraftFromSelection(sel);
          if (state.mcpDraft) draft.cleanup = (state.mcpDraft.cleanup || []).slice();
          state.mcpDraft = draft;
        }
        renderMCPScope();
      }
      updateScopeWarning();
    }
    function mcpUpdateModeButtons() {
      var mode = state.mcpDraft.mode === "all" ? "all" : "custom";
      if (mcpModeAllBtn) {
        mcpModeAllBtn.className = "btn harness-mcp-mode" + (mode === "all" ? " on" : "");
        mcpModeAllBtn.setAttribute("aria-selected", mode === "all" ? "true" : "false");
      }
      if (mcpModeCustomBtn) {
        mcpModeCustomBtn.className = "btn harness-mcp-mode" + (mode === "custom" ? " on" : "");
        mcpModeCustomBtn.setAttribute("aria-selected", mode === "custom" ? "true" : "false");
      }
      if (mcpModeHint) {
        mcpModeHint.textContent = mode === "all"
          ? "下次新增服务将默认勾选，确认后才会写入。"
          : "下次保留本次选择，新增服务需手动勾选。";
      }
    }
    function renderMCPScope() {
      if (!hasMCPUI) return;
      var scope = state.mcpScope;
      var draft = state.mcpDraft;
      mcpUpdateModeButtons();
      if (mcpGroups) clear(mcpGroups);
      var options = mcpScopeOptions();
      var total = 0;
      for (var i = 0; i < options.length; i++) if (!options[i].disabled) total++;
      var selectedCount = 0;
      for (var j = 0; j < (draft.selected || []).length; j++) {
        if (draft.mode === "all") break;
        var key = draft.selected[j];
        var match = false;
        for (var k = 0; k < options.length; k++) {
          if (!options[k].disabled && mcpOptionKey(options[k]) === key) { match = true; break; }
        }
        if (match) selectedCount++;
      }
      if (draft.mode === "all") {
        for (var a = 0; a < options.length; a++) if (!options[a].disabled) selectedCount++;
      }
      var mcpChecked = !mcpContentBox() || mcpContentBox().checked;
      if (mcpRowMeta) mcpRowMeta.textContent = "已选 " + (mcpChecked ? selectedCount : 0) + " / " + total;
      var groups = mcpScopeGroups();
      if (mcpGroups) {
        for (var gi = 0; gi < groups.length; gi++) {
          var group = groups[gi] || {};
          var groupEl = make("div", "harness-mcp-group");
          groupEl.setAttribute("data-harness-mcp-group", group.key || "");
          groupEl.appendChild(make("h4", "", group.label || ""));
          var groupOptions = group.options || [];
          for (var oi = 0; oi < groupOptions.length; oi++) {
            var option = groupOptions[oi] || {};
            var optionKey = mcpOptionKey(option);
            var label = make("label", "harness-mcp-option" + (option.disabled ? " is-disabled" : ""));
            label.setAttribute("data-harness-mcp-option", optionKey);
            var input = document.createElement("input");
            input.type = "checkbox";
            input.setAttribute("data-harness-mcp-checkbox", optionKey);
            input.value = optionKey;
            var isChecked = false;
            if (!option.disabled) {
              isChecked = draft.mode === "all" ? true : draft.selected.indexOf(optionKey) >= 0;
            }
            input.checked = isChecked;
            input.disabled = !!option.disabled;
            var mcpCheckbox = input;
            (function (keyValue, checkbox) {
              checkbox.addEventListener("change", function () {
                state.mcpDraft.touched = true;
                if (state.mcpDraft.mode === "all") {
                  state.mcpDraft.mode = "custom";
                  state.mcpDraft.selected = mcpEnabledOptionKeys();
                }
                var idx = state.mcpDraft.selected.indexOf(keyValue);
                if (checkbox.checked && idx < 0) state.mcpDraft.selected.push(keyValue);
                if (!checkbox.checked && idx >= 0) state.mcpDraft.selected.splice(idx, 1);
                state.mcpDraft.cleanup = [];
                renderMCPScope();
                updateScopeWarning();
              });
            })(optionKey, mcpCheckbox);
            label.appendChild(input);
            var copy = make("span", "harness-mcp-option-copy");
            var title = make("span", "harness-mcp-option-title", option.title || option.name || optionKey);
            if (option.is_new) title.appendChild(make("span", "badge info", "新增"));
            copy.appendChild(title);
            copy.appendChild(make("span", "harness-mcp-option-name", option.name || optionKey));
            if (option.reason) copy.appendChild(make("span", "harness-mcp-option-reason", option.reason));
            label.appendChild(copy);
            label.appendChild(make("span", "harness-mcp-option-path", option.path || ""));
            groupEl.appendChild(label);
          }
          if (group.key === "hub") groupEl.appendChild(make("p", "harness-mcp-hub-note", "即使取消独立服务，Hub 仍可能提供相同工具。"));
          mcpGroups.appendChild(groupEl);
        }
      }
      // Hub not reported: explain that it is not offered while existing entries remain.
      var extraText = "";
      if (scope && scope.status === "ready") {
        for (var s = 0; s < options.length; s++) {
          if (options[s].stale && String(options[s].reason || "").indexOf("未提供") >= 0) {
            extraText = "外部服务未提供，保留上次选择。受影响的条目暂不变更。";
            break;
          }
        }
        if (!extraText && scope.hub_reported === false && !scope.hub_failure) extraText = "Hub 未报告：暂不加入可选范围，保留已有条目。";
      }
      setText(mcpExtraNote, extraText);
      setHidden(mcpExtraNote, !extraText);
      if (mcpEmpty) {
        var empty = !!(scope && scope.status === "ready" && options.length === 0);
        mcpEmpty.textContent = "暂无可选服务。仅在完整比对后，才标记已失效的条目。";
        setHidden(mcpEmpty, !empty);
      }
      if (mcpStaleNote) {
        var stale = false;
        for (var st = 0; st < options.length; st++) if (options[st].stale) { stale = true; break; }
        if (stale) mcpStaleNote.textContent = "旧条目已失效，不计入可选数。可在预览中查看本地条目。";
        setHidden(mcpStaleNote, !stale);
      }
      if (mcpStatus) {
        if (state.mcpLoading) {
          mcpStatus.textContent = "正在获取 MCP 服务... 暂停相关操作，模型仍可单独预览。";
          setHidden(mcpStatus, false);
        } else if (scope && (scope.status === "unqueried" || scope.status === "stale")) {
          mcpStatus.textContent = scope.message || (scope.status === "stale" ? "尚未刷新服务目录，保留上次选择。" : "尚未查询 MCP 服务目录。");
          setHidden(mcpStatus, false);
        } else {
          mcpStatus.textContent = "";
          setHidden(mcpStatus, true);
        }
      }
      if (mcpFailureBox) {
        var failed = !!(scope && scope.status === "failed" && !state.mcpLoading);
        setHidden(mcpFailureBox, !failed);
        if (failed) {
          var failure = scope.failure || {};
          var reason = failure.reason || scope.message || "MCP 服务目录查询超时，请重试。";
          var title = failure.class || "目录查询超时";
          var text = "已保留原选择。本次不能据此移除服务。";
          if (String(reason).indexOf("无权") >= 0 || String(title).indexOf("权限") >= 0) {
            title = "无权限";
            text = "当前密钥无权查看目录。请检查密钥授权。";
          } else if (!options.length) {
            text = reason;
          }
          setText(mcpFailureTitle, title);
          setText(mcpFailureText, text);
          if (mcpRetryBtn) mcpRetryBtn.disabled = !!state.mcpRefreshPending || !!state.mcpLoading;
        }
      }
      var mcpCheckedNow = !mcpContentBox() || mcpContentBox().checked;
      if (mcpPanel) mcpPanel.hidden = !mcpCheckedNow;
      if (mcpStopped) {
        var confirmedOrDraft = !!(state.confirmedMCPMode !== "" || (state.confirmedMCPServices && state.confirmedMCPServices.length) ||
          (draft.restored && draft.restored.length) || (draft.selected && draft.selected.length) || (state.mcpScope && state.mcpScope.selected_count));
        setHidden(mcpStopped, mcpCheckedNow || !confirmedOrDraft);
      }
      updateScopeSelected();
    }
    function mcpRefresh() {
      if (!hasMCPUI || state.mcpRefreshPending) return;
      var seq = ++state.mcpRefreshSeq;
      state.mcpRefreshPending = true;
      state.mcpLoading = true;
      renderMCPScope();
      harnessRequest("POST", "/api/sync/mcp/refresh", {}, 20000).then(function (res) {
        if (seq !== state.mcpRefreshSeq) return;
        state.mcpRefreshPending = false;
        state.mcpLoading = false;
        if (res && res.ok && res.data && res.data.mcp_scope) {
          state.mcpScope = res.data.mcp_scope;
        }
        if (state.mcpScope) {
          var fresh = mcpDraftFromScope(state.mcpScope);
          var refreshFailed = state.mcpScope.status === "failed";
          var opts = mcpScopeOptions();
          if (refreshFailed && opts.length === 0) {
            // A failed directory refresh must not wipe the user's selection.
          } else if (!state.mcpDraft.touched || state.mcpDraft.mode === "all") {
            state.mcpDraft = fresh;
          } else {
            // Keep the user's custom picks that still exist; new items stay unchecked.
            var valid = {};
            for (var i = 0; i < opts.length; i++) if (!opts[i].disabled) valid[mcpOptionKey(opts[i])] = true;
            var kept = [];
            for (var j = 0; j < state.mcpDraft.selected.length; j++) if (valid[state.mcpDraft.selected[j]]) kept.push(state.mcpDraft.selected[j]);
            if (refreshFailed && kept.length === 0) {
              // Keep the selection visible until a retry succeeds or the user edits.
            } else {
              state.mcpDraft.selected = kept;
              state.mcpDraft.mode = "custom";
            }
          }
        }
        renderMCPScope();
        updateScopeCounts();
      }, function () {
        if (seq !== state.mcpRefreshSeq) return;
        state.mcpRefreshPending = false;
        state.mcpLoading = false;
        renderMCPScope();
      });
    }
    function clearScopeError() {
      if (scopeError) { scopeError.textContent = ""; scopeError.hidden = true; }
    }
    function showScopeError(msg) {
      if (scopeError) {
        scopeError.textContent = msg || "";
        scopeError.hidden = !msg;
        return;
      }
      if (scopeWarning) {
        scopeWarning.hidden = false;
        if (scopeWarningText) scopeWarningText.textContent = msg || "";
        else scopeWarning.textContent = msg || "";
      }
    }
    function mcpDraftChangedFromConfirmed(sel) {
      if (!hasMCPUI) return false;
      var confirmedMCP = (state.confirmedContents || []).indexOf("mcp") >= 0 || state.confirmedMCPMode !== "" || (state.confirmedMCPServices && state.confirmedMCPServices.length > 0);
      if (!confirmedMCP) return state.mcpDraft.touched;
      var hasMCPNow = (sel.contents || []).indexOf("mcp") >= 0;
      if (!hasMCPNow) return true;
      var mode = sel.mcp_mode === "all" ? "all" : "custom";
      if (state.confirmedMCPMode && state.confirmedMCPMode !== mode) return true;
      var oldNames = [];
      var confirmed = state.confirmedMCPServices || [];
      for (var i = 0; i < confirmed.length; i++) {
        var item = confirmed[i];
        var name = typeof item === "string" ? item : (item && (item.name || item.key) || "");
        if (name) oldNames.push(name);
      }
      var newNames = [];
      var services = sel.mcp_mode === "all" ? [] : (sel.mcp_services || []);
      if (sel.mcp_mode === "all") {
        var opts = mcpEnabledOptionKeys();
        newNames = opts;
      } else {
        for (var j = 0; j < services.length; j++) {
          var svc = services[j];
          var nm = typeof svc === "string" ? svc : (svc && (svc.name || svc.key) || "");
          if (nm) newNames.push(nm);
        }
      }
      if (oldNames.length !== newNames.length) return true;
      for (var k = 0; k < newNames.length; k++) if (oldNames.indexOf(newNames[k]) < 0) return true;
      return false;
    }
    function scopePendingMCPChange(sel) {
      if (!hasMCPUI) return false;
      if (mcpDraftChangedFromConfirmed(sel)) return true;
      if (state.mcpDraft && state.mcpDraft.cleanup && state.mcpDraft.cleanup.length) return true;
      var cleanup = state.preview && state.preview.cleanup;
      for (var i = 0; i < (cleanup || []).length; i++) {
        var candidate = cleanup[i];
        if (candidate && candidate.deletable && candidate.selected) return true;
      }
      return false;
    }
    function scopeCanApply(sel) {
      if (!sel) return false;
      var pendingMCP = scopePendingMCPChange(sel);
      if (!sel.targets || !sel.targets.length) return pendingMCP;
      if (sel.contents && sel.contents.length) return true;
      if (pendingMCP) return true;
      if (state.preview && (state.preview.cleanup || []).length) return true;
      return false;
    }
    function updateScopeSelected() {
      var sel = readScope();
      if (scopeSelected) scopeSelected.textContent = "已选 " + sel.targets.length + " 款工具";
      if (scopeApply) {
        var can = scopeCanApply(sel);
        scopeApply.disabled = !can;
        scopeApply.setAttribute("aria-disabled", can ? "false" : "true");
        var missingText = !sel.targets.length ? "请选择比对范围" : "请选择同步内容。";
        if (!can) {
          if (scopeError) {
            scopeError.textContent = missingText;
            scopeError.hidden = false;
          }
        } else if (scopeError && (scopeError.textContent === "请选择比对范围" || scopeError.textContent === "请选择同步内容。")) {
          scopeError.textContent = "";
          scopeError.hidden = true;
        }
      }
    }
    function updateScopeWarning() {
      var sel = readScope();
      var prev = state.confirmedTargets || [];
      var hasConfirmed = prev.length > 0;
      var prevAuto = harnessAutoRestoreTools(prev);
      var nextAuto = harnessAutoRestoreTools(sel.targets);
      var autoChanged = hasConfirmed && !sameHarnessToolSet(prevAuto, nextAuto);
      var selectionChanged = hasConfirmed && (!sameHarnessToolSet(prev, sel.targets) || !sameHarnessToolSet(state.confirmedContents || [], sel.contents));
      if (hasMCPUI) selectionChanged = selectionChanged || mcpDraftChangedFromConfirmed(sel);
      if (scopeSubtitle) scopeSubtitle.textContent = "取消勾选会停止后续同步和恢复，已写入的条目默认保留。" + harnessRecoverySentence(sel.targets);
      if (scopeWarning) scopeWarning.hidden = !autoChanged;
      if (scopeWarningTitle && autoChanged) {
        var dropped = [], added = [];
        for (var i = 0; i < prevAuto.length; i++) if (nextAuto.indexOf(prevAuto[i]) < 0) dropped.push(prevAuto[i]);
        for (var j = 0; j < nextAuto.length; j++) if (prevAuto.indexOf(nextAuto[j]) < 0) added.push(nextAuto[j]);
        scopeWarningTitle.textContent = (dropped.length && !added.length) ? "下次重建的自动恢复范围将缩小" : "下次重建的自动恢复范围将改变";
      }
      if (scopeWarningText && autoChanged) {
        var droppedTools = [], addedTools = [];
        for (var k = 0; k < prevAuto.length; k++) if (nextAuto.indexOf(prevAuto[k]) < 0) droppedTools.push(prevAuto[k]);
        for (var m = 0; m < nextAuto.length; m++) if (prevAuto.indexOf(nextAuto[m]) < 0) addedTools.push(nextAuto[m]);
        if (droppedTools.length && !addedTools.length && nextAuto.length > 0) {
          scopeWarningText.textContent = "确认后，下次重建时将只自动恢复 " + harnessToolNameList(nextAuto) + "；" + harnessToolNameList(droppedTools) + " 不会自动恢复。当前已写入的文件不会被删除，Claude Code 始终需手动同步。";
        } else {
          scopeWarningText.textContent = "确认后，" + harnessRecoverySentence(sel.targets) + "当前已写入的文件不会被删除。";
        }
      }
      if (scopeRestore) scopeRestore.hidden = !(autoChanged || selectionChanged) && !(hasMCPUI && mcpDraftChangedFromConfirmed(sel));
      updateScopeSelected();
      if (hasMCPUI) {
        var box = mcpContentBox();
        if (box) {
          if (mcpPanel) mcpPanel.hidden = !box.checked;
          if (mcpStopped) {
            var confirmedOrDraft = !!(state.confirmedMCPMode !== "" || (state.confirmedMCPServices && state.confirmedMCPServices.length) ||
              (state.mcpDraft.restored && state.mcpDraft.restored.length) || (state.mcpDraft.selected && state.mcpDraft.selected.length));
            setHidden(mcpStopped, box.checked || !confirmedOrDraft);
          }
        }
      }
    }
    function updateScopeCounts() {
      var preview = state.preview;
      for (var i = 0; i < targetBoxes.length; i++) {
        var tool = targetBoxes[i].value;
        var count = 0;
        if (preview && preview.targets) {
          for (var j = 0; j < preview.targets.length; j++) {
            if (preview.targets[j].tool === tool) count = preview.targets[j].changed_files || 0;
          }
        }
        var holder = scopeDialog && scopeDialog.querySelector ? scopeDialog.querySelector('[data-harness-scope-count="' + tool + '"]') : null;
        if (holder) setText(holder, count > 0 ? count + " 个文件变化" : "无变化");
      }
      if (hasMCPUI) renderMCPScope();
    }
    function opLabel(file) {
      if (!file.existed && ((file.added || 0) > 0 || (file.updated || 0) > 0 || file.changed)) return "新建";
      if (file.existed && (file.removed || 0) > 0 && !(file.added || 0) && !(file.updated || 0)) return "删除";
      return "更新";
    }
    function afterText(file) {
      var parts = [];
      if (file.added) parts.push("新增 " + file.added + " 项");
      if (file.updated) parts.push("更新 " + file.updated + " 项");
      if (file.removed) parts.push("删除 " + file.removed + " 项");
      if (file.generate_on_write) parts.push("写入时生成");
      return parts.length ? parts.join("，") : (file.note || "已与 Magpie 一致");
    }
    function fileCounts(plan) { return "本地 " + (plan.existed ? "已有" : "缺失") + " → 同步后 " + (plan.generate_on_write ? "生成配置" : "一致"); }
    function renderSourceMeta(source) {
      if (!sourceMeta || !source) return;
      clear(sourceMeta);
      var target = source.target || source.Target || "";
      var first = make("span", "", "Magpie" + (target ? " · " + target : ""));
      sourceMeta.appendChild(first);
      if (source.query_ready) {
        sourceMeta.appendChild(make("span", "harness-meta-sep", " ｜ "));
        sourceMeta.appendChild(make("span", "", "密钥可用"));
      }
      if (source.models_ready) {
        sourceMeta.appendChild(make("span", "harness-meta-sep", " ｜ "));
        sourceMeta.appendChild(make("span", "", (source.models_count || 0) + " 个模型"));
      }
      if (source.models_at_text || source.models_at) {
        sourceMeta.appendChild(make("span", "harness-meta-sep", " ｜ "));
        sourceMeta.appendChild(make("span", "", (source.models_at_text || source.models_at) + " 更新"));
      }
    }
    function setBusy(on) {
      state.busy = !!on;
      if (repreviewBtn) repreviewBtn.disabled = !!on;
      if (errorRetry) errorRetry.disabled = !!on;
      if (uncomparedRetry) uncomparedRetry.disabled = !!on;
      if (scopeOpen) scopeOpen.disabled = !!on;
      if (scopeOpenClean) scopeOpenClean.disabled = !!on;
    }
    function updateUnchangedToggle() {
      var count = String((state.unchangedFiles || []).length);
      var open = !!(unchangedWrap && unchangedWrap.open);
      if (unchangedLabel) unchangedLabel.textContent = open ? "收起未变化的文件（" + count + "）" : "查看未变化的文件";
      if (unchangedCount) {
        unchangedCount.textContent = count;
        unchangedCount.hidden = open || count === "0";
      }
    }
    function previewCleanupCandidates(preview) { return (preview && preview.cleanup) || []; }
    function cleanupSelectedIdsFromCandidates(list) {
      var out = [];
      for (var i = 0; i < (list || []).length; i++) {
        var c = list[i] || {};
        if (c.deletable && c.selected) out.push(c.id);
      }
      return out;
    }
    function cleanupRetainedCandidates(list) {
      var out = [];
      for (var i = 0; i < (list || []).length; i++) {
        var c = list[i] || {};
        if (!(c.deletable && c.selected)) out.push(c);
      }
      return out;
    }
    function cleanupStatusText(c) {
      if (!c) return "";
      var reason = String(c.reason || "");
      if (c.deletable) return c.selected ? "已勾选 · 受管且未修改" : "已取消 · 受管且未修改";
      if (reason.indexOf("修改") >= 0) return "已失效 · 用户已修改（" + reason + "）";
      if (reason.indexOf("无法确认") >= 0) return "已失效 · 归属不明（" + reason + "）";
      return reason || "已失效 · 归属不明";
    }
    function renderPreviewCleanup(preview) {
      if (!hasCleanupUI) return;
      var list = previewCleanupCandidates(preview);
      var card = cleanupCard || confirmCleanupCard;
      if (card) setHidden(card, list.length === 0);
      var deleted = cleanupSelectedIdsFromCandidates(list);
      var retained = cleanupRetainedCandidates(list);
      if (cleanupDeleteCount) cleanupDeleteCount.textContent = String(deleted.length);
      if (cleanupRetainCount) cleanupRetainCount.textContent = String(retained.length);
      if (cleanupBody) clear(cleanupBody);
      if (cleanupBody) {
        for (var i = 0; i < list.length; i++) {
          var c = list[i] || {};
          var tr = document.createElement("tr");
          tr.setAttribute("data-harness-cleanup-row", c.id || "");
          tr.setAttribute("data-harness-cleanup-tool", c.tool || "");
          var tdTool = make("td", "");
          tdTool.appendChild(harnessToolCell(c.tool));
          tr.appendChild(tdTool);
          var tdFile = make("td", "");
          var code = make("code", "", shortPath(c.file));
          code.title = c.file || "";
          tdFile.appendChild(code);
          tr.appendChild(tdFile);
          var tdService = make("td", "");
          var serviceWrap = make("span", "harness-cleanup-service");
          serviceWrap.appendChild(make("code", "", c.service || ""));
          if (c.title && c.title !== c.service) serviceWrap.appendChild(make("span", "muted", c.title));
          tdService.appendChild(serviceWrap);
          tr.appendChild(tdService);
          var tdStatus = make("td", "");
          var status = make("span", "harness-cleanup-status" + (c.deletable ? "" : " muted"), cleanupStatusText(c));
          tdStatus.appendChild(status);
          tr.appendChild(tdStatus);
          var tdAction = make("td", "");
          if (c.deletable) {
            var label = make("label", "harness-cleanup-check");
            var input = document.createElement("input");
            input.type = "checkbox";
            input.checked = !!c.selected;
            input.setAttribute("data-harness-cleanup-checkbox", c.id || "");
            input.disabled = !!state.cleanupBusy;
            var cleanupCheckbox = input;
            (function (candidateId, checkbox) {
              checkbox.addEventListener("change", function () {
                if (state.cleanupBusy) return;
                var current = previewCleanupCandidates(state.preview);
                var ids = [];
                for (var k = 0; k < current.length; k++) {
                  var item = current[k] || {};
                  if (!item.deletable) continue;
                  if (item.id === candidateId) {
                    if (checkbox.checked) ids.push(item.id);
                  } else if (item.selected) {
                    ids.push(item.id);
                  }
                }
                state.mcpDraft.cleanup = ids.slice();
                state.cleanupBusy = true;
                if (checkbox) checkbox.disabled = true;
                if (toConfirm) toConfirm.disabled = true;
                if (previewBar) previewBar.textContent = "正在重新核对删除项…";
                var base = (state.preview && state.preview.selection) || state.selection || {};
                var next = {};
                for (var key in base) if (Object.prototype.hasOwnProperty.call(base, key)) next[key] = base[key];
                next.targets = (base.targets || []).slice();
                next.contents = (base.contents || []).slice();
                next.mcp_cleanup = ids.slice();
                if (hasMCPUI && next.mcp_mode === undefined) {
                  next.mcp_mode = state.mcpDraft.mode === "all" ? "all" : "custom";
                  next.mcp_services = state.mcpDraft.selected.slice();
                }
                runPreview(next, state.token || "");
              });
            })(c.id, cleanupCheckbox);
            label.appendChild(input);
            label.appendChild(make("span", "", "删除"));
            tdAction.appendChild(label);
          } else {
            tdAction.appendChild(make("span", "badge m", "仅保留"));
            if (c.reason) tdStatus.title = c.reason;
          }
          tr.appendChild(tdAction);
          cleanupBody.appendChild(tr);
        }
      }
      if (cleanupWarning) {
        var warn = "";
        if (list.length && retained.length && !deleted.length) warn = "";
        cleanupWarning.hidden = !warn;
        cleanupWarning.textContent = warn;
      }
      if (hasCleanupUI && state.mcpDraft) state.mcpDraft.cleanup = deleted.slice();
      if (mcpStaleNote && list.length) {
        mcpStaleNote.textContent = "旧条目已失效，不计入可选数。可在预览中查看本地条目。";
        setHidden(mcpStaleNote, false);
      }
    }
    function renderPreview(preview, token, unchanged) {
      state.preview = preview;
      state.token = token || "";
      state.resultTargets = null;
      state.resultContents = null;
      state.resultSource = null;
      state.uncompared = [];
      setBusy(false);
      setHidden(uncompared, true);
      setHidden(loading, true);
      setStep("preview");
      showRootError("");
      renderSourceMeta(preview && preview.source);
      var changed = 0;
      var addedFiles = 0;
      var updatedFiles = 0;
      var changedTools = 0;
      var selection = (preview && preview.selection) || state.selection || {};
      var previewContents = selection.contents || (state.selection && state.selection.contents) || [];
      var selectedTargets = selection.targets || [];
      var previewDynamicMCP = !!(hasMCPUI && preview && preview.selection && mcpSelectionIsDynamic(preview.selection));
      var previewScopeOnly = !!(preview && preview.scope_only);
      var previewScopeChanged = !!(preview && preview.scope_changed && preview.confirmable !== false);
      var scopeEmpty = (!selectedTargets.length || !previewContents.length) && !previewScopeOnly && !previewScopeChanged;
      if (previewHint) previewHint.textContent = harnessPreviewScopeHint(previewContents);
      var previewCleanup = previewCleanupCandidates(preview);
      if (hasCleanupUI) {
        state.cleanupBusy = false;
        renderPreviewCleanup(preview);
      }
      if (diffBody) clear(diffBody);
      var unchangedFiles = [];
      var warnings = (preview && preview.warnings) || [];
      var blockedReason = "";
      for (var i = 0; i < (preview && preview.targets ? preview.targets.length : 0); i++) {
        var target = preview.targets[i];
        if (target.blocked) blockedReason = target.blocked_reason || (target.refusals && target.refusals[0] && target.refusals[0].reason) || "配置无法安全写入";
        var toolChanged = 0;
        for (var j = 0; j < (target.files || []).length; j++) {
          var file = target.files[j];
          if (!file.changed) { unchangedFiles.push({ tool: target.tool, file: file }); continue; }
          changed++;
          toolChanged++;
          if (!file.existed) addedFiles++; else updatedFiles++;
          if (!diffBody) continue;
          var tr = document.createElement("tr");
          tr.setAttribute("data-harness-diff-tool", target.tool);
          tr.setAttribute("data-harness-diff-path", file.path || "");
          var tdTool = make("td", "");
          tdTool.setAttribute("data-label", "工具");
          tdTool.appendChild(harnessToolCell(target.tool));
          tr.appendChild(tdTool);
          var tdPath = make("td", "");
          tdPath.setAttribute("data-label", "配置文件");
          var code = make("code", "", shortPath(file.path));
          code.title = file.path || "";
          tdPath.appendChild(code);
          if (file.blocked && file.refusal) tdPath.appendChild(make("span", "badge err", file.refusal.reason || "无法写入"));
          tr.appendChild(tdPath);
          var tdOp = make("td", "");
          tdOp.setAttribute("data-label", "操作");
          var op = opLabel(file);
          tdOp.appendChild(make("span", "harness-op-badge" + (op === "新建" ? " add" : (op === "删除" ? " del" : "")), op));
          tr.appendChild(tdOp);
          var tdAfter = make("td", "");
          tdAfter.setAttribute("data-label", "本地 → 同步后");
          var after = make("div", "harness-diff-after");
          after.appendChild(make("strong", "", harnessAfterHeadline(file, preview)));
          after.appendChild(make("span", "", harnessAfterDetail(file, preview) || afterText(file)));
          tdAfter.appendChild(after);
          tr.appendChild(tdAfter);
          diffBody.appendChild(tr);
        }
        if (toolChanged > 0) changedTools++;
      }
      if (diffCount) diffCount.textContent = changed + " 个文件有变化";
      var hasChanges = !!(preview && preview.has_changes) && changed > 0;
      var recheck = !!(preview && preview.recheck_required);
      var cleanState = !scopeEmpty && !hasChanges && !blockedReason && !recheck;
      var showClean = cleanState || scopeEmpty;
      var mcpSummary = previewDynamicMCP ? mcpSelectionSummary(preview.selection) : "";
      var cleanupSelectedCount = cleanupSelectedIdsFromCandidates(previewCleanup).length;
      var onlyCleanupCandidates = !hasChanges && !previewScopeOnly && previewCleanup.length > 0;
      var scopeOnlyAllowed = previewScopeOnly || (preview && preview.scope_changed && preview.confirmable !== false && !hasChanges);
      if (previewSummary) {
        if (hasChanges) {
          var sum = "涉及 " + changedTools + " 款工具 · 新建 " + addedFiles + " 个，更新 " + updatedFiles + " 个";
          if (mcpSummary) sum += " · " + mcpSummary;
          previewSummary.textContent = sum;
        } else if (recheck) previewSummary.textContent = "文件状态已变化，需要重新预览核对。";
        else if (previewScopeOnly) previewSummary.textContent = "仅改变恢复范围" + (mcpSummary ? " · " + mcpSummary : "");
        else if (onlyCleanupCandidates) previewSummary.textContent = "暂无变更" + (mcpSummary ? " · " + mcpSummary : "");
        else if (previewDynamicMCP && !scopeEmpty) previewSummary.textContent = blockedReason ? "存在无法安全写入的文件" : ("所有工具配置均已是最新" + (mcpSummary ? " · " + mcpSummary : ""));
        else previewSummary.textContent = blockedReason ? "存在无法安全写入的文件" : (scopeEmpty ? "请选择比对范围" : "");
      }
      if (previewWarning) {
        var warnParts = [];
        if (blockedReason) warnParts.push(blockedReason);
        if (warnings.length) warnParts.push(warnings.join(" "));
        var warnText = warnParts.join(" ");
        previewWarning.hidden = !warnText;
        previewWarning.textContent = warnText;
      }
      if (diffHead) diffHead.hidden = showClean;
      if (diffTableWrap) diffTableWrap.hidden = changed === 0;
      if (clean) clean.hidden = !showClean;
      if (cleanTitle) {
        if (scopeEmpty) cleanTitle.textContent = "请选择比对范围";
        else if (previewScopeOnly) cleanTitle.textContent = "仅改变恢复范围，配置文件保持不变";
        else if (onlyCleanupCandidates) cleanTitle.textContent = "暂无变更";
        else if (previewDynamicMCP && !hasChanges) cleanTitle.textContent = "暂无变更";
        else cleanTitle.textContent = "当前范围内的配置已是最新，无需同步";
      }
      if (cleanIcon) cleanIcon.className = "harness-clean-icon" + (scopeEmpty ? " is-warn" : "");
      if (cleanIconUse) cleanIconUse.setAttribute("href", scopeEmpty ? "#i-alert" : "#i-check");
      if (scopeOpenClean) scopeOpenClean.className = scopeEmpty ? "btn primary" : "btn";
      if (diffCard) diffCard.className = "card harness-sync-card harness-diff-card" + (showClean ? " is-clean" : "") + (unchangedFiles.length ? " has-unchanged" : "");
      if (unchangedWrap) {
        unchangedWrap.open = false;
        unchangedWrap.hidden = unchangedFiles.length === 0;
      }
      if (unchangedList) {
        clear(unchangedList);
        var groupOrder = [];
        var groups = {};
        for (var u = 0; u < unchangedFiles.length; u++) {
          var key = unchangedFiles[u].tool || "";
          if (!groups[key]) { groups[key] = []; groupOrder.push(key); }
          groups[key].push(unchangedFiles[u].file || {});
        }
        for (var g = 0; g < groupOrder.length; g++) {
          var toolKey = groupOrder[g];
          var groupLi = make("li", "harness-unchanged-group");
          groupLi.appendChild(make("strong", "harness-unchanged-tool", toolLabel(toolKey)));
          var pathList = make("ul", "harness-unchanged-paths");
          for (var f = 0; f < groups[toolKey].length; f++) {
            var fileItem = groups[toolKey][f];
            var pLi = make("li", "");
            var pathCode = make("code", "", shortPath(fileItem.path));
            pathCode.title = fileItem.path || "";
            pLi.appendChild(pathCode);
            pathList.appendChild(pLi);
          }
          groupLi.appendChild(pathList);
          unchangedList.appendChild(groupLi);
        }
      }
      state.unchangedFiles = unchangedFiles;
      updateUnchangedToggle();
      state.previewAdded = addedFiles;
      state.previewUpdated = updatedFiles;
      var confirmablePreview = !!(preview && (preview.confirmable || (hasChanges && !previewDynamicMCP) || previewScopeOnly || (hasChanges && !preview.confirmable === false)));
      if (preview && Object.prototype.hasOwnProperty.call(preview, "confirmable")) confirmablePreview = !!preview.confirmable;
      var allowConfirm = !blockedReason && confirmablePreview && (hasChanges || scopeOnlyAllowed || cleanupSelectedCount > 0);
      if (previewDynamicMCP && !hasChanges && !scopeOnlyAllowed && !cleanupSelectedCount) allowConfirm = false;
      if (preview && preview.confirmable === false) allowConfirm = false;
      setSkipSteps(cleanState && !allowConfirm);
      if (previewBar) {
        if (previewScopeOnly) previewBar.textContent = "仅改变恢复范围，配置文件保持不变。";
        else if (onlyCleanupCandidates && !cleanupSelectedCount) previewBar.textContent = "选择后才能确认。";
        else if (!hasChanges && previewDynamicMCP && !previewCleanup.length && !blockedReason && !scopeOnlyAllowed) previewBar.textContent = "请选择同步内容。";
        else if (!hasChanges && previewDynamicMCP && !scopeOnlyAllowed) previewBar.textContent = "当前仅预览，尚未保存范围或写入文件。";
        else if (previewDynamicMCP || hasCleanupUI) previewBar.textContent = hasChanges ? "当前仅预览，尚未保存范围或写入文件。" : "当前无需写入文件。";
        else previewBar.textContent = hasChanges ? "当前仅预览，尚未写入文件。" : "当前无需写入文件。";
      }
      if (previewActions) previewActions.hidden = showClean && !allowConfirm && !onlyCleanupCandidates;
      if (toConfirm) {
        toConfirm.hidden = !allowConfirm;
        toConfirm.disabled = !allowConfirm || !!state.cleanupBusy;
      }
      updateScopeCounts();
      renderConfirm(preview, hasChanges);
    }
    function previewSelectionAndWarnings(preview) { return false; }
    function confirmDetail(file, preview) {
      var kind = harnessFileKind(file && file.path);
      var models = harnessModelCount(preview);
      if (kind === "mcp") {
        if (hasMCPUI && preview && preview.selection && mcpSelectionIsDynamic(preview.selection)) {
          var services = preview.selection.mcp_services || [];
          if (services.length) return { type: "MCP", detail: services.length + " 项服务的地址与认证头" };
          return { type: "MCP", detail: "清理本地 MCP 配置" };
        }
        return { type: "MCP", detail: "4 项服务的地址与认证头" };
      }
      if (kind === "claude-settings") {
        return { type: "模型和网关", detail: (models || 0) + " 个模型、网关地址与密钥" };
      }
      var parts = [];
      if (file.added) parts.push("新增 " + file.added + " 项");
      if (file.updated) parts.push("更新 " + file.updated + " 项");
      if (file.removed) parts.push("删除 " + file.removed + " 项");
      var type = (kind === "models" || kind === "dsh-patch") ? "模型目录" : "配置文件";
      return { type: type, detail: parts.length ? parts.join("，") + "，保留当前默认模型" : "更新配置内容，保留当前默认模型" };
    }
    function confirmMCPSelectedNames(preview) {
      var sel = preview && preview.selection;
      if (!sel) return [];
      var services = sel.mcp_services || [];
      var names = [];
      for (var i = 0; i < services.length; i++) {
        var svc = services[i];
        if (typeof svc === "string") names.push(svc);
        else if (svc) names.push(svc.title || svc.name || svc.key || "");
      }
      if (!names.length && sel.mcp_mode === "all" && state.mcpScope) {
        var opts = mcpScopeOptions();
        for (var j = 0; j < opts.length; j++) if (!opts[j].disabled) names.push(opts[j].title || opts[j].name || "");
      }
      return names;
    }
    function renderConfirm(preview, hasChanges) {
      if (confirmFiles) clear(confirmFiles);
      var count = 0;
      var tools = {};
      var toolCount = 0;
      var selected = (preview && preview.selection && preview.selection.targets) || state.selection.targets || [];
      var previewDynamicMCP = !!(hasMCPUI && preview && preview.selection && mcpSelectionIsDynamic(preview.selection));
      var previewScopeOnly = !!(preview && preview.scope_only) || (!hasChanges && preview && preview.scope_changed && preview.confirmable !== false);
      var cleanupList = previewCleanupCandidates(preview);
      var deleteList = [];
      var retainList = cleanupRetainedCandidates(cleanupList);
      for (var d = 0; d < cleanupList.length; d++) if (cleanupList[d].deletable && cleanupList[d].selected) deleteList.push(cleanupList[d]);
      for (var i = 0; i < (preview && preview.targets ? preview.targets.length : 0); i++) {
        var target = preview.targets[i];
        for (var j = 0; j < (target.files || []).length; j++) {
          var file = target.files[j];
          if (!file.changed) continue;
          count++;
          if (!tools[target.tool]) { tools[target.tool] = true; toolCount++; }
          if (!confirmFiles) continue;
          var tr = document.createElement("tr");
          tr.setAttribute("data-harness-confirm-tool", target.tool);
          var tdTool = make("td", "");
          tdTool.appendChild(harnessToolCell(target.tool));
          tr.appendChild(tdTool);
          var tdPath = make("td", "");
          var code = make("code", "", shortPath(file.path));
          code.title = file.path || "";
          tdPath.appendChild(code);
          tr.appendChild(tdPath);
          var tdOp = make("td", "");
          var op = opLabel(file);
          tdOp.appendChild(make("span", "harness-op-badge" + (op === "新建" ? " add" : (op === "删除" ? " del" : "")), op));
          tr.appendChild(tdOp);
          var tdContent = make("td", "");
          var content = confirmDetail(file, preview);
          var wrap = make("div", "harness-confirm-content");
          wrap.appendChild(make("strong", "", content.type));
          wrap.appendChild(make("span", "", content.detail));
          tdContent.appendChild(wrap);
          tr.appendChild(tdContent);
          confirmFiles.appendChild(tr);
        }
      }
      var gateway = harnessGateway(preview);
      var mcpSummary = previewDynamicMCP ? mcpSelectionSummary(preview.selection) : "";
      if (confirmSummary) {
        clear(confirmSummary);
        if (previewScopeOnly && deleteList.length === 0 && count === 0) {
          confirmSummary.appendChild(make("strong", "", "配置文件保持不变"));
          var scopeSub = make("span", "harness-confirm-sub", "仅改变恢复范围");
          confirmSummary.appendChild(scopeSub);
        } else if (deleteList.length > 0 && previewScopeOnly && count === 0 && (preview.selection.mcp_services || []).length === 0) {
          confirmSummary.appendChild(make("strong", "", "删除最后 " + deleteList.length + " 项本地 MCP 配置"));
          var lastSub = make("span", "harness-confirm-sub", "不新增服务");
          confirmSummary.appendChild(lastSub);
        } else if (count > 0) {
          if (previewDynamicMCP) {
            confirmSummary.appendChild(make("strong", "", "将更新 " + count + " 个配置文件"));
            var sub = toolCount + " 款工具" + (mcpSummary ? " · " + mcpSummary : "") + (gateway ? " · Magpie " + gateway : "");
            confirmSummary.appendChild(make("span", "harness-confirm-sub", sub));
          } else {
            confirmSummary.appendChild(make("strong", "", "将写入 " + count + " 个文件"));
            confirmSummary.appendChild(make("span", "harness-confirm-sub", toolCount + " 款工具 · Magpie" + (gateway ? " · " + gateway : "")));
          }
        } else if (deleteList.length > 0) {
          confirmSummary.appendChild(make("strong", "", "将删除 " + deleteList.length + " 项本地 MCP 配置"));
          confirmSummary.appendChild(make("span", "harness-confirm-sub", "不新增服务"));
        } else {
          confirmSummary.textContent = "将写入配置文件";
        }
      }
      if (confirmScopeRow) {
        var names = previewDynamicMCP ? confirmMCPSelectedNames(preview) : [];
        setHidden(confirmScopeRow, !previewDynamicMCP);
        if (previewDynamicMCP) {
          clear(confirmScopeNames);
          confirmScopeNames.textContent = names.length ? names.join("、") : "不写入 MCP 服务";
        }
      }
      if (hasCleanupUI) {
        if (confirmCleanupBody) clear(confirmCleanupBody);
        if (confirmCleanupCard) setHidden(confirmCleanupCard, deleteList.length === 0);
        if (confirmCleanupTitle) confirmCleanupTitle.textContent = "将删除 " + deleteList.length + " 项本地 MCP 配置";
        if (confirmCleanupBody) {
          for (var cd = 0; cd < deleteList.length; cd++) {
            var item = deleteList[cd];
            var dtr = document.createElement("tr");
            dtr.setAttribute("data-harness-confirm-cleanup-row", item.id || "");
            var dtdTool = make("td", "");
            dtdTool.appendChild(harnessToolCell(item.tool));
            dtr.appendChild(dtdTool);
            var dtdFile = make("td", "");
            var dcode = make("code", "", shortPath(item.file));
            dcode.title = item.file || "";
            dtdFile.appendChild(dcode);
            dtr.appendChild(dtdFile);
            var dtdOp = make("td", "");
            dtdOp.appendChild(make("span", "badge err", "删除"));
            dtr.appendChild(dtdOp);
            var dtdSvc = make("td", "");
            dtdSvc.appendChild(make("strong", "", item.title || item.service || ""));
            dtdSvc.appendChild(make("code", "muted", item.service || ""));
            dtr.appendChild(dtdSvc);
            confirmCleanupBody.appendChild(dtr);
          }
        }
        if (confirmRetainCard) setHidden(confirmRetainCard, retainList.length === 0);
        if (confirmRetainTitle) confirmRetainTitle.textContent = "保留 " + retainList.length + " 项本地配置";
        if (confirmRetainText) {
          if (!retainList.length) {
            confirmRetainText.textContent = "";
          } else {
            var byTool = {};
            for (var r = 0; r < retainList.length; r++) {
              var rTool = toolLabel(retainList[r].tool);
              if (!byTool[rTool]) byTool[rTool] = [];
              byTool[rTool].push(retainList[r].title || retainList[r].service || "");
            }
            var toolParts = [];
            for (var t in byTool) if (Object.prototype.hasOwnProperty.call(byTool, t)) toolParts.push(t + " 的 " + byTool[t].join("、"));
            var firstLine = toolParts.join("，") + "仍留在本地，客户端可能继续加载。";
            var restoreTargets = (preview && preview.selection && preview.selection.targets) || selected || [];
            var auto = harnessAutoRestoreTools(restoreTargets);
            var autoLabel = auto.length ? harnessToolNameList(auto) : "所选工具";
            var selectedCount = 0;
            var svcs = (preview && preview.selection && preview.selection.mcp_services) || [];
            if (svcs.length) selectedCount = svcs.length;
            else if (preview && preview.selection && preview.selection.mcp_mode === "all") selectedCount = mcpEnabledOptionKeys().length;
            var secondLine = "下次重建时，" + autoLabel + "只恢复本次确认且仍有效的 " + selectedCount + " 项服务。";
            if (!auto.length) secondLine = "下次重建时不会自动重新写入 MCP 服务。";
            confirmRetainText.textContent = firstLine + " " + secondLine;
          }
        }
      }
      if (confirmBarText) {
        if (previewScopeOnly) confirmBarText.textContent = "确认后保存恢复范围，配置文件保持不变。";
        else if (deleteList.length > 0) confirmBarText.textContent = "确认后保存自选范围并更新文件，删除 " + deleteList.length + " 项本地配置。";
        else confirmBarText.textContent = "仅写入清单中的文件。来源或文件有变化时，需重新预览。";
      }
      if (confirmSubmit) {
        if (!state.applying) {
          if (deleteList.length > 0) {
            confirmSubmit.textContent = (previewScopeOnly || count === 0 ? "确认变更范围并删除 " : "确认写入并删除 ") + deleteList.length + " 项";
          } else if (previewScopeOnly) {
            confirmSubmit.textContent = "确认范围变更";
          } else {
            confirmSubmit.textContent = "确认写入";
          }
        }
      }
      var warningFiles = harnessClaudeWarningFiles(preview);
      if (claudeWarnFiles) {
        clear(claudeWarnFiles);
        for (var w = 0; w < warningFiles.length; w++) {
          var wli = make("li", "");
          var wico = make("span", "harness-file-ico");
          wico.innerHTML = '<svg class="ico"><use href="#i-lock"></use></svg>';
          wli.appendChild(wico);
          wli.appendChild(make("code", "", warningFiles[w].path));
          wli.appendChild(make("span", "muted", warningFiles[w].label));
          claudeWarnFiles.appendChild(wli);
        }
      }
      if (claudeWarn) claudeWarn.hidden = !(warningFiles.length && (hasChanges || count > 0 || deleteList.length > 0));
      if (rebuildNoteText) rebuildNoteText.textContent = harnessRecoverySentence(selected);
      confirmErrorHidden();
    }
    function confirmErrorHidden() { setHidden(confirmError, true); }
    function showConfirmError(msg) {
      if (!confirmError) return;
      confirmError.textContent = msg || "";
      confirmError.hidden = !msg;
    }
    function setApplying(on, text) {
      state.applying = !!on;
      if (confirmSubmit) confirmSubmit.disabled = !!on;
      if (repreviewBtn) repreviewBtn.disabled = !!on || state.busy;
      if (scopeOpen) scopeOpen.disabled = !!on || state.busy;
      if (scopeOpenClean) scopeOpenClean.disabled = !!on || state.busy;
      setHidden(confirmProgress, !on);
      if (text && confirmProgressText) confirmProgressText.textContent = text;
    }

    function cancelToken() {
      if (!state.token) return;
      var token = state.token;
      state.token = "";
      harnessRequest("POST", "/api/sync/confirm/cancel", { confirm_token: token }, 10000).catch(function () {});
    }
    function sourceFailureReason(res, fallback) {
      var data = (res && res.data) || {};
      var failure = data.failure || {};
      if (failure.reason) return String(failure.reason);
      if (data.error) return String(data.error);
      if (data.message) return String(data.message);
      if (res && res.status >= 500) return "管理服务返回服务端错误（HTTP " + res.status + "）。";
      if (res && res.status) return "请求失败（HTTP " + res.status + "）。";
      return fallback || "获取最新信息失败。";
    }
    function sourceRefreshCall(path, timeoutMs, key, item, fallback) {
      return harnessRequest("POST", path, {}, timeoutMs).then(function (res) {
        if (res && res.ok && res.data && res.data.ok !== false) return null;
        return { key: key, item: item, reason: sourceFailureReason(res, fallback) };
      }, function (err) {
        var reason = fallback || "获取最新信息失败。";
        if (err && err.timeout) reason = "请求超时，未完成比对。";
        else if (err && err.message) reason = "无法连接管理服务：" + err.message;
        else reason = "无法连接管理服务，未完成比对。";
        return { key: key, item: item, reason: reason };
      });
    }
    function ensureSource() {
      // Entry into the sync flow always refreshes the key usage and model
      // catalog first. Callers must not diff or confirm from stale snapshots
      // when either refresh fails.
      var failures = [];
      return sourceRefreshCall("/api/magpie/key/query", 15000, "key", "任务密钥状态", "密钥查询失败，未完成比对。").then(function (failure) {
        if (failure) failures.push(failure);
        return sourceRefreshCall("/api/magpie/models/refresh", 20000, "models", "模型和网关", "模型目录刷新失败，未完成比对。");
      }).then(function (failure) {
        if (failure) failures.push(failure);
        return failures;
      });
    }
    function uncomparedRows(failures, selection) {
      var rows = [];
      var targets = (selection && selection.targets) || [];
      var contents = (selection && selection.contents) || [];
      var hasModels = contents.indexOf("models") >= 0;
      if (!targets.length) targets = [""];
      for (var i = 0; i < (failures || []).length; i++) {
        var failure = failures[i];
        if (!failure) continue;
        if (failure.key === "models" && !hasModels) continue;
        for (var j = 0; j < targets.length; j++) {
          rows.push({ tool: targets[j], item: failure.item, reason: failure.reason });
        }
      }
      return rows;
    }
    function showUncompared(rows) {
      rows = rows || [];
      state.preview = null;
      state.uncompared = rows;
      cancelToken();
      state.token = "";
      setBusy(false);
      setSkipSteps(false);
      setHidden(loading, true);
      showRootError("");
      if (!uncompared) return;
      uncompared.hidden = false;
      if (uncomparedList) clear(uncomparedList);
      for (var i = 0; i < rows.length; i++) {
        if (!uncomparedList) continue;
        var li = make("li", "");
        var label = (rows[i].tool ? toolLabel(rows[i].tool) + " · " : "") + rows[i].item + "：";
        li.appendChild(make("b", "", label));
        li.appendChild(make("span", "", rows[i].reason || "未完成比对。"));
        uncomparedList.appendChild(li);
      }
      for (var name in panels) {
        if (Object.prototype.hasOwnProperty.call(panels, name)) setHidden(panels[name], true);
      }
      if (toConfirm) toConfirm.hidden = true;
      if (confirmFiles) clear(confirmFiles);
      if (confirmSummary) confirmSummary.textContent = "";
      if (uncomparedRetry) uncomparedRetry.disabled = false;
      updateScopeCounts();
    }
    function isSourceRefreshFailure(failure) {
      if (!failure || !failure.class) return false;
      switch (failure.class) {
        case "超时":
        case "网络不可达或证书错误":
        case "服务端错误":
        case "模型响应无法解析":
        case "响应无效":
        case "响应过大":
        case "请求受限":
        case "连接已变化":
          return true;
      }
      return false;
    }
    function backendUncomparedRows(selection, reason) {
      var rows = [];
      var targets = (selection && selection.targets) || [];
      var contents = (selection && selection.contents) || [];
      var item = contents.indexOf("models") >= 0 ? "模型和网关" : "最新来源信息";
      if (!targets.length) targets = [""];
      for (var i = 0; i < targets.length; i++) {
        rows.push({ tool: targets[i], item: item, reason: reason || "最新信息获取失败，未完成比对。" });
      }
      return rows;
    }
    function refreshAndPreview(selection, token, recompare) {
      state.selection = selection;
      showRootError("");
      setBusy(true);
      setSkipSteps(false);
      if (loadingTitle) loadingTitle.textContent = recompare ? "正在比对…" : "正在获取最新配置并完成比对…";
      setHidden(uncompared, true);
      setHidden(loading, false);
      for (var name in panels) {
        if (Object.prototype.hasOwnProperty.call(panels, name)) setHidden(panels[name], true);
      }
      return ensureSource().then(function (failures) {
        var rows = uncomparedRows(failures, selection);
        if (rows.length) {
          showUncompared(rows);
          return null;
        }
        return runPreview(selection, token || "");
      });
    }
    function runPreview(selection, token, tokenRetried) {
      if (hasMCPUI) selection = mcpApplyFields(selection);
      state.selection = selection;
      showRootError("");
      setHidden(uncompared, true);
      state.uncompared = [];
      setHidden(loading, false);
      setBusy(true);
      var body = {
        targets: selection.targets,
        contents: selection.contents,
        default_model: selection.change_default_model ? selection.default_model : "",
        overwrite_unmanaged: !!selection.overwrite_unmanaged
      };
      if (hasMCPUI && (selection.mcp_mode !== undefined || selection.mcp_services !== undefined || selection.mcp_cleanup !== undefined)) {
        body.mcp_mode = selection.mcp_mode || "custom";
        body.mcp_services = selection.mcp_services !== undefined ? selection.mcp_services : [];
        body.mcp_cleanup = selection.mcp_cleanup || [];
      }
      if (token) body.confirm_token = token;
      return harnessRequest("POST", "/api/sync/preview", body, 45000).then(function (res) {
        state.cleanupBusy = false;
        if (!res.ok) {
          var data = res.data || {};
          var msg = data.error || data.message || (data.failure && (data.failure.reason || data.failure.class)) || "预览失败，请稍后重试。";
          var confirmInvalid = res.status === 403 && data.code === "confirm_invalid";
          var tokenStale = res.status === 409 && (data.code === "confirm_expired" || data.code === "sync_changed");
          if (token && (confirmInvalid || tokenStale) && !tokenRetried) {
            return runPreview(selection, "", true).then(function (again) {
              if (previewWarning && again) {
                previewWarning.hidden = false;
                previewWarning.textContent = confirmInvalid ? "确认已失效，已重新分析差异。请核对后再次确认写入。" : "预览已过期，已重新分析差异。请核对后再次确认写入。";
              }
              return again;
            });
          }
          if (res.status === 409 && isSourceRefreshFailure(data.failure)) {
            setHidden(loading, true);
            showUncompared(backendUncomparedRows(selection, msg));
            return null;
          }
          setHidden(loading, true);
          setBusy(false);
          showRootError(msg);
          return null;
        }
        if (res.data && res.data.preview) {
          writeScope(res.data.preview.selection || selection);
          renderPreview(res.data.preview, res.data.confirm_token || "", !!res.data.unchanged);
          if (res.data.message) setHidden(loading, true);
        } else {
          setBusy(false);
        }
        return res.data;
      }, function (err) {
        state.cleanupBusy = false;
        setHidden(loading, true);
        setBusy(false);
        showRootError((err && err.message) || "预览请求失败，请稍后重试。");
        return null;
      });
    }
    function scopeConfirmedOnPage() {
      return !!(root && root.getAttribute && root.getAttribute("data-scope-confirmed") === "true");
    }
    function scopeSelectionEmpty(selection) {
      return !selection || !(selection.targets || []).length || !(selection.contents || []).length;
    }
    function initialSelection() {
      var scopeConfirmed = scopeConfirmedOnPage();
      var targets = [];
      for (var i = 0; i < targetBoxes.length; i++) {
        if (!scopeConfirmed || targetBoxes[i].checked) targets.push(targetBoxes[i].value);
      }
      if (!targetBoxes.length) targets = ["dsh", "codex", "claude"];
      var contents = [];
      for (var j = 0; j < contentBoxes.length; j++) {
        if (!scopeConfirmed || contentBoxes[j].checked) contents.push(contentBoxes[j].value);
      }
      if (!contentBoxes.length) contents = ["models", "mcp"];
      var changeDefault = !!(changeDefaultBox && changeDefaultBox.checked);
      var initial = {
        targets: targets,
        contents: contents,
        default_model: changeDefault && defaultModelSelect ? defaultModelSelect.value : "",
        change_default_model: changeDefault,
        overwrite_unmanaged: false
      };
      return mcpApplyFields(initial);
    }
    function loadConfirmedScope() {
      return harnessRequest("GET", "/api/sync", null, 15000).then(function (res) {
        if (res.ok && res.data && res.data.confirmed_scope) {
          var cs = res.data.confirmed_scope;
          state.confirmedTargets = (cs.targets || []).slice();
          state.confirmedContents = (cs.contents || []).slice();
          if (hasMCPUI) {
            state.confirmedMCPMode = cs.mcp_mode || "";
            state.confirmedMCPServices = (cs.mcp_services || []).slice();
            if (!state.confirmedMCPMode && (cs.contents || []).indexOf("mcp") >= 0) {
              state.confirmedMCPMode = "custom";
            }
          }
          updateScopeWarning();
        }
        if (hasMCPUI && res.ok && res.data && res.data.mcp_scope) {
          if (!state.mcpScope || state.mcpScope.status === "unqueried" || state.mcpScope.status === "stale") {
            state.mcpScope = res.data.mcp_scope;
            if (!state.mcpDraft.touched) state.mcpDraft = mcpDraftFromScope(state.mcpScope);
            renderMCPScope();
          }
        }
        if (res.ok && res.data && res.data.models) {
          var opts = [];
          for (var i = 0; i < res.data.models.length; i++) if (res.data.models[i].id) opts.push(res.data.models[i].id);
          if (defaultModelSelect && opts.length > state.models.length) {
            defaultModelSelect.innerHTML = "";
            var first = make("option", "", "请选择模型"); first.value = ""; defaultModelSelect.appendChild(first);
            for (var k = 0; k < opts.length; k++) { var o = make("option", "", opts[k]); o.value = opts[k]; defaultModelSelect.appendChild(o); }
          }
        }
      }, function () {});
    }
    function toSelectionFromTargets(targets) {
      var sel = initialSelection();
      sel.targets = targets.slice();
      if (state.preview && state.preview.selection) {
        sel.contents = (state.preview.selection.contents || sel.contents).slice();
        sel.change_default_model = !!state.preview.selection.change_default_model;
        sel.default_model = state.preview.selection.default_model || "";
      }
      return sel;
    }
    function showConfirm() {
      if (!state.preview) return;
      if (!state.preview.has_changes && !state.preview.scope_only && !(state.token && state.preview.confirmable !== false && (state.preview.scope_changed || (state.preview.cleanup || []).some(function (c) { return c && c.deletable && c.selected; })))) return;
      setStep("confirm");
      confirmErrorHidden();
    }
    function resultClockText() {
      var d = new Date();
      function p(n) { return n < 10 ? "0" + n : String(n); }
      return p(d.getMonth() + 1) + "-" + p(d.getDate()) + " " + p(d.getHours()) + ":" + p(d.getMinutes()) + " 完成";
    }
    function resultContents() {
      if (state.preview && state.preview.selection && state.preview.selection.contents) return state.preview.selection.contents;
      if (state.resultContents) return state.resultContents;
      return (state.selection && state.selection.contents) || [];
    }
    function resultToolFiles(tool, item) {
      if (item && item.files && item.files.length) return item.files.slice();
      var files = [];
      var targets = (state.preview && state.preview.targets) || [];
      for (var i = 0; i < targets.length; i++) {
        if (targets[i].tool !== tool) continue;
        var list = targets[i].files || [];
        for (var j = 0; j < list.length; j++) {
          if (list[j] && list[j].changed && list[j].path) files.push(list[j].path);
        }
      }
      return files;
    }
    function itHasRetainedCleanup(list) {
      for (var i = 0; i < (list || []).length; i++) if (list[i] && !list[i].deleted) return true;
      return false;
    }
    function resultConfigSummary(item) {
      var modelCount = harnessModelCount(state.preview);
      if (!modelCount && state.resultSource && state.resultSource.models_count) modelCount = Number(state.resultSource.models_count) || 0;
      var contents = resultContents();
      var hasModels = contents.indexOf("models") >= 0;
      var hasMCP = contents.indexOf("mcp") >= 0;
      if (item.tool === "claude") {
        var toolFiles = resultToolFiles(item.tool, item);
        var writesModels = false;
        var writesMCP = false;
        for (var fi = 0; fi < toolFiles.length; fi++) {
          var fileKind = harnessFileKind(toolFiles[fi]);
          if (fileKind === "mcp") writesMCP = true;
          else if (fileKind === "claude-settings" || fileKind === "claude") writesModels = true;
        }
        if (toolFiles.length) {
          hasModels = hasModels && writesModels;
          hasMCP = hasMCP && writesMCP;
        }
      }
      var parts = [];
      if (hasModels && modelCount > 0) parts.push(modelCount + " 个模型");
      if (hasMCP) {
        var mcpCount = -1;
        var resSel = (state.preview && state.preview.selection) || state.selection || {};
        if (hasMCPUI && mcpSelectionIsDynamic(resSel)) {
          mcpCount = (resSel.mcp_services || []).length;
        } else if (resSel.mcp_services && resSel.mcp_services.length) {
          mcpCount = resSel.mcp_services.length;
        }
        if (mcpCount >= 0) {
          if (mcpCount > 0) parts.push(mcpCount + " 项 MCP");
        } else {
          parts.push("4 项 MCP");
        }
      }
      var headline = parts.length ? parts.join(" · ") : "配置已同步";
      var detail = "";
      if (item.result === "failed" || item.result === "blocked" || item.result === "restore_failed") detail = item.reason || item.description || "写入失败，请重试";
      else if (item.result === "pending") detail = "正在写入并核对…";
      else if (item.tool === "claude") {
        if (!(item.cleanup && item.cleanup.length)) {
          return { headline: headline, detail: item.result === "unchanged" ? "内容已是最新，文件没有改动" : "明文密钥已写入，实际生效情况未验证" };
        }
        detail = item.result === "unchanged" ? "内容已是最新，文件没有改动" : "明文密钥已写入，实际生效情况未验证";
      }
      else if (item.result === "unchanged") detail = "内容已是最新，文件没有改动";
      else detail = (item.key_status === "available" ? "任务密钥可用" : (item.key_status === "missing" ? "任务密钥不可用" : "任务密钥可用")) + " · 默认模型未变";
      if (item.description && item.tool !== "claude") detail = item.description;
      if (item.cleanup && item.cleanup.length) {
        var deletedNames = [], retainedNames = [];
        for (var ci = 0; ci < item.cleanup.length; ci++) {
          var cl = item.cleanup[ci] || {};
          var cname = cl.title || cl.service || "";
          if (cl.deleted) deletedNames.push(cname); else retainedNames.push(cname);
        }
        if (item.result === "failed" || item.result === "blocked" || item.result === "unwritten" || item.result === "restore_failed") {
          if (retainedNames.length) detail = (item.reason || "写入失败") + "，" + retainedNames.join("、") + "仍保留。新范围未生效。";
          else detail = item.reason || "写入失败，新范围未生效。";
        } else if (item.result === "recovered") {
          detail = "写入失败，已恢复原文件。" + (retainedNames.length ? retainedNames.join("、") + "仍保留。新范围未生效。" : "新范围未生效。");
        } else {
          if (deletedNames.length) detail += (detail ? " " : "") + "已删除 " + deletedNames.join("、") + "。";
          else if (itHasRetainedCleanup(item.cleanup)) detail += (detail ? " " : "") + "未删除本地条目。";
        }
      }
      return { headline: headline, detail: detail };
    }
    function renderResultUnchanged() {
      if (!resultUnchanged) return;
      var files = state.unchangedFiles || [];
      resultUnchanged.hidden = files.length === 0;
      if (resultUnchangedCount) resultUnchangedCount.textContent = String(files.length);
      if (!resultUnchangedList) return;
      clear(resultUnchangedList);
      for (var i = 0; i < files.length; i++) {
        var li = make("li", "");
        li.appendChild(make("b", "", toolLabel(files[i].tool) + " · "));
        li.appendChild(make("code", "", shortPath(files[i].file && files[i].file.path)));
        resultUnchangedList.appendChild(li);
      }
    }
    function renderResult(items, status, detail, pending) {
      setStep("result");
      if (resultBody) clear(resultBody);
      var anyFailure = false;
      var failedTools = [];
      var fileTotal = 0;
      for (var i = 0; i < (items || []).length; i++) {
        var item = items[i];
        var ok = item.result === "written" || item.result === "unchanged" || item.result === "recovered";
        if (!ok) { anyFailure = true; failedTools.push(item.tool); }
        if (!resultBody) continue;
        var tr = document.createElement("tr");
        tr.setAttribute("data-harness-result-tool", item.tool || "");
        tr.setAttribute("data-harness-result-status", item.result || "");
        var tdTool = make("td", "");
        tdTool.appendChild(harnessToolCell(item.tool));
        tr.appendChild(tdTool);
        var tdVerify = make("td", "");
        var verify = { label: "回读通过", cls: "ok" };
        if (item.result === "unchanged") verify = { label: "无需变更", cls: "muted" };
        else if (item.result === "pending" || pending) verify = { label: "写入中", cls: "warn" };
        else if (item.result === "restore_failed") verify = { label: "恢复失败", cls: "err" };
        else if (item.result === "failed" || item.result === "blocked") verify = { label: "未通过", cls: "err" };
        else if (item.result === "recovered") verify = { label: "已恢复原文件", cls: "warn" };
        else if (item.result === "written" || item.result === "recovered") verify = { label: "回读通过", cls: "ok" };
        tdVerify.appendChild(make("span", "harness-result-verify " + verify.cls, (verify.cls === "ok" ? "✓ " : "") + verify.label));
        tr.appendChild(tdVerify);
        var tdFiles = make("td", "");
        var files = item.files || [];
        fileTotal += files.length;
        var filesWrap = make("div", "harness-result-files");
        if (files.length) {
          for (var fi = 0; fi < files.length; fi++) filesWrap.appendChild(make("code", "", shortPath(files[fi])));
        } else {
          filesWrap.appendChild(make("span", "muted", "—"));
        }
        tdFiles.appendChild(filesWrap);
        tr.appendChild(tdFiles);
        var tdConfig = make("td", "");
        var summary = resultConfigSummary(item);
        var configWrap = make("div", "harness-result-config");
        configWrap.appendChild(make("strong", "", summary.headline));
        configWrap.appendChild(make("span", "", summary.detail));
        tdConfig.appendChild(configWrap);
        tr.appendChild(tdConfig);
        resultBody.appendChild(tr);
      }
      var allOk = !anyFailure && !!items && items.length > 0;
      var resultScopeOnly = !!(state.preview && state.preview.scope_only);
      if (resultBadge) {
        resultBadge.textContent = pending ? "写入中" : (allOk ? (anyFailure ? "部分完成" : "完成") : (items && items.length ? (items.length > 1 && failedTools.length < items.length ? "部分完成" : "未写入") : "无结果"));
        resultBadge.className = "badge " + (pending ? "warn" : (allOk && !anyFailure ? "ok" : (items && items.length && !allOk ? "warn" : "err")));
      }
      var title;
      if (pending) title = "正在写入工具配置";
      else if (anyFailure && items && items.length) {
        var okCount = items.length - failedTools.length;
        if (okCount > 0) title = okCount + " 款成功，" + failedTools.length + " 款写入失败";
        else title = "部分完成，" + failedTools.length + " 款工具写入失败";
      } else if (allOk && resultScopeOnly) {
        title = "恢复范围已更新，配置文件保持不变";
      } else if (allOk) {
        var writtenTotal = fileTotal || ((state.previewAdded || 0) + (state.previewUpdated || 0));
        title = writtenTotal > 0 ? ("同步完成，" + writtenTotal + " 个文件均已写入并回读通过") : "同步完成";
      } else title = detail || "同步结果";
      if (resultSummary) resultSummary.textContent = title;
      if (resultStats) {
        var statsParts = [];
        if (items && items.length) statsParts.push(items.length + " 款工具");
        if (state.previewAdded) statsParts.push("新建 " + state.previewAdded + " 个");
        if (state.previewUpdated) statsParts.push("更新 " + state.previewUpdated + " 个");
        if (state.unchangedFiles && state.unchangedFiles.length) statsParts.push("另有 " + state.unchangedFiles.length + " 个文件无变化");
        var statsText = statsParts.join(" · ");
        if (!statsText) statsText = detail || (pending ? "正在写入工具配置，请稍候…" : (allOk ? "所选工具的配置已写入并完成回读核对。" : "部分工具未能写入，请查看结果后重试失败项。"));
        else if (!allOk && !pending && detail) statsText = detail;
        resultStats.textContent = statsText;
      }
      if (resultBanner) {
        if (pending) resultBanner.className = "harness-result-banner is-pending";
        else if (allOk) resultBanner.className = "harness-result-banner";
        else resultBanner.className = "harness-result-banner is-failed";
      }
      if (resultTime) resultTime.textContent = pending ? "" : resultClockText();
      if (resultPartial) {
        resultPartial.hidden = !(anyFailure && !pending);
        var partialExtra = "";
        if (anyFailure && !pending) {
          var anyCleanup = false;
          for (var pc = 0; pc < (items || []).length; pc++) if (items[pc] && items[pc].cleanup && items[pc].cleanup.length) { anyCleanup = true; break; }
          partialExtra = anyCleanup ? "重新预览后需再次勾选删除。重启不会继续上一次清理。" : "可点击「仅重新预览失败项」重试。";
        }
        resultPartial.textContent = anyFailure && !pending ? "部分工具写入失败，其余工具不受影响。" + partialExtra : "";
      }
      var resultTargets = state.resultTargets || (state.preview && state.preview.selection && state.preview.selection.targets) || state.selection.targets || [];
      var nextText = pending ? "写入完成后会核对任务入口。" : harnessRecoverySentence(resultTargets);
      if (resultNextText) resultNextText.textContent = nextText;
      else if (resultNext) resultNext.textContent = nextText;
      if (resultRetry) resultRetry.hidden = !(anyFailure && !pending) || failedTools.length === 0;
      if (resultAgain) resultAgain.hidden = !(anyFailure && !pending);
      renderResultUnchanged();
      state.failedTools = failedTools;
    }
    function pollOperation(opId) {
      state.pollGeneration++;
      var gen = state.pollGeneration;
      if (state.pollTimer) window.clearTimeout(state.pollTimer);
      function tick() {
        harnessRequest("GET", "/api/sync/operations/" + encodeURIComponent(opId), null, 15000).then(function (res) {
          if (gen !== state.pollGeneration) return;
          if (!res.ok) {
            setApplying(false);
            showConfirmError("无法读取写入进度，请刷新结果。");
            return;
          }
          var op = res.data || {};
          if (op.status === "done") {
            setApplying(false, "");
            var r = op.result || {};
            renderResult(r.targets || [], r.status || op.status, r.detail || op.message || "", false);
            if (op.message && r.status === "done") {}
            return;
          }
          if (op.status === "failed") {
            setApplying(false, "");
            var rr = op.result || {};
            renderResult(rr.targets || [], rr.status || "failed", op.message || "同步失败，请重试。", false);
            return;
          }
          var steps = op.steps || [];
          var active = "";
          for (var i = 0; i < steps.length; i++) if (steps[i].status === "writing" || steps[i].status === "verifying") active = steps[i].name || steps[i].tool;
          if (confirmProgressText) confirmProgressText.textContent = active ? "正在处理 " + active + "…" : "正在写入工具配置…";
          state.pollTimer = window.setTimeout(tick, 500);
        }, function () {
          if (gen !== state.pollGeneration) return;
          state.pollTimer = window.setTimeout(tick, 1000);
        });
      }
      tick();
    }
    function confirmApply() {
      if (state.applying) return;
      if (!state.token) {
        showConfirmError("确认已过期，请重新预览。");
        return;
      }
      showConfirmError("");
      setApplying(true, "正在准备写入…");
      var token = state.token;
      harnessRequest("POST", "/api/sync/apply", { confirm_token: token }, 30000).then(function (res) {
        if (!res.ok) {
          setApplying(false);
          var data = res.data || {};
          var msg = data.error || data.message || (data.failure && (data.failure.reason || data.failure.class)) || "写入失败，请重新预览后重试。";
          if ((res.status === 409 && (data.code === "confirm_expired" || data.code === "sync_changed" || data.code === "operation_conflict")) || (res.status === 403 && data.code === "confirm_invalid")) {
            state.token = "";
            showConfirmError(msg);
            return;
          }
          showConfirmError(msg);
          return;
        }
        state.token = "";
        var opId = res.data.operation_id || "";
        if (!opId) {
          setApplying(false);
          showConfirmError("未返回写入任务，请刷新结果。");
          return;
        }
        state.operationId = opId;
        setApplying(true, "正在写入工具配置…");
        pollOperation(opId);
      }, function (err) {
        setApplying(false);
        showConfirmError((err && err.message) || "写入请求失败，请稍后重试。");
      });
    }
    function openScope() {
      if (!scopeDialog) return;
      var sel = state.preview && state.preview.selection ? state.preview.selection : state.selection;
      clearScopeError();
      if (hasMCPUI) {
        state.mcpDraft = mcpSelectionIsDynamic(sel) ? mcpDraftFromSelection(sel) : mcpDraftFromScope(state.mcpScope);
        state.mcpDraft.cleanup = [];
        writeScope(sel);
        renderMCPScope();
      } else {
        writeScope(sel);
      }
      updateScopeCounts();
      updateScopeSelected();
      if (typeof scopeDialog.showModal === "function") {
        if (!scopeDialog.open) scopeDialog.showModal();
      } else {
        scopeDialog.setAttribute("open", "");
      }
      if (hasMCPUI && (!state.mcpScope || state.mcpScope.status === "unqueried" || state.mcpScope.status === "stale")) {
        mcpRefresh();
      }
    }
    function closeScope() {
      if (!scopeDialog) return;
      if (hasMCPUI) {
        state.mcpDraft.touched = false;
        state.mcpDraft.cleanup = [];
      }
      if (typeof scopeDialog.close === "function") {
        if (scopeDialog.open) scopeDialog.close();
      } else {
        scopeDialog.removeAttribute("open");
      }
    }

    if (changeDefaultBox) {
      changeDefaultBox.addEventListener("change", function () {
        if (defaultModelSelect) defaultModelSelect.disabled = !changeDefaultBox.checked;
        clearScopeError();
      });
    }
    for (var tb = 0; tb < targetBoxes.length; tb++) {
      targetBoxes[tb].addEventListener("change", function () { clearScopeError(); updateScopeWarning(); });
    }
    for (var cb = 0; cb < contentBoxes.length; cb++) {
      (function (box) {
        box.addEventListener("change", function () {
          clearScopeError();
          if (!hasMCPUI || box.value !== "mcp") {
            updateScopeWarning();
            return;
          }
          state.mcpDraft.touched = true;
          if (box.checked) {
            if (!state.mcpDraft.selected.length && state.mcpDraft.restored && state.mcpDraft.restored.length) {
              state.mcpDraft.selected = state.mcpDraft.restored.slice();
            }
          } else if (state.mcpDraft.selected && state.mcpDraft.selected.length) {
            state.mcpDraft.restored = state.mcpDraft.selected.slice();
            state.mcpDraft.cleanup = [];
          }
          renderMCPScope();
          updateScopeWarning();
        });
      })(contentBoxes[cb]);
    }
    if (mcpModeAllBtn) {
      mcpModeAllBtn.addEventListener("click", function () {
        state.mcpDraft.touched = true;
        state.mcpDraft.mode = "all";
        state.mcpDraft.selected = mcpEnabledOptionKeys();
        state.mcpDraft.cleanup = [];
        renderMCPScope();
        updateScopeWarning();
      });
    }
    if (mcpModeCustomBtn) {
      mcpModeCustomBtn.addEventListener("click", function () {
        state.mcpDraft.touched = true;
        state.mcpDraft.mode = "custom";
        if (!state.mcpDraft.selected.length) {
          state.mcpDraft.selected = mcpEnabledOptionKeys();
        }
        renderMCPScope();
        updateScopeWarning();
      });
    }
    if (mcpClearBtn) {
      mcpClearBtn.addEventListener("click", function () {
        state.mcpDraft.touched = true;
        if (state.mcpDraft.selected && state.mcpDraft.selected.length) {
          state.mcpDraft.restored = state.mcpDraft.selected.slice();
        }
        state.mcpDraft.mode = "custom";
        state.mcpDraft.selected = [];
        state.mcpDraft.cleanup = [];
        var box = mcpContentBox();
        if (box) box.checked = false;
        renderMCPScope();
        updateScopeWarning();
      });
    }
    if (mcpRetryBtn) mcpRetryBtn.addEventListener("click", function () { if (!state.mcpRefreshPending) mcpRefresh(); });
    if (mcpRestoreBtn) {
      mcpRestoreBtn.addEventListener("click", function () {
        var box = mcpContentBox();
        if (box) box.checked = true;
        var selected = [];
        var services = state.confirmedMCPServices || [];
        for (var i = 0; i < services.length; i++) {
          var svc = services[i];
          var name = typeof svc === "string" ? svc : (svc && (svc.name || svc.key) || "");
          if (name) selected.push(name);
        }
        if (!selected.length && state.mcpDraft.restored) selected = state.mcpDraft.restored.slice();
        if (!selected.length && state.mcpScope) selected = mcpDraftFromScope(state.mcpScope).selected;
        state.mcpDraft.mode = state.confirmedMCPMode === "all" ? "all" : (state.confirmedMCPMode || "custom");
        state.mcpDraft.selected = selected;
        state.mcpDraft.cleanup = [];
        state.mcpDraft.touched = true;
        renderMCPScope();
        updateScopeWarning();
      });
    }
    if (repreviewBtn) {
      repreviewBtn.addEventListener("click", function () {
        if (state.applying || state.busy) return;
        var sel = state.preview && state.preview.selection ? state.preview.selection : state.selection;
        refreshAndPreview(sel, "", true);
      });
    }
    if (errorRetry) {
      errorRetry.addEventListener("click", function () {
        if (state.applying || state.busy) return;
        var sel = state.preview && state.preview.selection ? state.preview.selection : state.selection;
        refreshAndPreview(sel || initialSelection(), "", true);
      });
    }
    if (uncomparedRetry) {
      uncomparedRetry.addEventListener("click", function () {
        if (uncomparedRetry.disabled || state.applying || state.busy) return;
        refreshAndPreview(state.selection, "", true);
      });
    }
    if (scopeOpen) scopeOpen.addEventListener("click", openScope);
    if (scopeOpenClean) scopeOpenClean.addEventListener("click", openScope);
    if (scopeClose) scopeClose.addEventListener("click", function (e) { if (e && e.preventDefault) e.preventDefault(); closeScope(); });
    if (scopeCancel) scopeCancel.addEventListener("click", function (e) { if (e && e.preventDefault) e.preventDefault(); closeScope(); });
    if (scopeDialog) scopeDialog.addEventListener("click", function (e) { if (e && e.target === scopeDialog) closeScope(); });
    if (scopeRestore) {
      scopeRestore.addEventListener("click", function () {
        var sel = readScope();
        sel.targets = state.confirmedTargets.slice();
        if (state.confirmedContents && state.confirmedContents.length) sel.contents = state.confirmedContents.slice();
        if (hasMCPUI && (state.confirmedMCPMode !== "" || (state.confirmedMCPServices && state.confirmedMCPServices.length))) {
          var selected = [];
          var services = state.confirmedMCPServices || [];
          for (var i = 0; i < services.length; i++) {
            var svc = services[i];
            var name = typeof svc === "string" ? svc : (svc && (svc.name || svc.key) || "");
            if (name) selected.push(name);
          }
          state.mcpDraft.mode = state.confirmedMCPMode === "all" ? "all" : (state.confirmedMCPMode || "custom");
          state.mcpDraft.selected = selected;
          state.mcpDraft.cleanup = [];
          state.mcpDraft.touched = false;
          sel.mcp_mode = state.mcpDraft.mode;
          sel.mcp_services = state.mcpDraft.mode === "all" ? [] : selected.slice();
          sel.mcp_cleanup = [];
        }
        writeScope(sel);
        updateScopeCounts();
      });
    }
    if (scopeApply) {
      scopeApply.addEventListener("click", function (e) {
        if (e && e.preventDefault) e.preventDefault();
        var sel = readScope();
        if (!scopeCanApply(sel)) {
          showScopeError(!sel.targets.length ? "请选择比对范围" : "请选择同步内容。");
          return;
        }
        if (sel.change_default_model && !sel.default_model) {
          showScopeError("请选择默认模型。");
          return;
        }
        if (hasMCPUI) {
          state.mcpDraft.cleanup = [];
          sel.mcp_cleanup = [];
        }
        clearScopeError();
        closeScope();
        refreshAndPreview(sel, state.token, true);
      });
    }
    if (toConfirm) toConfirm.addEventListener("click", showConfirm);
    if (backPreview) backPreview.addEventListener("click", function () { setStep("preview"); showConfirmError(""); });
    if (confirmSubmit) confirmSubmit.addEventListener("click", confirmApply);
    if (resultAgain) resultAgain.addEventListener("click", function () {
      var sel = state.preview && state.preview.selection ? state.preview.selection : state.selection;
      refreshAndPreview(sel, "", true);
    });
    if (resultRetry) {
      resultRetry.addEventListener("click", function () {
        var sel = toSelectionFromTargets(state.failedTools || []);
        if (!sel.targets.length) return;
        refreshAndPreview(sel, "", true);
      });
    }
    if (unchangedWrap) unchangedWrap.addEventListener("toggle", updateUnchangedToggle);
    var dialogOpen = function () { return scopeDialog && (scopeDialog.open || (scopeDialog.hasAttribute && scopeDialog.hasAttribute("open"))); };
    window.addEventListener("keydown", function (event) {
      if (!event || !dialogOpen()) return;
      if (event.key === "Escape") {
        if (event.preventDefault) event.preventDefault();
        closeScope();
      }
    });
    window.addEventListener("pagehide", function () {
      state.pollGeneration++;
      if (state.pollTimer) window.clearTimeout(state.pollTimer);
      cancelToken();
    });

    var params = typeof URLSearchParams !== "undefined" ? new URLSearchParams(window.location.search || "") : null;
    if (params && params.get("result") === "1") {
      setStep("result");
      setHidden(loading, true);
      harnessRequest("GET", "/api/sync", null, 15000).then(function (res) {
        if (res.ok && res.data && res.data.last_sync) {
          var ls = res.data.last_sync;
          state.resultTargets = (ls.targets || (res.data.confirmed_scope && res.data.confirmed_scope.targets) || []).slice();
          state.resultContents = (ls.contents || (res.data.confirmed_scope && res.data.confirmed_scope.contents) || []).slice();
          state.resultSource = res.data.source || null;
          if (res.data.confirmed_scope) {
            state.confirmedTargets = (res.data.confirmed_scope.targets || []).slice();
            state.confirmedContents = (res.data.confirmed_scope.contents || []).slice();
          }
          renderResult(ls.items || [], ls.status, ls.detail || ls.label || "", false);
          if (ls.pending) {
            setApplying(true, "正在写入工具配置…");
            renderResult(ls.items || [], ls.status, "正在写入工具配置…", true);
            if (res.data.operation && res.data.operation.id) pollOperation(res.data.operation.id);
          }
        } else {
          renderResult([], "", "尚无同步结果。", false);
        }
      }, function () {
        renderResult([], "", "无法读取同步结果，请稍后重试。", false);
      });
      return;
    }

    function renderConfirmedEmptyScope(selection) {
      var sel = selection || state.selection || { targets: [], contents: [] };
      var preview = {
        selection: {
          targets: (sel.targets || []).slice(),
          contents: (sel.contents || []).slice(),
          default_model: sel.default_model || "",
          change_default_model: !!sel.change_default_model,
          overwrite_unmanaged: !!sel.overwrite_unmanaged
        },
        targets: [],
        warnings: [],
        has_changes: false,
        changes: 0,
        total_files: 0,
        blocked: false,
        scope_changed: false,
        scope_only: false,
        confirmable: false
      };
      renderPreview(preview, "", true);
      if (repreviewBtn) repreviewBtn.disabled = true;
    }

    state.selection = initialSelection();
    writeScope(state.selection);
    loadConfirmedScope();
    if (scopeConfirmedOnPage() && scopeSelectionEmpty(state.selection)) {
      renderConfirmedEmptyScope(state.selection);
      return;
    }
    refreshAndPreview(state.selection, "", false);
  }

  function initHarness() {
    var page = document.getElementById("harness-page");
    if (!page) return;
    var errorBox = document.getElementById("harness-refresh-error");
    function setError(msg) {
      if (!errorBox) return;
      errorBox.textContent = msg || "";
      errorBox.hidden = !msg;
    }
    var refreshAll = document.getElementById("harness-refresh-all");
    if (refreshAll) {
      refreshAll.addEventListener("click", function () {
        if (refreshAll.disabled) return;
        refreshAll.disabled = true;
        setError("");
        harnessRequest("POST", "/api/harness/refresh", {}, 120000).then(function (res) {
          refreshAll.disabled = false;
          if (!res.ok) {
            setError((res.data && res.data.error) || "刷新失败，请稍后重试。");
            return;
          }
          window.location.reload();
        }, function (err) {
          refreshAll.disabled = false;
          setError((err && err.message) || "刷新失败，请稍后重试。");
        });
      });
    }
    var dshBundleInput = document.getElementById("harness-dsh-bundle-input");
    var dshBundleError = document.getElementById("harness-dsh-bundle-error");
    var dshBundleStatus = document.getElementById("harness-dsh-bundle-status");
    function setDSHBundleMessage(errorText, statusText) {
      if (dshBundleError) {
        dshBundleError.textContent = errorText || "";
        dshBundleError.hidden = !errorText;
      }
      if (dshBundleStatus) {
        dshBundleStatus.textContent = statusText || "";
        dshBundleStatus.hidden = !statusText;
      }
    }
    function uploadDSHBundle(file) {
      if (!file) return;
      var uploadBtn = dshBundleInput && dshBundleInput.closest ? dshBundleInput.closest("label") : null;
      if (dshBundleInput) dshBundleInput.disabled = true;
      if (uploadBtn) uploadBtn.classList.add("disabled");
      setDSHBundleMessage("", "正在上传并校验 DSH runtime bundle…");
      var body = new FormData();
      body.append("bundle", file, file.name || "dsh-runtime.tgz");
      var controller = typeof AbortController !== "undefined" ? new AbortController() : null;
      var timer = controller ? window.setTimeout(function () { try { controller.abort(); } catch (e) {} }, 240000) : null;
      var headers = { "Accept": "application/json", "X-CSRF-Token": harnessCSRF() };
      var options = { method: "POST", credentials: "same-origin", headers: headers, body: body };
      if (controller) options.signal = controller.signal;
      fetch("/api/harness/dsh/bundle", options).then(function (response) {
        if (response.status === 401) {
          window.location.assign("/");
          return null;
        }
        return response.json().catch(function () { return {}; }).then(function (data) {
          return { ok: response.ok, status: response.status, data: data || {} };
        });
      }).then(function (res) {
        if (timer) window.clearTimeout(timer);
        if (!res) return;
        if (dshBundleInput) { dshBundleInput.disabled = false; dshBundleInput.value = ""; }
        if (uploadBtn) uploadBtn.classList.remove("disabled");
        if (!res.ok || res.data.ok === false) {
          setDSHBundleMessage(res.data.error || "上传 DSH runtime bundle 失败，请检查文件后重试。", "");
          return;
        }
        var data = res.data;
        if (data.init_error) {
          setDSHBundleMessage(data.message || ("bundle 已保存，但初始化 DSH profile 失败：" + data.init_error), "");
          return;
        }
        setDSHBundleMessage("", data.message || "已保存 DSH runtime bundle，正在刷新页面…");
        window.setTimeout(function () { window.location.reload(); }, 800);
      }).catch(function () {
        if (timer) window.clearTimeout(timer);
        if (dshBundleInput) { dshBundleInput.disabled = false; dshBundleInput.value = ""; }
        if (uploadBtn) uploadBtn.classList.remove("disabled");
        setDSHBundleMessage("上传 DSH runtime bundle 超时或网络异常，请稍后重试。", "");
      });
    }
    if (dshBundleInput) {
      dshBundleInput.addEventListener("change", function () {
        var file = dshBundleInput.files && dshBundleInput.files[0] ? dshBundleInput.files[0] : null;
        uploadDSHBundle(file);
      });
    }
    var depsRepairBtn = document.getElementById("harness-deps-repair");
    var depsRepairError = document.getElementById("harness-deps-repair-error");
    var depsRepairStatus = document.getElementById("harness-deps-repair-status");
    function setDepsMessage(errorText, statusText) {
      if (depsRepairError) {
        depsRepairError.textContent = errorText || "";
        depsRepairError.hidden = !errorText;
      }
      if (depsRepairStatus) {
        depsRepairStatus.textContent = statusText || "";
        depsRepairStatus.hidden = !statusText;
      }
    }
    if (depsRepairBtn) {
      depsRepairBtn.addEventListener("click", function () {
        if (depsRepairBtn.disabled) return;
        depsRepairBtn.disabled = true;
        setDepsMessage("", "正在自动修复 npm / pnpm 依赖…");
        harnessRequest("POST", "/api/harness/deps/repair", {}, 300000).then(function (res) {
          if (!res.ok || res.data.ok === false) {
            depsRepairBtn.disabled = false;
            setDepsMessage(
              (res.data && (res.data.message || res.data.error)) || "自动修复失败，请按卡片提示配置 PATH 或离线依赖包。",
              ""
            );
            return;
          }
          setDepsMessage("", (res.data && res.data.message) || "依赖已修复，正在刷新页面…");
          window.setTimeout(function () { window.location.reload(); }, 800);
        }, function (err) {
          depsRepairBtn.disabled = false;
          setDepsMessage((err && err.message) || "自动修复请求超时或网络异常，请稍后重试。", "");
        });
      });
    }
    var dialog = document.getElementById("harness-version-drawer");
    var detailDialog = document.getElementById("harness-detail-drawer");
    var detailClose = document.getElementById("harness-detail-close");
    var detailSubtitle = document.getElementById("harness-detail-subtitle");
    var titleTool = document.getElementById("harness-version-tool-name");
    var currentValue = document.getElementById("harness-version-current-value");
    var currentLine = document.getElementById("harness-version-current-line");
    var compatBox = document.getElementById("harness-version-compat");
    var list = document.getElementById("harness-version-list");
    var errorBox2 = document.getElementById("harness-version-error");
    var search = document.getElementById("harness-version-search");
    var preBox = document.getElementById("harness-version-prerelease");
    var refreshBtn = document.getElementById("harness-version-refresh");
    var impact = document.getElementById("harness-upgrade-impact-text");
    var impactRoute = document.getElementById("harness-upgrade-impact-route");
    var stepsList = document.getElementById("harness-version-steps");
    var progressDetail = document.getElementById("harness-version-progress-detail");
    var confirmBtn = document.getElementById("harness-version-confirm");
    var cancelBtn = document.getElementById("harness-version-cancel");
    var rollbackBtn = document.getElementById("harness-version-rollback");
    var initialBtn = document.getElementById("harness-version-initial");
    var closeBtn = document.getElementById("harness-version-close");
    var moreBtn = document.getElementById("harness-version-more");
    var vstate = {
      tool: "", name: "", package: "", current: "", latest: "", previous: "", initial: "",
      includePre: false, prereleaseProbed: false, hasPrerelease: false, compatibility: null,
      query: "", selected: null, selectedAction: "", loading: false, applying: false, versions: [], expanded: false
    };
    function vError(msg) {
      if (!errorBox2) return;
      errorBox2.textContent = msg || "";
      errorBox2.hidden = !msg;
    }
    function isPre(v) { return String(v || "").indexOf("-") >= 0; }
    function cmpVersion(a, b) {
      function parse(v) {
        var m = String(v || "").match(/^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?(?:-([0-9A-Za-z.-]+))?/);
        if (!m) return { nums: [0, 0, 0], pre: "" };
        return { nums: [parseInt(m[1] || "0", 10), parseInt(m[2] || "0", 10), parseInt(m[3] || "0", 10)], pre: m[4] || "" };
      }
      var pa = parse(a), pb = parse(b);
      for (var i = 0; i < 3; i++) if (pa.nums[i] !== pb.nums[i]) return pa.nums[i] - pb.nums[i];
      if (pa.pre === pb.pre) return 0;
      if (!pa.pre) return 1;
      if (!pb.pre) return -1;
      return pa.pre < pb.pre ? -1 : 1;
    }
    function openDrawer(card, actionHint) {
      if (!card || !dialog) return;
      vstate.tool = card.getAttribute("data-harness-tool") || "";
      vstate.name = card.getAttribute("data-tool-name") || card.getAttribute("data-harness-name") || vstate.tool;
      vstate.package = card.getAttribute("data-package") || "";
      vstate.current = card.getAttribute("data-current") || "";
      vstate.latest = card.getAttribute("data-latest") || "";
      vstate.previous = card.getAttribute("data-previous") || "";
      vstate.initial = card.getAttribute("data-initial") || "";
      vstate.selected = actionHint === "upgrade" && vstate.latest && vstate.latest !== vstate.current ? vstate.latest : null;
      vstate.selectedAction = actionHint === "upgrade" && vstate.selected ? "upgrade" : "switch";
      vstate.query = "";
      vstate.includePre = false;
      vstate.prereleaseProbed = false;
      vstate.hasPrerelease = false;
      vstate.compatibility = null;
      vstate.expanded = false;
      if (search) search.value = "";
      if (preBox) preBox.checked = false;
      vError("");
      if (titleTool) titleTool.textContent = vstate.name;
      if (currentValue) currentValue.textContent = vstate.current || "未安装";
      if (currentLine) {
        clearElement(currentLine);
        currentLine.appendChild(make("span", "", vstate.package || ""));
        currentLine.appendChild(make("span", "sr-only", (vstate.package && vstate.current ? " · " : "") + (vstate.current || "未知")));
      }
      if (list) list.innerHTML = "";
      if (compatBox) { compatBox.hidden = true; compatBox.textContent = ""; compatBox.className = "harness-version-compat"; }
      if (moreBtn) moreBtn.hidden = true;
      renderSteps(null, false);
      if (stepsList) stepsList.hidden = true;
      if (progressDetail) progressDetail.textContent = "";
      updateImpact();
      if (rollbackBtn) {
        rollbackBtn.hidden = !(vstate.previous && vstate.previous !== vstate.current);
        rollbackBtn.setAttribute("data-version", vstate.previous || "");
      }
      if (initialBtn) {
        initialBtn.hidden = !(vstate.initial && vstate.initial !== vstate.current);
        initialBtn.setAttribute("data-version", vstate.initial || "");
      }
      if (typeof dialog.showModal === "function") { if (!dialog.open) dialog.showModal(); }
      else dialog.setAttribute("open", "");
      loadVersions();
    }
    function closeDrawer() {
      if (!dialog) return;
      if (vstate.applying) return;
      if (typeof dialog.close === "function") { if (dialog.open) dialog.close(); }
      else dialog.removeAttribute("open");
    }
    function actionFor(version) {
      if (version === vstate.current) return "";
      if (version === vstate.initial && vstate.initial !== vstate.current) return "restore_initial";
      // Explicit versions are installed as selected; only the latest tag uses
      // the upgrade action (whose backend semantics follow the explicit version).
      if (cmpVersion(version, vstate.current) > 0 && version === vstate.latest) return "upgrade";
      return "switch";
    }
    function actionLabel(action, version) {
      if (action === "restore_initial") return "恢复镜像初始版";
      if (action === "upgrade" || cmpVersion(version, vstate.current) > 0) return "升级";
      if (action === "rollback") return "回退";
      return cmpVersion(version, vstate.current) < 0 ? "降级" : "切换";
    }
    function selectVersion(version, action) {
      if (vstate.applying) return;
      vstate.selected = version;
      vstate.selectedAction = action || actionFor(version) || "switch";
      updateImpact();
      renderVersionList();
    }
    function renderImpactRoute() {
      if (!impactRoute) return;
      clearElement(impactRoute);
      impactRoute.appendChild(make("span", "", vstate.current || "—"));
      impactRoute.appendChild(make("span", "impact-arrow", "→"));
      impactRoute.appendChild(make("span", "impact-target", vstate.selected || "—"));
    }
    function findVersionItem(version) {
      var items = vstate.versions || [];
      for (var i = 0; i < items.length; i++) {
        var item = items[i];
        var ver = item && typeof item === "object" ? (item.version || "") : item;
        if (ver === version) return item && typeof item === "object" ? item : { version: ver };
      }
      return null;
    }
    function isVersionIncompatible(version) {
      var item = findVersionItem(version);
      return !!(item && item.compatible === false);
    }
    function renderCompatibilityNote() {
      if (!compatBox) return;
      var c = vstate.compatibility;
      if (!c || !c.requirement) {
        compatBox.hidden = true;
        compatBox.textContent = "";
        compatBox.className = "harness-version-compat";
        return;
      }
      var plugin = c.plugin || "Multica DSH 插件";
      if (c.plugin_version) plugin += "@" + c.plugin_version;
      var text = plugin + " 要求 DSH 版本 " + c.requirement;
      if (c.current_version) {
        text += "；当前 " + c.current_version + (c.current_compatible ? " 兼容" : " 不兼容");
      }
      if (c.message) text += "。" + c.message;
      compatBox.hidden = false;
      compatBox.textContent = text;
      compatBox.className = "harness-version-compat" + (c.current_compatible === false ? " incompatible" : "");
    }
    function updateImpact() {
      renderImpactRoute();
      renderCompatibilityNote();
      var selectedIncompatible = !!(vstate.selected && isVersionIncompatible(vstate.selected));
      var selectedItem = vstate.selected ? findVersionItem(vstate.selected) : null;
      if (confirmBtn) {
        confirmBtn.disabled = !vstate.selected || vstate.selected === vstate.current || vstate.applying || selectedIncompatible;
        if (vstate.selected) {
          var act = vstate.selectedAction || actionFor(vstate.selected);
          confirmBtn.textContent = act === "upgrade" ? "确认升级至 " + vstate.selected : "确认切换至 " + vstate.selected;
        } else {
          confirmBtn.textContent = "确认切换";
        }
      }
      if (!impact) return;
      if (selectedIncompatible) {
        var note = selectedItem && selectedItem.compatibility_note ? selectedItem.compatibility_note : "与当前 Multica DSH 插件不兼容";
        impact.textContent = "目标版本 " + vstate.selected + " " + note + "，无法切换；请选择兼容版本。";
      } else if (vstate.selected && vstate.selected !== vstate.current) {
        impact.textContent = "将 " + vstate.name + " 从 " + (vstate.current || "未知") + " 切换至 " + vstate.selected + "。仅新任务使用目标版本，运行中的任务不受影响；保留现有配置，校验未通过时继续使用原版本。";
      } else if (vstate.selected === vstate.current) {
        impact.textContent = "当前已是该版本。";
      } else {
        impact.textContent = "选择一个版本后查看切换影响；切换会保留当前配置并核对任务入口。";
      }
    }
    function addVersionTag(info, text, cls, srText) {
      var tag = make("span", "harness-version-tag" + (cls ? " " + cls : ""));
      tag.appendChild(make("span", "", text));
      if (srText) tag.appendChild(make("span", "sr-only", srText));
      info.appendChild(tag);
    }
    function versionStatusText(item, v) {
      if (item && item.compatible === false) return "不兼容当前插件";
      if (v === vstate.current) return "可重装";
      if (item.latest || v === vstate.latest) return "在线安装";
      if (v === vstate.initial) return "离线可用";
      if (v === vstate.previous || item.available) return "本地已验证";
      return "在线安装";
    }
    function renderVersionList() {
      if (!list) return;
      list.innerHTML = "";
      if (vstate.loading) {
        list.appendChild(make("p", "muted harness-version-empty", "正在查询可用版本…"));
        if (moreBtn) moreBtn.hidden = true;
        return;
      }
      if (!vstate.versions.length) {
        var emptyText = "没有匹配的版本。";
        if (!vstate.includePre && !vstate.query && vstate.hasPrerelease) {
          emptyText = "没有匹配的正式版；含预发布版本，可勾选「显示预发布版本」查看。";
        }
        list.appendChild(make("p", "muted harness-version-empty", emptyText));
        if (moreBtn) moreBtn.hidden = true;
        return;
      }
      var all = vstate.versions;
      var visible = (!vstate.expanded && all.length > 4) ? all.slice(0, 4) : all;
      if (moreBtn) {
        moreBtn.hidden = all.length <= 4;
        moreBtn.textContent = vstate.expanded ? "收起更多版本" : "更多已发布版本";
      }
      for (var i = 0; i < visible.length; i++) {
        var item = visible[i];
        var v = item.version || item;
        var incompatible = item && typeof item === "object" && item.compatible === false;
        var row = make("div", "harness-version-row" + (v === vstate.selected ? " on" : "") + (incompatible ? " incompatible" : ""));
        row.setAttribute("data-version", v);
        row.setAttribute("data-version-compatible", incompatible ? "false" : "true");
        if (incompatible && item.compatibility_note) row.setAttribute("title", item.compatibility_note);
        row.setAttribute("role", "radio");
        row.setAttribute("aria-checked", v === vstate.selected ? "true" : "false");
        row.setAttribute("tabindex", "0");
        row.appendChild(make("span", "harness-version-radio"));
        var info = make("div", "harness-version-info");
        info.appendChild(make("b", "", v));
        if (item.latest || v === vstate.latest) addVersionTag(info, "latest", "latest", "最新");
        if (v === vstate.current) addVersionTag(info, "当前版本", "current", "");
        if (v === vstate.previous) addVersionTag(info, "上一可用版", "previous", "");
        if (v === vstate.initial) addVersionTag(info, "镜像初始版", "initial", "");
        if (incompatible) addVersionTag(info, "不兼容", "incompatible", "与当前插件不兼容");
        row.appendChild(info);
        row.appendChild(make("span", "harness-version-status" + (incompatible ? " incompatible" : ""), versionStatusText(item, v)));
        (function (version) {
          function choose() { selectVersion(version); }
          row.addEventListener("click", choose);
          row.addEventListener("keydown", function (event) {
            if (!event) return;
            if (event.key === "Enter" || event.key === " ") {
              if (event.preventDefault) event.preventDefault();
              choose();
            }
          });
        })(v);
        list.appendChild(row);
      }
    }
    function fetchVersions(includePre, probePrerelease) {
      var q = "/api/harness/versions?tool=" + encodeURIComponent(vstate.tool);
      if (includePre) q += "&include_prerelease=1";
      if (vstate.query) q += "&q=" + encodeURIComponent(vstate.query);
      harnessRequest("GET", q, null, 30000).then(function (res) {
        vstate.loading = false;
        if (!res.ok) {
          vstate.versions = [];
          vError((res.data && res.data.error) || "版本查询失败，请检查 registry 后重试。");
          renderVersionList();
          return;
        }
        var data = res.data || {};
        var versions = data.versions || [];
        if (probePrerelease) {
          vstate.hasPrerelease = versions.length > 0;
          if (versions.length > 0) {
            vstate.includePre = true;
            if (preBox) preBox.checked = true;
          }
        }
        // A tool with only prerelease releases returns an empty default list.
        // Probe once for prereleases and enable the toggle only if they exist.
        if (!probePrerelease && !vstate.includePre && !vstate.query && !vstate.prereleaseProbed && versions.length === 0 && !data.error) {
          vstate.prereleaseProbed = true;
          vstate.loading = true;
          renderVersionList();
          fetchVersions(true, true);
          return;
        }
        vstate.versions = versions;
        vstate.compatibility = data.compatibility || null;
        if (data.current_version) vstate.current = data.current_version;
        if (data.latest_version) vstate.latest = data.latest_version;
        if (data.previous_version) vstate.previous = data.previous_version;
        if (data.initial_version) vstate.initial = data.initial_version;
        if (currentValue) currentValue.textContent = vstate.current || "未安装";
        if (data.error) vError(data.error);
        updateImpact();
        renderVersionList();
      }, function (err) {
        vstate.loading = false;
        vError((err && err.message) || "版本查询失败，请稍后重试。");
        renderVersionList();
      });
    }
    function loadVersions() {
      if (!vstate.tool || vstate.loading) return;
      vstate.loading = true;
      vError("");
      renderVersionList();
      fetchVersions(vstate.includePre, false);
    }
    var stepDefs = [["prepare", "准备"], ["verify", "校验"], ["switch", "切换"], ["entry", "核对任务入口"]];
    function renderSteps(steps, applying) {
      if (!stepsList) return;
      stepsList.hidden = false;
      stepsList.innerHTML = "";
      var byKey = {};
      for (var i = 0; i < (steps || []).length; i++) byKey[steps[i].key || steps[i].name] = steps[i];
      for (var j = 0; j < stepDefs.length; j++) {
        var key = stepDefs[j][0], label = stepDefs[j][1];
        var found = byKey[key] || (steps || [])[j] || null;
        var li = document.createElement("li");
        li.setAttribute("data-version-step", key);
        var status = found ? (found.status || "pending") : (applying ? "pending" : "pending");
        li.setAttribute("data-version-step-status", status);
        li.className = "harness-step " + status;
        li.appendChild(make("span", "harness-step-dot", String(j + 1)));
        li.appendChild(make("span", "harness-step-label", label));
        var statusLabel = status === "ok" || status === "done" ? "完成" : status === "failed" || status === "error" ? "失败" : (status === "running" || status === "active") ? "进行中" : "等待";
        li.appendChild(make("span", "badge " + (status === "ok" || status === "done" ? "ok" : (status === "failed" || status === "error" ? "err" : "warn")), statusLabel));
        if (found && found.detail) li.appendChild(make("span", "muted", found.detail));
        stepsList.appendChild(li);
      }
    }
    function applyVersion(tool, version, action) {
      if (vstate.applying) return;
      if (!version) { vError("请选择版本。"); return; }
      vstate.applying = true;
      vError("");
      if (confirmBtn) confirmBtn.disabled = true;
      if (stepsList) stepsList.hidden = false;
      if (search) search.disabled = true;
      if (preBox) preBox.disabled = true;
      if (refreshBtn) refreshBtn.disabled = true;
      if (rollbackBtn) rollbackBtn.disabled = true;
      if (initialBtn) initialBtn.disabled = true;
      renderSteps(null, true);
      if (progressDetail) progressDetail.textContent = "正在切换版本，请稍候…";
      harnessRequest("POST", "/api/harness/version/apply", { tool: tool, version: version, action: action }, 300000).then(function (res) {
        var data = res.data || {};
        if (!res.ok || data.ok === false) {
          vstate.applying = false;
          if (confirmBtn) confirmBtn.disabled = !vstate.selected || vstate.selected === vstate.current;
          if (search) search.disabled = false;
          if (preBox) preBox.disabled = false;
          if (refreshBtn) refreshBtn.disabled = false;
          if (rollbackBtn) rollbackBtn.disabled = false;
          if (initialBtn) initialBtn.disabled = false;
          renderSteps(data.steps || [], false);
          var failure = data.error || "版本切换失败，已保留原版本。";
          vError(failure);
          if (progressDetail) progressDetail.textContent = failure;
          return;
        }
        renderSteps(data.steps || [], false);
        if (progressDetail) progressDetail.textContent = "版本切换完成，正在刷新页面…";
        window.setTimeout(function () { window.location.reload(); }, 600);
      }, function (err) {
        vstate.applying = false;
        if (confirmBtn) confirmBtn.disabled = !vstate.selected || vstate.selected === vstate.current;
        if (search) search.disabled = false;
        if (preBox) preBox.disabled = false;
        if (refreshBtn) refreshBtn.disabled = false;
        if (rollbackBtn) rollbackBtn.disabled = false;
        if (initialBtn) initialBtn.disabled = false;
        vError((err && err.message) || "版本切换请求失败，已保留原版本。");
      });
    }

    var detailButtonOpen = null;
    function hideDetailPanels(except) {
      var ids = ["dsh", "codex", "claude"];
      for (var i = 0; i < ids.length; i++) {
        var panel = document.getElementById("harness-detail-panel-" + ids[i]);
        if (panel) panel.hidden = ids[i] !== except;
      }
    }
    function openDetail(tool, card, button) {
      if (!detailDialog) return;
      hideDetailPanels(tool);
      if (detailSubtitle) {
        var name = card ? (card.getAttribute("data-tool-name") || "") : "";
        detailSubtitle.textContent = (name ? name + " · " : "") + "版本、调用链与同步范围";
      }
      if (typeof detailDialog.showModal === "function") { if (!detailDialog.open) detailDialog.showModal(); }
      else detailDialog.setAttribute("open", "");
      if (button) { button.setAttribute("aria-expanded", "true"); detailButtonOpen = button; }
    }
    function closeDetail() {
      if (!detailDialog) return;
      if (typeof detailDialog.close === "function") { if (detailDialog.open) detailDialog.close(); }
      else detailDialog.removeAttribute("open");
      if (detailButtonOpen) { detailButtonOpen.setAttribute("aria-expanded", "false"); detailButtonOpen = null; }
    }

    var manageButtons = page.querySelectorAll ? page.querySelectorAll("[data-harness-manage]") : [];
    for (var mb = 0; mb < manageButtons.length; mb++) {
      (function (btn) {
        btn.addEventListener("click", function () {
          var card = btn.closest ? btn.closest("[data-harness-tool]") : null;
          openDrawer(card, "switch");
        });
      })(manageButtons[mb]);
    }
    var upgradeButtons = page.querySelectorAll ? page.querySelectorAll("[data-harness-upgrade]") : [];
    for (var ub = 0; ub < upgradeButtons.length; ub++) {
      (function (btn) {
        btn.addEventListener("click", function () {
          var card = btn.closest ? btn.closest("[data-harness-tool]") : null;
          openDrawer(card, "upgrade");
        });
      })(upgradeButtons[ub]);
    }
    var detailButtons = page.querySelectorAll ? page.querySelectorAll("[data-harness-detail]") : [];
    for (var db = 0; db < detailButtons.length; db++) {
      (function (btn) {
        btn.addEventListener("click", function () {
          var card = btn.closest ? btn.closest("[data-harness-tool]") : null;
          var tool = btn.getAttribute("data-harness-detail") || (card ? card.getAttribute("data-harness-tool") : "") || "";
          openDetail(tool, card, btn);
        });
      })(detailButtons[db]);
    }
    var startupJump = page.querySelectorAll ? page.querySelectorAll("[data-harness-startup-jump]") : [];
    for (var sj = 0; sj < startupJump.length; sj++) {
      startupJump[sj].addEventListener("click", function () {
        var target = document.getElementById("harness-startup-record");
        if (target) {
          target.open = true;
          if (target.scrollIntoView) target.scrollIntoView({ behavior: "smooth", block: "start" });
        }
      });
    }
    if (search) {
      var searchTimer = null;
      search.addEventListener("input", function () {
        if (searchTimer) window.clearTimeout(searchTimer);
        searchTimer = window.setTimeout(function () { vstate.query = search.value.trim(); loadVersions(); }, 250);
      });
    }
    if (preBox) {
      preBox.addEventListener("change", function () { vstate.includePre = !!preBox.checked; loadVersions(); });
    }
    if (refreshBtn) refreshBtn.addEventListener("click", function () { if (!vstate.loading) loadVersions(); });
    if (cancelBtn) cancelBtn.addEventListener("click", closeDrawer);
    if (closeBtn) closeBtn.addEventListener("click", closeDrawer);
    if (moreBtn) {
      moreBtn.addEventListener("click", function () {
        vstate.expanded = !vstate.expanded;
        renderVersionList();
      });
    }
    if (rollbackBtn) {
      rollbackBtn.addEventListener("click", function () {
        var v = rollbackBtn.getAttribute("data-version") || vstate.previous;
        if (v) applyVersion(vstate.tool, v, "rollback");
      });
    }
    if (initialBtn) {
      initialBtn.addEventListener("click", function () {
        var v = initialBtn.getAttribute("data-version") || vstate.initial;
        if (v) applyVersion(vstate.tool, v, "restore_initial");
      });
    }
    if (confirmBtn) {
      confirmBtn.addEventListener("click", function () {
        if (!vstate.selected) { vError("请选择要切换的版本。"); return; }
        applyVersion(vstate.tool, vstate.selected, vstate.selectedAction || "switch");
      });
    }
    if (dialog) {
      dialog.addEventListener("close", function () { if (!vstate.applying) vError(""); });
    }
    if (detailDialog) {
      detailDialog.addEventListener("close", function () {
        if (detailButtonOpen) { detailButtonOpen.setAttribute("aria-expanded", "false"); detailButtonOpen = null; }
      });
      detailDialog.addEventListener("click", function (event) {
        if (event && event.target === detailDialog) closeDetail();
      });
    }
    if (detailClose) detailClose.addEventListener("click", closeDetail);

    var daemonDialog = document.getElementById("harness-daemon-confirm-dialog");
    var daemonDialogBody = document.getElementById("harness-daemon-confirm-body");
    var daemonDialogError = document.getElementById("harness-daemon-confirm-error");
    var daemonDialogOk = document.getElementById("harness-daemon-confirm-ok");
    var daemonDialogCancel = document.getElementById("harness-daemon-confirm-cancel");
    var daemonRestart = { token: "", busy: false };
    function setDaemonDialogError(msg) {
      if (!daemonDialogError) return;
      daemonDialogError.textContent = msg || "";
      daemonDialogError.hidden = !msg;
    }
    function closeDaemonDialog() {
      if (!daemonDialog) return;
      if (typeof daemonDialog.close === "function") {
        if (daemonDialog.open) {
          try { daemonDialog.close(); } catch (e) {}
        }
      } else {
        daemonDialog.removeAttribute("open");
      }
    }
    function cancelDaemonToken() {
      var token = daemonRestart.token;
      daemonRestart.token = "";
      if (!token) return;
      harnessRequest("POST", "/api/multica/confirm/cancel", { confirm_token: token }, 10000).then(function () {}, function () {});
    }
    function dismissDaemonDialog() {
      if (daemonRestart.busy) return;
      cancelDaemonToken();
      closeDaemonDialog();
    }
    function beginDaemonRestart() {
      if (daemonRestart.busy) return;
      if (page.getAttribute("data-readonly") === "true") {
        setError("当前只读，无法重启 daemon，请恢复后重试。");
        return;
      }
      daemonRestart.busy = true;
      setError("");
      harnessRequest("POST", "/api/multica/daemon/restart/prepare", {}, 10000).then(function (res) {
        daemonRestart.busy = false;
        if (!res.ok || !res.data || !res.data.confirm_token) {
          setError((res.data && res.data.error) || "无法准备 daemon 重启确认。");
          return;
        }
        if (!daemonDialog) {
          harnessRequest("POST", "/api/multica/confirm/cancel", { confirm_token: res.data.confirm_token }, 10000).then(function () {}, function () {});
          setError("无法显示确认对话框，未重启 daemon。");
          return;
        }
        daemonRestart.token = res.data.confirm_token;
        setDaemonDialogError("");
        if (daemonDialogBody) daemonDialogBody.textContent = res.data.impact || "将重启当前 daemon。";
        if (daemonDialogOk) daemonDialogOk.disabled = false;
        if (typeof daemonDialog.showModal === "function") {
          if (!daemonDialog.open) daemonDialog.showModal();
        } else {
          daemonDialog.setAttribute("open", "");
        }
      }, function (err) {
        daemonRestart.busy = false;
        setError((err && err.message) || "无法准备 daemon 重启确认。");
      });
    }
    function confirmDaemonRestart() {
      if (!daemonRestart.token || daemonRestart.busy) return;
      daemonRestart.busy = true;
      var token = daemonRestart.token;
      if (daemonDialogOk) daemonDialogOk.disabled = true;
      setDaemonDialogError("");
      harnessRequest("POST", "/api/multica/daemon/restart", { confirm_token: token }, 60000).then(function (res) {
        daemonRestart.busy = false;
        if (!res.ok || (res.data && res.data.error)) {
          daemonRestart.token = "";
          if (daemonDialogOk) daemonDialogOk.disabled = true;
          var msg = (res.data && (res.data.error || (res.data.failure && res.data.failure.reason))) || "重启 daemon 失败，请稍后重试。";
          setDaemonDialogError(msg + " 请取消后重新发起。");
          return;
        }
        daemonRestart.token = "";
        closeDaemonDialog();
        window.location.reload();
      }, function (err) {
        daemonRestart.busy = false;
        daemonRestart.token = "";
        if (daemonDialogOk) daemonDialogOk.disabled = true;
        setDaemonDialogError(((err && err.message) || "重启 daemon 请求失败，请稍后重试。") + " 请取消后重新发起。");
      });
    }
    if (daemonDialog) {
      daemonDialog.addEventListener("cancel", function (event) {
        if (event && event.preventDefault) event.preventDefault();
        dismissDaemonDialog();
      });
      daemonDialog.addEventListener("close", function () {
        if (!daemonRestart.busy) cancelDaemonToken();
      });
    }
    if (daemonDialogCancel) daemonDialogCancel.addEventListener("click", dismissDaemonDialog);
    if (daemonDialogOk) daemonDialogOk.addEventListener("click", confirmDaemonRestart);
    var daemonRestartButtons = queryAllHarnessLive("[data-harness-daemon-restart]");
    for (var dr = 0; dr < daemonRestartButtons.length; dr++) {
      daemonRestartButtons[dr].addEventListener("click", beginDaemonRestart);
    }
    window.addEventListener("pagehide", function () { vstate.applying = false; });

    // The first paint is a local-only skeleton with loading placeholders.
    // Fetch the live probe data asynchronously and fill dependencies, daemon
    // discovery and version placeholders without blocking the page load.
    var liveError = document.getElementById("harness-live-error");
    var liveErrorText = document.getElementById("harness-live-error-text");
    var liveRetry = document.getElementById("harness-live-retry");
    var liveLoading = false;

    // The detail drawer lives outside #harness-page (it is a top-level <dialog>),
    // so live updates must query both the page and the drawer.
    function queryAllHarnessLive(selector) {
      var results = [];
      var scopes = [page, detailDialog];
      for (var s = 0; s < scopes.length; s++) {
        var scope = scopes[s];
        if (!scope || typeof scope.querySelectorAll !== "function") continue;
        var found = scope.querySelectorAll(selector) || [];
        for (var i = 0; i < found.length; i++) {
          var node = found[i];
          if (!node) continue;
          var exists = false;
          for (var j = 0; j < results.length; j++) {
            if (results[j] === node) { exists = true; break; }
          }
          if (!exists) results.push(node);
        }
      }
      return results;
    }

    function harnessDepStatusText(dep) {
      if (!dep || dep.pending) return "加载中…";
      if (dep.available) return dep.version ? "可用 · " + dep.version : "可用";
      if (dep.state === "missing") return "未检测到";
      if (dep.state === "unavailable") return "不可用";
      return dep.state || "—";
    }
    function harnessDepTone(dep) {
      if (!dep || dep.pending) return "muted";
      return dep.available ? "ok" : "warn";
    }
    function harnessDaemonStatusLabel(rt) {
      if (!rt || rt.pending) return "加载中…";
      if (!rt.daemon_running) return "daemon 未运行";
      if (rt.not_installed) return "未安装";
      if (rt.compat_incompatible) return "插件不兼容";
      if (rt.profile_probe_checked && !rt.profile_probe_ok) return "profile 探测失败";
      if (rt.mismatch) return rt.path ? "发现路径不一致" : "未发现任务入口";
      if (rt.checked && !rt.registered) return "未注册为运行时";
      if (!rt.checked) return "未确认";
      return "已发现";
    }
    function harnessDaemonTone(rt) {
      if (!rt || rt.pending) return "muted";
      if (!rt.daemon_running || rt.not_installed) return "muted";
      if (rt.compat_incompatible || (rt.profile_probe_checked && !rt.profile_probe_ok) || rt.mismatch || (rt.checked && !rt.registered) || !rt.checked) return "warn";
      return "ok";
    }
    function setStatusPill(el, tone, text) {
      if (!el) return;
      el.className = "status-pill" + (tone ? " " + tone : "");
      el.textContent = text == null ? "" : String(text);
    }
    function setCheckState(el, tone, text) {
      if (!el) return;
      el.className = "harness-check-state" + (tone === "ok" ? " ok" : (tone === "warn" ? " warn" : ""));
      el.textContent = text == null ? "" : String(text);
    }
    function setOptionalText(container, selector, text) {
      if (!container || typeof container.querySelector !== "function") return;
      var el = container.querySelector(selector);
      if (!el) return;
      el.textContent = text || "";
      el.hidden = !text;
    }
    function findHarnessDep(deps, name) {
      var list = deps || [];
      for (var i = 0; i < list.length; i++) {
        if (list[i] && list[i].name === name) return list[i];
      }
      return null;
    }
    function applyHarnessDependencies(deps) {
      var list = deps || [];
      var needsRepair = false;
      var nodeAvailable = false;
      var targetMissing = false;
      for (var i = 0; i < list.length; i++) {
        var dep = list[i] || {};
        if (dep.pending) continue;
        if (dep.required && !dep.available) needsRepair = true;
        if (dep.name === "node") nodeAvailable = !!dep.available;
        if ((dep.name === "npm" || dep.name === "pnpm") && !dep.available) targetMissing = true;
      }
      var card = document.getElementById("harness-deps-card");
      if (card) {
        card.setAttribute("data-deps-needs-repair", needsRepair ? "true" : "false");
        card.setAttribute("data-deps-pending", "false");
      }
      var overall = document.getElementById("harness-deps-overall");
      if (overall) setStatusPill(overall, needsRepair ? "warn" : "ok", needsRepair ? "需要处理" : "依赖就绪");
      var repairBtn = document.getElementById("harness-deps-repair");
      if (repairBtn) repairBtn.hidden = !(nodeAvailable && targetMissing);

      var names = ["node", "npm", "pnpm", "corepack"];
      for (var n = 0; n < names.length; n++) {
        var name = names[n];
        var item = document.getElementById("harness-dep-" + name);
        if (!item) continue;
        var depView = findHarnessDep(list, name);
        item.setAttribute("data-dep-state", depView ? (depView.pending ? "pending" : (depView.state || "")) : "");
        item.setAttribute("data-dep-available", depView && depView.available ? "true" : "false");
        if (typeof item.querySelector === "function") {
          setStatusPill(item.querySelector("[data-harness-dep-status]"), harnessDepTone(depView), harnessDepStatusText(depView));
        }
        setOptionalText(item, "[data-harness-dep-path]", depView ? (depView.display || depView.path || "") : "");
        setOptionalText(item, "[data-harness-dep-detail]", depView ? (depView.detail || "") : "");
        setOptionalText(item, "[data-harness-dep-hint]", depView ? (depView.repair_hint || "") : "");
      }

      var rows = queryAllHarnessLive("[data-harness-detail-dep]");
      for (var r = 0; r < rows.length; r++) {
        var row = rows[r];
        if (!row || typeof row.querySelector !== "function") continue;
        var rowName = row.getAttribute("data-harness-detail-dep") || "";
        var rowDep = findHarnessDep(list, rowName);
        var stateEl = row.querySelector("[data-harness-detail-dep-status]");
        if (stateEl) {
          var tone = rowDep && !rowDep.pending ? (rowDep.available ? "ok" : "warn") : "muted";
          setCheckState(stateEl, tone, harnessDepStatusText(rowDep));
        }
        var depPath = rowDep ? (rowDep.display || rowDep.path || "") : "";
        var pathEl = row.querySelector("[data-harness-detail-dep-path]");
        if (pathEl) {
          pathEl.textContent = depPath;
          pathEl.hidden = !depPath;
        }
        var depDetail = rowDep ? (rowDep.detail || "") : "";
        var detailEl = row.querySelector("[data-harness-detail-dep-detail]");
        if (detailEl) {
          detailEl.textContent = depDetail;
          detailEl.hidden = !depDetail;
        }
      }
    }
    function applyHarnessDaemonRuntime(tool) {
      var rt = tool.daemon_runtime || {};
      var sections = queryAllHarnessLive("[data-harness-detail-daemon]");
      for (var i = 0; i < sections.length; i++) {
        var section = sections[i];
        if (!section || typeof section.querySelector !== "function") continue;
        if ((section.getAttribute("data-harness-detail-daemon") || "") !== (tool.id || "")) continue;
        section.setAttribute("data-harness-daemon-pending", rt.pending ? "true" : "false");
        setCheckState(section.querySelector("[data-harness-daemon-status]"), harnessDaemonTone(rt), harnessDaemonStatusLabel(rt));
        var pathEl = section.querySelector("[data-harness-daemon-path]");
        if (pathEl) {
          pathEl.textContent = rt.path_display || "";
          pathEl.hidden = !!rt.pending || !rt.path_display;
        }
        var versionEl = section.querySelector("[data-harness-daemon-version]");
        if (versionEl) {
          versionEl.textContent = rt.version ? " · " + rt.version : "";
          versionEl.hidden = !!rt.pending || !rt.version;
        }
        var pendingEl = section.querySelector("[data-harness-daemon-pending]");
        if (pendingEl) pendingEl.hidden = !rt.pending;
        var emptyEl = section.querySelector("[data-harness-daemon-empty]");
        if (emptyEl) emptyEl.hidden = !!rt.pending || !!rt.path_display;
        var msgEl = section.querySelector("[data-harness-daemon-message]");
        var msgRow = section.querySelector("[data-harness-daemon-message-row]");
        if (msgEl) msgEl.textContent = rt.message || "";
        if (msgRow) msgRow.hidden = !rt.message;
        var hintEl = section.querySelector("[data-harness-daemon-hint]");
        var hintRow = section.querySelector("[data-harness-daemon-hint-row]");
        if (hintEl) hintEl.textContent = rt.hint || "";
        if (hintRow) hintRow.hidden = !rt.hint;
        var warning = section.querySelector("[data-harness-daemon-warning]");
        if (rt.needs_restart) {
          var readonly = page.getAttribute("data-readonly") === "true";
          if (!warning) {
            warning = make("div", "harness-daemon-warning");
            warning.setAttribute("data-harness-daemon-warning", "");
            var btn = make("button", "btn sm harness-daemon-restart", "重启 daemon 生效");
            btn.type = "button";
            btn.setAttribute("data-harness-daemon-restart", tool.id || "");
            if (readonly) {
              btn.disabled = true;
              btn.title = "当前只读，无法重启 daemon";
            }
            btn.addEventListener("click", beginDaemonRestart);
            warning.appendChild(btn);
            if (readonly) {
              warning.appendChild(make("span", "muted harness-daemon-readonly", "当前只读，无法重启 daemon。"));
            }
            section.appendChild(warning);
          }
          warning.hidden = false;
          var restartBtn = section.querySelector("[data-harness-daemon-restart]");
          if (restartBtn) {
            restartBtn.disabled = readonly;
            restartBtn.title = readonly ? "当前只读，无法重启 daemon" : "";
          }
        } else if (warning) {
          warning.hidden = true;
        }
      }
    }
    function applyHarnessToolLive(tool) {
      if (!tool) return;
      var card = document.getElementById("harness-card-" + tool.id);
      if (card) {
        card.setAttribute("data-install-source", tool.install_source || "");
        card.setAttribute("data-current", tool.current_version || "");
        card.setAttribute("data-latest", tool.latest_version || "");
        card.setAttribute("data-previous", tool.previous_version || "");
        card.setAttribute("data-initial", tool.initial_version || "");
        card.setAttribute("data-version-pending", tool.version_pending ? "true" : "false");
      }
      var currentEl = document.getElementById("harness-current-" + tool.id);
      if (currentEl) currentEl.textContent = tool.version_pending ? "加载中…" : (tool.current_version || "未安装");
      var detailCurrent = document.getElementById("harness-detail-current-" + tool.id);
      if (detailCurrent) detailCurrent.textContent = tool.version_pending ? "加载中…" : (tool.current_version || "未安装");
      var detailInitial = document.getElementById("harness-detail-initial-" + tool.id);
      if (detailInitial) detailInitial.textContent = tool.version_pending ? "加载中…" : (tool.initial_version || "—");
      var latestEl = document.getElementById("harness-latest-" + tool.id);
      if (latestEl && tool.latest_known) {
        var baseClass = String(latestEl.className || "").replace(/\bis-empty\b/g, "").replace(/\s+/g, " ").trim();
        latestEl.className = baseClass + (tool.latest_version && tool.latest_version !== tool.current_version ? " is-new" : "");
        latestEl.textContent = tool.latest_version || "—";
      }
      var detailLatest = document.getElementById("harness-detail-latest-" + tool.id);
      if (detailLatest) detailLatest.textContent = tool.latest_known ? (tool.latest_version || "—") : "尚未刷新";
      applyHarnessDaemonRuntime(tool);
    }
    function formatHarnessLiveTime(raw) {
      if (!raw) return "";
      var parsed = new Date(raw);
      if (!parsed || isNaN(parsed.getTime())) return String(raw);
      function pad(n) { return n < 10 ? "0" + n : String(n); }
      return pad(parsed.getMonth() + 1) + "-" + pad(parsed.getDate()) + " " + pad(parsed.getHours()) + ":" + pad(parsed.getMinutes());
    }
    function setLiveErrorVisible(text) {
      if (liveError) liveError.hidden = !text;
      if (liveErrorText && text) liveErrorText.textContent = text;
    }
    function markHarnessVersionPlaceholders(text) {
      var ids = ["dsh", "codex", "claude"];
      for (var i = 0; i < ids.length; i++) {
        var id = ids[i];
        var card = document.getElementById("harness-card-" + id);
        if (!card || card.getAttribute("data-version-pending") !== "true") continue;
        var currentEl = document.getElementById("harness-current-" + id);
        if (currentEl) currentEl.textContent = text;
        var detailCurrent = document.getElementById("harness-detail-current-" + id);
        if (detailCurrent) detailCurrent.textContent = text;
        var detailInitial = document.getElementById("harness-detail-initial-" + id);
        if (detailInitial) detailInitial.textContent = text;
      }
    }
    function resetHarnessPlaceholders() {
      page.setAttribute("data-harness-live-state", "loading");
      var card = document.getElementById("harness-deps-card");
      if (card) {
        card.setAttribute("data-deps-needs-repair", "false");
        card.setAttribute("data-deps-pending", "true");
      }
      var overall = document.getElementById("harness-deps-overall");
      if (overall) setStatusPill(overall, "muted", "加载中…");
      var repairBtn = document.getElementById("harness-deps-repair");
      if (repairBtn) repairBtn.hidden = true;
      markHarnessVersionPlaceholders("加载中…");
      var deps = queryAllHarnessLive("[data-harness-dep]");
      for (var i = 0; i < deps.length; i++) {
        var item = deps[i];
        if (!item) continue;
        item.setAttribute("data-dep-state", "pending");
        item.setAttribute("data-dep-available", "false");
        if (typeof item.querySelector === "function") {
          setStatusPill(item.querySelector("[data-harness-dep-status]"), "muted", "加载中…");
        }
        setOptionalText(item, "[data-harness-dep-path]", "");
        setOptionalText(item, "[data-harness-dep-detail]", "");
        setOptionalText(item, "[data-harness-dep-hint]", "");
      }
      var depRows = queryAllHarnessLive("[data-harness-detail-dep]");
      for (var d = 0; d < depRows.length; d++) {
        var row = depRows[d];
        if (!row || typeof row.querySelector !== "function") continue;
        setCheckState(row.querySelector("[data-harness-detail-dep-status]"), "muted", "加载中…");
        var rowPath = row.querySelector("[data-harness-detail-dep-path]");
        if (rowPath) { rowPath.textContent = ""; rowPath.hidden = true; }
        var rowDetail = row.querySelector("[data-harness-detail-dep-detail]");
        if (rowDetail) { rowDetail.textContent = ""; rowDetail.hidden = true; }
      }
      var sections = queryAllHarnessLive("[data-harness-detail-daemon]");
      for (var s = 0; s < sections.length; s++) {
        var section = sections[s];
        if (!section || typeof section.querySelector !== "function") continue;
        section.setAttribute("data-harness-daemon-pending", "true");
        setCheckState(section.querySelector("[data-harness-daemon-status]"), "muted", "加载中…");
        var pathEl = section.querySelector("[data-harness-daemon-path]");
        if (pathEl) { pathEl.textContent = ""; pathEl.hidden = true; }
        var verEl = section.querySelector("[data-harness-daemon-version]");
        if (verEl) { verEl.textContent = ""; verEl.hidden = true; }
        var pendingEl = section.querySelector("[data-harness-daemon-pending]");
        if (pendingEl) { pendingEl.textContent = "加载中…"; pendingEl.hidden = false; }
        var emptyEl = section.querySelector("[data-harness-daemon-empty]");
        if (emptyEl) emptyEl.hidden = true;
        var msgRow = section.querySelector("[data-harness-daemon-message-row]");
        var msgEl = section.querySelector("[data-harness-daemon-message]");
        if (msgEl) msgEl.textContent = "正在检测 daemon 任务发现状态…";
        if (msgRow) msgRow.hidden = false;
        var hintRow = section.querySelector("[data-harness-daemon-hint-row]");
        if (hintRow) hintRow.hidden = true;
        var warning = section.querySelector("[data-harness-daemon-warning]");
        if (warning) warning.hidden = true;
      }
    }
    function markHarnessLiveFailure() {
      page.setAttribute("data-harness-live-state", "failed");
      setLiveErrorVisible("探测数据加载失败，当前显示的数据不完整，请稍后重试。");
      var overall = document.getElementById("harness-deps-overall");
      if (overall) setStatusPill(overall, "warn", "加载失败");
      markHarnessVersionPlaceholders("加载失败");
      var deps = queryAllHarnessLive("[data-harness-dep]");
      for (var i = 0; i < deps.length; i++) {
        var item = deps[i];
        if (!item) continue;
        item.setAttribute("data-dep-state", "failed");
        item.setAttribute("data-dep-available", "false");
        if (typeof item.querySelector === "function") {
          setStatusPill(item.querySelector("[data-harness-dep-status]"), "warn", "加载失败");
        }
      }
      var rows = queryAllHarnessLive("[data-harness-detail-dep]");
      for (var r = 0; r < rows.length; r++) {
        if (!rows[r] || typeof rows[r].querySelector !== "function") continue;
        setCheckState(rows[r].querySelector("[data-harness-detail-dep-status]"), "warn", "加载失败");
      }
      var sections = queryAllHarnessLive("[data-harness-detail-daemon]");
      for (var s = 0; s < sections.length; s++) {
        var section = sections[s];
        if (!section || typeof section.querySelector !== "function") continue;
        setCheckState(section.querySelector("[data-harness-daemon-status]"), "warn", "加载失败");
        var pathEl = section.querySelector("[data-harness-daemon-path]");
        if (pathEl) { pathEl.textContent = ""; pathEl.hidden = true; }
        var verEl = section.querySelector("[data-harness-daemon-version]");
        if (verEl) { verEl.textContent = ""; verEl.hidden = true; }
        var pendingEl = section.querySelector("[data-harness-daemon-pending]");
        if (pendingEl) { pendingEl.textContent = "加载失败"; pendingEl.hidden = false; }
        var emptyEl = section.querySelector("[data-harness-daemon-empty]");
        if (emptyEl) emptyEl.hidden = true;
        var msgEl = section.querySelector("[data-harness-daemon-message]");
        var msgRow = section.querySelector("[data-harness-daemon-message-row]");
        if (msgEl) msgEl.textContent = "daemon 探测数据加载失败，请重试。";
        if (msgRow) msgRow.hidden = false;
        var hintRow = section.querySelector("[data-harness-daemon-hint-row]");
        if (hintRow) hintRow.hidden = true;
        var warning = section.querySelector("[data-harness-daemon-warning]");
        if (warning) warning.hidden = true;
      }
    }
    function applyHarnessLiveView(view) {
      page.setAttribute("data-harness-live-state", "ready");
      setLiveErrorVisible("");
      var deps = view.dependencies || [];
      applyHarnessDependencies(deps);
      var tools = view.tools || [];
      for (var i = 0; i < tools.length; i++) {
        var tool = tools[i] || {};
        applyHarnessToolLive(tool);
        if (!deps.length && tool.dependencies && tool.dependencies.length) {
          applyHarnessDependencies(tool.dependencies);
        }
      }
      var detectedAt = document.getElementById("harness-detected-at");
      if (detectedAt && view.generated_at) {
        detectedAt.textContent = formatHarnessLiveTime(view.generated_at);
        detectedAt.setAttribute("datetime", view.generated_at);
      }
    }
    function loadHarnessLive(isRetry) {
      if (liveLoading) return;
      liveLoading = true;
      if (isRetry) resetHarnessPlaceholders();
      else page.setAttribute("data-harness-live-state", "loading");
      if (liveRetry) liveRetry.disabled = true;
      setLiveErrorVisible("");
      if (typeof fetch !== "function") {
        liveLoading = false;
        if (liveRetry) liveRetry.disabled = false;
        markHarnessLiveFailure();
        return;
      }
      harnessRequest("GET", "/api/harness", null, 60000).then(function (res) {
        liveLoading = false;
        if (liveRetry) liveRetry.disabled = false;
        if (res && res.status === 401) return;
        if (!res || !res.ok || !res.data || !res.data.tools) {
          markHarnessLiveFailure();
          return;
        }
        applyHarnessLiveView(res.data);
      }, function () {
        liveLoading = false;
        if (liveRetry) liveRetry.disabled = false;
        markHarnessLiveFailure();
      });
    }
    if (liveRetry) {
      liveRetry.addEventListener("click", function () { loadHarnessLive(true); });
    }
    loadHarnessLive(false);
  }

  function initSync() {
    var page = document.getElementById("sync-page");
    if (!page) {
      return;
    }
    if (page.getAttribute("data-harness-flow") === "true") {
      initHarnessSync(page);
      return;
    }
    var nativeMode = page.getAttribute("data-native-mode") === "1";
    var entryKind = page.getAttribute("data-entry-kind");
    if (entryKind && entryKind !== "form") {
      return;
    }
    var shell = typeof document.querySelector === "function" ? document.querySelector(".shell") : null;
    var csrfMeta = document.querySelector('meta[name="csrf-token"]');
    var csrf = csrfMeta ? csrfMeta.getAttribute("content") : "";
    var targetToolOrder = ["dsh", "codex", "claude"];
    var contentOrder = ["models", "mcp", "provider"];
    var contentLabels = { models: "模型和网关配置", mcp: "MCP", provider: "Codex provider" };
    var scopePanel = document.getElementById("sync-step-scope");
    var previewPanel = document.getElementById("sync-step-preview");
    var resultPanel = document.getElementById("sync-step-result");
    var scopeBar = document.getElementById("sync-scope-bar");
    var scopeReason = document.getElementById("sync-scope-reason");
    var previewButton = document.getElementById("sync-preview-button");
    var previewSummary = document.getElementById("sync-preview-summary");
    var previewError = document.getElementById("sync-preview-error");
    var previewNotice = document.getElementById("sync-preview-notice");
    var previewUnmanaged = document.getElementById("sync-preview-unmanaged");
    var previewUnmanagedText = document.getElementById("sync-preview-unmanaged-text");
    var overwriteUnmanagedBox = document.getElementById("sync-overwrite-unmanaged");
    var previewCards = document.getElementById("sync-preview-cards");
    var previewBarText = document.getElementById("sync-preview-bar-text");
    var backScopeButton = document.getElementById("sync-back-scope");
    var checkScopeButton = document.getElementById("sync-check-scope");
    var resultError = document.getElementById("sync-result-error");
    var resultRestoreFailed = document.getElementById("sync-result-restore-failed");
    var resultTableWrap = document.getElementById("sync-result-table-wrap");
    var resultTable = document.getElementById("sync-result-table");
    var resultBody = document.getElementById("sync-result-body");
    var resultEmpty = document.getElementById("sync-result-empty");
    var resultBar = document.getElementById("sync-result-bar");
    var resultBarText = document.getElementById("sync-result-bar-text");
    var resultOverview = document.getElementById("sync-result-overview");
    var resultRetry = document.getElementById("sync-result-retry");
    var resultRefresh = document.getElementById("sync-result-refresh");
    var resultScopeButton = document.getElementById("sync-result-scope");
    var sourceBadge = document.getElementById("sync-source-badge");
    var sourceTarget = document.getElementById("sync-source-target");
    var sourceKey = document.getElementById("sync-source-key");
    var sourceModels = document.getElementById("sync-source-models");
    var sourceError = document.getElementById("sync-source-error");
    var reconcileBlock = document.getElementById("sync-reconcile");
    var reconcileSummary = document.getElementById("sync-reconcile-summary");
    var reconcileNext = document.getElementById("sync-reconcile-next");
    var reconcileError = document.getElementById("sync-reconcile-error");
    var reconcileWarnings = document.getElementById("sync-reconcile-warnings");
    var reconcileRetry = document.getElementById("sync-reconcile-retry");
    var reconcilePreview = document.getElementById("sync-reconcile-preview");
    var claudeWarningTop = document.getElementById("sync-claude-warning-top");
    var claudeWarningTopMessage = document.getElementById("sync-claude-warning-message-top");
    var claudeWarningTopNext = document.getElementById("sync-claude-warning-next-top");
    var claudePreviewTop = document.getElementById("sync-claude-preview-top");
    var claudeWarning = document.getElementById("sync-claude-warning");
    var claudeWarningMessage = document.getElementById("sync-claude-warning-message");
    var claudeWarningNext = document.getElementById("sync-claude-warning-next");
    var claudePreview = document.getElementById("sync-claude-preview");
    var sourceRetry = document.getElementById("sync-source-retry");
    var sourceAutoHint = document.getElementById("sync-source-auto-hint");
    var defaultRow = document.getElementById("sync-default-row");
    var changeDefaultBox = document.getElementById("sync-change-default");
    var defaultModelSelect = document.getElementById("sync-default-model");
    var scopeNote = document.getElementById("sync-scope-note");
    var confirmDialog = document.getElementById("sync-confirm-dialog");
    var confirmForm = document.getElementById("sync-confirm-form");
    var confirmTitle = document.getElementById("sync-confirm-title");
    var confirmStatic = document.getElementById("sync-confirm-static");
    var confirmRange = document.getElementById("sync-confirm-range");
    var confirmFiles = document.getElementById("sync-confirm-files");
    var confirmBlocked = document.getElementById("sync-confirm-blocked");
    var confirmImpact = document.getElementById("sync-confirm-impact");
    var confirmError = document.getElementById("sync-confirm-error");
    var confirmWriting = document.getElementById("sync-confirm-writing");
    var writeSteps = document.getElementById("sync-write-steps");
    var writeNotice = document.getElementById("sync-write-notice");
    var confirmBack = document.getElementById("sync-confirm-back");
    var confirmSubmit = document.getElementById("sync-confirm-submit");
    var targetBoxes = [];
    for (var targetIndex = 0; targetIndex < targetToolOrder.length; targetIndex++) {
      var box = document.getElementById("sync-target-" + targetToolOrder[targetIndex]);
      if (box) {
        targetBoxes.push(box);
      }
    }
    var contentBoxes = [];
    for (var contentIndex = 0; contentIndex < contentOrder.length; contentIndex++) {
      var cbox = document.getElementById("sync-content-" + contentOrder[contentIndex]);
      if (cbox) {
        contentBoxes.push(cbox);
      }
    }
    var state = {
      queryReady: page.getAttribute("data-query-ready") === "true",
      modelsReady: page.getAttribute("data-models-ready") === "true",
      keyConfigured: page.getAttribute("data-key-configured") === "true",
      keyReadOnly: page.getAttribute("data-key-read-only") === "true",
      target: page.getAttribute("data-target") || "",
      mode: page.getAttribute("data-mode") || "",
      scopeConfirmed: page.getAttribute("data-scope-confirmed") === "true",
      pendingSync: page.getAttribute("data-pending-sync") === "true",
      entryBlocked: false,
      source: {},
      reconcile: null,
      reconcileStatus: page.getAttribute("data-reconcile-status") || "",
      reconcileAction: page.getAttribute("data-reconcile-action") || "",
      reconcileRunning: page.getAttribute("data-reconcile-running") === "true",
      reconcileRetryPending: false,
      reconcilePollGeneration: 0,
      reconcilePollTimer: null,
      reconcilePollActive: false,
      claudeMCPLost: page.getAttribute("data-claude-mcp-lost") === "true",
      models: [],
      preview: null,
      previewSelection: null,
      previewMessage: "",
      token: "",
      operationId: "",
      lastResult: null,
      lastRetryTool: "",
      previewPending: false,
      checkPending: false,
      overwriteUnmanaged: false,
      applyPending: false,
      applying: false,
      queryPending: false,
      modelsPending: false,
      queryFailed: false,
      modelsFailed: false,
      resultRefreshPending: false,
      confirmOpen: false,
      redirecting: false,
      pollGeneration: 0,
      pollTimer: null
    };
    if (state.reconcileStatus || state.reconcileAction || state.reconcileRunning) {
      state.reconcile = {
        status: state.reconcileStatus,
        action: state.reconcileAction,
        running: state.reconcileRunning,
        summary: reconcileSummary ? reconcileSummary.textContent : "",
        next_step: reconcileNext ? reconcileNext.textContent : ""
      };
    }

    function toolName(tool) {
      if (tool === "dsh") {
        return "DSH";
      }
      if (tool === "codex") {
        return "Codex";
      }
      if (tool === "claude") {
        return "Claude Code";
      }
      return tool ? String(tool) : "";
    }

    function newEl(tag, className, text) {
      var el = document.createElement(tag);
      if (className) {
        el.className = className;
      }
      if (typeof text === "string") {
        el.textContent = text;
      }
      return el;
    }

    function appendText(parent, text) {
      if (!parent) {
        return;
      }
      var value = text == null ? "" : String(text);
      if (typeof document.createTextNode === "function") {
        parent.appendChild(document.createTextNode(value));
        return;
      }
      var span = document.createElement("span");
      span.textContent = value;
      parent.appendChild(span);
    }

    function setHidden(el, hidden) {
      if (el) {
        el.hidden = !!hidden;
      }
    }

    function setMessage(el, text, visible) {
      if (!el) {
        return;
      }
      el.textContent = visible ? (text || "") : "";
      el.hidden = !visible;
    }

    function showSourceError(message) {
      setMessage(sourceError, message, !!message);
    }

    function showPreviewError(message) {
      setMessage(previewError, message, !!message);
    }

    function showPreviewFailure(message) {
      if (previewPanel && !previewPanel.hidden) {
        showPreviewError(message);
      } else {
        showSourceError(message);
      }
    }

    function showResultError(message) {
      setMessage(resultError, message, !!message);
    }

    function updateSyncTime(container, prefix, text, title, datetime, suffix) {
      if (!container) {
        return;
      }
      container.textContent = "";
      if (prefix) {
        appendText(container, prefix);
      }
      if (text) {
        var timeEl = newEl("time", "", text);
        if (title) {
          timeEl.setAttribute("title", title);
        }
        if (datetime) {
          timeEl.setAttribute("datetime", datetime);
        }
        container.appendChild(timeEl);
      }
      if (suffix) {
        appendText(container, suffix);
      }
    }

    function shortSyncPath(path) {
      if (!path) {
        return "";
      }
      var text = String(path);
      var markers = ["/.claude.json", "/.claude/", "/.codex/", "/.dsh/", "/.claude", "/.codex", "/.dsh"];
      for (var i = 0; i < markers.length; i++) {
        var index = text.indexOf(markers[i]);
        if (index >= 0) {
          return "~" + text.slice(index);
        }
      }
      return text;
    }

    function refusalLabel(classId) {
      if (classId === "parse") {
        return "无法解析";
      }
      if (classId === "unsafe_edit") {
        return "无法安全修改";
      }
      if (classId === "path") {
        return "路径不在允许的目录内";
      }
      if (classId === "unwritable") {
        return "目录不可写";
      }
      if (classId === "credential_conflict") {
        return "凭据冲突";
      }
      return "无法安全修改";
    }

    function keyStatusHint(status) {
      if (status === "verification_required") {
        return "任务密钥可用性：需重新同步。请在配置同步页重新预览并写入 DSH、Codex，回读通过后新启动的任务才会取得密钥。";
      }
      if (status === "blocked" || status === "missing" || status === "mismatch") {
        return "任务密钥可用性：不可用。请按同步结果重新同步工具配置，回读通过后新启动的任务才会取得密钥。";
      }
      return "";
    }

    function failureText(failure) {
      if (!failure) {
        return "";
      }
      var text = failure.reason || failure.class || "";
      if (failure.next_step) {
        text += (text ? " " : "") + "下一步：" + failure.next_step;
      }
      return text;
    }

    function syncRequest(method, path, body, timeoutMs, noRedirectOn401) {
      var limit = typeof timeoutMs === "number" ? timeoutMs : 15000;
      return new Promise(function (resolve, reject) {
        var settled = false;
        var AbortCtor = (window && window.AbortController) || (typeof AbortController !== "undefined" ? AbortController : null);
        var controller = AbortCtor ? new AbortCtor() : null;
        var timer = window.setTimeout(function () {
          if (settled) {
            return;
          }
          settled = true;
          var timeoutError = new Error("request timed out");
          timeoutError.requestTimedOut = true;
          reject(timeoutError);
          if (controller) {
            try {
              controller.abort();
            } catch (e) {}
          }
        }, limit);
        function finishResolve(result) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          resolve(result);
        }
        function finishReject(err) {
          if (settled) {
            return;
          }
          settled = true;
          window.clearTimeout(timer);
          reject(err || new Error("request failed"));
        }
        var headers = { "Accept": "application/json" };
        var options = {
          method: method || "GET",
          credentials: "same-origin",
          headers: headers
        };
        if (method === "POST") {
          headers["Content-Type"] = "application/json";
          headers["X-CSRF-Token"] = csrf;
          options.body = JSON.stringify(body || {});
        }
        if (controller) {
          options.signal = controller.signal;
        }
        var request;
        try {
          request = fetch(path, options);
        } catch (e) {
          finishReject(e);
          return;
        }
        Promise.resolve(request).then(function (response) {
          if (response.status === 401) {
            if (!noRedirectOn401 && !state.redirecting) {
              state.redirecting = true;
              window.location.assign("/");
            }
            finishResolve({ status: 401, ok: false, redirect: !noRedirectOn401, data: null });
            return null;
          }
          var parser;
          try {
            parser = response.json();
          } catch (e) {
            parser = Promise.reject(e);
          }
          return Promise.resolve(parser).then(function (data) {
            finishResolve({ status: response.status, ok: !!response.ok, data: data || {} });
          }, function () {
            if (response.ok) {
              finishReject(new Error("response body unreadable"));
              return;
            }
            finishResolve({ status: response.status, ok: false, data: {} });
          });
        }).catch(function (err) {
          finishReject(err);
        });
      });
    }

    function cancelSyncToken(token) {
      if (!token) {
        return Promise.resolve();
      }
      return syncRequest("POST", "/api/sync/confirm/cancel", { confirm_token: token }, 10000, true).then(function () {}, function () {});
    }

    function updatePageAttrs() {
      if (!page || typeof page.setAttribute !== "function") {
        return;
      }
      page.setAttribute("data-query-ready", state.queryReady ? "true" : "false");
      page.setAttribute("data-models-ready", state.modelsReady ? "true" : "false");
      page.setAttribute("data-key-configured", state.keyConfigured ? "true" : "false");
      page.setAttribute("data-key-read-only", state.keyReadOnly ? "true" : "false");
      page.setAttribute("data-target", state.target || "");
      page.setAttribute("data-mode", state.mode || "");
      page.setAttribute("data-scope-confirmed", state.scopeConfirmed ? "true" : "false");
      page.setAttribute("data-pending-sync", state.pendingSync ? "true" : "false");
      page.setAttribute("data-reconcile-status", state.reconcileStatus || "");
      page.setAttribute("data-reconcile-action", state.reconcileAction || "");
      page.setAttribute("data-reconcile-running", state.reconcileRunning ? "true" : "false");
      page.setAttribute("data-claude-mcp-lost", state.claudeMCPLost ? "true" : "false");
    }

    function updateScopeNote() {
      setHidden(scopeNote, !state.scopeConfirmed);
    }

    function setReconcileError(message) {
      if (reconcileError) {
        setMessage(reconcileError, message, !!message);
        return;
      }
      if (message) {
        showSourceError(message);
      }
    }

    function updateReconcileUI(reconcile) {
      var current = reconcile || state.reconcile || {};
      state.reconcile = current;
      var status = current.status || "";
      var action = current.action || "";
      var running = !!current.running || status === "running";
      state.reconcileStatus = status;
      state.reconcileAction = action;
      state.reconcileRunning = running;
      if (reconcileBlock) {
        if (typeof reconcileBlock.setAttribute === "function") {
          reconcileBlock.setAttribute("data-reconcile-status", status);
          reconcileBlock.setAttribute("data-reconcile-action", action);
          reconcileBlock.setAttribute("data-reconcile-running", running ? "true" : "false");
        }
      }
      if (reconcileSummary) {
        var summaryText = current.summary || (running ? "正在核对…" : "");
        var atText = current.at_text || "";
        var prefix = summaryText;
        if (prefix && atText) {
          prefix += " ";
        }
        if (atText) {
          updateSyncTime(reconcileSummary, prefix, atText, current.at_title || "", current.at_datetime || current.at || "", "");
        } else {
          reconcileSummary.textContent = summaryText;
        }
      }
      if (reconcileNext) {
        var nextText = current.next_step || "";
        reconcileNext.textContent = nextText;
        reconcileNext.hidden = !nextText;
      }
      if (reconcileWarnings) {
        reconcileWarnings.textContent = "";
        var warnings = current.warnings || [];
        for (var wi = 0; wi < warnings.length; wi++) {
          if (!warnings[wi]) {
            continue;
          }
          reconcileWarnings.appendChild(newEl("p", "note warn sync-reconcile-warning", warnings[wi]));
        }
      }
      if (reconcileRetry) {
        reconcileRetry.hidden = action !== "retry";
        reconcileRetry.disabled = action !== "retry" || running || state.reconcileRetryPending || state.entryBlocked;
        reconcileRetry.textContent = state.reconcileRetryPending || running ? "核对中…" : "重试核对";
      }
      if (reconcilePreview) {
        reconcilePreview.hidden = action !== "preview";
        reconcilePreview.disabled = action !== "preview" || running;
        reconcilePreview.textContent = "去预览";
      }
      updatePageAttrs();
    }

    function updateClaudeMCPUI(claude) {
      var info = claude || {};
      var lost = !!info.lost;
      state.claudeMCPLost = lost;
      var message = info.message || (nativeMode
        ? "Claude Code 的 MCP 配置已丢失，需要重新同步。"
        : "容器重建后，Claude Code 的容器内 MCP 配置已丢失，需要重新同步。");
      var nextStep = info.next_step || "勾选 Claude Code 的 MCP 并重新预览确认。";
      setHidden(claudeWarningTop, !lost);
      setHidden(claudeWarning, !lost);
      if (claudeWarningTopMessage) {
        claudeWarningTopMessage.textContent = lost ? message : "";
      }
      if (claudeWarningTopNext) {
        claudeWarningTopNext.textContent = lost ? nextStep : "";
      }
      if (claudeWarningMessage) {
        claudeWarningMessage.textContent = lost ? message : "";
      }
      if (claudeWarningNext) {
        claudeWarningNext.textContent = lost ? nextStep : "";
      }
      updatePageAttrs();
    }

    function handleReconcilePreview() {
      setReconcileError("");
      showScopeStep();
    }

    function stopReconcilePolling() {
      state.reconcilePollGeneration += 1;
      if (state.reconcilePollTimer) {
        window.clearTimeout(state.reconcilePollTimer);
        state.reconcilePollTimer = null;
      }
      state.reconcilePollActive = false;
    }

    function startReconcilePolling() {
      if (state.reconcilePollActive) {
        return;
      }
      stopReconcilePolling();
      state.reconcilePollActive = true;
      var generation = state.reconcilePollGeneration;
      var failures = 0;
      function schedule(ms) {
        if (generation !== state.reconcilePollGeneration) {
          return;
        }
        state.reconcilePollTimer = window.setTimeout(tick, ms || 1000);
      }
      function pollFailed() {
        failures += 1;
        if (failures >= 3) {
          stopReconcilePolling();
          state.reconcileRetryPending = false;
          updateReconcileUI(state.reconcile);
          setReconcileError("自动核对状态刷新失败，请稍后重试。");
          return;
        }
        schedule(1000);
      }
      function tick() {
        state.reconcilePollTimer = null;
        if (generation !== state.reconcilePollGeneration) {
          return;
        }
        syncRequest("GET", "/api/sync", null, 10000, true).then(function (res) {
          if (generation !== state.reconcilePollGeneration) {
            return;
          }
          if (!res) {
            pollFailed();
            return;
          }
          if (res.status === 401) {
            stopReconcilePolling();
            state.reconcileRetryPending = false;
            updateReconcileUI(state.reconcile);
            return;
          }
          if (res.ok && res.data && typeof res.data === "object") {
            failures = 0;
            applySyncView(res.data);
            if (state.reconcileRunning) {
              schedule(1000);
              return;
            }
            stopReconcilePolling();
            state.reconcileRetryPending = false;
            updateReconcileUI(state.reconcile);
            return;
          }
          pollFailed();
        }).catch(function () {
          if (generation !== state.reconcilePollGeneration) {
            return;
          }
          pollFailed();
        });
      }
      tick();
    }

    function handleReconcileRetry() {
      if (state.reconcileRetryPending || state.reconcileRunning || state.entryBlocked) {
        return;
      }
      if (reconcileRetry && reconcileRetry.disabled) {
        return;
      }
      state.reconcileRetryPending = true;
      setReconcileError("");
      updateReconcileUI(state.reconcile);
      syncRequest("POST", "/api/sync/reconcile-retry", {}, 15000, false).then(function (res) {
        if (!res || res.redirect) {
          state.reconcileRetryPending = false;
          updateReconcileUI(state.reconcile);
          return;
        }
        var data = res.data || {};
        if (res.status === 409) {
          state.reconcileRetryPending = false;
          updateReconcileUI(state.reconcile);
          setReconcileError(data.error || "另一个操作正在进行，请稍后重试。");
          return;
        }
        if (res.ok) {
          if (data.reconcile && typeof data.reconcile === "object") {
            updateReconcileUI(data.reconcile);
          } else {
            updateReconcileUI({ status: "running", running: true, summary: "正在核对…" });
          }
          if (data.status === "running") {
            state.reconcileStatus = "running";
            state.reconcileRunning = true;
            state.reconcile = state.reconcile || {};
            state.reconcile.status = "running";
            state.reconcile.running = true;
            state.reconcile.summary = state.reconcile.summary || "正在核对…";
            updateReconcileUI(state.reconcile);
          }
          if (state.reconcileRunning) {
            state.reconcileRetryPending = true;
            startReconcilePolling();
          } else {
            state.reconcileRetryPending = false;
            updateReconcileUI(state.reconcile);
          }
          return;
        }
        state.reconcileRetryPending = false;
        updateReconcileUI(state.reconcile);
        setReconcileError(data.error || "重试核对失败，请稍后重试。");
      }, function () {
        state.reconcileRetryPending = false;
        updateReconcileUI(state.reconcile);
        setReconcileError("无法连接管理服务，请重试。");
      });
    }

    function updateSourceCard() {
      var source = state.source || {};
      if (sourceBadge) {
        sourceBadge.textContent = source.key_source || "未配置";
      }
      if (sourceTarget) {
        sourceTarget.textContent = source.target || "未设置";
      }
      if (sourceKey) {
        if (state.queryPending) {
          sourceKey.textContent = "正在查询…";
        } else if (source.query_ready) {
          updateSyncTime(sourceKey, "可调用 · ", source.query_at_text || "", source.query_at_title || "", source.query_at_datetime || "", " 查询");
        } else if (state.queryFailed) {
          sourceKey.textContent = "查询失败";
        } else {
          sourceKey.textContent = "尚未查询";
        }
      }
      if (sourceModels) {
        if (state.modelsPending) {
          sourceModels.textContent = "正在刷新…";
        } else if (source.models_ready) {
          updateSyncTime(sourceModels, (typeof source.models_count === "number" ? source.models_count : 0) + " 个模型 · ", source.models_at_text || "", source.models_at_title || "", source.models_at_datetime || "", " 更新");
        } else if (state.modelsFailed) {
          sourceModels.textContent = "刷新失败";
        } else {
          sourceModels.textContent = "尚未刷新";
        }
      }
      if (sourceAutoHint) {
        if (state.queryPending || state.modelsPending) {
          sourceAutoHint.textContent = state.queryPending ? "正在自动查询密钥…" : "正在自动刷新模型目录…";
          sourceAutoHint.hidden = false;
        } else {
          sourceAutoHint.hidden = true;
        }
      }
      if (sourceRetry) {
        sourceRetry.hidden = !(state.queryFailed || state.modelsFailed);
      }
    }

    function applyModelsOptions(models, forceRebuild) {
      if (!defaultModelSelect || !models) {
        return;
      }
      var list = [];
      for (var i = 0; i < models.length; i++) {
        var model = models[i];
        if (!model || !model.id) {
          continue;
        }
        list.push({ id: String(model.id), name: model.name ? String(model.name) : "" });
      }
      state.models = list;
      if (!forceRebuild && typeof defaultModelSelect.appendChild !== "function") {
        return;
      }
      var current = defaultModelSelect.value ? String(defaultModelSelect.value) : "";
      defaultModelSelect.textContent = "";
      var placeholder = document.createElement("option");
      placeholder.value = "";
      placeholder.textContent = "请选择模型";
      defaultModelSelect.appendChild(placeholder);
      var matched = false;
      for (var j = 0; j < list.length; j++) {
        var option = document.createElement("option");
        option.value = list[j].id;
        option.textContent = list[j].id + (list[j].name ? " · " + list[j].name : "");
        defaultModelSelect.appendChild(option);
        if (current && current === list[j].id) {
          matched = true;
        }
      }
      if (current && matched) {
        defaultModelSelect.value = current;
      } else if (current && !matched) {
        defaultModelSelect.value = "";
      }
    }

    function headerTone(lastSync) {
      if (!lastSync) {
        return "";
      }
      if (lastSync.pending || lastSync.status === "pending") {
        return "warn";
      }
      if (lastSync.status === "written") {
        return "ok";
      }
      if (lastSync.status === "partial" || lastSync.status === "unwritten") {
        return "warn";
      }
      return "";
    }

    function countWritten(items) {
      var count = 0;
      for (var i = 0; i < (items || []).length; i++) {
        if (items[i] && items[i].result === "written") {
          count++;
        }
      }
      return count;
    }

    function headerLabel(lastSync) {
      if (!lastSync) {
        return "尚未同步";
      }
      if (lastSync.pending || lastSync.status === "pending") {
        return "结果待核实";
      }
      if (lastSync.status === "written") {
        var written = typeof lastSync.written_count === "number" && lastSync.written_count > 0 ? lastSync.written_count : countWritten(lastSync.items);
        return written + " 款已写入";
      }
      if (lastSync.status === "partial") {
        return "部分完成";
      }
      if (lastSync.status === "unwritten") {
        return "未写入";
      }
      if (lastSync.status === "unchanged") {
        return "已是最新";
      }
      return lastSync.label || lastSync.status || "";
    }

    function updateHeader(pendingSync, lastSync) {
      var line = document.getElementById("sync-title-line");
      if (!line) {
        return;
      }
      line.textContent = "";
      if (pendingSync) {
        var pendingLine = newEl("span", "sync-pending-line");
        pendingLine.setAttribute("data-sync-pending", "");
        pendingLine.appendChild(newEl("i", "led warn"));
        pendingLine.appendChild(newEl("strong", "", "待同步"));
        line.appendChild(pendingLine);
        appendText(line, " ");
      }
      var lastLine = newEl("span", "sync-last-line");
      if (!lastSync) {
        lastLine.appendChild(newEl("i", "led"));
        appendText(lastLine, "尚未同步");
      } else {
        var tone = headerTone(lastSync);
        lastLine.appendChild(newEl("i", "led" + (tone ? " " + tone : "")));
        appendText(lastLine, "上次同步 ");
        var timeEl = newEl("time", "", lastSync.at_text || "");
        if (lastSync.at_title) {
          timeEl.setAttribute("title", lastSync.at_title);
        }
        if (lastSync.at_datetime || lastSync.at) {
          timeEl.setAttribute("datetime", lastSync.at_datetime || lastSync.at);
        }
        lastLine.appendChild(timeEl);
        appendText(lastLine, " · " + headerLabel(lastSync));
      }
      line.appendChild(lastLine);
    }

    function applySyncView(view) {
      if (!view) {
        return;
      }
      var source = view.source || {};
      state.source = source;
      state.queryReady = !!source.query_ready;
      state.modelsReady = !!source.models_ready;
      state.keyConfigured = !!source.key_configured;
      state.keyReadOnly = !!source.key_read_only;
      state.target = source.target || "";
      state.mode = source.mode || state.mode;
      state.scopeConfirmed = !!view.scope_confirmed || !!view.confirmed_scope;
      state.pendingSync = !!view.pending_sync;
      state.entryBlocked = !!(view.entry && view.entry.blocked);
      if (view.models && typeof view.models.length === "number") {
        applyModelsOptions(view.models, true);
      }
      var reconcile = view.reconcile || source.reconcile || null;
      var claudeMCP = view.claude_mcp || source.claude_mcp || null;
      updateReconcileUI(reconcile);
      updateClaudeMCPUI(claudeMCP);
      updatePageAttrs();
      updateSourceCard();
      updateScopeNote();
      updateHeader(state.pendingSync, view.last_sync || null);
      updateScopeState();
      if (state.reconcileRunning && !state.reconcilePollActive) {
        startReconcilePolling();
      }
    }

    function loadSyncView() {
      return syncRequest("GET", "/api/sync", null, 10000, false).then(function (res) {
        if (!res || res.redirect) {
          return null;
        }
        if (!res.ok || !res.data) {
          return null;
        }
        applySyncView(res.data);
        return res.data;
      }, function () {
        return null;
      });
    }

    function applyMagpieFallback(kind, data) {
      var view = (data && data.view) || {};
      if (kind === "query") {
        if (view.query) {
          state.queryReady = true;
          state.source = state.source || {};
          state.source.query_ready = true;
          state.source.query_at = view.query.at || "";
          state.source.query_at_text = view.query.at_text || "";
          state.source.query_at_title = view.query.at_title || "";
          state.source.query_at_datetime = view.query.at_datetime || "";
          if (typeof view.key_source === "string" && view.key_source) {
            state.source.key_source = view.key_source;
          }
          if (typeof view.key_configured === "boolean") {
            state.keyConfigured = view.key_configured;
            state.source.key_configured = view.key_configured;
          }
          state.keyReadOnly = !!view.query.read_only;
          state.source.key_read_only = !!view.query.read_only;
        }
      }
      if (kind === "models") {
        if (view.models) {
          state.modelsReady = true;
          state.source = state.source || {};
          state.source.models_ready = true;
          state.source.models_at = view.models.at || "";
          state.source.models_at_text = view.models.at_text || "";
          state.source.models_at_title = view.models.at_title || "";
          state.source.models_at_datetime = view.models.at_datetime || "";
          var entries = view.models.models || [];
          var options = [];
          for (var i = 0; i < entries.length; i++) {
            if (!entries[i] || !entries[i].id) {
              continue;
            }
            var name = entries[i].label && entries[i].label !== "未知" ? entries[i].label : "";
            options.push({ id: entries[i].id, name: name });
          }
          state.source.models_count = options.length;
          applyModelsOptions(options, true);
        }
      }
      updatePageAttrs();
      updateSourceCard();
      updateScopeState();
    }

    var sourceChain = Promise.resolve();

    function markSourceFailed(kind) {
      if (kind === "query") {
        state.queryFailed = true;
      } else {
        state.modelsFailed = true;
      }
    }

    function runSourceAction(kind) {
      if (kind === "query" ? state.queryPending : state.modelsPending) {
        return sourceChain;
      }
      if (kind === "query") {
        state.queryPending = true;
        state.queryFailed = false;
      } else {
        state.modelsPending = true;
        state.modelsFailed = false;
      }
      updateSourceCard();
      updateScopeState();
      sourceChain = sourceChain.then(function () {
        showSourceError("");
        var path = kind === "query" ? "/api/magpie/key/query" : "/api/magpie/models/refresh";
        return syncRequest("POST", path, {}, 20000, false).then(function (res) {
          if (!res || res.redirect) {
            return null;
          }
          var data = res.data || {};
          if (res.status !== 200 || data.ok === false || data.failure) {
            var message = "";
            if (data.failure) {
              message = failureText(data.failure);
            } else {
              message = data.error || (kind === "query" ? "查询失败，请重试。" : "刷新失败，请重试。");
            }
            showSourceError(message);
            markSourceFailed(kind);
            return null;
          }
          return loadSyncView().then(function (view) {
            if (!view) {
              applyMagpieFallback(kind, data);
            }
          });
        }).catch(function (err) {
          var timeoutMessage = kind === "query" ? "查询超时，请重试。" : "刷新超时，请重试。";
          showSourceError(err && err.requestTimedOut ? timeoutMessage : "无法连接管理服务，请重试。");
          markSourceFailed(kind);
        }).then(function () {
          if (kind === "query") {
            state.queryPending = false;
          } else {
            state.modelsPending = false;
          }
          updateSourceCard();
          updateScopeState();
        });
      });
      return sourceChain;
    }

    function ensureSource(contents, includeModels) {
      var wantModels = !!includeModels || (contents && contents.indexOf && contents.indexOf("models") !== -1);
      var chain = sourceChain.then(function () {
        if (!state.queryReady && !state.queryFailed) {
          return runSourceAction("query");
        }
        return null;
      });
      chain = chain.then(function () {
        if (wantModels && !state.modelsReady && !state.modelsFailed) {
          return runSourceAction("models");
        }
        return null;
      });
      return chain;
    }

    function handleSourceRetry() {
      state.queryFailed = false;
      state.modelsFailed = false;
      showSourceError("");
      var contents = selectedContents();
      ensureSource(contents, true);
    }

    function selectedTargets() {
      var list = [];
      for (var i = 0; i < targetBoxes.length; i++) {
        if (targetBoxes[i].checked && !targetBoxes[i].disabled) {
          list.push(targetBoxes[i].value);
        }
      }
      return list;
    }

    function selectedContents() {
      var list = [];
      for (var i = 0; i < contentBoxes.length; i++) {
        if (contentBoxes[i].checked) {
          list.push(contentBoxes[i].value);
        }
      }
      return list;
    }

    function collectSelection() {
      var contents = selectedContents();
      var model = "";
      var hasModels = contents.indexOf("models") !== -1;
      if (hasModels && changeDefaultBox && changeDefaultBox.checked && defaultModelSelect) {
        model = String(defaultModelSelect.value || "").trim();
      }
      return { targets: selectedTargets(), contents: contents, default_model: model, overwrite_unmanaged: !!state.overwriteUnmanaged };
    }

    function selectionFromPreview(selection) {
      var sel = selection || {};
      return {
        targets: sel.targets ? sel.targets.slice() : [],
        contents: sel.contents ? sel.contents.slice() : [],
        default_model: sel.default_model || "",
        overwrite_unmanaged: !!sel.overwrite_unmanaged
      };
    }

    function scopePreviewReason() {
      var targets = selectedTargets();
      var contents = selectedContents();
      if (targets.length === 0) {
        return "请至少选择一款工具。";
      }
      if (contents.length === 0) {
        return "请至少选择一类同步内容。";
      }
      if (!state.queryReady) {
        if (state.queryFailed) {
          return "密钥查询失败，请点击来源卡片的重试。";
        }
        return state.queryPending ? "正在自动查询密钥，请稍候。" : "正在自动查询密钥，请稍候。";
      }
      if (contents.indexOf("models") !== -1 && !state.modelsReady) {
        if (state.modelsFailed) {
          return "模型目录刷新失败，请点击来源卡片的重试，或只同步 MCP。";
        }
        return "正在自动刷新模型目录，请稍候或只同步 MCP。";
      }
      if (contents.indexOf("models") !== -1 && changeDefaultBox && changeDefaultBox.checked) {
        if (!defaultModelSelect || !String(defaultModelSelect.value || "").trim()) {
          return "请选择要切换到的默认模型。";
        }
      }
      return "预览不会写入文件。";
    }

    function updateScopeState() {
      var contents = selectedContents();
      var modelsChecked = contents.indexOf("models") !== -1;
      var mcpChecked = contents.indexOf("mcp") !== -1;
      var providerChecked = contents.indexOf("provider") !== -1;
      setHidden(defaultRow, (mcpChecked || providerChecked) && !modelsChecked);
      if (defaultModelSelect) {
        var canChooseDefault = modelsChecked && changeDefaultBox && changeDefaultBox.checked;
        defaultModelSelect.disabled = !canChooseDefault;
      }
      var reason = scopePreviewReason();
      if (scopeReason) {
        scopeReason.textContent = reason;
      }
      if (previewButton) {
        previewButton.disabled = reason !== "预览不会写入文件。" || state.previewPending;
      }
    }

    function selectionSummary(selection, source) {
      var sel = selection || {};
      var tools = [];
      for (var i = 0; i < (sel.targets || []).length; i++) {
        tools.push(toolName(sel.targets[i]));
      }
      var contents = [];
      for (var j = 0; j < (sel.contents || []).length; j++) {
        contents.push(contentLabels[sel.contents[j]] || sel.contents[j]);
      }
      var root = (source && source.target) || state.target || "";
      var defaultText = sel.default_model ? "默认模型改为 " + sel.default_model : "保留默认模型";
      var overwriteText = sel.overwrite_unmanaged ? " · 完全覆盖未识别归属模型" : "";
      return (root ? root + " · " : "") + tools.join("、") + " · " + contents.join("、") + " · " + defaultText + overwriteText;
    }

    function scopeTag(tool, path) {
      if (tool === "claude" && String(path || "").indexOf(".claude.json") !== -1) {
        if (nativeMode) {
          return { label: "宿主机配置", className: "tag" };
        }
        return { label: "仅容器内", className: "tag warn" };
      }
      return { label: "容器内用户配置", className: "tag" };
    }

    function renderPreviewNotice(preview) {
      if (!previewNotice) {
        return;
      }
      var targets = preview.targets || [];
      var previewWarnings = (preview && preview.warnings) || [];
      var blockedParts = [];
      var blockedNames = [];
      var otherNames = [];
      for (var i = 0; i < targets.length; i++) {
        var target = targets[i];
        if (target.blocked) {
          var path = target.blocked_path || "";
          if (!path && target.refusals && target.refusals.length) {
            path = target.refusals[0].path || "";
          }
          var label = refusalLabel(target.blocked_class);
          var name = toolName(target.tool);
          blockedNames.push(name);
          blockedParts.push(name + " 暂不能写入：" + (path ? shortSyncPath(path) + " " : "") + label + "。");
        } else {
          otherNames.push(toolName(target.tool));
        }
      }
      if (!blockedParts.length) {
        if (previewWarnings.length) {
          previewNotice.textContent = previewWarnings.join(" ");
          previewNotice.hidden = false;
          return;
        }
        previewNotice.textContent = "";
        previewNotice.hidden = true;
        return;
      }
      var text = blockedParts.join("");
      if (otherNames.length) {
        text += "可以取消选择 " + blockedNames.join("、") + "，或修复后重新预览；" + otherNames.join("、") + " 不受影响。";
      } else {
        text += "可以取消选择 " + blockedNames.join("、") + "，或修复后重新预览。";
      }
      if (previewWarnings.length) {
        text += " " + previewWarnings.join(" ");
      }
      previewNotice.textContent = text;
      previewNotice.hidden = false;
    }

    function renderPreviewUnmanaged(preview) {
      if (!previewUnmanaged) {
        return;
      }
      var targets = (preview && preview.targets) || [];
      var parts = [];
      for (var i = 0; i < targets.length; i++) {
        var target = targets[i];
        var models = (target && target.unmanaged_models) || [];
        if (!models.length) {
          continue;
        }
        parts.push(toolName(target.tool) + "：" + models.join("、"));
      }
      var overwrite = !!(preview && preview.selection && preview.selection.overwrite_unmanaged);
      state.overwriteUnmanaged = overwrite;
      if (overwriteUnmanagedBox) {
        overwriteUnmanagedBox.checked = overwrite;
      }
      if (!parts.length) {
        if (previewUnmanagedText) {
          previewUnmanagedText.textContent = "";
        }
        previewUnmanaged.hidden = true;
        return;
      }
      if (previewUnmanagedText) {
        var joined = parts.join("；");
        if (overwrite) {
          previewUnmanagedText.textContent = "已选择完全覆盖，确认后将清理以下未识别归属的模型条目：" + joined + "。";
        } else {
          previewUnmanagedText.textContent = "以下模型条目没有受管标记且不在上次同步快照中，默认会保留，不会删除：" + joined + "。勾选下方选项可清理这些条目。";
        }
      }
      previewUnmanaged.hidden = false;
    }

    function targetNeedsKeyRecheck(target) {
      if (!target || target.blocked) {
        return false;
      }
      if (target.tool !== "dsh" && target.tool !== "codex") {
        return false;
      }
      var status = target.key_status || "";
      return status !== "" && status !== "available";
    }

    function previewNeedsKeyRecheck(preview) {
      if (!preview) {
        return false;
      }
      if (preview.recheck_required) {
        return true;
      }
      var targets = preview.targets || [];
      for (var i = 0; i < targets.length; i++) {
        if (targetNeedsKeyRecheck(targets[i])) {
          return true;
        }
      }
      return false;
    }

    function previewCardBadge(target) {
      if (target.blocked) {
        return { label: "暂不能写入", className: "badge warn" };
      }
      var changed = target.changed_files || 0;
      if (changed > 0) {
        return { label: changed + " 个文件有变化", className: "badge ok" };
      }
      return { label: "已是最新", className: "badge" };
    }

    function appendDiffRows(container, file) {
      var diff = newEl("div", "diff");
      var rows = file.rows || [];
      for (var i = 0; i < rows.length; i++) {
        var row = rows[i];
        var kindText = "更新";
        var kindClass = "mod";
        if (row.kind === "add") {
          kindText = "新增";
          kindClass = "add";
        } else if (row.kind === "keep") {
          kindText = "保留";
          kindClass = "keep";
        } else if (row.kind === "conflict") {
          kindText = "冲突";
          kindClass = "conflict";
        } else if (row.kind === "del") {
          kindText = "删除";
          kindClass = "del";
        }
        var drow = newEl("div", "drow " + kindClass);
        if (row.key) {
          drow.setAttribute("data-row-key", row.key);
        }
        appendText(drow, kindText + "　" + (row.label || ""));
        var value = "";
        if (row.secret) {
          value = row.env_ref ? "引用环境变量 " + row.env_ref : "凭据将更新（明文）";
        } else if (row.old || row.new) {
          value = (row.old || "（空）") + " → " + (row.new || "（空）");
        }
        if (value) {
          drow.appendChild(newEl("span", "val", value));
        }
        diff.appendChild(drow);
      }
      if (file.retained > 0) {
        var more = newEl("details", "more");
        more.appendChild(newEl("summary", "", "保留 " + file.retained + " 项"));
        diff.appendChild(more);
      }
      if ((file.unlisted_rows || 0) > 0) {
        diff.appendChild(newEl("p", "muted sync-diff-note", "差异行只列出前 80 项，另有 " + file.unlisted_rows + " 项未列出；新增、更新、删除的数量是完整的。"));
      }
      container.appendChild(diff);
    }

    function claudeWritePaths(target) {
      var files = (target && target.files) || [];
      var paths = [];
      for (var i = 0; i < files.length; i++) {
        var file = files[i];
        if (!file || !file.changed || file.blocked || file.refusal) {
          continue;
        }
        var display = shortSyncPath(file.path || "");
        if (display && paths.indexOf(display) === -1) {
          paths.push(display);
        }
      }
      return paths;
    }

    function claudeWriteText(target) {
      var paths = claudeWritePaths(target);
      if (!paths.length) {
        return "";
      }
      var text = "将写入明文 Key：" + paths.join("、") + "。";
      if (!nativeMode) {
        for (var i = 0; i < paths.length; i++) {
          if (/\.claude\.json$/.test(paths[i])) {
            text += "容器内的 MCP 文件在容器重建后会丢失。";
            break;
          }
        }
      }
      return text;
    }

    function renderPreviewCards(preview) {
      if (!previewCards) {
        return;
      }
      previewCards.textContent = "";
      var targets = preview.targets || [];
      for (var ti = 0; ti < targets.length; ti++) {
        var target = targets[ti];
        var card = newEl("article", "card sync-preview-card");
        card.setAttribute("data-sync-preview-tool", target.tool || "");
        var head = newEl("header", "chead");
        head.appendChild(newEl("h3", "", toolName(target.tool)));
        head.appendChild(newEl("span", "spacer"));
        var badge = previewCardBadge(target);
        head.appendChild(newEl("span", badge.className, badge.label));
        card.appendChild(head);
        var files = target.files || [];
        for (var fi = 0; fi < files.length; fi++) {
          var file = files[fi];
          var path = file.path || "";
          var scope = scopeTag(target.tool, path);
          var details = newEl("details", "file");
          details.setAttribute("data-sync-file", path);
          var summary = newEl("summary");
          var pathCode = newEl("code", "", shortSyncPath(path));
          summary.appendChild(pathCode);
          summary.appendChild(newEl("span", scope.className, scope.label));
          if (file.blocked || file.refusal) {
            details.setAttribute("data-sync-blocked", "true");
            var refusalClass = (file.refusal && file.refusal.class) || target.blocked_class || "";
            var refusalTag = newEl("span", refusalClass === "credential_conflict" ? "tag conflict" : "tag warn", refusalLabel(refusalClass));
            refusalTag.setAttribute("data-sync-refusal", refusalClass);
            summary.appendChild(refusalTag);
            details.appendChild(summary);
          } else if (file.generate_on_write) {
            summary.appendChild(newEl("span", "tag", "新增"));
            summary.appendChild(newEl("span", "cmute sync-file-note", file.note || "写入时生成"));
            details.appendChild(summary);
          } else {
            var changed = !!file.changed;
            if (changed) {
              if (file.added > 0) {
                summary.appendChild(newEl("span", "tag", "新增 " + file.added));
              }
              if (file.updated > 0) {
                summary.appendChild(newEl("span", "tag", "更新 " + file.updated));
              }
              if (file.removed > 0) {
                summary.appendChild(newEl("span", "tag del", "删除 " + file.removed));
              }
              if (!(file.added > 0) && !(file.updated > 0) && !(file.removed > 0)) {
                summary.appendChild(newEl("span", "tag", "仅格式变化"));
              }
            } else {
              summary.appendChild(newEl("span", "tag", "已是最新"));
            }
            details.appendChild(summary);
            if (changed) {
              if (!(file.added > 0) && !(file.updated > 0) && !(file.removed > 0)) {
                details.appendChild(newEl("p", "muted sync-format-note", "条目内容相同，只统一格式和顺序。"));
              } else {
                appendDiffRows(details, file);
              }
            }
          }
          card.appendChild(details);
        }
        if (!target.blocked && (target.tool === "dsh" || target.tool === "codex")) {
          var keyStatus = target.key_status || "";
          if (keyStatus === "available") {
            var okHint = newEl("p", "note sync-key-hint", "任务密钥可用性：可用。");
            okHint.setAttribute("data-sync-key-status", "available");
            card.appendChild(okHint);
          } else if (keyStatus) {
            var hint = newEl("p", "note warn sync-key-hint", keyStatusHint(keyStatus));
            hint.setAttribute("data-sync-key-status", keyStatus);
            card.appendChild(hint);
          }
        }
        if (target.tool === "claude" && !target.blocked && (target.changed_files || 0) > 0) {
          var claudeNote = claudeWriteText(target);
          if (claudeNote) {
            card.appendChild(newEl("p", "muted sync-claude-note", claudeNote));
          }
        }
        if (!target.blocked && (target.changed_files || 0) === 0) {
          card.appendChild(newEl("p", "muted", "内容已是最新，文件没有改动。"));
        }
        previewCards.appendChild(card);
      }
    }

    function updatePreviewBar(preview, message) {
      if (!previewBarText) {
        return;
      }
      var targets = (preview && preview.targets) || [];
      var writable = 0;
      var blocked = 0;
      for (var i = 0; i < targets.length; i++) {
        if (targets[i] && targets[i].blocked) {
          blocked++;
        } else {
          writable++;
        }
      }
      var hasChanges = !!(preview && preview.has_changes);
      var needsRecheck = previewNeedsKeyRecheck(preview);
      if (hasChanges || needsRecheck) {
        var text;
        if (hasChanges) {
          text = writable + " 款工具 · " + (preview.changes || 0) + " 个文件有变化";
          if (blocked > 0) {
            text += "；另有 " + blocked + " 款暂不能写入";
          }
          text += "。预览不会写入文件。";
          if (needsRecheck) {
            text += "部分工具的任务密钥需重新核对。";
          }
        } else {
          text = "所选工具文件已是最新，但任务密钥尚未通过核对；确认后将重新核对地址，不会修改文件。";
          if (blocked > 0) {
            text += "另有 " + blocked + " 款暂不能写入。";
          }
        }
        previewBarText.textContent = message || text;
        if (checkScopeButton) {
          checkScopeButton.textContent = hasChanges ? "核对写入范围 →" : "确认并核对 →";
          checkScopeButton.hidden = !state.token;
          checkScopeButton.disabled = !state.token;
        }
      } else {
        var emptyText = "所选工具都已是最新，没有需要写入的变化。";
        if (blocked > 0 && writable === 0) {
          emptyText = "所选工具都暂不能写入，没有可以写入的内容。";
        } else if (blocked > 0) {
          emptyText = writable + " 款工具已是最新；另有 " + blocked + " 款暂不能写入。";
        }
        previewBarText.textContent = message || emptyText;
        if (checkScopeButton) {
          checkScopeButton.textContent = "核对写入范围 →";
          checkScopeButton.hidden = true;
          checkScopeButton.disabled = true;
        }
      }
    }

    function renderPreview(preview, message) {
      showPreviewError("");
      if (previewSummary) {
        previewSummary.textContent = selectionSummary(preview.selection, preview.source);
      }
      renderPreviewNotice(preview);
      renderPreviewUnmanaged(preview);
      renderPreviewCards(preview);
      updatePreviewBar(preview, message || "");
      setActiveStep("preview");
    }

    function setActiveStep(step) {
      var panelStep = step;
      if (panelStep === "confirm") {
        panelStep = "preview";
      }
      if (typeof page.setAttribute === "function") {
        page.setAttribute("data-step", step);
      }
      if (scopePanel) {
        scopePanel.hidden = panelStep !== "scope";
      }
      if (previewPanel) {
        previewPanel.hidden = panelStep !== "preview";
      }
      if (resultPanel) {
        resultPanel.hidden = panelStep !== "result";
      }
      var steps = ["scope", "preview", "confirm", "result"];
      var currentIndex = steps.indexOf(step);
      for (var i = 0; i < steps.length; i++) {
        var item = document.getElementById("sync-step-tab-" + steps[i]);
        if (!item) {
          continue;
        }
        if (i === currentIndex) {
          item.className = "on";
        } else if (i < currentIndex) {
          item.className = "done";
        } else {
          item.className = "";
        }
      }
    }

    function syncTokenErrorMessage(data, status) {
      data = data || {};
      if (data.code === "confirm_expired") {
        return "确认已过期，已重新预览，请核对。";
      }
      if (data.code === "confirm_invalid") {
        return "确认已失效，已重新预览，请核对。";
      }
      if (data.code === "sync_changed") {
        return "来源或文件有变化，已重新预览，请核对。";
      }
      if (status === 403) {
        return data.error || "确认已失效，请重新预览。";
      }
      return data.error || "来源或文件有变化，已重新预览，请核对。";
    }

    function runPreviewRequest(selection, options) {
      options = options || {};
      var isCheck = !!options.confirmToken || !!options.openIfSignature;
      if (state.previewPending || state.checkPending || state.applyPending) {
        return Promise.resolve(null);
      }
      if (isCheck) {
        state.checkPending = true;
        if (checkScopeButton) {
          checkScopeButton.disabled = true;
        }
      } else {
        state.previewPending = true;
        if (previewButton) {
          previewButton.disabled = true;
        }
      }
      var body = {
        targets: selection.targets || [],
        contents: selection.contents || [],
        default_model: selection.default_model || "",
        overwrite_unmanaged: !!selection.overwrite_unmanaged
      };
      if (options.confirmToken) {
        body.confirm_token = options.confirmToken;
      }
      var followUp = null;
      return syncRequest("POST", "/api/sync/preview", body, 20000, false).then(function (res) {
        if (!res || res.redirect) {
          return;
        }
        var data = res.data || {};
        if (isCheck) {
          if (res.ok && data.preview) {
            state.preview = data.preview;
            state.previewSelection = data.preview.selection || selection;
            state.overwriteUnmanaged = !!(data.preview.selection && data.preview.selection.overwrite_unmanaged);
            var previousToken = state.token || options.confirmToken || "";
            var nextToken = data.confirm_token || "";
            if (previousToken && nextToken && previousToken !== nextToken) {
              cancelSyncToken(previousToken);
            }
            state.token = nextToken;
            if (options.openIfSignature) {
              if (JSON.stringify(data.preview) === options.openIfSignature && state.token) {
                renderPreview(data.preview, "");
                openConfirmDialog();
              } else {
                renderPreview(data.preview, data.message || "来源或文件有变化，已重新预览，请核对。");
              }
              return;
            }
            if (data.unchanged === true && state.token) {
              renderPreview(data.preview, "");
              openConfirmDialog();
            } else {
              renderPreview(data.preview, data.message || "来源或文件有变化，已重新预览，请核对。");
            }
            return;
          }
          if (res.status === 403 || res.status === 409) {
            if (data.failure) {
              state.token = "";
              showPreviewError(failureText(data.failure));
              updatePreviewBar(state.preview, "");
              return;
            }
            state.token = "";
            var message = syncTokenErrorMessage(data, res.status);
            followUp = function () {
              return runPreviewRequest(selection, { message: message });
            };
            return;
          }
          if (res.status === 400) {
            showPreviewError(data.error || "选择无效，请检查后重试。");
            return;
          }
          showPreviewError(data.error || "预览失败，请重试。");
          return;
        }
        if (res.ok && data.preview) {
          state.preview = data.preview;
          state.previewSelection = data.preview.selection || selection;
          state.overwriteUnmanaged = !!(data.preview.selection && data.preview.selection.overwrite_unmanaged);
          var previousPreviewToken = state.token || "";
          var nextPreviewToken = data.confirm_token || "";
          if (previousPreviewToken && nextPreviewToken && previousPreviewToken !== nextPreviewToken) {
            cancelSyncToken(previousPreviewToken);
          }
          state.token = nextPreviewToken;
          var text = options.message || data.message || "";
          renderPreview(data.preview, text);
          return;
        }
        if (res.status === 403 || res.status === 409) {
          if (data.failure) {
            showPreviewFailure(failureText(data.failure));
          } else {
            showPreviewFailure(data.error || "当前页面不能同步工具配置。");
          }
          return;
        }
        if (res.status === 400) {
          showPreviewFailure(data.error || "选择无效，请检查后重试。");
          return;
        }
        showPreviewFailure(data.error || "预览失败，请重试。");
      }).catch(function (err) {
        var message = err && err.requestTimedOut ? "请求超时，请重试。" : "无法连接管理服务，请重试。";
        if (isCheck) {
          showPreviewError(message);
        } else {
          showPreviewFailure(message);
        }
      }).then(function () {
        state.previewPending = false;
        state.checkPending = false;
        updateScopeState();
        if (checkScopeButton && state.preview && (state.preview.has_changes || previewNeedsKeyRecheck(state.preview)) && state.token && !checkScopeButton.hidden) {
          checkScopeButton.disabled = false;
        }
        if (followUp) {
          return followUp();
        }
        return null;
      });
    }

    function handlePreviewClick() {
      if (state.previewPending) {
        return;
      }
      var selection = collectSelection();
      showSourceError("");
      state.previewPending = true;
      updateScopeState();
      ensureSource(selection.contents, false).then(function () {
        state.previewPending = false;
        updateScopeState();
        if (scopePreviewReason() !== "预览不会写入文件。") {
          return;
        }
        runPreviewRequest(selection, {});
      });
    }

    function handleCheckScope() {
      if (state.previewPending || state.checkPending || state.applyPending || !state.preview) {
        return;
      }
      var selection = state.preview.selection ? selectionFromPreview(state.preview.selection) : collectSelection();
      showPreviewError("");
      if (state.token) {
        runPreviewRequest(selection, { confirmToken: state.token });
        return;
      }
      var signature = JSON.stringify(state.preview);
      runPreviewRequest(selection, { openIfSignature: signature });
    }

    function clearPreviewState() {
      state.preview = null;
      state.previewSelection = null;
      state.previewMessage = "";
      state.overwriteUnmanaged = false;
      if (overwriteUnmanagedBox) {
        overwriteUnmanagedBox.checked = false;
      }
      if (previewUnmanaged) {
        previewUnmanaged.hidden = true;
      }
      if (previewUnmanagedText) {
        previewUnmanagedText.textContent = "";
      }
      showPreviewError("");
      if (previewCards) {
        previewCards.textContent = "";
      }
      if (previewNotice) {
        previewNotice.textContent = "";
        previewNotice.hidden = true;
      }
      if (previewSummary) {
        previewSummary.textContent = "";
      }
    }

    function showScopeStep() {
      setActiveStep("scope");
      updateScopeNote();
      updateScopeState();
    }

    function leavePreviewToScope() {
      if (state.checkPending || state.previewPending || state.applyPending) {
        return;
      }
      if (state.token) {
        var token = state.token;
        state.token = "";
        cancelSyncToken(token);
      }
      if (overwriteUnmanagedBox) {
        overwriteUnmanagedBox.checked = false;
      }
      state.overwriteUnmanaged = false;
      clearPreviewState();
      updateScopeNote();
      showScopeStep();
    }

    function previewTargets() {
      return (state.preview && state.preview.targets) || [];
    }

    function computeConfirmSummary() {
      var targets = previewTargets();
      var active = [];
      var blockedTargets = [];
      var recheckTargets = [];
      for (var i = 0; i < targets.length; i++) {
        var target = targets[i];
        if (target.blocked) {
          blockedTargets.push(target);
          continue;
        }
        if ((target.changed_files || 0) > 0) {
          active.push(target);
        } else if (targetNeedsKeyRecheck(target)) {
          recheckTargets.push(target);
          active.push(target);
        }
      }
      var writeTargets = [];
      var files = 0;
      for (var k = 0; k < active.length; k++) {
        writeTargets.push(active[k]);
        files += active[k].changed_files || 0;
      }
      return {
        targets: targets,
        active: active,
        blockedTargets: blockedTargets,
        recheckTargets: recheckTargets,
        writeTargets: writeTargets,
        files: files
      };
    }

    function targetNames(list) {
      var names = [];
      for (var i = 0; i < (list || []).length; i++) {
        names.push(toolName(list[i].tool));
      }
      return names.join("、");
    }

    function changedTargetsOf(info) {
      var changed = [];
      for (var i = 0; i < info.active.length; i++) {
        if ((info.active[i].changed_files || 0) > 0) {
          changed.push(info.active[i]);
        }
      }
      return changed;
    }

    function updateConfirmImpact() {
      var info = computeConfirmSummary();
      var recheckOnly = info.files === 0 && info.recheckTargets.length > 0;
      if (confirmTitle && !state.applying) {
        confirmTitle.textContent = recheckOnly ? "确认并核对任务密钥？" : "确认写入工具配置？";
      }
      if (confirmImpact) {
        if (recheckOnly) {
          confirmImpact.textContent = "文件已是最新，本次只重新核对 " + targetNames(info.recheckTargets) + " 的任务密钥地址，不改动文件。";
        } else if (info.writeTargets.length > 0) {
          var impactText = "写入 " + info.writeTargets.length + " 款工具的 " + info.files + " 个文件。";
          if (info.recheckTargets.length > 0) {
            impactText += "同时核对 " + targetNames(info.recheckTargets) + " 的任务密钥地址。";
          }
          confirmImpact.textContent = impactText;
        } else {
          confirmImpact.textContent = "没有需要写入的文件。";
        }
      }
      if (confirmSubmit) {
        confirmSubmit.disabled = state.applying || info.writeTargets.length === 0;
        var count = info.writeTargets.length > 0 ? info.writeTargets.length : Math.max(info.active.length, 1);
        confirmSubmit.textContent = recheckOnly ? "确认并核对 " + count + " 款工具 →" : "确认写入 " + count + " 款工具 →";
      }
    }

    function populateConfirm() {
      var preview = state.preview || { targets: [], selection: {} };
      if (confirmRange) {
        confirmRange.textContent = selectionSummary(preview.selection, preview.source);
      }
      var info = computeConfirmSummary();
      if (confirmFiles) {
        var totalFiles = 0;
        for (var i = 0; i < info.active.length; i++) {
          totalFiles += info.active[i].changed_files || 0;
        }
        if (totalFiles > 0) {
          if (info.recheckTargets.length > 0) {
            confirmFiles.textContent = "写入 " + targetNames(changedTargetsOf(info)) + " 的 " + totalFiles + " 个文件。同时重新核对 " + targetNames(info.recheckTargets) + " 的任务密钥地址。不中断运行中的任务，重启工具后生效。";
          } else {
            confirmFiles.textContent = "写入 " + targetNames(changedTargetsOf(info)) + " 的 " + totalFiles + " 个文件。不中断运行中的任务，重启工具后生效。";
          }
        } else if (info.recheckTargets.length > 0) {
          confirmFiles.textContent = "文件已是最新，确认后重新核对 " + targetNames(info.recheckTargets) + " 的任务密钥地址，不改动文件。";
        } else {
          confirmFiles.textContent = "没有需要写入的文件。";
        }
        if (preview.selection && preview.selection.overwrite_unmanaged && confirmFiles.textContent) {
          confirmFiles.textContent += " 将清理未识别归属的模型条目。";
        }
      }
      if (confirmBlocked) {
        if (info.blockedTargets.length > 0) {
          confirmBlocked.textContent = targetNames(info.blockedTargets) + " 暂不能写入，本次不写。";
          confirmBlocked.hidden = false;
        } else {
          confirmBlocked.textContent = "";
          confirmBlocked.hidden = true;
        }
      }
      updateConfirmImpact();
    }

    function resetConfirmPresentation() {
      if (confirmTitle) {
        confirmTitle.textContent = "确认写入工具配置？";
      }
      if (confirmStatic) {
        confirmStatic.hidden = false;
      }
      if (confirmWriting) {
        confirmWriting.hidden = true;
      }
      if (confirmError) {
        confirmError.textContent = "";
        confirmError.hidden = true;
      }
      if (writeNotice) {
        writeNotice.textContent = "";
        writeNotice.hidden = true;
      }
      if (writeSteps) {
        writeSteps.textContent = "";
      }
      if (confirmBack) {
        confirmBack.disabled = false;
      }
      if (confirmSubmit) {
        confirmSubmit.disabled = false;
      }
    }

    function dialogVisible() {
      return state.confirmOpen || isDialogOpen(confirmDialog);
    }

    function hideConfirmDialog() {
      if (!dialogVisible()) {
        state.confirmOpen = false;
        setShellInert(shell, false);
        return;
      }
      state.confirmOpen = false;
      if (confirmDialog) {
        try {
          if (isDialogOpen(confirmDialog) && typeof confirmDialog.close === "function") {
            confirmDialog.close();
          } else if (typeof confirmDialog.removeAttribute === "function") {
            confirmDialog.removeAttribute("open");
          }
        } catch (e) {}
      }
      setShellInert(shell, false);
      resetConfirmPresentation();
    }

    function openConfirmDialog() {
      if (!confirmDialog) {
        showPreviewError("无法打开确认对话框，请刷新页面后重试。");
        return;
      }
      if (state.confirmOpen) {
        return;
      }
      state.confirmOpen = true;
      resetConfirmPresentation();
      populateConfirm();
      setShellInert(shell, true);
      try {
        if (typeof confirmDialog.showModal === "function") {
          if (!isDialogOpen(confirmDialog)) {
            confirmDialog.showModal();
          }
        } else if (typeof confirmDialog.setAttribute === "function") {
          confirmDialog.setAttribute("open", "");
        }
      } catch (e) {
        state.confirmOpen = false;
        setShellInert(shell, false);
        showPreviewError("无法打开确认对话框，请刷新页面后重试。");
        return;
      }
      setActiveStep("confirm");
      if (confirmBack && confirmBack.focus) {
        confirmBack.focus();
      }
    }

    function backFromConfirm() {
      if (state.applying) {
        return;
      }
      hideConfirmDialog();
      if (state.token) {
        var token = state.token;
        state.token = "";
        cancelSyncToken(token);
      }
      updatePreviewBar(state.preview, "");
      setActiveStep("preview");
    }

    function writeStatusLabel(status) {
      switch (status) {
        case "writing":
          return "写入中…";
        case "verifying":
          return "校验回读…";
        case "written":
          return "已写入";
        case "unchanged":
          return "已是最新";
        case "skipped":
          return "已跳过";
        case "blocked":
          return "暂不能写入";
        case "unwritten":
          return "未写入";
        case "recovered":
          return "已恢复原文件";
        case "restore_failed":
          return "恢复失败";
        case "pending":
          return "等待";
        default:
          return status || "等待";
      }
    }

    function renderWriteSteps(list, initial) {
      if (!writeSteps) {
        return;
      }
      writeSteps.textContent = "";
      var steps = list || [];
      for (var i = 0; i < steps.length; i++) {
        var step = steps[i] || {};
        var row = newEl("div", "sync-write-row");
        row.setAttribute("data-sync-write-tool", step.tool || "");
        row.appendChild(newEl("b", "", step.name || toolName(step.tool)));
        var status = step.status || (initial ? (i === 0 ? "writing" : "pending") : "pending");
        row.appendChild(newEl("span", "", writeStatusLabel(status)));
        writeSteps.appendChild(row);
      }
    }

    function renderInitialWriteSteps() {
      var targets = previewTargets();
      var list = [];
      if (targets.length === 0 && state.preview && state.preview.selection && state.preview.selection.targets) {
        for (var i = 0; i < state.preview.selection.targets.length; i++) {
          list.push({ tool: state.preview.selection.targets[i] });
        }
      } else {
        for (var j = 0; j < targets.length; j++) {
          list.push({ tool: targets[j].tool });
        }
      }
      renderWriteSteps(list, true);
    }

    function restoreConfirmAfterError(message) {
      state.applying = false;
      state.applyPending = false;
      if (confirmTitle) {
        confirmTitle.textContent = "确认写入工具配置？";
      }
      if (confirmStatic) {
        confirmStatic.hidden = false;
      }
      if (confirmWriting) {
        confirmWriting.hidden = true;
      }
      if (confirmBack) {
        confirmBack.disabled = false;
      }
      if (confirmError) {
        confirmError.textContent = message || "";
        confirmError.hidden = !message;
      }
      updateConfirmImpact();
    }

    function submitApply() {
      if (state.applying || state.applyPending || !state.token) {
        return;
      }
      var info = computeConfirmSummary();
      if (info.writeTargets.length === 0) {
        updateConfirmImpact();
        return;
      }
      var token = state.token;
      state.applyPending = true;
      state.applying = true;
      if (confirmError) {
        confirmError.textContent = "";
        confirmError.hidden = true;
      }
      if (writeNotice) {
        writeNotice.textContent = "";
        writeNotice.hidden = true;
      }
      if (confirmTitle) {
        confirmTitle.textContent = "正在写入…";
      }
      if (confirmStatic) {
        confirmStatic.hidden = true;
      }
      if (confirmWriting) {
        confirmWriting.hidden = false;
      }
      if (confirmBack) {
        confirmBack.disabled = true;
      }
      if (confirmSubmit) {
        confirmSubmit.disabled = true;
      }
      renderInitialWriteSteps();
      syncRequest("POST", "/api/sync/apply", { confirm_token: token }, 20000, false).then(function (res) {
        if (!res || res.redirect) {
          return;
        }
        var data = res.data || {};
        if (res.ok && data.operation_id) {
          state.token = "";
          state.applyPending = false;
          state.operationId = String(data.operation_id);
          if (data.operation && data.operation.steps) {
            renderWriteSteps(data.operation.steps, false);
          }
          if (data.operation && (data.operation.status === "done" || data.operation.status === "failed")) {
            finishOperation(data.operation);
            return;
          }
          startSyncPolling(state.operationId);
          return;
        }
        if (res.status === 403) {
          state.token = "";
          state.applying = false;
          state.applyPending = false;
          var selection = state.preview && state.preview.selection ? selectionFromPreview(state.preview.selection) : collectSelection();
          var reason = syncTokenErrorMessage(data, 403);
          hideConfirmDialog();
          runPreviewRequest(selection, { message: reason });
          return;
        }
        if (res.status === 409) {
          var conflict = data.error || "";
          if (data.code === "operation_conflict" || (!data.code && !data.failure && conflict.indexOf("另一个操作正在进行") !== -1)) {
            restoreConfirmAfterError(conflict || "另一个操作正在进行，请稍后重试。");
            return;
          }
          state.token = "";
          state.applying = false;
          state.applyPending = false;
          var staleSelection = state.preview && state.preview.selection ? selectionFromPreview(state.preview.selection) : collectSelection();
          var staleMessage = syncTokenErrorMessage(data, 409);
          hideConfirmDialog();
          runPreviewRequest(staleSelection, { message: staleMessage });
          return;
        }
        restoreConfirmAfterError(data.error || "写入失败，请重试。");
      }).catch(function (err) {
        restoreConfirmAfterError(err && err.requestTimedOut ? "写入请求超时，请刷新结果核实。" : "无法连接管理服务，请重试。");
      });
    }

    function stopSyncPolling() {
      state.pollGeneration += 1;
      if (state.pollTimer) {
        window.clearTimeout(state.pollTimer);
        state.pollTimer = null;
      }
    }

    function pendingSelectionTargets() {
      if (state.preview && state.preview.selection && state.preview.selection.targets) {
        return state.preview.selection.targets.slice();
      }
      if (state.previewSelection && state.previewSelection.targets) {
        return state.previewSelection.targets.slice();
      }
      return selectedTargets();
    }

    function pendingItems() {
      var targets = pendingSelectionTargets();
      var items = [];
      for (var i = 0; i < targets.length; i++) {
        items.push({
          tool: targets[i],
          result: "pending",
          description: "连接中断，没有收到写入结果。请先核对工具文件，不要立即重试。"
        });
      }
      return items;
    }

    function showSyncAuthExpired() {
      if (writeNotice) {
        writeNotice.textContent = "登录已失效，已停止自动刷新；请重新登录后查看结果。";
        writeNotice.hidden = false;
      }
      state.applying = false;
      state.applyPending = false;
      if (confirmBack) {
        confirmBack.disabled = false;
      }
      if (confirmSubmit) {
        confirmSubmit.disabled = true;
      }
    }

    function startSyncPolling(operationId) {
      stopSyncPolling();
      state.operationId = operationId;
      var generation = state.pollGeneration;
      var failures = 0;
      function schedule(ms) {
        if (generation !== state.pollGeneration) {
          return;
        }
        state.pollTimer = window.setTimeout(tick, ms || 500);
      }
      function pollFailed() {
        failures += 1;
        if (failures >= 3) {
          stopSyncPolling();
          showPendingResult();
          return;
        }
        schedule(500);
      }
      function tick() {
        state.pollTimer = null;
        if (generation !== state.pollGeneration) {
          return;
        }
        syncRequest("GET", "/api/sync/operations/" + encodeURIComponent(operationId), null, 15000, true).then(function (res) {
          if (generation !== state.pollGeneration) {
            return;
          }
          if (!res) {
            pollFailed();
            return;
          }
          if (res.status === 401) {
            stopSyncPolling();
            showSyncAuthExpired();
            return;
          }
          if (res.ok && res.data && typeof res.data === "object" && res.data.id === operationId) {
            failures = 0;
            var op = res.data;
            if (op.steps && typeof op.steps.length === "number") {
              renderWriteSteps(op.steps, false);
            }
            if (op.status === "running" || op.status === "pending" || !op.status) {
              schedule(500);
              return;
            }
            if (op.status === "done" || op.status === "failed") {
              finishOperation(op);
              return;
            }
            pollFailed();
            return;
          }
          pollFailed();
        }).catch(function () {
          if (generation !== state.pollGeneration) {
            return;
          }
          pollFailed();
        });
      }
      tick();
    }

    function resultLabel(result) {
      switch (result) {
        case "pending":
          return "结果待核实";
        case "written":
          return "已写入";
        case "unchanged":
          return "已是最新";
        case "skipped":
          return "已跳过";
        case "blocked":
          return "暂不能写入";
        case "unwritten":
          return "未写入";
        case "recovered":
          return "已恢复原文件";
        case "restore_failed":
          return "恢复失败";
        default:
          return result || "";
      }
    }

    function resultBadgeClass(result) {
      if (result === "written") {
        return "ok";
      }
      if (result === "recovered" || result === "unwritten" || result === "pending" || result === "blocked") {
        return "warn";
      }
      if (result === "restore_failed") {
        return "err";
      }
      return "";
    }

    function resultKeyHint(item) {
      if (item.tool !== "dsh" && item.tool !== "codex") {
        return "";
      }
      if (item.key_status === "available") {
        return "";
      }
      if (item.key_detail) {
        var detail = String(item.key_detail);
        if (detail && !/[。！？]$/.test(detail)) {
          detail += "。";
        }
        return "任务密钥可用性：不可用。" + detail + "请重新同步工具配置。";
      }
      return keyStatusHint(item.key_status);
    }

    function applyKeyAvailabilityFromItems(items) {
      var list = items || [];
      for (var i = 0; i < list.length; i++) {
        var item = list[i] || {};
        if (item.tool !== "dsh" && item.tool !== "codex") {
          continue;
        }
        var row = document.querySelector('[data-sync-key-tool="' + item.tool + '"]');
        if (!row) {
          continue;
        }
        var status = item.key_status || "blocked";
        row.setAttribute("data-sync-key-status", status);
        var badge = row.querySelector("[data-sync-key-badge]");
        var detail = row.querySelector("[data-sync-key-detail]");
        var next = row.querySelector("[data-sync-key-next]");
        if (badge) {
          badge.className = "badge " + (status === "available" ? "ok" : (status === "verification_required" ? "warn" : "err"));
          badge.textContent = status === "available" ? "可用" : (status === "verification_required" ? "需重新同步" : "不可用");
        }
        if (detail) {
          detail.textContent = status === "available" ? "网关地址回读一致，新启动的 DSH、Codex 任务会按当前连接取得密钥。" : (item.key_detail || "任务密钥不可用，请重新同步工具配置。");
        }
        if (next) {
          next.textContent = status === "available" ? "" : "请到配置同步页重新预览并写入，回读通过后才会注入任务密钥。";
          next.hidden = status === "available";
        }
      }
    }

    function rollupStatus(items) {
      var list = items || [];
      if (!list.length) {
        return "unchanged";
      }
      var successes = 0;
      var written = 0;
      var failures = 0;
      var restoreFailed = false;
      for (var i = 0; i < list.length; i++) {
        var result = list[i] && list[i].result;
        if (result === "written" || result === "unchanged") {
          successes++;
          if (result === "written") {
            written++;
          }
        } else if (result === "restore_failed") {
          restoreFailed = true;
          failures++;
        } else {
          failures++;
        }
      }
      if (restoreFailed) {
        return "partial";
      }
      if (failures === 0 && written > 0) {
        return "written";
      }
      if (failures === 0) {
        return "unchanged";
      }
      if (successes > 0) {
        return "partial";
      }
      return "unwritten";
    }

    function headerFromItems(items, at, pending, atText, atTitle, atDatetime) {
      var list = items || [];
      if (pending) {
        return { at: at || "", at_text: atText || "", at_title: atTitle || "", at_datetime: atDatetime || "", status: "pending", pending: true, written_count: 0, items: list };
      }
      var status = rollupStatus(list);
      return {
        at: at || "",
        at_text: atText || "",
        at_title: atTitle || "",
        at_datetime: atDatetime || "",
        status: status,
        pending: false,
        written_count: countWritten(list),
        items: list
      };
    }

    function renderRestoreFailure(items) {
      if (!resultRestoreFailed) {
        return;
      }
      resultRestoreFailed.textContent = "";
      var failures = [];
      for (var i = 0; i < (items || []).length; i++) {
        if (items[i] && items[i].result === "restore_failed") {
          failures.push(items[i]);
        }
      }
      if (!failures.length) {
        resultRestoreFailed.hidden = true;
        return;
      }
      for (var j = 0; j < failures.length; j++) {
        var item = failures[j];
        var name = toolName(item.tool);
        var paths = item.restore_failed_files || [];
        var text = name + " 的原文件没能恢复";
        if (paths.length) {
          text += "：" + paths.join("、");
        }
        text += "。修复之前不要重试同步。";
        var line = newEl("p");
        appendText(line, text);
        resultRestoreFailed.appendChild(line);
      }
      resultRestoreFailed.hidden = false;
    }

    function renderResult(items, options) {
      options = options || {};
      var list = items || [];
      var pending = !!options.pending;
      for (var i = 0; i < list.length; i++) {
        if (list[i] && list[i].result === "pending") {
          pending = true;
        }
      }
      if (resultBody) {
        resultBody.textContent = "";
        for (var j = 0; j < list.length; j++) {
          var item = list[j] || {};
          var tr = newEl("tr");
          tr.setAttribute("data-sync-result-tool", item.tool || "");
          var tdTool = newEl("td");
          tdTool.appendChild(newEl("b", "", toolName(item.tool)));
          var tdResult = newEl("td");
          tdResult.appendChild(newEl("span", "badge " + resultBadgeClass(item.result), resultLabel(item.result)));
          var tdDesc = newEl("td");
          appendText(tdDesc, item.description || "");
          var hint = resultKeyHint(item);
          if (hint) {
            tdDesc.appendChild(newEl("p", "note warn sync-key-hint", hint));
          }
          var tdNext = newEl("td");
          appendText(tdNext, item.next_step || "");
          tr.appendChild(tdTool);
          tr.appendChild(tdResult);
          tr.appendChild(tdDesc);
          tr.appendChild(tdNext);
          resultBody.appendChild(tr);
        }
      }
      if (resultEmpty) {
        resultEmpty.hidden = list.length > 0;
      }
      renderRestoreFailure(list);
      if (resultBarText) {
        if (pending) {
          var at = options.at_text || "";
          resultBarText.textContent = at ? "上次同步 " + at + " · 结果待核实" : "结果待核实";
        } else if (list.length) {
          var parts = [];
          for (var k = 0; k < list.length; k++) {
            parts.push(toolName(list[k].tool) + " " + resultLabel(list[k].result));
          }
          resultBarText.textContent = parts.join("；");
        } else {
          resultBarText.textContent = "尚无同步结果。";
        }
      }
      var retryTool = "";
      for (var m = 0; m < list.length; m++) {
        if (list[m] && (list[m].result === "recovered" || list[m].result === "restore_failed")) {
          retryTool = list[m].tool || "";
          break;
        }
      }
      state.lastRetryTool = retryTool;
      if (resultRetry) {
        resultRetry.hidden = !retryTool;
        resultRetry.disabled = !retryTool;
        resultRetry.textContent = retryTool ? "只选 " + toolName(retryTool) + " 重新预览" : "重新预览";
      }
      if (resultRefresh) {
        resultRefresh.hidden = !pending;
        resultRefresh.disabled = false;
        resultRefresh.textContent = "刷新结果";
      }
      if (resultBar && typeof resultBar.setAttribute === "function") {
        resultBar.setAttribute("data-result-retry-tool", retryTool);
        resultBar.setAttribute("data-result-pending", pending ? "true" : "false");
      }
      state.lastResult = { items: list, pending: pending, at: options.at || "", at_text: options.at_text || "", at_title: options.at_title || "", at_datetime: options.at_datetime || "" };
      updateHeader(state.pendingSync, headerFromItems(list, options.at || "", pending, options.at_text || "", options.at_title || "", options.at_datetime || ""));
    }

    function finishOperation(op) {
      stopSyncPolling();
      state.applying = false;
      state.applyPending = false;
      hideConfirmDialog();
      var items = [];
      var failed = !op || op.status === "failed" || !op.result;
      if (op && op.result && op.result.targets && typeof op.result.targets.length === "number") {
        items = op.result.targets;
      }
      var pending = failed || (op && op.status === "failed") || (items.length === 0 && op && op.status !== "done");
      if (pending && items.length === 0) {
        items = pendingItems();
      }
      var resultInfo = (op && op.result) || {};
      var at = resultInfo.at || (op && (op.updated_at || op.created_at)) || "";
      var atText = resultInfo.at_text || "";
      var atTitle = resultInfo.at_title || "";
      var atDatetime = resultInfo.at_datetime || "";
      state.scopeConfirmed = true;
      state.pendingSync = false;
      updateScopeNote();
      updatePageAttrs();
      showResultError("");
      renderResult(items, { at: at, at_text: atText, at_title: atTitle, at_datetime: atDatetime, pending: pending });
      applyKeyAvailabilityFromItems(items);
      setActiveStep("result");
      if (state.claudeMCPLost) {
        loadSyncView();
      }
    }

    function showPendingResult() {
      state.scopeConfirmed = true;
      updateScopeNote();
      var items = pendingItems();
      hideConfirmDialog();
      state.applying = false;
      state.applyPending = false;
      state.pendingSync = false;
      updatePageAttrs();
      showResultError("");
      renderResult(items, { at: "", pending: true });
      setActiveStep("result");
    }

    function renderEmptyResult() {
      if (resultBody) {
        resultBody.textContent = "";
      }
      if (resultEmpty) {
        resultEmpty.hidden = false;
      }
      if (resultRestoreFailed) {
        resultRestoreFailed.textContent = "";
        resultRestoreFailed.hidden = true;
      }
      if (resultBarText) {
        resultBarText.textContent = "尚无同步结果。";
      }
      if (resultRetry) {
        resultRetry.hidden = true;
        resultRetry.disabled = true;
      }
      if (resultRefresh) {
        resultRefresh.hidden = true;
      }
      state.lastResult = { items: [], pending: false, at: "" };
    }

    function refreshResult() {
      if (state.resultRefreshPending) {
        return;
      }
      state.resultRefreshPending = true;
      if (resultRefresh) {
        resultRefresh.disabled = true;
        resultRefresh.textContent = "刷新中…";
      }
      showResultError("");
      loadSyncView().then(function (view) {
        if (!view) {
          showResultError("刷新结果失败，请重试。");
          return;
        }
        var last = view.last_sync || null;
        if (!last) {
          renderEmptyResult();
          updateHeader(state.pendingSync, null);
          return;
        }
        var items = last.items || [];
        var pending = !!last.pending || last.status === "pending";
        if (!items.length && pending && last.targets) {
          items = [];
          for (var i = 0; i < last.targets.length; i++) {
            items.push({ tool: last.targets[i], result: "pending", description: "正在写入，等待结果。" });
          }
        }
        showResultError("");
        renderResult(items, { at: last.at || "", at_text: last.at_text || "", at_title: last.at_title || "", at_datetime: last.at_datetime || "", pending: pending });
        setActiveStep("result");
      }).then(function () {
        state.resultRefreshPending = false;
        if (resultRefresh) {
          resultRefresh.disabled = false;
          resultRefresh.textContent = "刷新结果";
        }
      });
    }

    function resultToScope() {
      state.token = "";
      clearPreviewState();
      showResultError("");
      setActiveStep("scope");
      updateScopeNote();
      updateScopeState();
    }

    function retryFailedTool() {
      var tool = state.lastRetryTool;
      if (!tool && resultBar && typeof resultBar.getAttribute === "function") {
        tool = resultBar.getAttribute("data-result-retry-tool") || "";
      }
      if (!tool) {
        return;
      }
      for (var i = 0; i < targetBoxes.length; i++) {
        targetBoxes[i].checked = targetBoxes[i].value === tool && !targetBoxes[i].disabled;
      }
      var selection = collectSelection();
      clearPreviewState();
      showResultError("");
      showScopeStep();
      runPreviewRequest(selection, {});
    }

    if (defaultModelSelect && typeof defaultModelSelect.addEventListener === "function") {
      defaultModelSelect.addEventListener("change", updateScopeState);
    }
    if (changeDefaultBox) {
      changeDefaultBox.addEventListener("change", updateScopeState);
    }
    for (var bi = 0; bi < targetBoxes.length; bi++) {
      targetBoxes[bi].addEventListener("change", updateScopeState);
    }
    for (var ci = 0; ci < contentBoxes.length; ci++) {
      contentBoxes[ci].addEventListener("change", updateScopeState);
    }
    if (overwriteUnmanagedBox) {
      overwriteUnmanagedBox.addEventListener("change", function () {
        if (state.previewPending || state.checkPending || state.applyPending) {
          return;
        }
        var wantOverwrite = !!overwriteUnmanagedBox.checked;
        var selection = state.preview && state.preview.selection ? selectionFromPreview(state.preview.selection) : collectSelection();
        selection.overwrite_unmanaged = wantOverwrite;
        state.overwriteUnmanaged = wantOverwrite;
        var oldToken = state.token || "";
        state.token = "";
        if (oldToken) {
          cancelSyncToken(oldToken);
        }
        showPreviewError("");
        runPreviewRequest(selection, {});
      });
    }
    if (previewButton) {
      previewButton.addEventListener("click", handlePreviewClick);
    }
    if (backScopeButton) {
      backScopeButton.addEventListener("click", leavePreviewToScope);
    }
    if (checkScopeButton) {
      checkScopeButton.addEventListener("click", handleCheckScope);
    }
    if (sourceRetry) {
      sourceRetry.addEventListener("click", handleSourceRetry);
    }
    if (confirmBack) {
      confirmBack.addEventListener("click", backFromConfirm);
    }
    if (confirmSubmit) {
      confirmSubmit.addEventListener("click", submitApply);
    }
    if (confirmForm) {
      confirmForm.addEventListener("submit", function (event) {
        if (event && event.preventDefault) {
          event.preventDefault();
        }
        if (!state.applying) {
          submitApply();
        }
      });
    }
    if (confirmDialog) {
      confirmDialog.addEventListener("cancel", function (event) {
        if (event && event.preventDefault) {
          event.preventDefault();
        }
        if (state.applying) {
          return;
        }
        backFromConfirm();
      });
      confirmDialog.addEventListener("close", function () {
        if (!state.confirmOpen || state.applying) {
          return;
        }
        backFromConfirm();
      });
    }
    if (reconcileRetry) {
      reconcileRetry.addEventListener("click", handleReconcileRetry);
    }
    if (reconcilePreview) {
      reconcilePreview.addEventListener("click", handleReconcilePreview);
    }
    if (claudePreviewTop) {
      claudePreviewTop.addEventListener("click", handleReconcilePreview);
    }
    if (claudePreview) {
      claudePreview.addEventListener("click", handleReconcilePreview);
    }
    if (resultRefresh) {
      resultRefresh.addEventListener("click", refreshResult);
    }
    if (resultScopeButton) {
      resultScopeButton.addEventListener("click", resultToScope);
    }
    if (resultRetry) {
      resultRetry.addEventListener("click", retryFailedTool);
    }
    window.addEventListener("keydown", function (event) {
      if (!event || !dialogVisible()) {
        return;
      }
      if (event.key === "Escape") {
        if (event.preventDefault) {
          event.preventDefault();
        }
        if (state.applying) {
          return;
        }
        backFromConfirm();
        return;
      }
      if (event.key === "Tab") {
        trapDrawerFocus(event, confirmDialog, false, [
          "sync-confirm-back",
          "sync-confirm-submit"
        ]);
      }
    });
    window.addEventListener("pagehide", function () {
      stopSyncPolling();
      stopReconcilePolling();
      if (state.reconcileRetryPending) {
        state.reconcileRetryPending = false;
        updateReconcileUI(state.reconcile);
      }
      state.applying = false;
      state.applyPending = false;
      if (state.token) {
        var token = state.token;
        state.token = "";
        cancelSyncToken(token);
      }
      if (dialogVisible()) {
        hideConfirmDialog();
      }
    });
    updatePageAttrs();
    updateSourceCard();
    updateScopeNote();
    updateScopeState();
    if (page.getAttribute("data-auto-refresh") === "true") {
      ensureSource(null, true);
    }
    if (resultPanel && !resultPanel.hidden) {
      setActiveStep("result");
    } else if (previewPanel && !previewPanel.hidden) {
      setActiveStep("preview");
    } else {
      setActiveStep("scope");
    }
    window.addEventListener("pageshow", function () {
      if (state.reconcileRunning && !state.reconcilePollActive) {
        startReconcilePolling();
      }
    });
    if (state.reconcileRunning) {
      startReconcilePolling();
    }
    var runningOperationId = page.getAttribute("data-operation-id") || "";
    if (runningOperationId && page.getAttribute("data-operation-running") === "true") {
      state.applying = true;
      state.applyPending = true;
      state.operationId = runningOperationId;
      renderResult(pendingItems(), { pending: true });
      setActiveStep("result");
      startSyncPolling(runningOperationId);
    }
  }

  function initWebVersion() {
    var line = document.getElementById("web-version-line");
    var button = document.getElementById("web-upgrade-btn");
    var checkButton = document.getElementById("web-check-btn");
    var checkStatus = document.getElementById("web-check-status");
    var dialog = document.getElementById("web-upgrade-dialog");
    if (!line) {
      return;
    }
    var dialogTitle = document.getElementById("web-upgrade-dialog-title");
    var dialogIcon = document.getElementById("web-upgrade-dialog-icon");
    var dialogIconUse = document.getElementById("web-upgrade-dialog-icon-use");
    var dialogLine1 = document.getElementById("web-upgrade-dialog-line1");
    var dialogLine2 = document.getElementById("web-upgrade-dialog-line2");
    var dialogConfirm = document.getElementById("web-upgrade-dialog-confirm");
    var dialogCancel = document.getElementById("web-upgrade-dialog-cancel");
    var dialogClose = document.getElementById("web-upgrade-dialog-close");
    var csrfMeta = document.querySelector('meta[name="csrf-token"]');
    var csrf = csrfMeta ? csrfMeta.getAttribute("content") : "";
    var WEB_UPGRADE_SUBMITTED_MESSAGE = "升级已提交，服务将短暂重启，请稍后重新登录查看结果。";
    var timer = null;
    var polling = false;
    var stopped = false;
    var submitting = false;
    var submitted = false;
    var checking = false;
    var state = null;
    var dialogAction = "";

    function requestJSON(url, options, timeoutMs) {
      return new Promise(function (resolve, reject) {
        var settled = false;
        var AbortCtor = (window && window.AbortController) || (typeof AbortController !== "undefined" ? AbortController : null);
        var controller = AbortCtor ? new AbortCtor() : null;
        var timeoutId = window.setTimeout(function () {
          if (settled) {
            return;
          }
          settled = true;
          if (controller) {
            try {
              controller.abort();
            } catch (e) {}
          }
          reject(new Error("timeout"));
        }, timeoutMs);
        if (controller) {
          options.signal = controller.signal;
        }
        var request;
        try {
          request = fetch(url, options);
        } catch (err) {
          window.clearTimeout(timeoutId);
          settled = true;
          reject(err);
          return;
        }
        Promise.resolve(request).then(function (response) {
          return response.json().then(function (data) {
            return { ok: response.ok, status: response.status, data: data || {} };
          }, function () {
            return { ok: false, status: response.status, data: {} };
          });
        }).then(function (result) {
          if (!settled) {
            settled = true;
            window.clearTimeout(timeoutId);
            resolve(result);
          }
        }, function (err) {
          if (!settled) {
            settled = true;
            window.clearTimeout(timeoutId);
            reject(err);
          }
        });
      });
    }

    function closeDialog() {
      if (!dialog) {
        return;
      }
      if (dialog.close && dialog.open) {
        dialog.close();
      } else if (dialog.removeAttribute) {
        dialog.removeAttribute("open");
      }
      dialogAction = "";
    }

    function setDialogIcon(href, tone) {
      if (dialogIconUse) {
        dialogIconUse.setAttribute("href", href || "#i-info");
      }
      if (dialogIcon) {
        dialogIcon.setAttribute("data-tone", tone || "info");
      }
    }

    function openDialog(options) {
      if (!dialog) {
        return;
      }
      dialogAction = options.action || "";
      if (dialogTitle) {
        dialogTitle.textContent = options.title || "升级提示";
      }
      setDialogIcon(options.icon, options.tone);
      if (dialogLine1) {
        dialogLine1.textContent = options.line1 || "";
      }
      if (dialogLine2) {
        dialogLine2.textContent = options.line2 || "";
        dialogLine2.hidden = !options.line2;
      }
      if (dialogCancel) {
        dialogCancel.hidden = !options.cancel;
        dialogCancel.disabled = false;
        dialogCancel.textContent = options.cancel || "取消";
      }
      if (dialogConfirm) {
        dialogConfirm.hidden = false;
        dialogConfirm.disabled = false;
        dialogConfirm.textContent = options.confirm || "知道了";
      }
      if (dialogClose) {
        dialogClose.disabled = false;
      }
      if (typeof dialog.showModal === "function") {
        if (!dialog.open) {
          dialog.showModal();
        }
      } else if (dialog.setAttribute) {
        dialog.setAttribute("open", "");
      }
      if (options.cancel && dialogCancel && typeof dialogCancel.focus === "function") {
        dialogCancel.focus();
      } else if (dialogConfirm && typeof dialogConfirm.focus === "function") {
        dialogConfirm.focus();
      }
    }

    function showContainerDialog() {
      openDialog({
        title: "需要手动更新",
        icon: "#i-box",
        tone: "info",
        line1: "当前为容器环境，请更新容器。",
        line2: "使用新版镜像重新创建容器后，请重新登录。",
        confirm: "知道了",
        cancel: "",
        action: ""
      });
    }

    function showConfirmDialog(targetVersion) {
      openDialog({
        title: "升级至 Web v" + targetVersion + "?",
        icon: "#i-upload",
        tone: "info",
        line1: "升级期间，Web 服务将短暂中断。",
        line2: "请先保存更改，升级完成后需重新登录。",
        confirm: "立即升级",
        cancel: "取消",
        action: "upgrade"
      });
    }

    function showErrorDialog(message) {
      openDialog({
        title: "升级失败",
        icon: "#i-alert-circle",
        tone: "danger",
        line1: message || "升级失败，请稍后重试。",
        line2: "",
        confirm: "知道了",
        cancel: "",
        action: ""
      });
    }

    function showUpgradeResult(record) {
      if (!record || !record.status) {
        return;
      }
      if (record.status === "success") {
        openDialog({
          title: "升级成功",
          icon: "#i-check-circle",
          tone: "success",
          line1: "Web 已升级至 v" + (record.target_version || "") + "，服务运行正常。",
          line2: "",
          confirm: "知道了",
          cancel: "",
          action: ""
        });
        return;
      }
      var message = record.message || "升级失败。";
      var oldVersion = record.old_version || "";
      var rollbackLine = "请查看服务日志，排查问题后再试。";
      if (oldVersion) {
        var prefix = message.indexOf("已保持原版本") !== -1 ? "已保持原版本 Web v" : "已回滚到原版本 Web v";
        rollbackLine = prefix + oldVersion + "。" + rollbackLine;
      }
      openDialog({
        title: "升级失败",
        icon: "#i-alert-circle",
        tone: "danger",
        line1: message,
        line2: rollbackLine,
        confirm: "知道了",
        cancel: "",
        action: ""
      });
    }

    function render(data) {
      if (!data) {
        return;
      }
      state = data;
      line.textContent = data.version_label || "dev";
      var available = !!data.update_available;
      if (button) {
        button.hidden = !available;
        if (available) {
          button.textContent = "升级至 v" + (data.latest_version || "");
          button.setAttribute("data-latest-version", data.latest_version || "");
        }
        button.setAttribute("data-native-mode", data.native_mode ? "1" : "0");
        button.disabled = submitting || submitted || !!data.upgrade_running;
      }
    }

    function showCheckStatus(text, tone) {
      if (!checkStatus) {
        return;
      }
      checkStatus.textContent = text || "";
      checkStatus.hidden = !text;
      checkStatus.className = "web-check-status" + (tone ? " " + tone : "");
    }

    function setChecking(value) {
      checking = !!value;
      if (!checkButton) {
        return;
      }
      checkButton.disabled = checking;
      if (checking) {
        checkButton.setAttribute("aria-busy", "true");
      } else {
        checkButton.removeAttribute("aria-busy");
      }
    }

    function checkUpdates() {
      if (checking) {
        return;
      }
      setChecking(true);
      showCheckStatus("正在检查更新…", "");
      requestJSON("/api/web/version/check", {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "Content-Type": "application/json",
          "X-CSRF-Token": csrf
        },
        body: "{}"
      }, 15000).then(function (result) {
        if (result.status === 401) {
          setChecking(false);
          window.location.assign("/");
          return;
        }
        if (result.status === 409) {
          setChecking(false);
          showCheckStatus((result.data && result.data.error) || "正在检查更新，请稍候。", "");
          return;
        }
        setChecking(false);
        if (result.ok && result.data && result.data.view) {
          render(result.data.view);
        }
        if (result.ok && result.data && result.data.ok) {
          var view = result.data.view || state;
          if (view && view.update_available) {
            showCheckStatus("发现新版本 v" + (view.latest_version || ""), "warn");
          } else {
            showCheckStatus("已是最新版本", "ok");
          }
          return;
        }
        var reason = result.data && result.data.error ? result.data.error : "请稍后重试。";
        showCheckStatus("检查更新失败：" + reason, "err");
      }, function () {
        setChecking(false);
        showCheckStatus("检查更新失败，请稍后重试。", "err");
      });
    }

    function stopPolling() {
      stopped = true;
      if (timer) {
        window.clearInterval(timer);
        timer = null;
      }
    }

    function fetchState() {
      if (polling || stopped) {
        return;
      }
      if (typeof document !== "undefined" && document.hidden) {
        return;
      }
      polling = true;
      requestJSON("/api/web/version", {
        method: "GET",
        credentials: "same-origin",
        headers: { "Accept": "application/json" }
      }, 5000).then(function (result) {
        polling = false;
        if (result.status === 401) {
          stopPolling();
          return;
        }
        if (result.ok) {
          render(result.data);
        }
      }, function () {
        polling = false;
      });
    }

    function consumeUpgradeResult() {
      requestJSON("/api/web/upgrade-result/consume", {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "Content-Type": "application/json",
          "X-CSRF-Token": csrf
        },
        body: "{}"
      }, 10000).then(function (result) {
        if (result.ok && result.data && result.data.result) {
          showUpgradeResult(result.data.result);
        }
      }, function () {});
    }

    function startUpgrade() {
      if (submitting || submitted) {
        return;
      }
      submitting = true;
      if (button) {
        button.disabled = true;
      }
      if (dialogConfirm) {
        dialogConfirm.disabled = true;
        dialogConfirm.textContent = "正在提交…";
      }
      if (dialogCancel) {
        dialogCancel.disabled = true;
      }
      if (dialogClose) {
        dialogClose.disabled = true;
      }
      requestJSON("/api/web/upgrade", {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "Content-Type": "application/json",
          "X-CSRF-Token": csrf
        },
        body: "{}"
      // Not shorter than the server's 4-minute preparation timeout so slow
      // downloads do not make the page report failure before the server.
      }, 300000).then(function (result) {
        submitting = false;
        if (result.status === 401) {
          window.location.assign("/");
          return;
        }
        if (result.ok) {
          submitted = true;
          if (button) {
            button.disabled = true;
          }
          openDialog({
            title: "升级提示",
            icon: "#i-info",
            tone: "info",
            line1: (result.data && result.data.message) || WEB_UPGRADE_SUBMITTED_MESSAGE,
            line2: "",
            confirm: "知道了",
            cancel: "",
            action: ""
          });
          return;
        }
        if (button) {
          button.disabled = false;
        }
        var errorMessage = (result.data && result.data.error) || "升级失败，请稍后重试。";
        if (errorMessage.indexOf("当前为容器环境") === 0) {
          showContainerDialog();
        } else {
          showErrorDialog(errorMessage);
        }
      }, function () {
        submitting = false;
        if (button) {
          button.disabled = false;
        }
        showErrorDialog("升级请求失败，请稍后重试。");
      });
    }

    if (dialogConfirm) {
      dialogConfirm.addEventListener("click", function () {
        if (submitting) {
          return;
        }
        if (dialogAction === "upgrade") {
          startUpgrade();
          return;
        }
        closeDialog();
      });
    }
    if (dialogCancel) {
      dialogCancel.addEventListener("click", function () {
        if (!submitting) {
          closeDialog();
        }
      });
    }
    if (dialogClose) {
      dialogClose.addEventListener("click", function () {
        if (!submitting) {
          closeDialog();
        }
      });
    }
    if (dialog) {
      dialog.addEventListener("cancel", function (event) {
        if (submitting) {
          event.preventDefault();
          return;
        }
        dialogAction = "";
      });
    }
    if (checkButton) {
      checkButton.addEventListener("click", function () {
        checkUpdates();
      });
    }
    if (button) {
      button.addEventListener("click", function () {
        if (button.disabled || submitting || submitted) {
          return;
        }
        var nativeMode = state ? !!state.native_mode : button.getAttribute("data-native-mode") === "1";
        if (!nativeMode) {
          showContainerDialog();
          return;
        }
        var targetVersion = state && state.latest_version ? state.latest_version : (button.getAttribute("data-latest-version") || "");
        showConfirmDialog(targetVersion);
      });
    }
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", function () {
        if (!document.hidden) {
          fetchState();
        }
      });
    }
    fetchState();
    consumeUpgradeResult();
    timer = window.setInterval(fetchState, 60000);
  }

  initLogin();
  initWebVersion();
  initOverview();
  initOverviewMagpie();
  initMultica();
  initHarness();
  initSync();
  initMagpie();
})();
