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

  initLogin();
  initOverview();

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
    var dirtyHint = document.getElementById("dirty-hint");
    var dirtyDialog = document.getElementById("dirty-dialog");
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
    var confirmResolve = null;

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

    function postJSON(path, body) {
      return fetch(path, {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Accept": "application/json",
          "Content-Type": "application/json",
          "X-CSRF-Token": csrf
        },
        body: JSON.stringify(body || {})
      }).then(function (response) {
        if (response.status === 401) {
          window.location.assign("/");
          return { ok: false, status: 401, data: {} };
        }
        return response.json().catch(function () { return {}; }).then(function (data) {
          return { ok: response.ok, status: response.status, data: data || {} };
        });
      });
    }

    function getJSON(path) {
      return fetch(path, {
        credentials: "same-origin",
        headers: { "Accept": "application/json" }
      }).then(function (response) {
        if (response.status === 401) {
          window.location.assign("/");
          return null;
        }
        return response.json();
      });
    }

    function setDirty(value) {
      dirty = !!value;
      form.setAttribute("data-dirty", dirty ? "true" : "false");
      if (dirtyHint) {
        dirtyHint.hidden = !dirty;
      }
      if (loginButton) {
        loginButton.disabled = dirty || loginButton.getAttribute("data-version-disabled") === "1";
      }
      if (dirty) {
        showBox(confirmWarning, "");
      }
    }

    if (loginButton && loginButton.disabled) {
      loginButton.setAttribute("data-version-disabled", "1");
    }

    function refreshPreview() {
      if (!targetInput || !targetInput.value) {
        showBox(previewBox, "");
        return;
      }
      postJSON("/api/multica/connection/preview", { target: targetInput.value }).then(function (res) {
        if (!res.ok) {
          showBox(previewBox, res.data.error || "预览失败");
          return;
        }
        if (res.data.error) {
          showBox(previewBox, res.data.error);
          return;
        }
        var text = "规范化后：" + res.data.normalized_after;
        if (res.data.address_changed) {
          text += "（地址已变化：原 " + res.data.normalized_before + "；需要重新输入 PAT，旧 PAT 不会发送到新目标）";
        }
        if (res.data.requires_pat) {
          text += " · 需要 PAT";
        }
        showBox(previewBox, text);
      }).catch(function () {
        showBox(previewBox, "无法连接管理服务，请重试。");
      });
    }

    function clearConnError() {
      showBox(connectionError, "");
    }

    function submitConnection() {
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
      }).catch(function () {
        showBox(connectionError, "无法连接管理服务，请重试。");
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
    if (discardButton) {
      discardButton.addEventListener("click", function () {
        window.location.reload();
      });
    }

    var dirtySave = document.getElementById("dirty-save");
    var dirtyDiscard = document.getElementById("dirty-discard");
    function closeDirty() {
      if (dirtyDialog) {
        dirtyDialog.hidden = true;
      }
    }
    if (dirtySave) {
      dirtySave.addEventListener("click", function () {
        submitConnection().then(function (ok) {
          if (!ok) {
            closeDirty();
          }
        });
      });
    }
    if (dirtyDiscard) {
      dirtyDiscard.addEventListener("click", function () {
        if (patInput) {
          patInput.value = "";
        }
        setDirty(false);
        closeDirty();
        window.location.reload();
      });
    }

    function openConfirm(options) {
      return new Promise(function (resolve) {
        confirmResolve = resolve;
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
      });
    }

    function finishConfirm(value) {
      var resolve = confirmResolve;
      confirmResolve = null;
      if (confirmDialog.close) {
        try { confirmDialog.close(); } catch (e) { /* ignore */ }
      } else {
        confirmDialog.removeAttribute("open");
      }
      if (resolve) {
        resolve(value);
      }
    }
    if (confirmDialog) {
      confirmDialog.addEventListener("cancel", function (event) {
        event.preventDefault();
        finishConfirm({ ok: false, checked: false });
      });
      confirmDialog.addEventListener("close", function () {
        if (confirmResolve) {
          var resolve = confirmResolve;
          confirmResolve = null;
          resolve({ ok: false, checked: false });
        }
      });
    }
    if (confirmCancel) {
      confirmCancel.addEventListener("click", function () {
        finishConfirm({ ok: false, checked: false });
      });
    }
    if (confirmOk) {
      confirmOk.addEventListener("click", function () {
        finishConfirm({ ok: true, checked: confirmCheck.checked });
      });
    }

    function requireCleanDraft() {
      if (!dirty) {
        return true;
      }
      if (dirtyDialog) {
        dirtyDialog.hidden = false;
      }
      return false;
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
      function tick() {
        attempts++;
        getJSON("/api/multica/operations/" + encodeURIComponent(id)).then(function (op) {
          if (!op) {
            return;
          }
          renderOperation(op);
          if (op.status === "running" && attempts < 1200) {
            window.setTimeout(tick, 500);
            return;
          }
          // Reload once so status/cards reflect the completed operation; the
          // random operation ID stays in the URL (never persisted storage).
          if (!alreadyDone && window.history && window.history.replaceState) {
            window.history.replaceState(null, "", "/multica?op=" + encodeURIComponent(id) + "&done=1");
            window.setTimeout(function () { window.location.reload(); }, 600);
          }
        }).catch(function () {
          if (attempts < 1200) {
            window.setTimeout(tick, 1000);
          }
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

    function cancelToken(token) {
      if (!token) {
        return;
      }
      postJSON("/api/multica/confirm/cancel", { confirm_token: token }).catch(function () {});
    }

    function showLoginConfirm(preview, token, interrupt, onlyStep1) {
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
      openConfirm({
        title: interrupt ? "确认中断 daemon 并登录" : "确认登录",
        lines: lines,
        warning: warning,
        checkbox: canInterrupt ? "同时中断并重启 daemon（不勾选则登录后进入待重启）" : ""
      }).then(function (choice) {
        if (!choice.ok) {
          cancelToken(token);
          return;
        }
        if (canInterrupt && choice.checked) {
          cancelToken(token);
          postJSON("/api/multica/login/confirm", { interrupt_daemon: true, only_step1: !!onlyStep1 }).then(function (again) {
            if (!again.ok) {
              showBox(actionError, again.data.error || "无法确认中断 daemon。");
              return;
            }
            // 重新申请的令牌必须用最新预览重新展示并再次确认。
            showLoginConfirm(again.data.preview || {}, again.data.confirm_token, true, onlyStep1);
          }).catch(function () {
            showBox(actionError, "无法连接管理服务，请重试。");
          });
          return;
        }
        startLoginWithToken(token, interrupt, onlyStep1);
      });
    }

    function startLoginConfirm(onlyStep1) {
      showBox(actionError, "");
      postJSON("/api/multica/login/confirm", { interrupt_daemon: false, only_step1: !!onlyStep1 }).then(function (res) {
        if (!res.ok) {
          showBox(actionError, res.data.error || "无法发起登录确认。");
          return;
        }
        showLoginConfirm(res.data.preview || {}, res.data.confirm_token, false, onlyStep1);
      }).catch(function () {
        showBox(actionError, "无法连接管理服务，请重试。");
      });
    }

    function startLoginWithToken(token, interrupt, onlyStep1) {
      showBox(actionError, "");
      postJSON("/api/multica/login", {
        confirm_token: token,
        interrupt_daemon: !!interrupt,
        only_step1: !!onlyStep1
      }).then(function (startRes) {
        if (!startRes.ok) {
          showBox(actionError, startRes.data.error || "登录未启动。");
          return;
        }
        var op = startRes.data.operation;
        if (window.history && window.history.replaceState) {
          window.history.replaceState(null, "", "/multica?op=" + encodeURIComponent(startRes.data.operation_id));
        }
        if (op) {
          renderOperation(op);
        }
        pollOperation(startRes.data.operation_id, false);
      }).catch(function () {
        showBox(actionError, "无法连接管理服务，请重试。");
      });
    }

    if (loginButton) {
      loginButton.addEventListener("click", function () {
        if (!requireCleanDraft()) {
          return;
        }
        startLoginConfirm(false);
      });
    }
    var retry1 = document.getElementById("retry-step-1");
    if (retry1) {
      retry1.addEventListener("click", function () {
        if (!requireCleanDraft()) {
          return;
        }
        startLoginConfirm(true);
      });
    }

    function executeClear(token, removeLogin) {
      return postJSON("/api/multica/connection/clear", {
        confirm_token: token,
        remove_profile_login: !!removeLogin
      }).then(function (done) {
        if (!done.ok) {
          showBox(actionError, done.data.error || "清除失败。");
          return;
        }
        window.location.reload();
      }).catch(function () {
        showBox(actionError, "无法连接管理服务，请重试。");
      });
    }

    function showClearConfirm(preview, token, removeLogin, allowCheckbox) {
      var lines = [
        "受影响 profile：" + ((preview.profiles || []).join("、") || "无"),
        "profile 登录：" + (preview.profile_login ? "已配置" : "未配置"),
        preview.daemon_impact || "",
        preview.external_copies || ""
      ];
      if (removeLogin) {
        lines.push("将同时删除 profile 登录（仅当仍匹配 Web 下发版本）。");
      }
      openConfirm({
        title: removeLogin ? "确认清除凭据并删除 profile 登录" : "确认清除凭据",
        lines: lines,
        warning: "清除后进入“已停用”，不会自动停止正在运行的 daemon。",
        checkbox: allowCheckbox ? "同时删除 profile 登录（仅当仍匹配 Web 下发版本）" : "",
        checkboxDisabled: allowCheckbox && !preview.profile_matches_web
      }).then(function (choice) {
        if (!choice.ok) {
          cancelToken(token);
          return;
        }
        if (allowCheckbox && choice.checked) {
          cancelToken(token);
          postJSON("/api/multica/connection/clear/confirm", { remove_profile_login: true }).then(function (again) {
            if (!again.ok) {
              showBox(actionError, again.data.error || "无法确认清除。");
              return;
            }
            // 重新申请的令牌必须用最新预览重新展示并再次确认。
            showClearConfirm(again.data.preview || {}, again.data.confirm_token, true, false);
          }).catch(function () {
            showBox(actionError, "无法连接管理服务，请重试。");
          });
          return;
        }
        executeClear(token, removeLogin);
      });
    }

    var openClear = document.getElementById("open-clear");
    if (openClear) {
      openClear.addEventListener("click", function () {
        showBox(actionError, "");
        postJSON("/api/multica/connection/clear/confirm", { remove_profile_login: false }).then(function (res) {
          if (!res.ok) {
            showBox(actionError, res.data.error || "无法读取清除预览。");
            return;
          }
          showClearConfirm(res.data.preview || {}, res.data.confirm_token, false, true);
        }).catch(function () {
          showBox(actionError, "无法连接管理服务，请重试。");
        });
      });
    }

    var openRestore = document.getElementById("open-restore");
    if (openRestore) {
      openRestore.addEventListener("click", function () {
        showBox(actionError, "");
        postJSON("/api/multica/connection/restore/confirm", {}).then(function (confirmRes) {
          if (!confirmRes.ok) {
            showBox(actionError, confirmRes.data.error || "无法确认恢复。");
            return;
          }
          var token = confirmRes.data.confirm_token;
          return openConfirm({
            title: "确认恢复外部配置",
            lines: [confirmRes.data.message || "恢复后 Multica 回到继承模式，旧入口重新可用；Web 保存的连接记录将被移除。"],
            warning: "此操作需要再次确认。"
          }).then(function (choice) {
            if (!choice.ok) {
              cancelToken(token);
              return;
            }
            return postJSON("/api/multica/connection/restore", { confirm_token: token }).then(function (done) {
              if (!done.ok) {
                showBox(actionError, done.data.error || "恢复失败。");
                return;
              }
              window.location.reload();
            });
          });
        }).catch(function () {
          showBox(actionError, "无法连接管理服务，请重试。");
        });
      });
    }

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
          }
          window.setTimeout(function () { window.location.reload(); }, 300);
        }).catch(function () {
          showBox(workspaceError, "无法连接管理服务，请重试。");
        });
      });
    }
    var workspaceError = document.getElementById("workspace-error");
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
        postJSON("/api/multica/workspaces/preview", { workspace: value }).then(function (res) {
          if (!res.ok) {
            showBox(workspaceError, res.data.error || "无法预览工作区更改。");
            return;
          }
          var preview = res.data;
          var token = preview.confirm_token;
          return openConfirm({
            title: "确认更改默认工作区",
            lines: ["原工作区：" + (preview.old || "未设置"), "新工作区：" + (preview.new || value), "确认后生效。"],
            warning: preview.changed ? "默认工作区将发生变化。" : ""
          }).then(function (choice) {
            if (!choice.ok) {
              cancelToken(token);
              return;
            }
            return postJSON("/api/multica/workspaces/change", { workspace: value, confirm_token: token }).then(function (done) {
              if (!done.ok) {
                showBox(workspaceError, done.data.error || "工作区更改失败。");
                return;
              }
              window.location.reload();
            });
          });
        }).catch(function () {
          showBox(workspaceError, "无法连接管理服务，请重试。");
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
          }
          window.setTimeout(function () { window.location.reload(); }, 500);
        }).catch(function () {
          showBox(actionError, "无法连接管理服务，请重试。");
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
            var failure = res.data.failure || {};
            showBox(daemonError, (failure.class || "未识别") + "：" + (res.data.error || "daemon 启动失败"));
            return;
          }
          window.location.reload();
        }).catch(function () {
          showBox(daemonError, "无法连接管理服务，请重试。");
        });
      });
    }
    function daemonConfirmedAction(preparePath, actionPath) {
      return function () {
        showBox(daemonError, "");
        postJSON(preparePath, {}).then(function (prep) {
          if (!prep.ok) {
            showBox(daemonError, prep.data.error || "无法准备 daemon 操作确认。");
            return;
          }
          var token = prep.data.confirm_token;
          return openConfirm({
            title: "确认 daemon 操作",
            lines: [prep.data.impact || ""],
            warning: "默认取消；需要一次性确认令牌才能执行。"
          }).then(function (choice) {
            if (!choice.ok) {
              cancelToken(token);
              return;
            }
            return postJSON(actionPath, { confirm_token: token }).then(function (res) {
              if (!res.ok) {
                var failure = res.data.failure || {};
                showBox(daemonError, (failure.class || "未识别") + "：" + (res.data.error || "daemon 操作失败"));
                return;
              }
              window.location.reload();
            });
          });
        }).catch(function () {
          showBox(daemonError, "无法连接管理服务，请重试。");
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
        }).catch(function () {
          showBox(cleanupError, "无法连接管理服务，请重试。");
        });
      });
    }
    var retry3 = document.getElementById("retry-step-3");
    if (retry3) {
      retry3.addEventListener("click", function () {
        showBox(actionError, "");
        postJSON("/api/multica/daemon/start", {}).then(function (res) {
          if (!res.ok) {
            var failure = res.data.failure || {};
            showBox(actionError, (failure.class || "未识别") + "：" + (res.data.error || "daemon 启动失败"));
            return;
          }
          window.location.reload();
        }).catch(function () {
          showBox(actionError, "无法连接管理服务，请重试。");
        });
      });
    }

    // Leaving with unsaved edits uses the same save/discard prompt.
    window.addEventListener("beforeunload", function (event) {
      if (dirty) {
        event.preventDefault();
        event.returnValue = "";
      }
    });
  }

  initLogin();
  initOverview();
  initMultica();
})();
