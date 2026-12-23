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
      row.setAttribute("data-cli-state", available ? "ready" : "failed");
      row.setAttribute("aria-busy", "false");
      if (version) {
        version.textContent = info && info.version ? info.version : "未知";
      }
      if (path) {
        path.textContent = info && info.path ? info.path : "—";
      }
      if (status) {
        status.textContent = info && info.status ? info.status : "检测失败";
        status.className = "cli-status end " + (available ? "ok" : "risk");
      }
      if (retry) {
        retry.hidden = available;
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

    function renderOperation(op) {
      var list = document.getElementById("step-list");
      var empty = document.getElementById("login-empty");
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
      }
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
          // Reload once so status/cards reflect the completed operation; the
          // random operation ID stays in the URL (never persisted storage).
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

    if (loginButton) {
      loginButton.addEventListener("click", function () {
        startLoginConfirm(false);
      });
    }
    var retry1 = document.getElementById("retry-step-1");
    if (retry1) {
      retry1.addEventListener("click", function () {
        startLoginConfirm(true);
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
        warning: "清除后进入“已停用”，不会自动停止正在运行的 daemon。",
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
    if (workspaceQuery) {
      workspaceQuery.addEventListener("click", function () {
        showBox(workspaceError, "");
        postJSON("/api/multica/workspaces/query", {}).then(function (res) {
          if (!res.ok) {
            showBox(workspaceError, res.data.error || "工作区查询失败。");
            return;
          }
          if (res.data.failure) {
            showBox(workspaceError, (res.data.failure.class || "") + "：" + (res.data.failure.reason || "") + " " + (res.data.failure.next_step || ""));
            return;
          }
          window.setTimeout(function () { window.location.reload(); }, 300);
        }).catch(function (err) {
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

    var retry2 = document.getElementById("retry-step-2");
    if (retry2) {
      retry2.addEventListener("click", function () {
        showBox(actionError, "");
        postJSON("/api/multica/workspaces/query", {}).then(function (res) {
          if (!res.ok) {
            showBox(actionError, res.data.error || "工作区查询失败。");
            return;
          }
          if (res.data.failure) {
            showBox(actionError, (res.data.failure.class || "") + "：" + (res.data.failure.reason || "") + " " + (res.data.failure.next_step || ""));
            return;
          }
          window.setTimeout(function () { window.location.reload(); }, 500);
        }).catch(function (err) {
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
    var daemonStop = document.getElementById("daemon-stop");
    if (daemonStop) {
      daemonStop.addEventListener("click", daemonConfirmedAction("/api/multica/daemon/stop/prepare", "/api/multica/daemon/stop"));
    }
    var daemonRestart = document.getElementById("daemon-restart");
    if (daemonRestart) {
      daemonRestart.addEventListener("click", daemonConfirmedAction("/api/multica/daemon/restart/prepare", "/api/multica/daemon/restart"));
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
    var retry3 = document.getElementById("retry-step-3");
    if (retry3) {
      retry3.addEventListener("click", function () {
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
    var modelsButton = document.getElementById("magpie-models-button");
    var queryResult = document.getElementById("magpie-query-result");
    var modelsResult = document.getElementById("magpie-models-result");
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
    var topModels = document.getElementById("magpie-top-models-content");
    var topModelsPanel = document.getElementById("magpie-top-models");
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

    function syncTopModels() {
      if (!queryResult || !topModels) {
        return;
      }
      if (typeof queryResult.querySelector !== "function") {
        return;
      }
      var source = queryResult.querySelector(".magpie-top-models-src");
      if (source) {
        topModels.innerHTML = nodeContent(source);
        if (topModelsPanel) {
          topModelsPanel.hidden = false;
        }
      } else {
        topModels.innerHTML = '<p class="muted">近 30 天暂无模型使用记录。</p>';
        if (topModelsPanel) {
          topModelsPanel.hidden = true;
        }
      }
    }

    function resetQueryPresentation() {
      if (titleLine && statusTitleSource) {
        titleLine.innerHTML = nodeContent(statusTitleSource);
      }
      if (gatewayVersion) {
        gatewayVersion.textContent = "查询失败";
      }
      if (topModels) {
        topModels.innerHTML = '<p class="muted">近 30 天暂无模型使用记录。</p>';
      }
      if (topModelsPanel) {
        topModelsPanel.hidden = true;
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
        syncTopModels();
      }
      if (kind === "models" && typeof data.models_html === "string" && modelsResult) {
        modelsResult.innerHTML = data.models_html;
        applyModelFilter();
      }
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
      if (queryButton) {
        queryButton.disabled = true;
        queryButton.textContent = "查询中…";
      }
      setResultProgress(queryResult, "正在查询密钥…");
      if (topModelsPanel) {
        topModelsPanel.hidden = true;
      }
      requestJSON("/api/magpie/key/query", {}, 20000).then(function (res) {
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
        if (queryButton) {
          queryButton.disabled = false;
          queryButton.textContent = "查询密钥";
        }
      });
    }

    function runModels() {
      if (modelsPending) {
        return;
      }
      modelsPending = true;
      if (modelsButton) {
        modelsButton.disabled = true;
        modelsButton.textContent = "刷新中…";
      }
      setResultProgress(modelsResult, "正在刷新模型目录…");
      if (searchEmpty) {
        searchEmpty.hidden = true;
      }
      requestJSON("/api/magpie/models/refresh", {}, 20000).then(function (res) {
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
        if (modelsButton) {
          modelsButton.disabled = false;
          modelsButton.textContent = "刷新模型";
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
      queryButton.addEventListener("click", runQuery);
    }
    if (modelsButton) {
      modelsButton.addEventListener("click", runModels);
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
    // Leaving with unsaved edits uses the same save/discard prompt as Multica.
    window.addEventListener("beforeunload", function (event) {
      if (dirty) {
        event.preventDefault();
        event.returnValue = "";
      }
    });
  }

  initLogin();
  initOverview();
  initOverviewMagpie();
  initMultica();
  initMagpie();
})();
