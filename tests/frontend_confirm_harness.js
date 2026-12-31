#!/usr/bin/env node
/*
 * Deterministic fake-DOM harness for internal/web/static/app.js.
 *
 * Runs with Node (including the runtime image) and with JavaScriptCore's jsc
 * for local diagnostics.  It uses virtual timers and a scripted fetch mock so
 * confirmation-dialog races, bounded requests, expired tokens, and preview
 * ordering can be exercised without a browser or a live server.
 */
(function () {
  "use strict";

  function loadSource() {
    var path = "internal/web/static/app.js";
    if (typeof process !== "undefined" && process.argv && process.argv[2]) {
      path = process.argv[2];
    } else if (typeof scriptArgs !== "undefined" && scriptArgs.length > 0 && scriptArgs[0] !== "--") {
      path = scriptArgs[0];
    } else if (typeof scriptArgs !== "undefined" && scriptArgs.length > 1) {
      path = scriptArgs[1];
    }
    if (typeof require === "function") {
      return require("fs").readFileSync(path, "utf8");
    }
    return readFile(path);
  }

  var APP_SOURCE = loadSource();

  function loadHarnessTemplate() {
    var path = "internal/web/templates/harness.html";
    if (typeof require === "function") {
      return require("fs").readFileSync(path, "utf8");
    }
    return readFile(path);
  }

  function assert(condition, message) {
    if (!condition) {
      throw new Error(message || "assertion failed");
    }
  }

  function assertContains(haystack, needle, message) {
    if (String(haystack).indexOf(needle) === -1) {
      throw new Error((message || "missing text") + ": expected " + JSON.stringify(needle) + " in " + JSON.stringify(String(haystack)));
    }
  }

  function assertNotContains(haystack, needle, message) {
    if (String(haystack).indexOf(needle) !== -1) {
      throw new Error((message || "unexpected text") + ": did not expect " + JSON.stringify(needle) + " in " + JSON.stringify(String(haystack)));
    }
  }

  function FakeElement(env, id, tagName) {
    this.env = env;
    this.id = id || "";
    this.tagName = (tagName || "DIV").toUpperCase();
    this.attributes = {};
    this.listeners = {};
    this.children = [];
    this._textContent = "";
    this._innerHTML = "";
    this.hidden = false;
    this.disabled = false;
    this.checked = false;
    this.value = "";
    this.isConnected = true;
    this._open = false;
  }
  FakeElement.prototype.addEventListener = function (type, fn) {
    if (!this.listeners[type]) {
      this.listeners[type] = [];
    }
    this.listeners[type].push(fn);
  };
  FakeElement.prototype.removeEventListener = function (type, fn) {
    var list = this.listeners[type] || [];
    this.listeners[type] = list.filter(function (item) { return item !== fn; });
  };
  FakeElement.prototype.setAttribute = function (name, value) {
    this.attributes[name] = String(value);
    if (name === "open" && this.id === "confirm-dialog") {
      this._open = true;
    }
  };
  FakeElement.prototype.getAttribute = function (name) {
    if (Object.prototype.hasOwnProperty.call(this.attributes, name)) {
      return this.attributes[name];
    }
    return null;
  };
  FakeElement.prototype.removeAttribute = function (name) {
    delete this.attributes[name];
    if (name === "open" && this.id === "confirm-dialog") {
      this._open = false;
    }
  };
  FakeElement.prototype.hasAttribute = function (name) {
    return Object.prototype.hasOwnProperty.call(this.attributes, name);
  };
  FakeElement.prototype.appendChild = function (child) {
    this.children.push(child);
    child.parentNode = this;
    return child;
  };
  Object.defineProperty(FakeElement.prototype, "lastChild", {
    get: function () {
      return this.children.length ? this.children[this.children.length - 1] : this;
    }
  });
  FakeElement.prototype.dispatchEvent = function (event) {
    event = event || {};
    event.target = event.target || this;
    event.currentTarget = this;
    if (!event.preventDefault) {
      event.preventDefault = function () { event.defaultPrevented = true; };
    }
    var list = (this.listeners[event.type] || []).slice();
    for (var i = 0; i < list.length; i++) {
      list[i].call(this, event);
    }
    return !event.defaultPrevented;
  };
  FakeElement.prototype.click = function () {
    this.dispatchEvent({ type: "click" });
  };
  FakeElement.prototype.focus = function () {
    this.focused = true;
    if (this.env) {
      this.env.focused = this;
      this.env.focusedId = this.id;
      if (this.env.document) {
        this.env.document.activeElement = this;
      }
    }
  };
  Object.defineProperty(FakeElement.prototype, "textContent", {
    get: function () {
      if (this.children.length) {
        return this.children.map(function (child) {
          return child && child.textContent != null ? String(child.textContent) : "";
        }).join("");
      }
      return this._textContent || "";
    },
    set: function (value) {
      this.children = [];
      this._innerHTML = "";
      this._textContent = value == null ? "" : String(value);
    }
  });
  Object.defineProperty(FakeElement.prototype, "innerHTML", {
    get: function () {
      if (this._innerHTML) {
        return this._innerHTML;
      }
      return this.children.map(function (child) {
        if (child && child.innerHTML != null) {
          return String(child.innerHTML);
        }
        return child && child.textContent != null ? String(child.textContent) : "";
      }).join("");
    },
    set: function (value) {
      this.children = [];
      this._textContent = "";
      this._innerHTML = value == null ? "" : String(value);
    }
  });

  function FakeDialog(env, id) {
    FakeElement.call(this, env, id, "DIALOG");
  }
  FakeDialog.prototype = Object.create(FakeElement.prototype);
  FakeDialog.prototype.constructor = FakeDialog;
  Object.defineProperty(FakeDialog.prototype, "open", {
    get: function () { return !!this._open; },
    set: function (value) { this._open = !!value; }
  });
  FakeDialog.prototype.showModal = function () {
    if (this._open) {
      throw new Error("dialog already open");
    }
    if (this.env.failShowModal) {
      throw new Error("synthetic showModal failure");
    }
    this._open = true;
    this.attributes.open = "";
  };
  FakeDialog.prototype.close = function () {
    if (!this._open) {
      return;
    }
    this._open = false;
    delete this.attributes.open;
    if (this.env.dropCloseEvents > 0) {
      this.env.dropCloseEvents--;
      return;
    }
    var self = this;
    this.env.setTimeout(function () {
      self.dispatchEvent({ type: "close" });
    }, 0);
  };
  FakeDialog.prototype.nativeClose = function () {
    if (!this._open) {
      return;
    }
    this._open = false;
    delete this.attributes.open;
    this.dispatchEvent({ type: "close" });
  };
  FakeDialog.prototype.pressEscape = function () {
    var event = { type: "cancel" };
    this.dispatchEvent(event);
    return !!event.defaultPrevented;
  };

  function FakeAbortController() {
    var listeners = [];
    this._abortListeners = listeners;
    this.signal = {
      aborted: false,
      reason: null,
      addEventListener: function (type, fn) {
        if (type === "abort") {
          listeners.push(fn);
        }
      },
      removeEventListener: function (type, fn) {
        if (type === "abort") {
          for (var i = listeners.length - 1; i >= 0; i--) {
            if (listeners[i] === fn) {
              listeners.splice(i, 1);
            }
          }
        }
      }
    };
  }
  FakeAbortController.prototype.abort = function () {
    if (this.signal.aborted) {
      return;
    }
    this.signal.aborted = true;
    this.signal.reason = new Error("aborted");
    var list = this._abortListeners.slice();
    for (var i = 0; i < list.length; i++) {
      list[i].call(this.signal, { type: "abort", target: this.signal });
    }
  };

  function responseFor(status, data) {
    status = status || 200;
    var payload = typeof data === "undefined" ? {} : data;
    return {
      ok: status >= 200 && status < 300,
      status: status,
      redirected: false,
      json: function () { return Promise.resolve(payload); },
      text: function () { return Promise.resolve(JSON.stringify(payload)); }
    };
  }

  function unreadableResponse(status) {
    status = status || 200;
    var fail = function () { return Promise.reject(new Error("synthetic response body read failure")); };
    return {
      ok: status >= 200 && status < 300,
      status: status,
      redirected: false,
      json: fail,
      text: fail
    };
  }

  function createEnv(options) {
    options = options || {};
    var env = {
      now: 0,
      nextTimer: 1,
      timers: {},
      requests: [],
      windowListeners: {},
      reloads: 0,
      assigns: [],
      historyCalls: [],
      failShowModal: false,
      dropCloseEvents: 0,
      elements: {},
      focused: null,
      focusedId: "",
      handle: null
    };

    env.setTimeout = function (fn, ms) {
      var id = env.nextTimer++;
      env.timers[id] = { at: env.now + Math.max(0, ms || 0), fn: fn, order: id };
      return id;
    };
    env.clearTimeout = function (id) {
      delete env.timers[id];
    };
    env.flush = async function (rounds) {
      var count = rounds || 40;
      for (var i = 0; i < count; i++) {
        await Promise.resolve();
      }
    };
    env.advance = async function (ms) {
      var target = env.now + Math.max(0, ms || 0);
      await env.flush();
      var guard = 0;
      while (guard++ < 10000) {
        var nextId = null;
        var next = null;
        Object.keys(env.timers).forEach(function (key) {
          var timer = env.timers[key];
          if (timer.at <= target) {
            if (!next || timer.at < next.at || (timer.at === next.at && timer.order < next.order)) {
              next = timer;
              nextId = key;
            }
          }
        });
        if (!next) {
          break;
        }
        env.now = next.at;
        delete env.timers[nextId];
        next.fn();
        await env.flush();
      }
      env.now = target;
      await env.flush();
    };

    env.el = function (id, tagName) {
      if (!env.elements[id]) {
        var el = new FakeElement(env, id, tagName);
        env.elements[id] = el;
      }
      return env.elements[id];
    };

    env.attachTo = function (parentId, ids) {
      var parent = env.el(parentId);
      ids.forEach(function (id) {
        env.el(id).parentNode = parent;
      });
      return parent;
    };

    env.window = {};
    env.window.Date = { now: function () { return env.now; } };
    env.window.setTimeout = env.setTimeout;
    env.window.clearTimeout = env.clearTimeout;
    env.window.setInterval = function (fn, ms) { return env.setTimeout(fn, ms); };
    env.window.clearInterval = function (id) { env.clearTimeout(id); };
    env.window.addEventListener = function (type, fn) {
      if (!env.windowListeners[type]) {
        env.windowListeners[type] = [];
      }
      env.windowListeners[type].push(fn);
    };
    env.window.dispatchEvent = function (event) {
      event = event || {};
      var list = (env.windowListeners[event.type] || []).slice();
      for (var i = 0; i < list.length; i++) {
        list[i].call(env.window, event);
      }
    };
    env.window.location = {
      assign: function (url) { env.assigns.push(url); },
      reload: function () { env.reloads++; }
    };
    env.window.history = {
      replaceState: function (_state, _title, url) { env.historyCalls.push(url); }
    };
    env.window.AbortController = FakeAbortController;
    env.window.URLSearchParams = undefined;
    env.window.encodeURIComponent = encodeURIComponent;

    var csrfMeta = new FakeElement(env, "csrf-meta", "META");
    csrfMeta.setAttribute("name", "csrf-token");
    csrfMeta.setAttribute("content", "csrf-test-value");

    var bodyEl = new FakeElement(env, "body", "BODY");
    env.document = {
      readyState: "complete",
      body: bodyEl,
      documentElement: new FakeElement(env, "html", "HTML"),
      activeElement: bodyEl,
      addEventListener: function () {},
      removeEventListener: function () {},
      getElementById: function (id) { return env.elements[id] || null; },
      querySelector: function (selector) {
        if (selector === 'meta[name="csrf-token"]') {
          return csrfMeta;
        }
        if (selector === ".shell") {
          return env.el("shell", "DIV");
        }
        return null;
      },
      createElement: function (tag) {
        return new FakeElement(env, "", tag);
      }
    };

    env.el("shell", "DIV");
    env.el("multica-page", "MAIN");
    env.el("connection-form", "FORM");
    var target = env.el("multica-target", "INPUT");
    target.value = "https://example.test";
    env.el("multica-pat", "INPUT");
    env.el("connection-preview");
    env.el("connection-error");
    env.el("open-multica-edit", "BUTTON");
    env.el("multica-edit-drawer", "ASIDE").hidden = true;
    env.el("multica-edit-scrim").hidden = true;
    env.el("multica-edit-close", "BUTTON");
    env.el("connection-discard", "BUTTON");
    env.el("connection-save", "BUTTON");
    env.el("open-login", "BUTTON");
    env.el("open-login-primary", "BUTTON");
    env.el("login-progress").hidden = true;
    env.el("action-error");
    env.el("action-status");
    env.el("step-list", "OL");
    env.el("login-empty");
    env.el("login-retry-actions").hidden = true;
    env.el("retry-login", "BUTTON").hidden = true;
    env.el("retry-workspace", "BUTTON").hidden = true;
    env.el("retry-daemon", "BUTTON").hidden = true;
    env.el("login-edit-connection", "BUTTON").hidden = true;
    env.el("open-more", "BUTTON");
    env.el("more-menu", "DIV").hidden = true;
    env.el("restart-effective", "BUTTON");
    env.el("inherited-restore", "BUTTON");
    env.el("inherited-edit", "BUTTON");
    env.el("workspace-error");
    env.el("workspace-select", "SELECT");
    env.el("workspace-query", "BUTTON");
    env.el("workspace-change", "BUTTON");
    env.el("workspace-overview-empty");
    env.el("overview-workspaces", "DIV");
    env.el("daemon-error");
    env.el("device-name-view", "SPAN");
    env.el("device-name-edit", "BUTTON");
    var deviceNameForm = env.el("device-name-form", "FORM");
    deviceNameForm.hidden = true;
    deviceNameForm.setAttribute("data-current", "dev-test");
    env.el("device-name-input", "INPUT").value = "dev-test";
    env.el("device-name-save", "BUTTON");
    env.el("device-name-cancel", "BUTTON");
    env.el("device-name-error").hidden = true;
    env.el("daemon-start", "BUTTON");
    env.el("daemon-stop", "BUTTON");
    env.el("daemon-restart", "BUTTON");
    env.el("cleanup-retry", "BUTTON");
    env.el("cleanup-error");
    env.el("open-clear", "BUTTON");
    env.el("open-restore", "BUTTON");
    env.el("confirm-title");
    env.el("confirm-body");
    env.el("confirm-warning");
    var checkWrap = env.el("confirm-check-wrap");
    checkWrap.appendChild({ textContent: " 我确认" });
    env.el("confirm-check", "INPUT");
    env.el("confirm-ok", "BUTTON");
    env.el("confirm-cancel", "BUTTON");
    env.dialog = new FakeDialog(env, "confirm-dialog");
    env.elements["confirm-dialog"] = env.dialog;
    env.el("unsaved-continue", "BUTTON");
    env.el("unsaved-discard", "BUTTON");
    env.unsavedDialog = new FakeDialog(env, "unsaved-dialog");
    env.elements["unsaved-dialog"] = env.unsavedDialog;
    if (options.magpie) {
      env.el("magpie-page", "MAIN");
      env.el("magpie-status-body");
      env.el("magpie-connection-form", "FORM");
      var magpieTarget = env.el("magpie-target", "INPUT");
      magpieTarget.value = "https://old.example";
      env.el("magpie-key", "INPUT");
      env.el("magpie-normalized-target", "CODE").textContent = "https://old.example";
      env.el("magpie-preview").hidden = true;
      env.el("magpie-connection-error").hidden = true;
      env.el("magpie-action-error").hidden = true;
      env.el("magpie-save", "BUTTON");
      env.el("magpie-clear", "BUTTON");
      env.el("magpie-restore", "BUTTON");
      env.el("magpie-query-button", "BUTTON").textContent = "刷新";
      env.el("magpie-key-state", "B").textContent = "未配置";
      env.el("magpie-key-source", "SPAN").hidden = true;
      env.el("magpie-key-source-badge", "SPAN").textContent = "未配置";
      env.el("magpie-query-result");
      env.el("magpie-models-result");
      env.el("magpie-model-search", "INPUT");
      env.el("magpie-model-search-empty").hidden = true;
      env.el("magpie-mcp-body").setAttribute("data-mcp-configured", "true");
      env.el("magpie-mcp-directory").innerHTML = "<p>尚未查询 MCP 服务。</p>";
      env.el("magpie-mcp-hub");
      env.el("magpie-mcp-query-time", "SPAN").hidden = true;
      env.el("magpie-mcp-footnote").hidden = true;
      env.el("magpie-title-line", "P").innerHTML = '<i class="led ok"></i>已接管';
      env.el("magpie-status-title-src", "DIV").hidden = true;
      env.el("magpie-status-title-src").innerHTML = '<i class="led ok"></i>已接管';
      var gatewayVersion = env.el("magpie-gateway-version", "B");
      gatewayVersion.textContent = "尚未查询";
      env.el("open-magpie-edit", "BUTTON");
      env.el("magpie-edit-drawer", "ASIDE").hidden = true;
      env.el("magpie-edit-scrim").hidden = true;
      env.el("magpie-edit-close", "BUTTON");
      env.el("magpie-edit-cancel", "BUTTON");
      env.el("magpie-confirm-body");
      env.el("magpie-confirm-cancel", "BUTTON");
      env.el("magpie-confirm-ok", "BUTTON");
      env.magpieDialog = new FakeDialog(env, "magpie-confirm-dialog");
      env.elements["magpie-confirm-dialog"] = env.magpieDialog;
    }
    if (options.webVersion) {
      env.el("web-version-line", "SPAN").textContent = "v1.0.8";
      var webUpgradeBtn = env.el("web-upgrade-btn", "BUTTON");
      webUpgradeBtn.hidden = true;
      webUpgradeBtn.setAttribute("data-native-mode", "1");
      env.el("web-check-btn", "BUTTON");
      env.el("web-check-status", "SPAN").hidden = true;
    }
    if (options.sync) {
      var syncOptions = options.sync === true ? {} : options.sync;
      var syncPage = env.el("sync-page", "MAIN");
      syncPage.setAttribute("data-entry-kind", syncOptions.entryKind || "form");
      syncPage.setAttribute("data-scope-confirmed", syncOptions.scopeConfirmed ? "true" : "false");
      syncPage.setAttribute("data-pending-sync", syncOptions.pendingSync ? "true" : "false");
      syncPage.setAttribute("data-query-ready", syncOptions.queryReady === false ? "false" : "true");
      syncPage.setAttribute("data-models-ready", syncOptions.modelsReady === false ? "false" : "true");
      syncPage.setAttribute("data-key-configured", syncOptions.keyConfigured === false ? "false" : "true");
      syncPage.setAttribute("data-key-read-only", syncOptions.keyReadOnly ? "true" : "false");
      syncPage.setAttribute("data-target", syncOptions.target || "https://magpie.example");
      syncPage.setAttribute("data-mode", syncOptions.mode || "inherited");
      syncPage.setAttribute("data-dsh-profiles-available", syncOptions.dshProfilesAvailable === false ? "false" : "true");
      syncPage.setAttribute("data-operation-id", syncOptions.operationId || "");
      syncPage.setAttribute("data-operation-running", syncOptions.operationRunning ? "true" : "false");
      var ssrReconcile = syncOptions.reconcile || null;
      var ssrClaude = syncOptions.claudeMCP || null;
      syncPage.setAttribute("data-reconcile-status", ssrReconcile ? (ssrReconcile.status || "") : "");
      syncPage.setAttribute("data-reconcile-action", ssrReconcile ? (ssrReconcile.action || "") : "");
      syncPage.setAttribute("data-reconcile-running", ssrReconcile && (ssrReconcile.running || ssrReconcile.status === "running") ? "true" : "false");
      syncPage.setAttribute("data-claude-mcp-lost", ssrClaude && ssrClaude.lost ? "true" : "false");
      env.el("sync-title-line", "P").textContent = "尚未同步";
      env.el("sync-step-tab-scope", "LI").className = "on";
      env.el("sync-step-tab-preview", "LI");
      env.el("sync-step-tab-confirm", "LI");
      env.el("sync-step-tab-result", "LI");
      env.el("sync-step-scope", "SECTION");
      env.el("sync-step-preview", "SECTION").hidden = true;
      env.el("sync-step-result", "SECTION").hidden = true;
      env.el("sync-source-badge").textContent = "环境变量";
      env.el("sync-source-target", "CODE").textContent = syncOptions.target || "https://magpie.example";
      env.el("sync-source-key").textContent = syncOptions.queryReady === false ? "尚未查询" : "可调用 · 12-23 08:00 查询";
      env.el("sync-source-models").textContent = syncOptions.modelsReady === false ? "尚未刷新" : "1 个模型 · 12-23 08:00 更新";
      env.el("sync-source-error").hidden = true;
      env.el("sync-source-retry", "BUTTON").hidden = true;
      env.el("sync-source-auto-hint", "SPAN").hidden = true;
      syncPage.setAttribute("data-auto-refresh", syncOptions.autoRefresh ? "true" : "false");
      var reconcileBlock = env.el("sync-reconcile", "DIV");
      env.el("sync-reconcile-label", "SPAN").textContent = "重启自动核对";
      reconcileBlock.setAttribute("data-sync-reconcile", "");
      reconcileBlock.setAttribute("data-reconcile-status", ssrReconcile ? (ssrReconcile.status || "") : "");
      reconcileBlock.setAttribute("data-reconcile-action", ssrReconcile ? (ssrReconcile.action || "") : "");
      reconcileBlock.setAttribute("data-reconcile-running", ssrReconcile && (ssrReconcile.running || ssrReconcile.status === "running") ? "true" : "false");
      env.el("sync-reconcile-summary", "SPAN").textContent = ssrReconcile ? (ssrReconcile.summary || "") : "";
      var reconcileNext = env.el("sync-reconcile-next", "SPAN");
      reconcileNext.textContent = ssrReconcile ? (ssrReconcile.next_step || "") : "";
      reconcileNext.hidden = !(ssrReconcile && ssrReconcile.next_step);
      var reconcileError = env.el("sync-reconcile-error", "SPAN");
      reconcileError.textContent = "";
      reconcileError.hidden = true;
      var reconcileWarnings = env.el("sync-reconcile-warnings", "DIV");
      if (ssrReconcile && ssrReconcile.warnings && ssrReconcile.warnings.length) {
        ssrReconcile.warnings.forEach(function (warning) {
          var item = env.document.createElement("p");
          item.textContent = warning;
          reconcileWarnings.appendChild(item);
        });
      }
      var reconcileRetry = env.el("sync-reconcile-retry", "BUTTON");
      reconcileRetry.hidden = !(ssrReconcile && ssrReconcile.action === "retry");
      reconcileRetry.disabled = !ssrReconcile || ssrReconcile.action !== "retry" || !!(ssrReconcile.running || ssrReconcile.status === "running");
      reconcileRetry.textContent = ssrReconcile && (ssrReconcile.running || ssrReconcile.status === "running") ? "核对中…" : "重试核对";
      var reconcilePreview = env.el("sync-reconcile-preview", "BUTTON");
      reconcilePreview.hidden = !(ssrReconcile && ssrReconcile.action === "preview");
      reconcilePreview.disabled = !ssrReconcile || ssrReconcile.action !== "preview";
      reconcilePreview.textContent = "去预览";
      var claudeWarningTop = env.el("sync-claude-warning-top", "DIV");
      claudeWarningTop.hidden = !(ssrClaude && ssrClaude.lost);
      env.el("sync-claude-warning-message-top", "SPAN").textContent = ssrClaude && ssrClaude.lost ? (ssrClaude.message || "") : "";
      env.el("sync-claude-warning-next-top", "SPAN").textContent = ssrClaude && ssrClaude.lost ? (ssrClaude.next_step || "") : "";
      env.el("sync-claude-preview-top", "BUTTON");
      var claudeWarning = env.el("sync-claude-warning", "DIV");
      claudeWarning.hidden = !(ssrClaude && ssrClaude.lost);
      env.el("sync-claude-warning-message", "SPAN").textContent = ssrClaude && ssrClaude.lost ? (ssrClaude.message || "") : "";
      env.el("sync-claude-warning-next", "SPAN").textContent = ssrClaude && ssrClaude.lost ? (ssrClaude.next_step || "") : "";
      env.el("sync-claude-preview", "BUTTON");
      var syncTargets = {
        dsh: env.el("sync-target-dsh", "INPUT"),
        codex: env.el("sync-target-codex", "INPUT"),
        claude: env.el("sync-target-claude", "INPUT")
      };
      Object.keys(syncTargets).forEach(function (tool) {
        syncTargets[tool].value = tool;
        syncTargets[tool].checked = false;
        syncTargets[tool].disabled = false;
      });
      if (syncOptions.dshProfilesAvailable === false) {
        syncTargets.dsh.disabled = true;
      }
      var syncContents = {
        models: env.el("sync-content-models", "INPUT"),
        mcp: env.el("sync-content-mcp", "INPUT")
      };
      Object.keys(syncContents).forEach(function (content) {
        syncContents[content].value = content;
        syncContents[content].checked = false;
      });
      env.el("sync-default-row", "DIV").hidden = false;
      env.el("sync-change-default", "INPUT").checked = false;
      var syncDefaultSelect = env.el("sync-default-model", "SELECT");
      syncDefaultSelect.value = "";
      syncDefaultSelect.disabled = true;
      env.el("sync-scope-note", "P").hidden = true;
      env.el("sync-scope-bar");
      env.el("sync-scope-reason");
      env.el("sync-preview-button", "BUTTON").disabled = true;
      env.el("sync-preview-summary");
      env.el("sync-preview-error", "P").hidden = true;
      env.el("sync-preview-notice", "DIV").hidden = true;
      env.el("sync-preview-cards", "DIV");
      env.el("sync-preview-bar-text");
      env.el("sync-back-scope", "BUTTON");
      env.el("sync-check-scope", "BUTTON").hidden = true;
      env.el("sync-result-error", "P").hidden = true;
      env.el("sync-result-restore-failed", "DIV").hidden = true;
      env.el("sync-result-table-wrap", "DIV");
      env.el("sync-result-table", "TABLE");
      env.el("sync-result-body", "TBODY");
      env.el("sync-result-empty", "P");
      env.el("sync-result-bar");
      env.el("sync-result-bar-text");
      env.el("sync-result-overview", "A");
      env.el("sync-result-retry", "BUTTON").hidden = true;
      env.el("sync-result-refresh", "BUTTON").hidden = true;
      env.el("sync-result-scope", "BUTTON");
      env.syncDialog = new FakeDialog(env, "sync-confirm-dialog");
      env.elements["sync-confirm-dialog"] = env.syncDialog;
      env.el("sync-confirm-form", "FORM");
      env.el("sync-confirm-title", "H3").textContent = "确认写入工具配置？";
      env.el("sync-confirm-static", "DIV");
      env.el("sync-confirm-range", "P");
      env.el("sync-confirm-files", "P");
      env.el("sync-confirm-blocked", "P").hidden = true;
      env.el("sync-confirm-impact", "P");
      env.el("sync-confirm-error", "P").hidden = true;
      env.el("sync-confirm-writing", "DIV").hidden = true;
      env.el("sync-write-steps", "DIV");
      env.el("sync-write-notice", "P").hidden = true;
      env.el("sync-confirm-back", "BUTTON");
      env.el("sync-confirm-submit", "BUTTON");
      env.attachTo("sync-confirm-dialog", [
        "sync-confirm-form", "sync-confirm-title", "sync-confirm-static", "sync-confirm-range",
        "sync-confirm-files", "sync-confirm-blocked",
        "sync-confirm-impact", "sync-confirm-error", "sync-confirm-writing", "sync-write-steps",
        "sync-write-notice", "sync-confirm-back", "sync-confirm-submit"
      ]);
      env.el("sync-confirm-dialog").hidden = false;
    }

    env.respond = options.respond || function () {
      return { status: 404, data: { error: "unexpected request" } };
    };
    env.fetch = function (path, init) {
      init = init || {};
      var entry = {
        path: path,
        method: init.method || "GET",
        headers: init.headers || {},
        body: {},
        signal: init.signal || null,
        index: env.requests.length
      };
      if (init.body) {
        try {
          entry.body = JSON.parse(init.body);
        } catch (e) {
          entry.body = { _raw: init.body };
        }
      }
      env.requests.push(entry);
      var deferred = null;
      function makeDeferred() {
        if (!deferred) {
          deferred = new Promise(function (resolve, reject) {
            entry.resolve = function (status, data) { resolve(responseFor(status, data)); };
            entry.reject = function (err) { reject(err || new Error("synthetic network failure")); };
          });
          if (entry.signal && entry.signal.addEventListener) {
            entry.signal.addEventListener("abort", function () {
              if (entry.reject) {
                entry.reject(new Error("aborted"));
              }
            });
          }
        }
        return deferred;
      }
      var result;
      try {
        result = env.respond(entry);
      } catch (e) {
        return Promise.reject(e);
      }
      if (result && result.defer) {
        return makeDeferred();
      }
      if (result && result.hang) {
        return makeDeferred();
      }
      if (result && result.reject) {
        return Promise.reject(result.reject);
      }
      if (result && result.promise) {
        return result.promise;
      }
      if (!result) {
        result = { status: 200, data: {} };
      }
      if (result.bodyReadError) {
        return Promise.resolve(unreadableResponse(result.status));
      }
      return Promise.resolve(responseFor(result.status, result.data));
    };

    env.load = function () {
      globalThis.window = env.window;
      globalThis.document = env.document;
      globalThis.fetch = env.fetch;
      new Function(APP_SOURCE)();
    };

    env.requestsTo = function (path) {
      return env.requests.filter(function (req) { return req.path === path; });
    };

    return env;
  }

  function loginConfirmResponse(token, extra) {
    var preview = {
      target: "https://example.test",
      profile: "main",
      credential_source: "Web 保存的 PAT",
      impact: "仅测试",
      daemon_running: false
    };
    if (extra) {
      Object.keys(extra).forEach(function (key) { preview[key] = extra[key]; });
    }
    return {
      status: 200,
      data: { confirm_token: token, preview: preview }
    };
  }

  function baseResponder(env, tokens) {
    var nextToken = 0;
    return function (req) {
      if (req.path === "/api/multica/login/confirm" && req.method === "POST") {
        nextToken++;
        return loginConfirmResponse((tokens || "tok") + nextToken);
      }
      if (req.path === "/api/multica/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { status: "cancelled", cancelled: true, expired: false } };
      }
      if (req.path === "/api/multica/login" && req.method === "POST") {
        return { status: 202, data: { operation_id: "op-1", operation: { steps: [] } } };
      }
      if (req.path.indexOf("/api/multica/operations/") === 0) {
        return { defer: true };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };
  }

  async function openLoginRound(env) {
    env.el("open-login").click();
    await env.flush();
  }

  var scenarios = [];

  function scenario(name, fn) {
    scenarios.push({ name: name, fn: fn });
  }

  // ---- Existing four sequences and batch-6 confirmation scenarios ----

  scenario("slow preview double click starts one flow", async function () {
    var env = createEnv();
    var pending = [];
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        pending.push(req);
        return { defer: true };
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login") {
        return { status: 202, data: { operation_id: "op-1", operation: { steps: [] } } };
      }
      if (req.path.indexOf("/api/multica/operations/") === 0) {
        return { defer: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-login").click();
    env.el("open-login").click();
    env.el("open-login").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/login/confirm").length === 1, "double click issued multiple preview requests");
    assert(!env.dialog.open, "dialog opened before preview");
    pending[0].resolve(200, loginConfirmResponse("slow-token").data);
    await env.flush();
    assert(env.dialog.open, "dialog did not open after slow preview");
    env.el("confirm-cancel").click();
    await env.flush();
  });

  scenario("late old close does not cancel a new round", async function () {
    var env = createEnv();
    env.respond = baseResponder(env, "late");
    env.load();
    await openLoginRound(env);
    assert(env.dialog.open, "first dialog not open");
    env.el("confirm-cancel").click();
    await env.flush();
    assert(!env.dialog.open, "first dialog did not close");
    assert(env.requestsTo("/api/multica/login/confirm").length === 1, "first cancel did not finish round");
    // The old round's close event is still queued (timer 0). Open a new round
    // before it arrives, then deliver the stale close event.
    await openLoginRound(env);
    assert(env.dialog.open, "new dialog not open");
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "entry not usable after first round");
    await env.advance(0);
    assert(env.dialog.open, "late old close cancelled the new round");
    assert(env.requestsTo("/api/multica/confirm/cancel").length === 1, "late close cancelled the new token");
    env.el("confirm-ok").click();
    await env.flush();
    var logins = env.requestsTo("/api/multica/login");
    assert(logins.length === 1, "new round did not execute after late close");
    assert(logins[0].body.confirm_token === "late2", "new round submitted wrong token");
  });

  scenario("lost old close: new page close and native close both settle", async function () {
    var env = createEnv();
    env.respond = baseResponder(env, "lost");
    env.load();
    // Round 1 closes from the page, but its close event is lost.
    await openLoginRound(env);
    env.dropCloseEvents = 1;
    env.el("confirm-cancel").click();
    await env.flush();
    assert(!env.dialog.open, "round1 dialog did not close");
    // Round 2 closes from the page; busy must release and the entry be usable.
    await openLoginRound(env);
    assert(env.dialog.open, "round2 dialog not open");
    env.el("confirm-cancel").click();
    await env.flush();
    assert(!env.dialog.open, "round2 page close did not close dialog");
    assert(env.requestsTo("/api/multica/confirm/cancel").length === 2, "round2 page close did not cancel token");
    // Round 3 closes natively (close event only, no cancel event).  The new
    // round still settles and its token is cancelled like a page cancel.
    await openLoginRound(env);
    assert(env.dialog.open, "round3 dialog not open");
    env.dialog.nativeClose();
    await env.flush();
    assert(!env.dialog.open, "round3 native close left dialog open");
    assert(env.requestsTo("/api/multica/confirm/cancel").length === 3, "round3 native close did not cancel token");
    var before = env.requestsTo("/api/multica/login/confirm").length;
    await openLoginRound(env);
    assert(env.requestsTo("/api/multica/login/confirm").length === before + 1, "entry stayed busy after native close");
    assert(env.dialog.open, "new round after native close did not open");
    env.el("confirm-cancel").click();
    await env.flush();
  });

  scenario("pagehide settles active round and BFCache return restores entry", async function () {
    var env = createEnv();
    var pendingPreview = [];
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        if (pendingPreview.length === 0) {
          pendingPreview.push(req);
          return { defer: true };
        }
        return loginConfirmResponse("bfcache-token-" + env.requestsTo("/api/multica/login/confirm").length);
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    // Page hidden while a preview request is in flight: flow must be released.
    env.el("open-login").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/login/confirm").length === 1, "preview request missing");
    env.window.dispatchEvent({ type: "pagehide" });
    env.window.dispatchEvent({ type: "pageshow" });
    pendingPreview[0].resolve(200, loginConfirmResponse("stale-preview").data);
    await env.flush();
    assert(!env.dialog.open, "stale preview opened a dialog after pagehide");
    // Entry is usable after BFCache return.
    await openLoginRound(env);
    assert(env.dialog.open, "entry not usable after pagehide with pending preview");
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "second preview request missing");
    // Page hidden while a dialog is active: round must settle and release busy.
    var cancelsBefore = env.requestsTo("/api/multica/confirm/cancel").length;
    env.window.dispatchEvent({ type: "pagehide" });
    await env.flush();
    assert(!env.dialog.open, "pagehide left dialog open");
    env.window.dispatchEvent({ type: "pageshow" });
    await env.flush();
    assert(env.requestsTo("/api/multica/confirm/cancel").length === cancelsBefore, "pagehide round sent a late cancel request");
    await openLoginRound(env);
    assert(env.dialog.open, "entry not usable after BFCache return");
    assert(env.requestsTo("/api/multica/login/confirm").length === 3, "third preview request missing");
    env.el("confirm-cancel").click();
    await env.flush();
  });

  scenario("preview timeout releases busy", async function () {
    var env = createEnv();
    var first = true;
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        if (first) {
          first = false;
          return { hang: true };
        }
        return loginConfirmResponse("after-timeout");
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-login").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/login/confirm").length === 1, "hanging preview not started");
    // Before the bound, another click must still be busy.
    env.el("open-login").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/login/confirm").length === 1, "flow not busy while preview pending");
    await env.advance(10000);
    assertContains(env.el("action-error").textContent, "无法连接管理服务", "preview timeout error missing");
    assert(env.el("action-error").hidden === false, "preview timeout error hidden");
    await openLoginRound(env);
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "busy not released after preview timeout");
    assert(env.dialog.open, "dialog did not open after preview timeout");
    env.el("confirm-cancel").click();
    await env.flush();
  });

  scenario("cancel timeout releases busy", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("cancel-hang-" + env.requestsTo("/api/multica/login/confirm").length);
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { hang: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-cancel").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/confirm/cancel").length === 1, "cancel request missing");
    env.el("open-login").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/login/confirm").length === 1, "entry not busy while cancel pending");
    await env.advance(10000);
    assertContains(env.el("action-error").textContent, "注销失败", "cancel timeout failure message missing");
    await openLoginRound(env);
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "busy not released after cancel timeout");
    assert(env.dialog.open, "dialog did not open after cancel timeout");
  });

  scenario("cancel failure is reported and releases busy", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("cancel-fail-" + env.requestsTo("/api/multica/login/confirm").length);
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "failed", cancelled: false, expired: false } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-cancel").click();
    await env.flush();
    assertContains(env.el("action-error").textContent, "注销失败", "cancel failure not shown");
    assertNotContains(env.el("action-error").textContent, "已失效", "cancel failure mislabeled expired");
    await openLoginRound(env);
    assert(env.dialog.open, "busy not released after cancel failure");
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "entry not usable after cancel failure");
  });

  scenario("expired token cancel and Esc are not failures", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("expired-" + env.requestsTo("/api/multica/login/confirm").length);
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "expired", cancelled: false, expired: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-cancel").click();
    await env.flush();
    assertContains(env.el("action-error").textContent, "已失效", "expired cancel message missing");
    assertNotContains(env.el("action-error").textContent, "注销失败", "expired cancel labeled failure");
    // Esc goes through the same cancel path and gets the same non-failure text.
    env.el("action-error").textContent = "";
    await openLoginRound(env);
    env.dialog.pressEscape();
    await env.flush();
    assertContains(env.el("action-error").textContent, "已失效", "expired Esc message missing");
    assertNotContains(env.el("action-error").textContent, "注销失败", "expired Esc labeled failure");
    await openLoginRound(env);
    assert(env.dialog.open, "busy not released after expired cancel/Esc");
  });

  scenario("display failure cancels token and releases busy", async function () {
    var env = createEnv();
    var cancelTokenSeen = "";
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("display-fail");
      }
      if (req.path === "/api/multica/confirm/cancel") {
        cancelTokenSeen = req.body.confirm_token || "";
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.failShowModal = true;
    await openLoginRound(env);
    assert(cancelTokenSeen === "display-fail", "display failure did not cancel the issued token");
    assertContains(env.el("action-error").textContent, "无法显示确认框", "display failure message missing");
    assert(!env.dialog.open, "dialog open after display failure");
    env.failShowModal = false;
    await openLoginRound(env);
    assert(env.dialog.open, "busy not released after display failure");
    env.el("confirm-cancel").click();
    await env.flush();
  });

  scenario("display failure plus cancel failure reports both", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("display-fail-cancel-fail");
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "failed", cancelled: false, expired: false } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.failShowModal = true;
    await openLoginRound(env);
    assertContains(env.el("action-error").textContent, "确认框未显示", "display-failure cancel-failure combined message missing");
    assertContains(env.el("action-error").textContent, "注销失败", "display-failure cancel-failure lost failure word");
    env.failShowModal = false;
    await openLoginRound(env);
    assert(env.dialog.open, "busy not released after display+cancel failure");
  });

  scenario("execution timeout reports unknown result without retry prompt", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("exec-timeout-" + env.requestsTo("/api/multica/login/confirm").length);
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login") {
        return { hang: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/login").length === 1, "execution request missing");
    await env.advance(10000);
    var error = env.el("action-error").textContent;
    assertContains(error, "结果未知", "execution timeout did not report unknown result");
    assertNotContains(error, "重试", "execution timeout induced a retry");
    assert(env.requestsTo("/api/multica/login").length === 1, "execution timeout retried automatically");
    await openLoginRound(env);
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "busy not released after execution timeout");
    assert(env.dialog.open, "entry not usable after execution timeout");
  });

  scenario("login success response body read failure reports unknown result", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("body-login-" + env.requestsTo("/api/multica/login/confirm").length);
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login") {
        return { status: 202, bodyReadError: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/login").length === 1, "login execution request missing");
    var error = env.el("action-error").textContent;
    assertContains(error, "结果未知", "login body read failure did not report unknown result");
    assertNotContains(error, "重试", "login body read failure induced a retry prompt");
    assert(env.requestsTo("/api/multica/login").length === 1, "login body read failure retried automatically");
    for (var i = 0; i < env.historyCalls.length; i++) {
      assertNotContains(env.historyCalls[i], "undefined", "login body read failure wrote undefined URL");
      assertNotContains(env.historyCalls[i], "op=", "login body read failure wrote an operation URL");
    }
    assert(env.requests.filter(function (req) { return req.path.indexOf("/api/multica/operations/") === 0; }).length === 0,
      "login body read failure started operation polling");
    await openLoginRound(env);
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "busy not released after login body read failure");
    assert(env.dialog.open, "login entry not usable after body read failure");
  });

  scenario("clear success response body read failure reports unknown result", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/connection/clear/confirm") {
        return {
          status: 200,
          data: {
            confirm_token: "clear-body-token",
            preview: { profiles: ["main"], profile_login: false, daemon_impact: "", external_copies: "", profile_matches_web: false }
          }
        };
      }
      if (req.path === "/api/multica/connection/clear") {
        return { status: 200, bodyReadError: true };
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-clear").click();
    await env.flush();
    assert(env.dialog.open, "clear dialog not open");
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/connection/clear").length === 1, "clear request missing");
    assertContains(env.el("action-error").textContent, "结果未知", "clear body read failure did not report unknown result");
    assert(env.reloads === 0, "clear body read failure reloaded the page");
    assert(env.requestsTo("/api/multica/connection/clear").length === 1, "clear body read failure retried automatically");
    env.el("open-clear").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/connection/clear/confirm").length === 2, "busy not released after clear body read failure");
    assert(env.dialog.open, "clear entry not usable after body read failure");
  });

  scenario("restore success response body read failure reports unknown result", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/connection/restore/confirm") {
        return { status: 200, data: { confirm_token: "restore-body-token", message: "恢复外部配置" } };
      }
      if (req.path === "/api/multica/connection/restore") {
        return { status: 200, bodyReadError: true };
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-restore").click();
    await env.flush();
    assert(env.dialog.open, "restore confirm dialog not open");
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/connection/restore").length === 1, "restore request missing");
    assertContains(env.el("action-error").textContent, "结果未知", "restore body read failure did not report unknown result");
    assert(env.reloads === 0, "restore body read failure reloaded the page");
    assert(env.requestsTo("/api/multica/connection/restore").length === 1, "restore body read failure retried automatically");
    env.el("open-restore").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/connection/restore/confirm").length === 2, "busy not released after restore body read failure");
    assert(env.dialog.open, "restore entry not usable after body read failure");
  });

  scenario("login success response missing operation_id reports unknown result", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("missing-op-" + env.requestsTo("/api/multica/login/confirm").length);
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login") {
        return { status: 202, data: { operation: { steps: [] } } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assertContains(env.el("action-error").textContent, "结果未知", "missing operation_id did not report unknown result");
    for (var i = 0; i < env.historyCalls.length; i++) {
      assertNotContains(env.historyCalls[i], "undefined", "missing operation_id wrote undefined URL");
      assertNotContains(env.historyCalls[i], "op=", "missing operation_id wrote an operation URL");
    }
    assert(env.requests.filter(function (req) { return req.path.indexOf("/api/multica/operations/") === 0; }).length === 0,
      "missing operation_id started operation polling");
    await openLoginRound(env);
    assert(env.requestsTo("/api/multica/login/confirm").length === 2, "busy not released after missing operation_id");
    assert(env.dialog.open, "login entry not usable after missing operation_id");
  });

  scenario("confirm preparation response missing confirm_token reports unknown result", async function () {
    async function checkMissingToken(path, trigger, errorBoxId) {
      var env = createEnv();
      env.respond = function (req) {
        if (req.path === path) {
          return { status: 200, data: {} };
        }
        if (req.path === "/api/multica/confirm/cancel") {
          return { status: 200, data: { status: "cancelled", cancelled: true } };
        }
        return { status: 404, data: {} };
      };
      env.load();
      trigger(env);
      await env.flush();
      assertContains(env.el(errorBoxId).textContent, "结果未知", path + " missing confirm_token did not report unknown result");
      assert(!env.dialog.open, path + " opened confirmation dialog without token");
      trigger(env);
      await env.flush();
      assert(env.requestsTo(path).length === 2, path + " busy not released after missing confirm_token");
    }
    await checkMissingToken("/api/multica/login/confirm", function (env) { env.el("open-login").click(); }, "action-error");
    await checkMissingToken("/api/multica/connection/clear/confirm", function (env) { env.el("open-clear").click(); }, "action-error");
    await checkMissingToken("/api/multica/connection/restore/confirm", function (env) { env.el("open-restore").click(); }, "action-error");
    await checkMissingToken("/api/multica/workspaces/preview", function (env) {
      env.el("workspace-select").value = "ws-2";
      env.el("workspace-change").click();
    }, "workspace-error");
    await checkMissingToken("/api/multica/daemon/stop/prepare", function (env) { env.el("daemon-stop").click(); }, "daemon-error");
    await checkMissingToken("/api/multica/daemon/restart/prepare", function (env) { env.el("daemon-restart").click(); }, "daemon-error");
  });

  scenario("unreadable operation poll response is not rendered as state", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("poll-body-token");
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login") {
        return { status: 202, data: { operation_id: "op-poll-body", operation: { steps: [] } } };
      }
      if (req.path.indexOf("/api/multica/operations/") === 0) {
        return { status: 200, bodyReadError: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/operations/op-poll-body").length === 1, "operation poll request missing");
    assert(env.historyCalls.length === 1 && env.historyCalls[0] === "/multica?op=op-poll-body",
      "unexpected operation history after unreadable poll: " + JSON.stringify(env.historyCalls));
    assert(env.el("step-list").children.length === 0, "unreadable poll response rendered operation state");
    await env.advance(10000);
    assert(env.reloads === 0, "unreadable poll response reloaded the page as completed");
    for (var i = 0; i < env.historyCalls.length; i++) {
      assertNotContains(env.historyCalls[i], "done=1", "unreadable poll response marked operation done");
    }
  });

  async function checkInvalidOperationPoll(label, opId, invalidPayload) {
    var env = createEnv();
    var pollCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse(label + "-token");
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login") {
        return { status: 202, data: { operation_id: opId, operation: { steps: [] } } };
      }
      if (req.path === "/api/multica/operations/" + opId) {
        pollCount++;
        if (pollCount === 1) {
          return {
            status: 200,
            data: {
              id: opId,
              kind: "login",
              status: "running",
              steps: [{ step: 1, name: "登录并写入 profile", status: "running" }],
              message: "正在执行登录"
            }
          };
        }
        return { status: 200, data: invalidPayload };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/operations/" + opId).length === 1, label + ": initial operation poll missing");
    assert(env.el("step-list").children.length === 1, label + ": initial operation step not rendered");
    assertContains(env.el("step-list").children[0].textContent, "1. 登录并写入 profile：running", label + ": initial step text missing");
    assertContains(env.el("action-status").textContent, "正在执行登录", label + ": initial operation message missing");
    await env.advance(600);
    assert(env.requestsTo("/api/multica/operations/" + opId).length >= 2, label + ": invalid operation response was not retried");
    assert(env.el("step-list").children.length === 1, label + ": invalid operation response rendered or erased displayed steps");
    assertContains(env.el("step-list").children[0].textContent, "1. 登录并写入 profile：running", label + ": displayed step changed after invalid response");
    assertContains(env.el("action-status").textContent, "正在执行登录", label + ": displayed message changed after invalid response");
    assertNotContains(env.el("step-list").children[0].textContent, "不应渲染", label + ": invalid operation steps were rendered");
    assertNotContains(env.el("action-status").textContent, "不应覆盖", label + ": invalid operation message was rendered");
    await env.advance(1300000);
    assert(env.requestsTo("/api/multica/operations/" + opId).length === 1200, label + ": invalid operation response did not stop at the poll retry limit");
    assertContains(env.el("action-error").textContent, "已达到重试上限", label + ": retry limit wording missing");
    assertContains(env.el("action-error").textContent, "已保留当前显示的结果", label + ": retained-result wording missing");
    assert(env.el("step-list").children.length === 1, label + ": retry limit erased displayed steps");
    assertContains(env.el("step-list").children[0].textContent, "1. 登录并写入 profile：running", label + ": retry limit changed displayed step");
    assert(env.historyCalls.length === 1 && env.historyCalls[0] === "/multica?op=" + opId,
      label + ": unexpected operation history after invalid poll: " + JSON.stringify(env.historyCalls));
    for (var i = 0; i < env.historyCalls.length; i++) {
      assertNotContains(env.historyCalls[i], "done=1", label + ": invalid operation response marked operation done");
    }
    assert(env.reloads === 0, label + ": invalid operation response reloaded the page");
  }

  scenario("operation poll 200 empty object is treated as unreadable", async function () {
    await checkInvalidOperationPoll("empty", "op-poll-empty", {});
  });

  scenario("operation poll 200 null is treated as unreadable", async function () {
    await checkInvalidOperationPoll("null", "op-poll-null", null);
  });

  scenario("operation poll unknown status is treated as unreadable", async function () {
    await checkInvalidOperationPoll("unknown", "op-poll-unknown", {
      id: "op-poll-unknown",
      kind: "login",
      status: "queued",
      steps: [{ step: 1, name: "不应渲染的步骤", status: "failed" }],
      message: "不应覆盖"
    });
  });

  scenario("operation poll hung request times out per request and reaches retry limit", async function () {
    var env = createEnv();
    var opId = "op-poll-hung";
    var pollCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm") {
        return loginConfirmResponse("hung-token");
      }
      if (req.path === "/api/multica/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login") {
        return { status: 202, data: { operation_id: opId, operation: { steps: [] } } };
      }
      if (req.path === "/api/multica/operations/" + opId) {
        pollCount++;
        if (pollCount === 1) {
          return {
            status: 200,
            data: {
              id: opId,
              kind: "login",
              status: "running",
              steps: [{ step: 1, name: "登录并写入 profile", status: "running" }],
              message: "正在执行登录"
            }
          };
        }
        return { hang: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/operations/" + opId).length === 1, "initial operation poll missing");
    assert(env.el("step-list").children.length === 1, "initial operation step not rendered");
    assertContains(env.el("action-status").textContent, "正在执行登录", "initial operation message missing");
    await env.advance(600);
    assert(env.requestsTo("/api/multica/operations/" + opId).length === 2, "hung operation poll request missing");
    await env.advance(10000);
    var hung = env.requestsTo("/api/multica/operations/" + opId);
    assert(hung.length === 2, "timed out operation request did not wait for the retry backoff: " + hung.length);
    assert(hung[1].signal && hung[1].signal.aborted, "hung operation request was not aborted by the per-request time budget");
    assert(env.el("step-list").children.length === 1, "request timeout erased displayed operation steps");
    assertContains(env.el("step-list").children[0].textContent, "1. 登录并写入 profile：running", "request timeout changed displayed step");
    assertContains(env.el("action-status").textContent, "正在执行登录", "request timeout changed displayed message");
    await env.advance(13300000);
    var all = env.requestsTo("/api/multica/operations/" + opId);
    assert(all.length === 1200, "hung operation poll did not stop at the retry limit: " + all.length);
    for (var i = 1; i < all.length; i++) {
      assert(all[i].signal && all[i].signal.aborted, "hung operation request " + (i + 1) + " was not aborted by the per-request time budget");
    }
    assertContains(env.el("action-error").textContent, "已达到重试上限", "retry limit wording missing after hung requests");
    assertContains(env.el("action-error").textContent, "已保留当前显示的结果", "retained-result wording missing after hung requests");
    assert(env.el("step-list").children.length === 1, "retry limit erased displayed operation steps");
    assertContains(env.el("step-list").children[0].textContent, "1. 登录并写入 profile：running", "retry limit changed displayed step");
    assertContains(env.el("action-status").textContent, "正在执行登录", "retry limit changed displayed message");
    assert(env.historyCalls.length === 1 && env.historyCalls[0] === "/multica?op=" + opId,
      "unexpected operation history after hung poll: " + JSON.stringify(env.historyCalls));
    for (var j = 0; j < env.historyCalls.length; j++) {
      assertNotContains(env.historyCalls[j], "done=1", "hung poll marked operation done");
    }
    assert(env.reloads === 0, "hung poll reloaded the page");
  });

  scenario("daemon error without classification is shown verbatim", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/daemon/start") {
        return { status: 502, data: { error: "脚本缺少分类的原始错误" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("daemon-start").click();
    await env.flush();
    assert(env.el("daemon-error").textContent === "脚本缺少分类的原始错误",
      "daemon error box altered unclassified error: " + JSON.stringify(env.el("daemon-error").textContent));
    assertNotContains(env.el("daemon-error").textContent, "未识别", "daemon error box still adds unknown prefix");
  });

  scenario("daemon stop execution timeout reports unknown result", async function () {
    var env = createEnv();
    var prepareCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/daemon/stop/prepare") {
        prepareCount++;
        return { status: 200, data: { confirm_token: "daemon-stop-" + prepareCount, impact: "停止 daemon" } };
      }
      if (req.path === "/api/multica/daemon/stop") {
        return { hang: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("daemon-stop").click();
    await env.flush();
    assert(env.dialog.open, "daemon stop dialog not open");
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/daemon/stop").length === 1, "daemon stop request missing");
    await env.advance(10000);
    assertContains(env.el("daemon-error").textContent, "结果未知", "daemon stop timeout did not report unknown result");
    assertNotContains(env.el("daemon-error").textContent, "重试", "daemon stop timeout induced retry");
    env.el("daemon-stop").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/daemon/stop/prepare").length === 2, "busy not released after daemon stop timeout");
  });

  scenario("daemon classified failure still shows class and error", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/daemon/start") {
        return { status: 500, data: { error: "有分类", failure: { class: "FailureServer" } } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("daemon-start").click();
    await env.flush();
    assert(env.el("daemon-error").textContent === "FailureServer：有分类", "classified daemon failure formatting changed");
  });

  // ---- Connection preview scenarios ----

  function previewResponder(env, pending) {
    return function (req) {
      if (req.path === "/api/multica/connection/preview" && req.method === "POST") {
        pending.push(req);
        return { defer: true };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };
  }

  function setTargetAndInput(env, value) {
    var input = env.el("multica-target");
    input.value = value;
    input.dispatchEvent({ type: "input" });
  }

  scenario("preview input change invalidates old text and in-flight response immediately", async function () {
    var env = createEnv();
    var pending = [];
    env.respond = previewResponder(env, pending);
    env.load();
    setTargetAndInput(env, "https://a.example");
    await env.advance(250);
    assert(pending.length === 1 && pending[0].body.target === "https://a.example", "first preview request missing");
    // Change to B: old preview text/state must vanish before debounce fires.
    setTargetAndInput(env, "https://b.example");
    await env.flush();
    assert(env.el("connection-preview").hidden, "old preview text remained visible after input change");
    assert(env.el("connection-preview").textContent === "", "old preview text not cleared immediately");
    pending[0].resolve(200, { normalized_after: "https://a.example/" });
    await env.flush();
    assert(env.el("connection-preview").hidden, "stale A response restored old preview text");
    assert(pending.length === 1, "changing input sent a request before debounce");
    await env.advance(250);
    assert(pending.length === 2 && pending[1].body.target === "https://b.example", "B preview request missing");
    pending[1].resolve(200, { normalized_after: "https://b.example/" });
    await env.flush();
    assert(!env.el("connection-preview").hidden, "B preview not displayed");
    assertContains(env.el("connection-preview").textContent, "https://b.example/", "B preview text wrong");
  });

  scenario("preview A-B-A ignores the first A response even when final value matches", async function () {
    var env = createEnv();
    var pending = [];
    env.respond = previewResponder(env, pending);
    env.load();
    setTargetAndInput(env, "https://a.example");
    await env.advance(250);
    assert(pending.length === 1, "first A request missing");
    var firstA = pending[0];
    setTargetAndInput(env, "https://b.example");
    setTargetAndInput(env, "https://a.example");
    await env.flush();
    assert(env.el("connection-preview").hidden, "preview text not cleared during A-B-A");
    firstA.resolve(200, { normalized_after: "https://a-old-stale.example/" });
    await env.flush();
    assert(env.el("connection-preview").hidden, "stale first A response displayed after returning to A");
    // No B request should have been sent before the debounce because the
    // final value was A again.
    await env.advance(250);
    assert(pending.length === 2 && pending[1].body.target === "https://a.example", "final A request missing or duplicated");
    pending[1].resolve(200, { normalized_after: "https://a-final.example/" });
    await env.flush();
    assertContains(env.el("connection-preview").textContent, "https://a-final.example/", "final A preview missing");
    firstA.resolve(200, { normalized_after: "https://a-old-stale.example/" });
    await env.flush();
    assertContains(env.el("connection-preview").textContent, "https://a-final.example/", "late stale A overwrote final A preview");
    assertNotContains(env.el("connection-preview").textContent, "stale.example", "stale A text leaked");
  });

  scenario("preview clearing invalidates response and empty blur sends nothing", async function () {
    var env = createEnv();
    var pending = [];
    env.respond = previewResponder(env, pending);
    env.load();
    setTargetAndInput(env, "https://a.example");
    await env.advance(250);
    assert(pending.length === 1, "A request missing");
    pending[0].resolve(200, { normalized_after: "https://a.example/" });
    await env.flush();
    assert(!env.el("connection-preview").hidden, "A preview not displayed");
    setTargetAndInput(env, "https://b.example");
    await env.advance(250);
    assert(pending.length === 2, "B request missing");
    var bReq = pending[1];
    // Clearing the field immediately removes B's old text and invalidates its
    // pending response.
    setTargetAndInput(env, "");
    await env.flush();
    assert(env.el("connection-preview").hidden, "clearing input left old preview visible");
    bReq.resolve(200, { normalized_after: "https://b.example/" });
    await env.flush();
    assert(env.el("connection-preview").hidden, "cleared preview was restored by stale response");
    await env.advance(500);
    env.el("multica-target").dispatchEvent({ type: "change" });
    await env.flush();
    assert(pending.length === 2, "empty preview or unchanged blur sent an extra request");
  });

  scenario("preview failure response is shown and unchanged blur does not repeat", async function () {
    var env = createEnv();
    var pending = [];
    env.respond = previewResponder(env, pending);
    env.load();
    setTargetAndInput(env, "https://bad.example");
    await env.advance(250);
    assert(pending.length === 1, "bad preview request missing");
    pending[0].resolve(400, { error: "预览地址无效" });
    await env.flush();
    assert(!env.el("connection-preview").hidden, "preview failure hidden");
    assert(env.el("connection-preview").textContent === "预览地址无效", "preview failure text wrong");
    assert(env.el("connection-preview").getAttribute("class") === "warn", "preview failure did not use warning color");
    // Blur with unchanged content must not re-issue the failed preview.
    env.el("multica-target").dispatchEvent({ type: "change" });
    await env.advance(500);
    assert(pending.length === 1, "unchanged blur re-requested failed preview");
    // A new input immediately clears the old failure and can show a new result.
    setTargetAndInput(env, "https://ok.example");
    await env.flush();
    assert(env.el("connection-preview").hidden, "old failure text remained after input change");
    await env.advance(250);
    assert(pending.length === 2 && pending[1].body.target === "https://ok.example", "recovery preview request missing");
    pending[1].resolve(200, { normalized_after: "https://ok.example/" });
    await env.flush();
    assertContains(env.el("connection-preview").textContent, "https://ok.example/", "recovery preview missing");
  });

  scenario("preview unchanged blur does not duplicate a successful request", async function () {
    var env = createEnv();
    var pending = [];
    env.respond = previewResponder(env, pending);
    env.load();
    // Typing then blurring before the debounce must still send only one request.
    setTargetAndInput(env, "https://a.example");
    env.el("multica-target").dispatchEvent({ type: "change" });
    await env.flush();
    assert(pending.length === 0, "blur bypassed debounce and sent an early request");
    await env.advance(250);
    assert(pending.length === 1, "debounced request missing after blur");
    pending[0].resolve(200, { normalized_after: "https://a.example/" });
    await env.flush();
    assertContains(env.el("connection-preview").textContent, "https://a.example/", "preview not shown after blur");
    env.el("multica-target").dispatchEvent({ type: "change" });
    await env.advance(500);
    assert(pending.length === 1, "unchanged blur duplicated the preview request");
    assertContains(env.el("connection-preview").textContent, "https://a.example/", "unchanged blur disturbed preview text");
  });

  // ---- Magpie page scenarios ----

  function magpieFragmentResponse(queryHtml, modelsHtml, statusHtml) {
    return {
      status: 200,
      data: {
        ok: true,
        failure: null,
        query: null,
        models: null,
        view: { status: { state: "takeover", label: "已接管", mode: "takeover" }, target: "https://magpie.example" },
        status_html: statusHtml || "<p>status</p>",
        query_html: queryHtml || "<p>query</p>",
        models_html: modelsHtml || "<p>models</p>"
      }
    };
  }

  function clickMagpieRetry(env, kind) {
    var page = env.el("magpie-page");
    page.dispatchEvent({
      type: "click",
      target: {
        parentNode: page,
        getAttribute: function (name) {
          return name === "data-magpie-retry" ? kind : null;
        }
      }
    });
  }

  scenario("magpie query and models progress clears its own old result without clobbering the other", async function () {
    var env = createEnv({ magpie: true });
    var pendingQuery = null;
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query") {
        pendingQuery = req;
        return { defer: true };
      }
      if (req.path === "/api/magpie/models/refresh") {
        return magpieFragmentResponse("<p>WRONG_QUERY</p>", "<p>NEW_MODELS</p>", "<p>STATUS_MODELS</p>");
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("magpie-query-result").innerHTML = "<p>OLD_QUERY</p>";
    env.el("magpie-models-result").innerHTML = "<p>OLD_MODELS</p>";
    env.el("magpie-query-button").click();
    env.el("magpie-query-button").click();
    await env.flush();
    assert(env.requestsTo("/api/magpie/key/query").length === 1, "double click started more than one query request");
    assert(env.el("magpie-query-result").innerHTML === "", "query progress did not clear old query result");
    assertContains(env.el("magpie-query-result").textContent, "正在查询密钥", "query progress text missing");
    assert(env.el("magpie-query-button").disabled === true, "query button not disabled while pending");
    clickMagpieRetry(env, "models");
    await env.flush();
    assertContains(env.el("magpie-models-result").innerHTML, "NEW_MODELS", "models result not applied");
    assertNotContains(env.el("magpie-models-result").innerHTML, "WRONG_QUERY", "models response applied query fragment");
    assertContains(env.el("magpie-query-result").textContent, "正在查询密钥", "models response replaced query progress");
    assertContains(env.el("magpie-status-body").innerHTML, "STATUS_MODELS", "status fragment not applied");
    pendingQuery.resolve(200, magpieFragmentResponse("<p>NEW_QUERY</p>", "<p>WRONG_MODELS</p>", "<p>STATUS_QUERY</p>").data);
    await env.flush();
    assertContains(env.el("magpie-query-result").innerHTML, "NEW_QUERY", "query result not applied");
    assertNotContains(env.el("magpie-query-result").innerHTML, "OLD_QUERY", "old query result remained after success");
    assertContains(env.el("magpie-models-result").innerHTML, "NEW_MODELS", "query response clobbered models result");
    assertNotContains(env.el("magpie-models-result").innerHTML, "WRONG_MODELS", "query response applied models fragment");
    assertContains(env.el("magpie-status-body").innerHTML, "STATUS_QUERY", "latest status fragment not applied");
    assert(env.el("magpie-query-button").disabled === false, "query button remained disabled after success");
    assert(env.el("magpie-page").getAttribute("data-target") === "https://magpie.example", "page target attribute not updated from view");
    assert(env.el("magpie-normalized-target").textContent === "https://magpie.example", "normalized target not updated from view");
  });

  scenario("magpie refresh button reloads usage, models, MCP, and key state with failure fallback", async function () {
    var env = createEnv({ magpie: true });
    var pending = {};
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        pending.query = req;
        return { defer: true };
      }
      if (req.path === "/api/magpie/models/refresh" && req.method === "POST") {
        pending.models = req;
        return { defer: true };
      }
      if (req.path === "/api/magpie/mcp/directory" && req.method === "POST") {
        pending.directory = req;
        return { defer: true };
      }
      if (req.path === "/api/magpie/mcp/hub" && req.method === "POST") {
        pending.hub = req;
        return { defer: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("magpie-query-result").innerHTML = "<p>OLD_QUERY</p>";
    env.el("magpie-models-result").innerHTML = "<p>OLD_MODELS</p>";
    env.el("magpie-mcp-directory").innerHTML = "<p>OLD_DIR</p>";
    env.el("magpie-mcp-hub").innerHTML = "<p>OLD_HUB</p>";
    env.el("magpie-query-button").click();
    env.el("magpie-query-button").click();
    await env.flush();
    assert(env.requestsTo("/api/magpie/key/query").length === 1, "double click started more than one key query");
    assert(env.requestsTo("/api/magpie/models/refresh").length === 1, "refresh did not request models");
    assert(env.requestsTo("/api/magpie/mcp/directory").length === 1, "refresh did not request MCP directory");
    assert(env.requestsTo("/api/magpie/mcp/hub").length === 1, "refresh did not request MCP hub");
    assert(env.el("magpie-query-button").disabled === true, "refresh button not disabled while pending");
    assert(env.el("magpie-query-button").textContent === "刷新中…", "refresh button label not pending: " + env.el("magpie-query-button").textContent);
    assertContains(env.el("magpie-query-result").textContent, "正在查询密钥", "query progress text missing");
    assertContains(env.el("magpie-models-result").textContent, "正在刷新模型目录", "models progress text missing");
    assertContains(env.el("magpie-mcp-directory").innerHTML, "正在查询服务目录...", "directory loading text missing");
    assertContains(env.el("magpie-mcp-hub").innerHTML, "正在查询 Hub...", "hub loading text missing");

    pending.query.resolve(200, {
      ok: true,
      failure: null,
      view: {
        status: { state: "takeover", label: "已接管", mode: "takeover" },
        target: "https://magpie.example",
        key_configured: true,
        key_source: "Web 管理"
      },
      status_html: "<p>NEW_STATUS</p>",
      query_html: "<p>NEW_QUERY</p>",
      models_html: ""
    });
    await env.flush();
    assertContains(env.el("magpie-query-result").innerHTML, "NEW_QUERY", "refresh did not apply query result");
    assertContains(env.el("magpie-status-body").innerHTML, "NEW_STATUS", "refresh did not apply status");
    assert(env.el("magpie-key-state").textContent === "已配置", "refresh did not update key state: " + env.el("magpie-key-state").textContent);
    assert(env.el("magpie-key-source").textContent === "（Web 管理）", "refresh did not update key source: " + env.el("magpie-key-source").textContent);
    assert(env.el("magpie-key-source").hidden === false, "refresh left key source hidden");
    assert(env.el("magpie-key-source-badge").textContent === "Web 管理", "refresh did not update key source badge: " + env.el("magpie-key-source-badge").textContent);
    assert(env.el("magpie-key-source-badge").className === "badge ok", "refresh did not update key source badge tone: " + env.el("magpie-key-source-badge").className);
    assert(env.el("magpie-page").getAttribute("data-magpie-state") === "takeover", "refresh did not update page state");

    pending.models.resolve(200, {
      ok: true,
      failure: null,
      view: { status: { state: "takeover", label: "已接管" }, key_configured: true, key_source: "Web 管理" },
      status_html: "<p>NEW_STATUS_2</p>",
      query_html: "<p>WRONG_QUERY</p>",
      models_html: "<p>NEW_MODELS</p>"
    });
    await env.flush();
    assertContains(env.el("magpie-models-result").innerHTML, "NEW_MODELS", "refresh did not apply models");
    assertContains(env.el("magpie-query-result").innerHTML, "NEW_QUERY", "models response clobbered query result");
    assertNotContains(env.el("magpie-query-result").innerHTML, "WRONG_QUERY", "models response applied query fragment");

    pending.directory.resolve(200, {
      ok: true,
      failure: null,
      view: { status: { state: "takeover", label: "已接管" }, mcp_directory: { at: "2026-12-31 10:00" } },
      directory_html: "<p>NEW_DIR</p>",
      hub_html: "<p>WRONG_HUB</p>",
      query_time: "2026-12-31 10:00"
    });
    pending.hub.resolve(200, {
      ok: true,
      failure: null,
      view: { status: { state: "takeover", label: "已接管" }, mcp_hub: { reported: true } },
      directory_html: "<p>WRONG_DIR</p>",
      hub_html: "<p>NEW_HUB</p>",
      query_time: ""
    });
    await env.flush();
    assertContains(env.el("magpie-mcp-directory").innerHTML, "NEW_DIR", "refresh did not apply MCP directory");
    assertContains(env.el("magpie-mcp-hub").innerHTML, "NEW_HUB", "refresh did not apply MCP hub");
    assertContains(env.el("magpie-mcp-query-time").textContent, "2026-12-31 10:00", "refresh did not apply MCP query time");
    assert(env.el("magpie-query-button").disabled === false, "refresh button remained disabled after success");
    assert(env.el("magpie-query-button").textContent === "刷新", "refresh button label not restored: " + env.el("magpie-query-button").textContent);

    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query") {
        return { status: 500, data: { error: "查询刷新失败" } };
      }
      if (req.path === "/api/magpie/models/refresh") {
        return { status: 500, data: { error: "模型刷新失败" } };
      }
      if (req.path === "/api/magpie/mcp/directory") {
        return { status: 500, data: { error: "目录刷新失败" } };
      }
      if (req.path === "/api/magpie/mcp/hub") {
        return { reject: new Error("hub network down") };
      }
      return { status: 404, data: {} };
    };
    env.el("magpie-query-button").click();
    await env.flush();
    assertContains(env.el("magpie-query-result").textContent, "查询刷新失败", "query failure message missing after refresh");
    var queryRetry = env.el("magpie-query-result").children[0].children[1];
    assert(queryRetry && queryRetry.getAttribute("data-magpie-retry") === "query", "query retry missing after refresh failure");
    assertContains(env.el("magpie-models-result").textContent, "模型刷新失败", "models failure message missing after refresh");
    var modelsRetry = env.el("magpie-models-result").children[0].children[1];
    assert(modelsRetry && modelsRetry.getAttribute("data-magpie-retry") === "models", "models retry missing after refresh failure");
    assertContains(env.el("magpie-mcp-directory").textContent, "目录刷新失败", "MCP directory failure message missing after refresh");
    assertContains(env.el("magpie-mcp-hub").textContent, "无法连接管理服务", "MCP hub network failure message missing after refresh");
    assert(env.el("magpie-query-button").disabled === false, "refresh button remained disabled after failure");
    assert(env.el("magpie-query-button").textContent === "刷新", "refresh button label not restored after failure");
  });

  scenario("magpie refresh skips MCP endpoints when MCP is not configured", async function () {
    var env = createEnv({ magpie: true });
    env.el("magpie-mcp-body").setAttribute("data-mcp-configured", "false");
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query") {
        return magpieFragmentResponse("<p>Q</p>", "", "<p>S</p>");
      }
      if (req.path === "/api/magpie/models/refresh") {
        return magpieFragmentResponse("", "<p>M</p>", "<p>S</p>");
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("magpie-query-button").click();
    await env.flush();
    assert(env.requestsTo("/api/magpie/key/query").length === 1, "refresh did not request key query");
    assert(env.requestsTo("/api/magpie/models/refresh").length === 1, "refresh did not request models");
    assert(env.requestsTo("/api/magpie/mcp/directory").length === 0, "refresh requested MCP directory while unconfigured");
    assert(env.requestsTo("/api/magpie/mcp/hub").length === 0, "refresh requested MCP hub while unconfigured");
    assertContains(env.el("magpie-mcp-directory").innerHTML, "尚未查询 MCP 服务。", "unconfigured MCP placeholder was replaced");
    assert(env.el("magpie-query-button").disabled === false, "refresh button remained disabled after unconfigured refresh");
  });

  scenario("magpie local query failure replaces old result and retry triggers a new query", async function () {
    var env = createEnv({ magpie: true });
    var queryCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query") {
        queryCount++;
        if (queryCount === 1) {
          return { status: 500, data: { error: "服务暂时不可用" } };
        }
        if (queryCount === 2) {
          return magpieFragmentResponse("<p>NEW_QUERY</p>", "<p>M</p>", "<p>S</p>");
        }
        if (queryCount === 3) {
          return { hang: true };
        }
        return magpieFragmentResponse("<p>AFTER_TIMEOUT_QUERY</p>", "<p>M</p>", "<p>S</p>");
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("magpie-query-result").innerHTML = "<p>OLD_QUERY</p>";
    env.el("magpie-query-button").click();
    await env.flush();
    var errorBox = env.el("magpie-query-result").children[0];
    assert(errorBox, "local error box not rendered");
    assertContains(env.el("magpie-query-result").textContent, "服务暂时不可用", "local error message missing");
    assertNotContains(env.el("magpie-query-result").textContent, "OLD_QUERY", "old result remained after failure");
    var retry = errorBox.children[1];
    assert(retry && retry.getAttribute("data-magpie-retry") === "query", "retry button missing from local error");
    assert(retry.className === "btn sm", "local query retry button missing btn sm style");
    assert(env.el("magpie-query-button").disabled === false, "query button stayed disabled after failure");
    env.el("magpie-page").dispatchEvent({ type: "click", target: retry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/key/query").length === 2, "retry did not trigger a second query request");
    assertContains(env.el("magpie-query-result").innerHTML, "NEW_QUERY", "retry result not rendered");
    env.el("magpie-query-button").click();
    await env.flush();
    assert(env.requestsTo("/api/magpie/key/query").length === 3, "timeout query not started");
    await env.advance(20000);
    assertContains(env.el("magpie-query-result").textContent, "查询超时", "query timeout message missing");
    assertNotContains(env.el("magpie-query-result").textContent, "NEW_QUERY", "old result remained after timeout");
    var timeoutRetry = env.el("magpie-query-result").children[0].children[1];
    assert(timeoutRetry && timeoutRetry.getAttribute("data-magpie-retry") === "query", "timeout retry button missing");
    assert(env.el("magpie-query-button").disabled === false, "query button stayed disabled after timeout");
    env.el("magpie-page").dispatchEvent({ type: "click", target: timeoutRetry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/key/query").length === 4, "timeout retry did not trigger a new query");
    assertContains(env.el("magpie-query-result").innerHTML, "AFTER_TIMEOUT_QUERY", "timeout retry result not rendered");
  });

  scenario("magpie startup retry shows progress and replaces old failure", async function () {
    var env = createEnv({ magpie: true });
    var pending = null;
    var calls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        calls++;
        if (calls === 1) {
          pending = req;
          return { defer: true };
        }
        if (calls === 2) {
          return { status: 500, data: { error: "启动重试服务失败" } };
        }
        if (calls === 3) {
          return { reject: new Error("network down") };
        }
        return magpieFragmentResponse("<p>Q</p>", "<p>M</p>", "<p>NEW_STARTUP_STATUS</p>");
      }
      return { status: 404, data: {} };
    };
    env.load();
    var body = env.el("magpie-status-body");
    body.innerHTML = "<div>OLD_STARTUP_FAILURE</div>";
    var button = env.document.createElement("button");
    button.setAttribute("data-magpie-retry", "startup");
    env.el("magpie-page").dispatchEvent({ type: "click", target: button });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 1, "startup retry request missing");
    assert(button.disabled === true, "startup retry button not disabled while pending");
    assertContains(body.textContent, "正在重试启动自动配置", "startup retry progress missing");
    assertNotContains(body.textContent, "OLD_STARTUP_FAILURE", "old startup failure remained during progress");
    pending.resolve(200, magpieFragmentResponse("<p>Q</p>", "<p>M</p>", "<p>NEW_STARTUP_STATUS</p>").data);
    await env.flush();
    assertContains(body.innerHTML, "NEW_STARTUP_STATUS", "startup retry status fragment not applied");
    assert(button.disabled === false && button.textContent === "重试", "startup retry button not restored");
    env.el("magpie-page").dispatchEvent({ type: "click", target: button });
    await env.flush();
    assertContains(body.textContent, "启动重试服务失败", "startup retry local error missing");
    assertNotContains(body.textContent, "NEW_STARTUP_STATUS", "old startup status remained after local failure");
    assert(body.getAttribute("data-startup-render-status") === "failed", "magpie retry HTTP failure did not return state to failed");
    var retry = body.children[0].children[1];
    assert(retry && retry.getAttribute("data-magpie-retry") === "startup", "startup retry local button missing");
    env.el("magpie-page").dispatchEvent({ type: "click", target: retry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 3, "startup retry network attempt missing");
    assert(body.getAttribute("data-startup-render-status") === "failed", "magpie retry network failure did not return state to failed");
    assertContains(body.textContent, "无法连接管理服务，请重试。", "startup retry network error missing");
    assertNotContains(body.textContent, "启动重试服务失败", "old startup retry error remained after network failure");
    var retryAgain = body.children[0].children[1];
    assert(retryAgain && retryAgain.getAttribute("data-magpie-retry") === "startup", "startup retry network button missing");
  });

  scenario("magpie save preview validation and address-change confirmation", async function () {
    var env = createEnv({ magpie: true });
    var previewCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/connection/preview") {
        previewCount++;
        if (previewCount === 1) {
          return { status: 200, data: { target_valid: false, error: "请改填服务根地址。", suggestion: "https://magpie.example" } };
        }
        return {
          status: 200,
          data: {
            target_valid: true,
            normalized_before: "https://old.example",
            normalized_after: "https://new.example",
            address_changed: true,
            requires_key: true,
            confirm_token: "addr-token-" + previewCount,
            message: "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。"
          }
        };
      }
      if (req.path === "/api/magpie/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/magpie/connection/save") {
        return { status: 200, data: { status: { state: "takeover" } } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-magpie-edit").click();
    env.el("magpie-target").value = "https://bad.example/me";
    env.el("magpie-key").value = "sk-synthetic-harness-key";
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(env.requestsTo("/api/magpie/connection/preview").length === 1, "preview request missing");
    assertContains(env.el("magpie-connection-error").textContent, "请改填服务根地址。", "invalid preview error missing");
    assertContains(env.el("magpie-connection-error").textContent, "https://magpie.example", "invalid preview suggestion missing");
    assert(!env.magpieDialog.open, "invalid preview opened confirm dialog");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "invalid preview saved");
    assert(env.el("magpie-save").disabled === false, "save button stayed disabled after invalid preview");
    env.el("magpie-target").value = "https://new.example";
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(env.el("magpie-connection-error").hidden === true, "connection error not cleared before second preview");
    assert(env.magpieDialog.open, "address change confirm dialog not open");
    assertContains(env.el("magpie-confirm-body").textContent, "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。", "address change copy missing");
    assert(env.focusedId === "magpie-confirm-cancel", "default focus is not cancel: " + env.focusedId);
    assert(env.el("magpie-normalized-target").textContent === "https://new.example", "normalized target not updated from preview");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "save sent before address-change confirmation");
    env.el("magpie-confirm-cancel").click();
    await env.flush();
    var cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "addr-token-2", "address-change cancel did not cancel token");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "cancelled address change still saved");
    assert(!env.magpieDialog.open, "address-change cancel left dialog open");
    assert(env.el("magpie-key").value === "sk-synthetic-harness-key", "cancelled address change cleared key input");
    assert(env.el("magpie-save").disabled === false, "save button not re-enabled after cancel");
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(env.magpieDialog.open, "second address-change dialog not open");
    assert(env.focusedId === "magpie-confirm-cancel", "default focus changed on second dialog");
    env.el("magpie-confirm-ok").click();
    await env.flush();
    var saves = env.requestsTo("/api/magpie/connection/save");
    assert(saves.length === 1, "confirmed save request missing");
    assert(saves[0].body.target === "https://new.example", "save target wrong");
    assert(saves[0].body.api_key === "sk-synthetic-harness-key", "save omitted key");
    assert(saves[0].body.confirm_token === "addr-token-3", "save confirm token wrong");
    assert(env.reloads === 1, "confirmed save did not reload");
    assert(env.el("magpie-key").value === "", "save did not clear key input before reload");
  });

  scenario("magpie address change validates non-blank key before confirm dialog", async function () {
    var env = createEnv({ magpie: true });
    var previewCount = 0;
    var addressError = "地址已变化，请重新输入密钥；旧密钥不会发送到新目标。";
    env.respond = function (req) {
      if (req.path === "/api/magpie/connection/preview") {
        previewCount++;
        return {
          status: 200,
          data: {
            target_valid: true,
            normalized_before: "https://old.example",
            normalized_after: "https://new.example",
            address_changed: true,
            requires_key: true,
            confirm_token: "blank-key-token-" + previewCount,
            message: "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。"
          }
        };
      }
      if (req.path === "/api/magpie/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/magpie/connection/save") {
        return { status: 200, data: { status: { state: "takeover" } } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-magpie-edit").click();
    env.el("magpie-target").value = "https://new.example";
    env.el("magpie-key").value = "";
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(env.requestsTo("/api/magpie/connection/preview").length === 1, "blank key preview request missing");
    assertContains(env.el("magpie-connection-error").textContent, addressError, "blank key error missing");
    assert(!env.magpieDialog.open, "blank key opened address-change dialog");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "blank key saved");
    var cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "blank-key-token-1", "blank key did not cancel address-change token");
    assert(env.el("magpie-save").disabled === false, "save button stayed disabled after blank key");

    env.el("magpie-key").value = "   \t ";
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(env.requestsTo("/api/magpie/connection/preview").length === 2, "whitespace key preview request missing");
    assertContains(env.el("magpie-connection-error").textContent, addressError, "whitespace key error missing");
    assert(!env.magpieDialog.open, "whitespace key opened address-change dialog");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "whitespace key saved");
    cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 2 && cancels[1].body.confirm_token === "blank-key-token-2", "whitespace key did not cancel address-change token");
    assert(env.el("magpie-save").disabled === false, "save button stayed disabled after whitespace key");

    env.el("magpie-key").value = "sk-synthetic-harness-key";
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(env.requestsTo("/api/magpie/connection/preview").length === 3, "non-blank key preview request missing");
    assert(env.magpieDialog.open, "non-blank key did not open address-change dialog");
    assert(env.focusedId === "magpie-confirm-cancel", "address-change default focus is not cancel");
    assert(env.el("magpie-connection-error").hidden === true, "old error remained visible before dialog");
    env.el("magpie-confirm-ok").click();
    await env.flush();
    var saves = env.requestsTo("/api/magpie/connection/save");
    assert(saves.length === 1, "confirmed save request missing after key entered");
    assert(saves[0].body.confirm_token === "blank-key-token-3", "confirmed save token wrong");
    assert(saves[0].body.api_key === "sk-synthetic-harness-key", "confirmed save key wrong");
    assert(env.reloads === 1, "confirmed save did not reload after key entered");
  });

  scenario("magpie clear and restore confirm dialogs use exact copy and cancel safely", async function () {
    var env = createEnv({ magpie: true });
    var clearCount = 0;
    var restoreCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/connection/clear/confirm") {
        clearCount++;
        return {
          status: 200,
          data: {
            confirm_token: "clear-token-" + clearCount,
            message: "删除页面保存的 Magpie 地址和密钥，并停止管理 Magpie。已经写入工具配置的内容不会被改动，之后启动时不再自动配置工具。"
          }
        };
      }
      if (req.path === "/api/magpie/connection/restore/confirm") {
        restoreCount++;
        return {
          status: 200,
          data: {
            confirm_token: "restore-token-" + restoreCount,
            message: "改回使用容器环境变量里的 Magpie 地址和密钥。恢复后会立即按环境变量自动配置工具，Claude 的密钥除外。"
          }
        };
      }
      if (req.path === "/api/magpie/confirm/cancel") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/magpie/connection/clear") {
        return { status: 200, data: { status: { state: "disabled" } } };
      }
      if (req.path === "/api/magpie/connection/restore") {
        return { status: 200, data: { status: { state: "unconfigured" } } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("magpie-clear").click();
    await env.flush();
    assert(env.magpieDialog.open, "clear confirm dialog not open");
    assert(env.el("magpie-confirm-body").textContent === "删除页面保存的 Magpie 地址和密钥，并停止管理 Magpie。已经写入工具配置的内容不会被改动，之后启动时不再自动配置工具。", "clear copy wrong: " + env.el("magpie-confirm-body").textContent);
    assert(env.focusedId === "magpie-confirm-cancel", "clear dialog default focus not cancel");
    env.el("magpie-confirm-cancel").click();
    await env.flush();
    var cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "clear-token-1", "clear cancel token wrong");
    assert(env.requestsTo("/api/magpie/connection/clear").length === 0, "cancelled clear still executed");
    assert(env.el("magpie-clear").disabled === false && env.el("magpie-restore").disabled === false, "action buttons stayed disabled after clear cancel");
    env.el("magpie-restore").click();
    await env.flush();
    assert(env.magpieDialog.open, "restore confirm dialog not open");
    assert(env.el("magpie-confirm-body").textContent === "改回使用容器环境变量里的 Magpie 地址和密钥。恢复后会立即按环境变量自动配置工具，Claude 的密钥除外。", "restore copy wrong: " + env.el("magpie-confirm-body").textContent);
    assert(env.focusedId === "magpie-confirm-cancel", "restore dialog default focus not cancel");
    env.magpieDialog.pressEscape();
    await env.flush();
    cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 2 && cancels[1].body.confirm_token === "restore-token-1", "restore Esc did not cancel token");
    assert(!env.magpieDialog.open, "restore Esc left dialog open");
    assert(env.requestsTo("/api/magpie/connection/restore").length === 0, "restore Esc still executed action");
    env.el("magpie-clear").click();
    await env.flush();
    env.el("magpie-confirm-ok").click();
    await env.flush();
    var clears = env.requestsTo("/api/magpie/connection/clear");
    assert(clears.length === 1 && clears[0].body.confirm_token === "clear-token-2", "clear confirm did not submit token");
    assert(env.reloads === 1, "clear confirm did not reload");
  });

  scenario("overview magpie startup retry replaces old result and handles conflict failure", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    env.el("overview-magpie-startup", "DIV");
    var attempts = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        attempts++;
        if (attempts === 1) {
          return { status: 409, data: { error: "当前不是继承配置模式或没有环境变量 Magpie 地址，无法重试启动自动渲染。" } };
        }
        if (attempts === 2) {
          return { reject: new Error("network down") };
        }
        return {
          status: 200,
          data: {
            ok: true,
            failure: null,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, target: "https://magpie.example" },
            status_html: "<p>SUCCESS_STATUS</p>",
            card_html: "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\">已按环境变量自动配置工具，Claude 的密钥未写入。</div>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var card = env.el("magpie-card");
    var box = env.el("overview-magpie-startup");
    box.textContent = "OLD_FAILURE_DETAIL";
    var button = env.document.createElement("button");
    button.setAttribute("data-overview-magpie-retry", "startup");
    box.appendChild(button);
    card.dispatchEvent({ type: "click", target: button });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 1, "overview retry request missing");
    assertContains(box.textContent, "继承配置", "overview conflict failure reason missing");
    assertNotContains(box.textContent, "OLD_FAILURE_DETAIL", "overview old failure remained during retry");
    assert(box.getAttribute("data-overview-magpie-startup") === "failed", "overview conflict retry failure did not set failed state");
    var localRetry = box.children[0].children[1];
    assert(localRetry && localRetry.getAttribute("data-overview-magpie-retry") === "startup", "overview local retry button missing");
    assert(localRetry.className === "btn sm", "overview local retry button missing btn sm style");
    card.dispatchEvent({ type: "click", target: localRetry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 2, "overview retry button did not re-request");
    assert(box.getAttribute("data-overview-magpie-startup") === "failed", "overview retry network error did not return state to failed");
    assertContains(box.textContent, "无法连接管理服务，请重试。", "overview retry network error missing");
    var networkRetry = box.children[0].children[1];
    assert(networkRetry && networkRetry.getAttribute("data-overview-magpie-retry") === "startup", "overview network retry button missing");
    card.dispatchEvent({ type: "click", target: networkRetry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 3, "overview retry button did not re-request after network error");
    assertContains(card.innerHTML, "已按环境变量自动配置工具", "overview card fragment not applied");
    assertNotContains(card.innerHTML, "data-overview-magpie-retry", "overview success card kept retry button");
    assert(card.getAttribute("data-magpie-state") === "inherited", "overview card state attribute not updated");
  });

  scenario("overview startup retry timeout switches to polling and trusts server state", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        return { hang: true };
      }
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "",
            card_html: "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\">SERVER_ACTUAL_SUCCESS</div>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var card = env.el("magpie-card");
    var button = env.document.createElement("button");
    button.setAttribute("data-overview-magpie-retry", "startup");
    box.appendChild(button);
    card.dispatchEvent({ type: "click", target: button });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 1, "overview retry request missing");
    await env.advance(20000);
    assertNotContains(box.textContent, "启动自动配置重试超时", "overview retry timeout still shown as failure");
    assertNotContains(box.textContent, "无法连接管理服务", "overview retry timeout was overwritten by connection failure");
    assert(env.requestsTo("/api/magpie/startup-render").length === 0, "overview poll started before timeout");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview poll after retry timeout missing");
    assertContains(card.innerHTML, "SERVER_ACTUAL_SUCCESS", "overview poll did not apply actual server state");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview polling continued after server success");
  });

  scenario("magpie startup retry timeout switches to polling and trusts server state", async function () {
    var env = createEnv({ magpie: true });
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        return { hang: true };
      }
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "<p>SERVER_ACTUAL_SUCCESS</p>",
            card_html: ""
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var body = env.el("magpie-status-body");
    var button = env.document.createElement("button");
    button.setAttribute("data-magpie-retry", "startup");
    env.el("magpie-page").dispatchEvent({ type: "click", target: button });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 1, "magpie retry request missing");
    await env.advance(20000);
    assertNotContains(body.textContent, "启动自动配置重试超时", "magpie retry timeout still shown as failure");
    assertNotContains(body.textContent, "无法连接管理服务", "magpie retry timeout was overwritten by connection failure");
    assert(env.requestsTo("/api/magpie/startup-render").length === 0, "magpie poll started before timeout");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie poll after retry timeout missing");
    assertContains(body.innerHTML, "SERVER_ACTUAL_SUCCESS", "magpie poll did not apply actual server state");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie polling continued after server success");
  });

  var partialSummary = "DSH、Codex 已配置；模型列表没有取到，可用模型清单没有更新。";
  var partialNextStep = "工具已可使用。请检查 Magpie 网关的地址、密钥与模型列表接口后重试，重试不会重复写入。";
  function partialStartupPayload() {
    return {
      status: "partial",
      detail: partialSummary,
      failure: {
        class: "模型列表没有取到",
        reason: partialSummary + "\n详情：gateway unavailable",
        next_step: partialNextStep
      }
    };
  }
  function partialMagpieHTML() {
    return "<div class=\"warn\" role=\"status\" data-magpie-startup=\"partial\"><p><b>部分完成</b>：" + partialSummary +
      "</p><p>下一步：" + partialNextStep + "</p><button data-magpie-retry=\"startup\">重试</button></div>";
  }
  function partialCardHTML() {
    return "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\" data-overview-magpie-startup=\"partial\">" +
      "<div class=\"warn\" role=\"status\"><p><b>部分完成</b>：" + partialSummary + "</p><p>下一步：" + partialNextStep +
      "</p><button data-overview-magpie-retry=\"startup\">重试</button></div></div>";
  }

  scenario("magpie partial startup display and retry recovers", async function () {
    var env = createEnv({ magpie: true });
    var calls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        calls++;
        if (calls === 1) {
          return {
            status: 200,
            data: {
              ok: false,
              startup_render: partialStartupPayload(),
              view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: partialStartupPayload() },
              status_html: partialMagpieHTML()
            }
          };
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "<p>SUCCESS_STARTUP</p>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var body = env.el("magpie-status-body");
    var button = env.document.createElement("button");
    button.setAttribute("data-magpie-retry", "startup");
    env.el("magpie-page").dispatchEvent({ type: "click", target: button });
    await env.flush();
    assertContains(body.innerHTML, "部分完成", "magpie partial title missing");
    assertContains(body.innerHTML, partialSummary, "magpie partial summary missing");
    assertContains(body.innerHTML, partialNextStep, "magpie partial next step missing");
    assertContains(body.innerHTML, "data-magpie-retry=\"startup\"", "magpie partial retry missing");
    assertContains(body.innerHTML, "class=\"warn\"", "magpie partial warning class missing");
    assertContains(body.innerHTML, "role=\"status\"", "magpie partial status role missing");
    var retry = env.document.createElement("button");
    retry.setAttribute("data-magpie-retry", "startup");
    env.el("magpie-page").dispatchEvent({ type: "click", target: retry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 2, "magpie partial retry did not re-request");
    assertContains(body.innerHTML, "SUCCESS_STARTUP", "magpie partial retry did not update status");
    assertNotContains(body.innerHTML, "部分完成", "magpie old partial remained after retry success");
  });

  scenario("overview partial startup card display and retry recovers", async function () {
    var env = createEnv({});
    var card = env.el("magpie-card", "ARTICLE");
    env.el("overview-magpie-startup", "DIV");
    var calls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        calls++;
        if (calls === 1) {
          return {
            status: 200,
            data: {
              ok: false,
              startup_render: partialStartupPayload(),
              view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: partialStartupPayload() },
              card_html: partialCardHTML()
            }
          };
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            card_html: "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\">SUCCESS_STARTUP</div>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var box = env.el("overview-magpie-startup");
    var button = env.document.createElement("button");
    button.setAttribute("data-overview-magpie-retry", "startup");
    box.appendChild(button);
    card.dispatchEvent({ type: "click", target: button });
    await env.flush();
    assertContains(card.innerHTML, "部分完成", "overview partial title missing");
    assertContains(card.innerHTML, partialSummary, "overview partial summary missing");
    assertContains(card.innerHTML, partialNextStep, "overview partial next step missing");
    assertContains(card.innerHTML, "data-overview-magpie-retry=\"startup\"", "overview partial retry missing");
    assertContains(card.innerHTML, "class=\"warn\"", "overview partial warning class missing");
    assertContains(card.innerHTML, "role=\"status\"", "overview partial status role missing");
    var retry = env.document.createElement("button");
    retry.setAttribute("data-overview-magpie-retry", "startup");
    card.dispatchEvent({ type: "click", target: retry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/startup-render/retry").length === 2, "overview partial retry did not re-request");
    assertContains(card.innerHTML, "SUCCESS_STARTUP", "overview partial retry did not update card");
    assertNotContains(card.innerHTML, "部分完成", "overview old partial remained after retry success");
  });

  scenario("overview running startup polls every 2s, ignores failures, and stops on completion", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "running");
    box.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return { reject: new Error("synthetic refresh failure") };
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: partialStartupPayload(),
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: partialStartupPayload() },
            status_html: "",
            card_html: partialCardHTML()
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var card = env.el("magpie-card");
    assert(env.requestsTo("/api/magpie/startup-render").length === 0, "overview poll fired before 2s");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview first poll missing");
    assertContains(box.textContent, "配置中", "overview running text changed by refresh failure");
    assertNotContains(box.textContent, "无法连接管理服务", "overview refresh failure popped an error");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "overview second poll missing");
    assertContains(card.innerHTML, "部分完成", "overview poll did not apply partial card");
    assertContains(card.innerHTML, partialSummary, "overview poll partial copy missing");
    assert(card.getAttribute("data-magpie-state") === "inherited", "overview poll did not update state");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "overview polling did not stop after non-running status");
  });

  scenario("magpie running startup polls every 2s, ignores failures, and stops on completion", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return { status: 500, data: { error: "refresh failed" } };
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: partialStartupPayload(),
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: partialStartupPayload() },
            status_html: partialMagpieHTML(),
            card_html: ""
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    assert(env.requestsTo("/api/magpie/startup-render").length === 0, "magpie poll fired before 2s");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie first poll missing");
    assertContains(body.textContent, "配置中", "magpie running text changed by refresh failure");
    assertNotContains(body.textContent, "无法连接管理服务", "magpie refresh failure popped an error");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "magpie second poll missing");
    assertContains(body.innerHTML, "部分完成", "magpie poll did not apply partial status");
    assert(body.getAttribute("data-startup-render-status") === "partial", "magpie poll did not update startup status attribute");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "magpie polling did not stop after non-running status");
  });

  var pollCapMessage = "仍在配置中，页面已停止自动刷新，请稍后刷新页面。";
  var pollAuthMessage = "登录已失效，已停止自动刷新；请重新登录后查看结果。";

  function runningMagpiePollResponse() {
    return {
      status: 200,
      data: {
        ok: true,
        startup_render: { status: "running", detail: "配置中：正在按环境变量自动配置工具…" },
        view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "running" } },
        status_html: "<p data-magpie-startup=\"running\">配置中：正在按环境变量自动配置工具…</p>",
        card_html: ""
      }
    };
  }

  function runningOverviewPollResponse() {
    return {
      status: 200,
      data: {
        ok: true,
        startup_render: { status: "running", detail: "配置中：正在按环境变量自动配置工具…" },
        view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "running" } },
        status_html: "",
        card_html: "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\" data-overview-magpie-startup=\"running\">配置中</div>"
      }
    };
  }

  scenario("magpie running startup polling caps at 150 attempts (300s) and shows stop notice", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return runningMagpiePollResponse();
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(300000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 150, "magpie polling did not run 150 times in 300 seconds: " + env.requestsTo("/api/magpie/startup-render").length);
    assertContains(body.textContent, pollCapMessage, "magpie polling cap notice missing");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 150, "magpie polling continued after 300 seconds");
  });

  scenario("overview running startup polling caps at 150 attempts (300s) and shows stop notice", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "running");
    box.textContent = "配置中：正在按环境变量自动配置工具…";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return runningOverviewPollResponse();
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(300000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 150, "overview polling did not run 150 times in 300 seconds: " + env.requestsTo("/api/magpie/startup-render").length);
    assertContains(box.textContent, pollCapMessage, "overview polling cap notice missing");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 150, "overview polling continued after 300 seconds");
  });

  scenario("magpie running startup polling stops on 401 and shows exact login notice", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return { status: 401, data: { error: "unauthorized" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie first poll missing");
    assertContains(body.textContent, pollAuthMessage, "magpie 401 notice missing");
    var notice = body.children[0];
    assert(notice && notice.className === "error", "magpie 401 notice not error styled");
    assert(notice && notice.getAttribute("role") === "alert", "magpie 401 notice not alert");
    assert(env.assigns.length === 0, "magpie poll 401 redirected unexpectedly");
    await env.advance(20000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie polling continued after 401");
  });

  scenario("overview running startup polling stops on 401 and shows exact login notice", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "running");
    box.textContent = "配置中：正在按环境变量自动配置工具…";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return { status: 401, data: { error: "unauthorized" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview first poll missing");
    assertContains(box.textContent, pollAuthMessage, "overview 401 notice missing");
    var notice = box.children[0];
    assert(notice && notice.className === "error", "overview 401 notice not error styled");
    assert(notice && notice.getAttribute("role") === "alert", "overview 401 notice not alert");
    assert(env.assigns.length === 0, "overview poll 401 redirected unexpectedly");
    await env.advance(20000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview polling continued after 401");
  });

  scenario("magpie startup polling stops on pagehide and resumes on persisted pageshow", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return runningMagpiePollResponse();
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "<p>RESUMED_SUCCESS</p>",
            card_html: ""
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie first poll missing");
    env.window.dispatchEvent({ type: "pagehide", persisted: true });
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie polling continued after pagehide");
    env.window.dispatchEvent({ type: "pageshow", persisted: false });
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie polling restarted on non-persisted pageshow");
    env.window.dispatchEvent({ type: "pageshow", persisted: true });
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "magpie polling did not resume on persisted pageshow");
    assertContains(body.innerHTML, "RESUMED_SUCCESS", "magpie resumed poll did not apply result");
  });

  scenario("overview startup polling stops on pagehide and resumes on persisted pageshow", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "running");
    box.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return runningOverviewPollResponse();
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "",
            card_html: "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\">RESUMED_SUCCESS</div>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var card = env.el("magpie-card");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview first poll missing");
    env.window.dispatchEvent({ type: "pagehide", persisted: true });
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview polling continued after pagehide");
    env.window.dispatchEvent({ type: "pageshow", persisted: false });
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview polling restarted on non-persisted pageshow");
    env.window.dispatchEvent({ type: "pageshow", persisted: true });
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "overview polling did not resume on persisted pageshow");
    assertContains(card.innerHTML, "RESUMED_SUCCESS", "overview resumed poll did not apply result");
  });

  function fakeRetryButton(el, attr, value) {
    if (!el) {
      return false;
    }
    if (el.getAttribute && el.getAttribute(attr) === value) {
      return true;
    }
    for (var i = 0; i < (el.children || []).length; i++) {
      if (fakeRetryButton(el.children[i], attr, value)) {
        return true;
      }
    }
    return false;
  }

  function delayedRunningPoll(env, payload) {
    return {
      promise: new Promise(function (resolve) {
        env.setTimeout(function () {
          resolve(responseFor(200, payload));
        }, 9000);
      })
    };
  }

  scenario("magpie startup polling stops after three consecutive failures and offers retry", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return { status: 500, data: { error: "server error" } };
        }
        if (polls === 2) {
          return { reject: new Error("network down") };
        }
        if (polls === 3) {
          return runningMagpiePollResponse();
        }
        if (polls === 4) {
          return { status: 503, data: {} };
        }
        if (polls === 5) {
          return { reject: new Error("network down again") };
        }
        return { hang: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(60000);
    assert(polls === 6, "magpie polls before three consecutive failures = " + polls);
    assertContains(body.textContent, "无法连接管理服务，请重试。", "magpie consecutive failure message missing");
    assertContains(body.textContent, "重试", "magpie consecutive failure retry missing");
    assert(fakeRetryButton(body, "data-magpie-retry", "startup"), "magpie consecutive failure retry hook missing");
    assert(body.getAttribute("data-startup-render-status") === "failed", "magpie consecutive failure did not set failed state");
    await env.advance(20000);
    assert(polls === 6, "magpie polling continued after three consecutive failures");
  });

  scenario("overview startup polling stops after three consecutive failures and offers retry", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "running");
    box.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return { status: 500, data: { error: "server error" } };
        }
        if (polls === 2) {
          return { reject: new Error("network down") };
        }
        if (polls === 3) {
          return runningOverviewPollResponse();
        }
        if (polls === 4) {
          return { status: 503, data: {} };
        }
        if (polls === 5) {
          return { reject: new Error("network down again") };
        }
        return { hang: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(60000);
    assert(polls === 6, "overview polls before three consecutive failures = " + polls);
    assertContains(box.textContent, "无法连接管理服务，请重试。", "overview consecutive failure message missing");
    assertContains(box.textContent, "重试", "overview consecutive failure retry missing");
    assert(fakeRetryButton(box, "data-overview-magpie-retry", "startup"), "overview consecutive failure retry hook missing");
    assert(box.getAttribute("data-overview-magpie-startup") === "failed", "overview consecutive failure did not set failed state");
    await env.advance(20000);
    assert(polls === 6, "overview polling continued after three consecutive failures");
  });

  scenario("magpie startup polling stops at 300 seconds before 150 attempts", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return delayedRunningPoll(env, runningMagpiePollResponse().data);
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(330000);
    var polls = env.requestsTo("/api/magpie/startup-render").length;
    assert(polls > 0 && polls < 150, "magpie time cap stopped at unexpected attempts: " + polls);
    assertContains(body.textContent, pollCapMessage, "magpie time cap notice missing");
    await env.advance(20000);
    assert(env.requestsTo("/api/magpie/startup-render").length === polls, "magpie polling continued after time cap");
  });

  scenario("overview startup polling stops at 300 seconds before 150 attempts", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "running");
    box.textContent = "配置中：正在按环境变量自动配置工具…";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return delayedRunningPoll(env, runningOverviewPollResponse().data);
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(330000);
    var polls = env.requestsTo("/api/magpie/startup-render").length;
    assert(polls > 0 && polls < 150, "overview time cap stopped at unexpected attempts: " + polls);
    assertContains(box.textContent, pollCapMessage, "overview time cap notice missing");
    await env.advance(20000);
    assert(env.requestsTo("/api/magpie/startup-render").length === polls, "overview polling continued after time cap");
  });

  scenario("magpie startup poll timeout counts as one failure and continues", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return { hang: true };
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "<p>TIMEOUT_RECOVERED</p>",
            card_html: ""
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie timed poll missing");
    await env.advance(9999);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "magpie poll timed out before 10 seconds");
    assertNotContains(body.textContent, "无法连接管理服务", "magpie poll timeout popped an error");
    await env.advance(1);
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "magpie polling did not continue after timed poll");
    assertContains(body.innerHTML, "TIMEOUT_RECOVERED", "magpie polling did not apply result after timeout");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "magpie polling continued after completion");
  });

  scenario("overview startup poll timeout counts as one failure and continues", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "running");
    box.textContent = "配置中：正在按环境变量自动配置工具…";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        if (polls === 1) {
          return { hang: true };
        }
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "",
            card_html: "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\">TIMEOUT_RECOVERED</div>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var card = env.el("magpie-card");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview timed poll missing");
    await env.advance(9999);
    assert(env.requestsTo("/api/magpie/startup-render").length === 1, "overview poll timed out before 10 seconds");
    assertNotContains(box.textContent, "无法连接管理服务", "overview poll timeout popped an error");
    await env.advance(1);
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "overview polling did not continue after timed poll");
    assertContains(card.innerHTML, "TIMEOUT_RECOVERED", "overview polling did not apply result after timeout");
    await env.advance(10000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 2, "overview polling continued after completion");
  });

  scenario("magpie query and models restart stopped startup polling when still running", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "running");
    body.textContent = "配置中：正在按环境变量自动配置工具…";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        return { status: 500, data: { error: "poll failed" } };
      }
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        return {
          status: 200,
          data: {
            status_html: "<p>RUNNING_AFTER_QUERY</p>",
            query_html: "<p>QUERY_RESULT</p>",
            startup_render: { status: "running", detail: "配置中" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "running" } }
          }
        };
      }
      if (req.path === "/api/magpie/models/refresh" && req.method === "POST") {
        return {
          status: 200,
          data: {
            status_html: "<p>RUNNING_AFTER_MODELS</p>",
            models_html: "<p>MODELS_RESULT</p>",
            startup_render: { status: "running", detail: "配置中" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "running" } }
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await env.advance(6000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 3, "magpie polling did not stop after three failures");
    assertContains(body.textContent, "无法连接管理服务，请重试。", "magpie failure notice missing before query");
    clickMagpieRetry(env, "query");
    await env.flush();
    assert(body.getAttribute("data-startup-render-status") === "running", "query response did not restore running state");
    assertContains(body.innerHTML, "RUNNING_AFTER_QUERY", "query response did not replace status panel");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 4, "query response did not restart startup polling");
    await env.advance(4000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 6, "restarted startup polling did not stop after three failures");
    assertContains(body.textContent, "无法连接管理服务，请重试。", "magpie failure notice missing before models refresh");
    clickMagpieRetry(env, "models");
    await env.flush();
    assert(body.getAttribute("data-startup-render-status") === "running", "models response did not restore running state");
    assertContains(body.innerHTML, "RUNNING_AFTER_MODELS", "models response did not replace status panel");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 7, "models response did not restart startup polling");
  });

  scenario("magpie startup retry timeout marks running and resumes polling from BFCache", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "partial");
    body.textContent = "old partial";
    var polls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        return { hang: true };
      }
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "<p>RETRY_TIMEOUT_RESUMED</p>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var retry = env.document.createElement("button");
    retry.setAttribute("data-magpie-retry", "startup");
    env.el("magpie-page").dispatchEvent({ type: "click", target: retry });
    assert(body.getAttribute("data-startup-render-status") === "running", "magpie retry did not mark startup running");
    assertContains(body.textContent, "正在重试启动自动配置…", "magpie retry progress text missing");
    await env.advance(19999);
    assert(polls === 0, "magpie retry poll started before timeout");
    await env.advance(1);
    assert(body.getAttribute("data-startup-render-status") === "running", "magpie retry timeout lost running state");
    env.window.dispatchEvent({ type: "pagehide", persisted: true });
    await env.advance(10000);
    assert(polls === 0, "magpie retry polling continued after pagehide");
    env.window.dispatchEvent({ type: "pageshow", persisted: true });
    await env.advance(2000);
    assert(polls === 1, "magpie retry timeout polling did not resume from BFCache");
    assertContains(body.innerHTML, "RETRY_TIMEOUT_RESUMED", "magpie retry resumed poll did not apply result");
    await env.advance(10000);
    assert(polls === 1, "magpie retry polling continued after completion");
  });

  scenario("multica edit drawer opens, focuses input, closes clean drafts and Esc", async function () {
    var env = createEnv();
    env.load();
    var drawer = env.el("multica-edit-drawer");
    var scrim = env.el("multica-edit-scrim");
    assert(drawer.hidden && scrim.hidden, "multica drawer starts closed");
    assert(!env.el("shell").hasAttribute("inert"), "multica page starts inert");
    env.el("open-multica-edit").click();
    assert(!drawer.hidden && !scrim.hidden, "multica drawer did not open");
    assert(env.el("shell").hasAttribute("inert"), "multica page not inert while drawer open");
    assert(env.focusedId === "multica-target", "focus did not enter multica drawer: " + env.focusedId);
    env.el("connection-discard").click();
    assert(drawer.hidden && scrim.hidden, "cancel did not close clean multica drawer");
    assert(!env.el("shell").hasAttribute("inert"), "cancel did not restore multica page inert");
    assert(env.focusedId === "open-multica-edit", "focus did not return to multica edit button");
    env.el("open-multica-edit").click();
    assert(env.el("shell").hasAttribute("inert"), "multica page not inert on second open");
    env.window.dispatchEvent({ type: "keydown", key: "Escape", preventDefault: function () {} });
    assert(drawer.hidden && scrim.hidden, "Esc did not close clean multica drawer");
    assert(!env.el("shell").hasAttribute("inert"), "Esc did not restore multica page inert");
    assert(env.focusedId === "open-multica-edit", "Esc did not return focus to multica opener");
    assert(env.el("multica-target").value === "https://example.test", "clean close changed target value");
  });

  scenario("multica edit drawer unsaved edits ask continue or discard and reset draft", async function () {
    var env = createEnv();
    env.load();
    var drawer = env.el("multica-edit-drawer");
    var target = env.el("multica-target");
    var pat = env.el("multica-pat");
    env.el("open-multica-edit").click();
    assert(env.el("shell").hasAttribute("inert"), "multica page not inert for unsaved test");
    target.value = "https://changed.example";
    target.dispatchEvent({ type: "input" });
    pat.value = "synthetic-harness-pat";
    pat.dispatchEvent({ type: "input" });
    assert(env.el("connection-form").getAttribute("data-dirty") === "true", "edited drawer not dirty");
    env.el("multica-edit-close").click();
    assert(env.unsavedDialog.open, "unsaved dialog did not open");
    assert(env.focusedId === "unsaved-continue", "unsaved dialog did not focus continue");
    assert(!drawer.hidden, "drawer closed before unsaved choice");
    env.el("unsaved-continue").click();
    await env.flush();
    assert(!env.unsavedDialog.open && !drawer.hidden, "continue did not keep drawer open");
    assert(env.el("shell").hasAttribute("inert"), "continue released inert while drawer remained open");
    assert(target.value === "https://changed.example" && pat.value === "synthetic-harness-pat", "continue lost draft values");
    assert(env.focusedId === "multica-target", "continue did not return focus to drawer");
    env.el("connection-discard").click();
    assert(env.unsavedDialog.open, "second close did not ask unsaved dialog");
    env.el("unsaved-discard").click();
    await env.flush();
    assert(!env.unsavedDialog.open && drawer.hidden, "discard did not close drawer");
    assert(!env.el("shell").hasAttribute("inert"), "discard did not restore multica page inert");
    assert(target.value === "https://example.test", "discard did not reset target");
    assert(pat.value === "", "discard did not clear pat");
    assert(env.el("connection-form").getAttribute("data-dirty") === "false", "discard left dirty state");
    assert(env.focusedId === "open-multica-edit", "discard did not return focus to opener");
    env.el("open-multica-edit").click();
    assert(target.value === "https://example.test" && pat.value === "", "reopen retained old draft");
    env.el("multica-edit-close").click();
    assert(drawer.hidden && !env.unsavedDialog.open, "reopened clean drawer did not close immediately");
  });

  scenario("multica edit drawer save failure stays open and success reloads", async function () {
    var env = createEnv();
    var saveCalls = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/connection/preview") {
        return { status: 200, data: { normalized_after: "https://saved.example/" } };
      }
      if (req.path === "/api/multica/connection/save") {
        saveCalls++;
        if (saveCalls === 1) {
          return { status: 400, data: { error: "合成保存失败" } };
        }
        return { status: 200, data: {} };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var drawer = env.el("multica-edit-drawer");
    var target = env.el("multica-target");
    var pat = env.el("multica-pat");
    env.el("open-multica-edit").click();
    target.value = "https://saved.example";
    target.dispatchEvent({ type: "input" });
    pat.value = "synthetic-harness-pat";
    pat.dispatchEvent({ type: "input" });
    env.el("connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(saveCalls === 1, "first save request missing");
    assert(!drawer.hidden && !env.unsavedDialog.open, "save failure closed drawer");
    assertContains(env.el("connection-error").textContent, "合成保存失败", "save failure message missing");
    assert(target.value === "https://saved.example", "save failure lost target");
    assert(pat.value === "", "save failure retained pat input");
    assert(env.reloads === 0, "failed save reloaded page");
    pat.value = "synthetic-harness-pat";
    pat.dispatchEvent({ type: "input" });
    env.el("connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    var saves = env.requestsTo("/api/multica/connection/save");
    assert(saves.length === 2, "second save request missing");
    assert(saves[1].body.target === "https://saved.example" && saves[1].body.pat === "synthetic-harness-pat", "save payload wrong");
    assert(env.reloads === 1, "successful save did not reload");
    assert(pat.value === "", "successful save did not clear pat input");
  });

  scenario("magpie edit drawer unsaved continue/discard resets draft and Esc closes clean drawer", async function () {
    var env = createEnv({ magpie: true });
    env.load();
    var drawer = env.el("magpie-edit-drawer");
    var scrim = env.el("magpie-edit-scrim");
    var target = env.el("magpie-target");
    var key = env.el("magpie-key");
    assert(drawer.hidden && scrim.hidden, "magpie drawer starts closed");
    assert(!env.el("shell").hasAttribute("inert"), "magpie page starts inert");
    env.el("open-magpie-edit").click();
    assert(!drawer.hidden && !scrim.hidden, "magpie drawer did not open");
    assert(env.el("shell").hasAttribute("inert"), "magpie page not inert while drawer open");
    assert(env.focusedId === "magpie-target", "focus did not enter magpie drawer");
    target.value = "https://new.example";
    target.dispatchEvent({ type: "input" });
    key.value = "sk-synthetic-harness-key";
    key.dispatchEvent({ type: "input" });
    assert(env.el("magpie-connection-form").getAttribute("data-dirty") === "true", "magpie draft not dirty");
    var unloadDirty = { type: "beforeunload", defaultPrevented: false, preventDefault: function () { this.defaultPrevented = true; } };
    env.window.dispatchEvent(unloadDirty);
    assert(unloadDirty.defaultPrevented && unloadDirty.returnValue === "", "magpie dirty unload did not prompt");
    env.el("magpie-edit-cancel").click();
    assert(env.unsavedDialog.open && !drawer.hidden, "unsaved dialog not shown for magpie cancel");
    assert(env.focusedId === "unsaved-continue", "magpie unsaved dialog focus not continue");
    env.el("unsaved-continue").click();
    await env.flush();
    assert(!env.unsavedDialog.open && !drawer.hidden, "magpie continue did not keep drawer open");
    assert(env.el("shell").hasAttribute("inert"), "magpie continue released inert while drawer remained open");
    assert(target.value === "https://new.example" && key.value === "sk-synthetic-harness-key", "magpie continue lost draft");
    env.el("magpie-edit-close").click();
    assert(env.unsavedDialog.open, "magpie close did not ask unsaved dialog");
    env.el("unsaved-discard").click();
    await env.flush();
    assert(!env.unsavedDialog.open && drawer.hidden && scrim.hidden, "magpie discard did not close drawer");
    assert(!env.el("shell").hasAttribute("inert"), "magpie discard did not restore page inert");
    var unloadClean = { type: "beforeunload", defaultPrevented: false, preventDefault: function () { this.defaultPrevented = true; } };
    env.window.dispatchEvent(unloadClean);
    assert(!unloadClean.defaultPrevented, "clean magpie unload still prompted");
    assert(target.value === "https://old.example", "magpie discard did not reset target");
    assert(key.value === "", "magpie discard did not clear key");
    assert(env.el("magpie-normalized-target").textContent === "https://old.example", "magpie discard did not reset normalized target");
    assert(env.focusedId === "open-magpie-edit", "magpie discard did not return focus");
    env.el("open-magpie-edit").click();
    assert(env.el("shell").hasAttribute("inert"), "magpie page not inert on reopened drawer");
    env.window.dispatchEvent({ type: "keydown", key: "Escape", preventDefault: function () {} });
    assert(drawer.hidden && scrim.hidden && !env.unsavedDialog.open, "magpie Esc did not close clean drawer");
    assert(!env.el("shell").hasAttribute("inert"), "magpie Esc did not restore page inert");
    assert(env.focusedId === "open-magpie-edit", "magpie Esc did not return focus to opener");
    assert(env.requests.length === 0, "drawer open/close triggered unexpected requests");
  });

  scenario("magpie edit drawer save submits target and key then reloads", async function () {
    var env = createEnv({ magpie: true });
    env.respond = function (req) {
      if (req.path === "/api/magpie/connection/preview") {
        return {
          status: 200,
          data: {
            target_valid: true,
            normalized_before: "https://old.example",
            normalized_after: "https://old.example",
            address_changed: false,
            requires_key: false,
            confirm_token: "",
            message: ""
          }
        };
      }
      if (req.path === "/api/magpie/connection/save") {
        return { status: 200, data: { status: { state: "takeover" } } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-magpie-edit").click();
    env.el("magpie-key").value = "sk-synthetic-harness-key";
    env.el("magpie-key").dispatchEvent({ type: "input" });
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(env.requestsTo("/api/magpie/connection/preview").length === 1, "drawer save preview missing");
    var saves = env.requestsTo("/api/magpie/connection/save");
    assert(saves.length === 1, "drawer save request missing");
    assert(saves[0].body.target === "https://old.example", "drawer save target wrong");
    assert(saves[0].body.api_key === "sk-synthetic-harness-key", "drawer save key wrong");
    assert(env.reloads === 1, "drawer save did not reload");
    assert(env.el("magpie-key").value === "", "drawer save did not clear key");
    assert(env.el("magpie-connection-form").getAttribute("data-dirty") === "false", "drawer save left dirty state");
  });

  scenario("magpie model search filters loaded rows locally without requests", async function () {
    var env = createEnv({ magpie: true });
    env.load();
    var result = env.el("magpie-models-result");
    var row1 = env.el("model-row-1", "TR");
    row1.setAttribute("data-magpie-model-row", "");
    row1.textContent = "example/model 示例模型";
    var row2 = env.el("model-row-2", "TR");
    row2.setAttribute("data-magpie-model-row", "");
    row2.textContent = "other/model 其他模型";
    var rows = [row1, row2];
    result.querySelectorAll = function (selector) {
      return selector === "[data-magpie-model-row]" ? rows : [];
    };
    var search = env.el("magpie-model-search");
    var empty = env.el("magpie-model-search-empty");
    search.value = "EXAMPLE";
    search.dispatchEvent({ type: "input" });
    assert(!row1.hidden && row2.hidden, "search did not filter case-insensitively");
    assert(empty.hidden, "empty message shown while a row matched");
    search.value = "no-such-model";
    search.dispatchEvent({ type: "input" });
    assert(row1.hidden && row2.hidden, "unmatched search left rows visible");
    assert(!empty.hidden, "no-match empty message not shown");
    search.value = "";
    search.dispatchEvent({ type: "input" });
    assert(!row1.hidden && !row2.hidden && empty.hidden, "clearing search did not restore rows");
    assert(env.requests.length === 0, "model search triggered network requests");
  });

  scenario("magpie server fragments keep new cost, M-token, and K-unit formats", async function () {
    var env = createEnv({ magpie: true });
    var queryHtml = '<div class="magpie-query"><table><tr data-magpie-period="30d"><td>近 30 天</td><td>159.51</td></tr></table><div id="magpie-top-models-content"><span>2318M tokens</span></div></div>';
    var modelsHtml = '<div class="magpie-models"><table><tr data-magpie-model-row><td>group/deepseek-v4.1-flash</td><td aria-label="上下文 1024K">1024K</td><td aria-label="最大输出 384K">384K</td></tr></table></div>';
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        return magpieFragmentResponse(queryHtml, "<p>M</p>", "<p>S</p>");
      }
      if (req.path === "/api/magpie/models/refresh" && req.method === "POST") {
        return magpieFragmentResponse("<p>Q</p>", modelsHtml, "<p>S</p>");
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("magpie-query-button").click();
    await env.flush();
    assertContains(env.el("magpie-query-result").innerHTML, "159.51", "formatted cost missing from query fragment");
    assertNotContains(env.el("magpie-query-result").innerHTML, "US$", "query fragment still showed US$ prefix");
    assertContains(env.el("magpie-query-result").innerHTML, "2318M tokens", "M-unit top model tokens missing from query fragment");
    clickMagpieRetry(env, "models");
    await env.flush();
    assertContains(env.el("magpie-models-result").innerHTML, "上下文 1024K", "K-unit context missing from models fragment");
    assertContains(env.el("magpie-models-result").innerHTML, "最大输出 384K", "K-unit max output missing from models fragment");
  });

  scenario("magpie MCP directory and hub load independently with scoped retry and focus", async function () {
    var env = createEnv({ magpie: true });
    var pending = {};
    env.respond = function (req) {
      if (req.path === "/api/magpie/mcp/directory" && req.method === "POST") {
        pending.directory = req;
        return { defer: true };
      }
      if (req.path === "/api/magpie/mcp/hub" && req.method === "POST") {
        pending.hub = req;
        return { defer: true };
      }
      return { status: 404, data: {} };
    };
    var page = env.el("magpie-page");
    page.setAttribute("data-auto-refresh", "true");
    page.setAttribute("data-query-status", "success");
    page.setAttribute("data-models-status", "success");
    page.setAttribute("data-mcp-directory-status", "none");
    page.setAttribute("data-mcp-hub-status", "none");
    page.setAttribute("data-magpie-state", "takeover");
    env.el("magpie-mcp-directory-title", "H3");
    env.load();
    await env.flush();
    assert(env.requestsTo("/api/magpie/mcp/directory").length === 1, "initial directory request missing");
    assert(env.requestsTo("/api/magpie/mcp/hub").length === 1, "initial hub request missing");
    assertContains(env.el("magpie-mcp-directory").innerHTML, "正在查询服务目录...", "directory loading text missing");
    assertContains(env.el("magpie-mcp-hub").innerHTML, "正在查询 Hub...", "hub loading text missing");

    pending.directory.resolve(200, {
      ok: true,
      failure: null,
      view: { status: { state: "takeover" }, mcp_directory: { at: "2026-12-31 10:00" } },
      directory_html: "<p>NEW_DIR</p>",
      hub_html: "<p>WRONG_HUB</p>",
      query_time: "2026-12-31 10:00"
    });
    await env.flush();
    assertContains(env.el("magpie-mcp-directory").innerHTML, "NEW_DIR", "directory fragment not applied");
    assertContains(env.el("magpie-mcp-query-time").textContent, "2026-12-31 10:00", "query time not applied");
    assert(env.el("magpie-mcp-query-time").hidden === false, "query time remained hidden");
    assertContains(env.el("magpie-mcp-hub").innerHTML, "正在查询 Hub...", "directory response replaced hub loading");
    assertNotContains(env.el("magpie-mcp-hub").innerHTML, "WRONG_HUB", "directory response applied hub fragment");
    assert(env.el("magpie-mcp-footnote").hidden === false, "footnote not shown after MCP result");

    pending.hub.resolve(200, {
      ok: true,
      failure: null,
      view: { status: { state: "takeover" }, mcp_hub: { reported: true } },
      directory_html: "<p>WRONG_DIR</p>",
      hub_html: "<p>NEW_HUB</p>",
      query_time: ""
    });
    await env.flush();
    assertContains(env.el("magpie-mcp-hub").innerHTML, "NEW_HUB", "hub fragment not applied");
    assertContains(env.el("magpie-mcp-directory").innerHTML, "NEW_DIR", "hub response clobbered directory result");
    assertNotContains(env.el("magpie-mcp-directory").innerHTML, "WRONG_DIR", "hub response applied directory fragment");
    assertContains(env.el("magpie-mcp-query-time").textContent, "2026-12-31 10:00", "hub response changed query time");

    var retry = env.el("mcp-directory-retry", "BUTTON");
    retry.setAttribute("data-magpie-retry", "mcp-directory");
    retry.setAttribute("aria-label", "重试服务目录查询");
    retry.parentNode = page;
    retry.focus();
    env.respond = function (req) {
      if (req.path === "/api/magpie/mcp/directory" && req.method === "POST") {
        pending.retry = req;
        return { defer: true };
      }
      return { status: 404, data: {} };
    };
    page.dispatchEvent({ type: "click", target: retry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/mcp/directory").length === 2, "scoped retry did not request directory");
    assert(env.requestsTo("/api/magpie/mcp/hub").length === 1, "directory retry requested hub");
    assert(retry.disabled === true, "retry button not disabled while pending");
    assert(retry.textContent === "重试中…", "retry button label not changed while pending");
    assertContains(env.el("magpie-mcp-directory").innerHTML, "NEW_DIR", "retry cleared old result before response");
    pending.retry.resolve(200, {
      ok: true,
      failure: null,
      view: { status: { state: "takeover" } },
      directory_html: "<p>RETRIED_DIR</p>",
      hub_html: "<p>WRONG_HUB</p>",
      query_time: "2026-12-31 10:05"
    });
    await env.flush();
    assertContains(env.el("magpie-mcp-directory").innerHTML, "RETRIED_DIR", "retried directory fragment not applied");
    assert(env.focusedId === "magpie-mcp-directory-title", "focus did not return to directory heading: " + env.focusedId);
  });

  scenario("magpie MCP results and time clear on connection action and ignore late response", async function () {
    var env = createEnv({ magpie: true });
    var pendingMCP = null;
    var pendingClear = null;
    env.respond = function (req) {
      if (req.path === "/api/magpie/mcp/directory" && req.method === "POST") {
        pendingMCP = req;
        return { defer: true };
      }
      if (req.path === "/api/magpie/connection/clear/confirm" && req.method === "POST") {
        return { status: 200, data: { confirm_token: "mcp-clear-token", message: "清除连接确认" } };
      }
      if (req.path === "/api/magpie/connection/clear" && req.method === "POST") {
        pendingClear = req;
        return { defer: true };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("magpie-mcp-directory").innerHTML = "<p>OLD_DIR</p>";
    env.el("magpie-mcp-query-time").textContent = "目录查询时间 2026-12-31 09:00";
    env.el("magpie-mcp-query-time").hidden = false;
    env.el("magpie-mcp-footnote").hidden = false;
    var page = env.el("magpie-page");
    var retry = env.el("mcp-directory-retry", "BUTTON");
    retry.setAttribute("data-magpie-retry", "mcp-directory");
    retry.parentNode = page;
    page.dispatchEvent({ type: "click", target: retry });
    await env.flush();
    assert(env.requestsTo("/api/magpie/mcp/directory").length === 1, "MCP request not started");
    env.el("magpie-clear").click();
    await env.flush();
    assert(env.magpieDialog.open, "clear confirm dialog not open");
    env.el("magpie-confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/magpie/connection/clear").length === 1, "clear request not sent");
    assertNotContains(env.el("magpie-mcp-directory").innerHTML, "OLD_DIR", "old directory remained after clear started");
    assertContains(env.el("magpie-mcp-hub").innerHTML, "", "hub content not cleared");
    assert(env.el("magpie-mcp-query-time").hidden === true, "query time remained visible after clear started");
    assert(env.el("magpie-mcp-footnote").hidden === true, "footnote remained visible after clear started");
    pendingMCP.resolve(200, {
      ok: true,
      failure: null,
      view: { status: { state: "takeover" }, mcp_directory: { at: "2026-12-31 09:00" } },
      directory_html: "<p>LATE_DIR</p>",
      hub_html: "<p>LATE_HUB</p>",
      query_time: "2026-12-31 09:00"
    });
    await env.flush();
    assertNotContains(env.el("magpie-mcp-directory").innerHTML, "LATE_DIR", "late response repopulated directory after clear");
    assertNotContains(env.el("magpie-mcp-hub").innerHTML, "LATE_HUB", "late response repopulated hub after clear");
    assert(env.el("magpie-mcp-query-time").hidden === true, "late response restored query time after clear");
    assert(env.el("magpie-mcp-footnote").hidden === true, "late response showed footnote after clear");
    pendingClear.resolve(200, { status: 200, data: { status: { state: "disabled" } } });
    await env.flush();
    assert(env.reloads === 1, "clear success did not reload");
  });

  // ---- Keyboard, drawer confirm, focus trap, and retry follow-up scenarios ----

  function windowKeydown(env, key, options) {
    options = options || {};
    var event = {
      type: "keydown",
      key: key,
      shiftKey: !!options.shiftKey,
      target: options.target,
      defaultPrevented: false,
      preventDefault: function () { this.defaultPrevented = true; }
    };
    env.window.dispatchEvent(event);
    return event;
  }

  function beforeUnloadEvent() {
    return {
      type: "beforeunload",
      defaultPrevented: false,
      preventDefault: function () { this.defaultPrevented = true; }
    };
  }

  function assertDrawerFocusLoop(env, drawerId, ids) {
    var drawer = env.el(drawerId);
    env.attachTo(drawerId, ids);
    var elements = ids.map(function (id) { return env.el(id); });
    var first = elements[0];
    var last = elements[elements.length - 1];

    last.focus();
    var tab = windowKeydown(env, "Tab", { target: last });
    assert(tab.defaultPrevented, drawerId + " Tab from last was not handled");
    assert(env.focusedId === first.id, drawerId + " Tab from last did not wrap to first: " + env.focusedId);
    assert(env.document.activeElement === first, drawerId + " activeElement did not move to first");
    assert(env.document.activeElement !== env.document.body, drawerId + " focus landed on body");

    first.focus();
    tab = windowKeydown(env, "Tab", { target: first, shiftKey: true });
    assert(tab.defaultPrevented, drawerId + " Shift+Tab from first was not handled");
    assert(env.focusedId === last.id, drawerId + " Shift+Tab from first did not wrap to last: " + env.focusedId);

    env.document.activeElement = env.document.body;
    tab = windowKeydown(env, "Tab", { target: env.document.body });
    assert(tab.defaultPrevented, drawerId + " Tab from body was not handled");
    assert(env.focusedId === first.id, drawerId + " Tab from body did not focus first: " + env.focusedId);
    assert(env.document.activeElement !== env.document.body, drawerId + " Tab from body left focus on body");

    env.document.activeElement = env.document.body;
    tab = windowKeydown(env, "Tab", { target: env.document.body, shiftKey: true });
    assert(tab.defaultPrevented, drawerId + " Shift+Tab from body was not handled");
    assert(env.focusedId === last.id, drawerId + " Shift+Tab from body did not focus last: " + env.focusedId);

    var only = elements[1];
    elements.forEach(function (el) {
      if (el !== only) {
        el.disabled = true;
      }
    });
    only.focus();
    tab = windowKeydown(env, "Tab", { target: only });
    assert(tab.defaultPrevented && env.focusedId === only.id, drawerId + " single focusable did not stay put on Tab");
    tab = windowKeydown(env, "Tab", { target: only, shiftKey: true });
    assert(tab.defaultPrevented && env.focusedId === only.id, drawerId + " single focusable did not stay put on Shift+Tab");
    elements.forEach(function (el) { el.disabled = false; });
    assert(env.el("shell").hasAttribute("inert"), drawerId + " focus trap removed shell inert");
  }

  scenario("multica drawer focus trap loops and skips dialog open", async function () {
    var env = createEnv();
    env.load();
    env.el("open-multica-edit").click();
    assertDrawerFocusLoop(env, "multica-edit-drawer", [
      "multica-edit-close", "multica-target", "multica-pat", "connection-discard", "connection-save"
    ]);
    env.el("multica-target").value = "https://changed.example";
    env.el("multica-target").dispatchEvent({ type: "input" });
    env.el("multica-edit-close").click();
    assert(env.unsavedDialog.open, "multica unsaved dialog not open for focus skip check");
    var target = env.el("multica-target");
    target.focus();
    var tab = windowKeydown(env, "Tab", { target: target });
    assert(!tab.defaultPrevented, "multica focus trap handled Tab while unsaved dialog was open");
    assert(env.focusedId === "multica-target", "multica focus trap moved focus while unsaved dialog was open");
    env.el("unsaved-discard").click();
    await env.flush();
    assert(env.el("multica-edit-drawer").hidden, "multica discard did not close drawer after focus check");
  });

  scenario("magpie drawer focus trap loops and skips dialog open", async function () {
    var env = createEnv({ magpie: true });
    env.load();
    env.el("open-magpie-edit").click();
    assertDrawerFocusLoop(env, "magpie-edit-drawer", [
      "magpie-edit-close", "magpie-target", "magpie-key", "magpie-edit-cancel", "magpie-save"
    ]);
    env.el("magpie-target").value = "https://changed.example";
    env.el("magpie-target").dispatchEvent({ type: "input" });
    env.el("magpie-edit-close").click();
    assert(env.unsavedDialog.open, "magpie unsaved dialog not open for focus skip check");
    var target = env.el("magpie-target");
    target.focus();
    var tab = windowKeydown(env, "Tab", { target: target });
    assert(!tab.defaultPrevented, "magpie focus trap handled Tab while unsaved dialog was open");
    assert(env.focusedId === "magpie-target", "magpie focus trap moved focus while unsaved dialog was open");
    env.el("unsaved-discard").click();
    await env.flush();
    assert(env.el("magpie-edit-drawer").hidden, "magpie discard did not close drawer after focus check");
  });

  scenario("multica scrim closes clean drawer and asks when dirty", async function () {
    var env = createEnv();
    env.load();
    var drawer = env.el("multica-edit-drawer");
    var scrim = env.el("multica-edit-scrim");
    env.el("open-multica-edit").click();
    scrim.click();
    assert(drawer.hidden && scrim.hidden, "multica scrim did not close clean drawer");
    assert(!env.el("shell").hasAttribute("inert"), "multica scrim close did not restore shell inert");
    assert(!env.unsavedDialog.open, "multica clean scrim close opened unsaved dialog");
    env.el("open-multica-edit").click();
    env.el("multica-target").value = "https://changed.example";
    env.el("multica-target").dispatchEvent({ type: "input" });
    scrim.click();
    assert(env.unsavedDialog.open && !drawer.hidden && !scrim.hidden, "multica dirty scrim click did not ask before closing");
    assert(env.focusedId === "unsaved-continue", "multica dirty scrim dialog focus wrong: " + env.focusedId);
    env.el("unsaved-discard").click();
    await env.flush();
    assert(drawer.hidden && scrim.hidden && !env.unsavedDialog.open, "multica dirty scrim discard did not close drawer");
    assert(env.el("multica-target").value === "https://example.test", "multica dirty scrim discard did not reset draft");
  });

  scenario("magpie scrim closes clean drawer and asks when dirty", async function () {
    var env = createEnv({ magpie: true });
    env.load();
    var drawer = env.el("magpie-edit-drawer");
    var scrim = env.el("magpie-edit-scrim");
    env.el("open-magpie-edit").click();
    scrim.click();
    assert(drawer.hidden && scrim.hidden, "magpie scrim did not close clean drawer");
    assert(!env.el("shell").hasAttribute("inert"), "magpie scrim close did not restore shell inert");
    assert(!env.unsavedDialog.open, "magpie clean scrim close opened unsaved dialog");
    env.el("open-magpie-edit").click();
    env.el("magpie-target").value = "https://changed.example";
    env.el("magpie-target").dispatchEvent({ type: "input" });
    scrim.click();
    assert(env.unsavedDialog.open && !drawer.hidden && !scrim.hidden, "magpie dirty scrim click did not ask before closing");
    assert(env.focusedId === "unsaved-continue", "magpie dirty scrim dialog focus wrong: " + env.focusedId);
    env.el("unsaved-discard").click();
    await env.flush();
    assert(drawer.hidden && scrim.hidden && !env.unsavedDialog.open, "magpie dirty scrim discard did not close drawer");
    assert(env.el("magpie-target").value === "https://old.example", "magpie dirty scrim discard did not reset draft");
  });

  scenario("multica beforeunload prompts only when dirty", async function () {
    var env = createEnv();
    env.load();
    var clean = beforeUnloadEvent();
    env.window.dispatchEvent(clean);
    assert(!clean.defaultPrevented, "multica clean page prompted beforeunload");
    env.el("open-multica-edit").click();
    env.el("multica-target").value = "https://changed.example";
    env.el("multica-target").dispatchEvent({ type: "input" });
    var dirty = beforeUnloadEvent();
    env.window.dispatchEvent(dirty);
    assert(dirty.defaultPrevented && dirty.returnValue === "", "multica dirty page did not prompt beforeunload");
    env.el("connection-discard").click();
    env.el("unsaved-discard").click();
    await env.flush();
    var cleanAgain = beforeUnloadEvent();
    env.window.dispatchEvent(cleanAgain);
    assert(!cleanAgain.defaultPrevented, "multica page still prompted after discarding edits");
  });

  function magpieConfirmResponder(env, token) {
    return function (req) {
      if (req.path === "/api/magpie/connection/preview" && req.method === "POST") {
        return {
          status: 200,
          data: {
            target_valid: true,
            normalized_before: "https://old.example",
            normalized_after: "https://new.example",
            address_changed: true,
            requires_key: true,
            confirm_token: token,
            message: "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。"
          }
        };
      }
      if (req.path === "/api/magpie/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/magpie/connection/save" && req.method === "POST") {
        return { status: 200, data: { status: { state: "takeover" } } };
      }
      return { status: 404, data: {} };
    };
  }

  function openMagpieAddressConfirm(env, token, markDirty) {
    env.respond = magpieConfirmResponder(env, token);
    env.load();
    env.el("open-magpie-edit").click();
    env.el("magpie-target").value = "https://new.example";
    if (markDirty) {
      env.el("magpie-target").dispatchEvent({ type: "input" });
    }
    env.el("magpie-key").value = "sk-synthetic-harness-key";
    if (markDirty) {
      env.el("magpie-key").dispatchEvent({ type: "input" });
    }
    env.el("magpie-connection-form").dispatchEvent({ type: "submit" });
  }

  scenario("magpie 保存确认框 + Esc", async function () {
    var env = createEnv({ magpie: true });
    openMagpieAddressConfirm(env, "confirm-esc-token", true);
    await env.flush();
    assert(env.magpieDialog.open, "magpie save confirm dialog not open");
    assert(!env.el("magpie-edit-drawer").hidden, "magpie drawer closed before confirm");
    var confirmTab = windowKeydown(env, "Tab", { target: env.el("magpie-target") });
    assert(!confirmTab.defaultPrevented, "magpie focus trap handled Tab while confirm open");
    windowKeydown(env, "Escape", { target: env.el("magpie-target") });
    assert(env.magpieDialog.open, "window Escape closed topmost magpie confirm dialog");
    assert(!env.el("magpie-edit-drawer").hidden, "window Escape closed magpie drawer while confirm open");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "window Escape saved magpie connection");
    env.magpieDialog.pressEscape();
    await env.flush();
    assert(!env.magpieDialog.open, "dialog Escape did not close magpie confirm dialog");
    assert(!env.el("magpie-edit-drawer").hidden, "dialog Escape closed magpie drawer too");
    var cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "confirm-esc-token", "dialog Escape did not cancel confirm token");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "cancelled confirm still saved magpie connection");
  });

  scenario("magpie 确认框挂着时放弃修改", async function () {
    var env = createEnv({ magpie: true });
    openMagpieAddressConfirm(env, "confirm-discard-token", true);
    await env.flush();
    assert(env.magpieDialog.open, "magpie save confirm dialog not open before discard");
    env.el("magpie-edit-cancel").click();
    assert(env.unsavedDialog.open, "magpie unsaved dialog not opened while confirm hanging");
    env.el("unsaved-discard").click();
    await env.flush();
    assert(!env.unsavedDialog.open && env.el("magpie-edit-drawer").hidden, "magpie discard did not close drawers");
    assert(!env.magpieDialog.open, "magpie discard did not close hanging confirm dialog");
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "magpie discard while confirm hanging still saved");
    var cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "confirm-discard-token", "magpie discard did not cancel hanging confirm token");
  });

  scenario("magpie 确认框挂着时修改草稿不保存", async function () {
    var env = createEnv({ magpie: true });
    openMagpieAddressConfirm(env, "confirm-draft-token", true);
    await env.flush();
    assert(env.magpieDialog.open, "magpie save confirm dialog not open before draft edit");
    env.el("magpie-target").value = "https://changed.example";
    env.el("magpie-target").dispatchEvent({ type: "input" });
    env.el("magpie-confirm-ok").click();
    await env.flush();
    assert(env.requestsTo("/api/magpie/connection/save").length === 0, "magpie save submitted after draft changed");
    var cancels = env.requestsTo("/api/magpie/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "confirm-draft-token", "draft change did not cancel confirm token");
  });

  scenario("multica 确认框 Esc 与关闭抽屉取消确认", async function () {
    var env = createEnv();
    var confirmCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/connection/clear/confirm" && req.method === "POST") {
        confirmCount++;
        return {
          status: 200,
          data: {
            confirm_token: "clear-confirm-" + confirmCount,
            preview: {
              profiles: ["main"],
              profile_login: true,
              profile_matches_web: true,
              daemon_impact: "",
              external_copies: ""
            }
          }
        };
      }
      if (req.path === "/api/multica/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { status: "cancelled", cancelled: true, expired: false } };
      }
      if (req.path === "/api/multica/connection/clear" && req.method === "POST") {
        return { status: 200, data: { ok: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-multica-edit").click();
    env.el("open-clear").click();
    await env.flush();
    assert(env.dialog.open, "multica clear confirm dialog not open");
    assert(!env.el("multica-edit-drawer").hidden, "multica drawer closed before confirm");
    windowKeydown(env, "Escape", { target: env.el("multica-target") });
    assert(env.dialog.open && !env.el("multica-edit-drawer").hidden, "multica window Escape closed confirm/drawer");
    var tab = windowKeydown(env, "Tab", { target: env.el("multica-target") });
    assert(!tab.defaultPrevented, "multica focus trap handled Tab while confirm open");
    env.dialog.pressEscape();
    await env.flush();
    assert(!env.dialog.open, "multica dialog Escape did not close confirm");
    assert(!env.el("multica-edit-drawer").hidden, "multica dialog Escape closed drawer too");
    var cancels = env.requestsTo("/api/multica/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "clear-confirm-1", "multica dialog Escape did not cancel token");
    assert(env.requestsTo("/api/multica/connection/clear").length === 0, "multica cancel still cleared connection");
    env.el("open-clear").click();
    await env.flush();
    assert(env.dialog.open, "multica second clear confirm dialog not open");
    env.el("connection-discard").click();
    await env.flush();
    assert(!env.dialog.open, "multica closing drawer did not close attached confirm dialog");
    assert(env.el("multica-edit-drawer").hidden, "multica drawer did not close");
    cancels = env.requestsTo("/api/multica/confirm/cancel");
    assert(cancels.length === 2 && cancels[1].body.confirm_token === "clear-confirm-2", "multica drawer close did not cancel attached confirm token");
    assert(env.requestsTo("/api/multica/connection/clear").length === 0, "multica drawer close still cleared connection");
  });

  scenario("multica preview rejection uses warn class and save clears preview", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/connection/preview" && req.method === "POST") {
        return { status: 400, data: { error: "预览被拒绝：合成原因" } };
      }
      if (req.path === "/api/multica/connection/save" && req.method === "POST") {
        return { status: 400, data: { error: "保存失败：合成原因" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("open-multica-edit").click();
    setTargetAndInput(env, "https://rejected.example");
    await env.advance(250);
    var preview = env.el("connection-preview");
    assert(!preview.hidden, "multica rejected preview was hidden");
    assertContains(preview.textContent, "预览被拒绝：合成原因", "multica rejected preview text missing");
    assert(preview.getAttribute("class") === "warn", "multica rejected preview did not use warn class");
    assert(env.el("connection-error").hidden, "multica rejected preview showed red error too");
    env.el("connection-form").dispatchEvent({ type: "submit" });
    await env.flush();
    assert(preview.hidden && preview.textContent === "", "multica save click did not clear preview box first");
    assert(!env.el("connection-error").hidden, "multica save failure red error hidden");
    assertContains(env.el("connection-error").textContent, "保存失败：合成原因", "multica save failure red error missing");
    assert(env.requestsTo("/api/multica/connection/save").length === 1, "multica save request missing");
  });

  scenario("overview startup retry 409 busy keeps running and polls server state", async function () {
    var env = createEnv({});
    env.el("magpie-card", "ARTICLE");
    var box = env.el("overview-magpie-startup", "DIV");
    box.setAttribute("data-overview-magpie-startup", "failed");
    box.textContent = "OLD_FAILURE";
    var retryCount = 0;
    var polls = 0;
    var stateAtPoll = "";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        retryCount++;
        return { status: 409, data: { error: "另一个操作正在进行，请稍后重试。" } };
      }
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        stateAtPoll = box.getAttribute("data-overview-magpie-startup");
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "",
            card_html: "<small>Magpie</small><strong>使用环境配置</strong><div id=\"overview-magpie-startup\">SERVER_BUSY_SUCCESS</div>"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var button = env.document.createElement("button");
    button.setAttribute("data-overview-magpie-retry", "startup");
    box.appendChild(button);
    env.el("magpie-card").dispatchEvent({ type: "click", target: button });
    await env.flush();
    assert(retryCount === 1, "overview busy retry request missing");
    assert(box.getAttribute("data-overview-magpie-startup") === "running", "overview 409 busy did not keep running state");
    assertContains(box.textContent, "正在重试启动自动配置", "overview 409 busy did not keep progress text");
    assertNotContains(box.textContent, "另一个操作正在进行", "overview 409 busy surfaced busy as failure");
    assertNotContains(box.textContent, "OLD_FAILURE", "overview 409 busy kept old failure");
    assert(polls === 0, "overview 409 busy polled before 2s");
    await env.advance(2000);
    assert(polls === 1, "overview 409 busy retry did not start polling");
    assert(stateAtPoll === "running", "overview 409 busy state was not running when polling began: " + stateAtPoll);
    assertContains(env.el("magpie-card").innerHTML, "SERVER_BUSY_SUCCESS", "overview 409 busy poll did not apply server state");
    await env.advance(10000);
    assert(polls === 1, "overview 409 busy polling did not stop after server success");
  });

  scenario("magpie startup retry 409 busy keeps running and polls server state", async function () {
    var env = createEnv({ magpie: true });
    var body = env.el("magpie-status-body");
    body.setAttribute("data-startup-render-status", "failed");
    body.innerHTML = "<div>OLD_FAILURE</div>";
    var retryCount = 0;
    var polls = 0;
    var stateAtPoll = "";
    env.respond = function (req) {
      if (req.path === "/api/magpie/startup-render/retry" && req.method === "POST") {
        retryCount++;
        return { status: 409, data: { error: "另一个操作正在进行，请稍后重试。" } };
      }
      if (req.path === "/api/magpie/startup-render" && req.method === "GET") {
        polls++;
        stateAtPoll = body.getAttribute("data-startup-render-status");
        return {
          status: 200,
          data: {
            ok: true,
            startup_render: { status: "success", detail: "已按环境变量自动配置工具，Claude 的密钥未写入。" },
            view: { status: { state: "inherited", label: "使用环境配置" }, startup_render: { status: "success" } },
            status_html: "<p>SERVER_BUSY_SUCCESS</p>",
            card_html: ""
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var button = env.document.createElement("button");
    button.setAttribute("data-magpie-retry", "startup");
    env.el("magpie-page").dispatchEvent({ type: "click", target: button });
    await env.flush();
    assert(retryCount === 1, "magpie busy retry request missing");
    assert(body.getAttribute("data-startup-render-status") === "running", "magpie 409 busy did not keep running state");
    assertContains(body.textContent, "正在重试启动自动配置", "magpie 409 busy did not keep progress text");
    assertNotContains(body.textContent, "另一个操作正在进行", "magpie 409 busy surfaced busy as failure");
    assertNotContains(body.textContent, "OLD_FAILURE", "magpie 409 busy kept old failure");
    assert(polls === 0, "magpie 409 busy polled before 2s");
    await env.advance(2000);
    assert(polls === 1, "magpie 409 busy retry did not start polling");
    assert(stateAtPoll === "running", "magpie 409 busy state was not running when polling began: " + stateAtPoll);
    assertContains(body.innerHTML, "SERVER_BUSY_SUCCESS", "magpie 409 busy poll did not apply server state");
    await env.advance(10000);
    assert(polls === 1, "magpie 409 busy polling did not stop after server success");
  });

  scenario("magpie query result updates title and gateway version", async function () {
    var env = createEnv({ magpie: true });
    var calls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        calls++;
        if (calls === 1) {
          return {
            status: 200,
            data: {
              ok: true,
              failure: null,
              query: null,
              models: null,
              view: { status: { state: "takeover", label: "已接管", mode: "takeover" }, target: "https://magpie.example" },
              status_html: "<p>STATUS</p>",
              query_html: "<div class=\"magpie-title-src\">QUERY_TITLE</div><div class=\"magpie-gateway-version-src\">v2.0</div><p>QUERY_OK</p>",
              models_html: "<p>M</p>"
            }
          };
        }
        return { status: 500, data: { error: "查询失败" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var queryResult = env.el("magpie-query-result");
    var titleLine = env.el("magpie-title-line");
    var version = env.el("magpie-gateway-version");
    queryResult.querySelector = function (selector) {
      if (this.innerHTML.indexOf("QUERY_OK") === -1) {
        return null;
      }
      if (selector === ".magpie-title-src") {
        return { innerHTML: '<i class="led ok"></i>密钥「新密钥」 · 2026-12-23 08:30 UTC 查询成功' };
      }
      if (selector === ".magpie-gateway-version-src") {
        return { textContent: "v2.0" };
      }
      return null;
    };
    env.el("magpie-query-button").click();
    await env.flush();
    assertContains(titleLine.innerHTML, "密钥「新密钥」", "query success did not update title line");
    assertNotContains(titleLine.innerHTML, "只读", "query title repeated readonly marker in title row");
    assert(version.textContent === "v2.0", "query success did not update gateway version: " + version.textContent);
    env.el("magpie-query-button").click();
    await env.flush();
    assert(titleLine.innerHTML === env.el("magpie-status-title-src").innerHTML, "query failure did not restore title line from status");
    assert(version.textContent === "查询失败", "query failure did not set gateway version to failure: " + version.textContent);
  });

  scenario("magpie query server failure sets gateway version to 查询失败", async function () {
    var env = createEnv({ magpie: true });
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        return { status: 500, data: { error: "服务端错误：合成查询失败" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var queryResult = env.el("magpie-query-result");
    var titleLine = env.el("magpie-title-line");
    var version = env.el("magpie-gateway-version");
    assert(version.textContent === "尚未查询", "initial gateway version was not 尚未查询: " + version.textContent);
    titleLine.innerHTML = "STALE_TITLE";
    env.el("magpie-query-button").click();
    await env.flush();
    assert(version.textContent === "查询失败", "server failure did not set gateway version to 查询失败: " + version.textContent);
    assert(titleLine.innerHTML === env.el("magpie-status-title-src").innerHTML, "server failure did not restore title line from status");
    var errorBox = queryResult.children[0];
    assert(errorBox && errorBox.className === "error", "server failure did not render local error box");
    assertContains(queryResult.textContent, "服务端错误：合成查询失败", "server failure message missing");
    assertNotContains(queryResult.textContent, "STALE_TOP", "server failure kept stale content");
    var retry = errorBox ? errorBox.children[1] : null;
    assert(retry && retry.getAttribute("data-magpie-retry") === "query", "server failure retry button missing");
    assert(retry.textContent === "重试", "server failure retry copy wrong: " + retry.textContent);
    assert(env.el("magpie-query-button").disabled === false, "query button stayed disabled after server failure");
  });

  scenario("magpie query ok:false response applies server failure fragments", async function () {
    var env = createEnv({ magpie: true });
    var failureReason = "Magpie 网关返回了服务端错误。";
    var statusHtml = '<p class="muted">STATUS_FROM_SERVER</p>';
    var queryHtml = '<div class="magpie-title-src" hidden>STATUS_TITLE_FROM_SERVER</div>' +
      '<div class="magpie-gateway-version-src" hidden>查询失败</div>' +
      '<div class="error card" role="alert"><p><b>服务端错误</b>：' + failureReason + '</p>' +
      '<p>下一步：请稍后重试。</p>' +
      '<button type="button" class="btn sm" data-magpie-retry="query">重试</button></div>';
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        return {
          status: 200,
          data: {
            ok: false,
            failure: { class: "服务端错误", reason: failureReason, next_step: "请稍后重试。" },
            query: null,
            models: null,
            view: { status: { state: "takeover", label: "已接管", mode: "takeover" }, target: "https://magpie.example" },
            status_html: statusHtml,
            query_html: queryHtml,
            models_html: ""
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var queryResult = env.el("magpie-query-result");
    var statusBody = env.el("magpie-status-body");
    var titleLine = env.el("magpie-title-line");
    var statusTitle = env.el("magpie-status-title-src");
    var version = env.el("magpie-gateway-version");
    titleLine.innerHTML = "STALE_TITLE";
    queryResult.querySelector = function (selector) {
      if (this.innerHTML !== queryHtml) {
        return null;
      }
      if (selector === ".magpie-title-src") {
        return { innerHTML: statusTitle.innerHTML };
      }
      if (selector === ".magpie-gateway-version-src") {
        return { textContent: "查询失败" };
      }
      return null;
    };
    env.el("magpie-query-button").click();
    await env.flush();
    assert(version.textContent === "查询失败", "server failure fragment did not set gateway version to 查询失败: " + version.textContent);
    assert(titleLine.innerHTML === statusTitle.innerHTML, "server failure fragment did not restore the status title line");
    assert(queryResult.innerHTML === queryHtml, "query result did not keep the server query_html fragment: " + queryResult.innerHTML);
    assertContains(queryResult.innerHTML, 'class="error card"', "server failure fragment missing the server error card");
    assertContains(queryResult.innerHTML, 'data-magpie-retry="query"', "server failure fragment missing retry button");
    assert(statusBody.innerHTML === statusHtml, "status body did not apply the server status_html: " + statusBody.innerHTML);
    assertNotContains(queryResult.innerHTML, "无法连接管理服务", "server failure fragment rendered the local connection error box");
    assertNotContains(statusBody.innerHTML, "无法连接管理服务", "server failure fragment rendered the local status connection error box");
    assert(env.el("magpie-query-button").disabled === false, "query button stayed disabled after server failure fragment");
    assert(env.el("magpie-query-button").textContent === "刷新", "query button label not restored after server failure fragment: " + env.el("magpie-query-button").textContent);
  });

  scenario("magpie query network failure sets gateway version to 查询失败", async function () {
    var env = createEnv({ magpie: true });
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        return { reject: new Error("synthetic network down") };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var queryResult = env.el("magpie-query-result");
    var titleLine = env.el("magpie-title-line");
    var version = env.el("magpie-gateway-version");
    assert(version.textContent === "尚未查询", "initial gateway version was not 尚未查询: " + version.textContent);
    titleLine.innerHTML = "STALE_TITLE";
    env.el("magpie-query-button").click();
    await env.flush();
    assert(version.textContent === "查询失败", "network failure did not set gateway version to 查询失败: " + version.textContent);
    assert(titleLine.innerHTML === env.el("magpie-status-title-src").innerHTML, "network failure did not restore title line from status");
    var errorBox = queryResult.children[0];
    assert(errorBox && errorBox.className === "error", "network failure did not render local error box");
    assertContains(queryResult.textContent, "无法连接管理服务，请重试。", "network failure message missing");
    assertNotContains(queryResult.textContent, "STALE_TOP", "network failure kept stale content");
    var retry = errorBox ? errorBox.children[1] : null;
    assert(retry && retry.getAttribute("data-magpie-retry") === "query", "network failure retry button missing");
    assert(retry.textContent === "重试", "network failure retry copy wrong: " + retry.textContent);
    assert(env.el("magpie-query-button").disabled === false, "query button stayed disabled after network failure");
  });

  scenario("Tab outside drawers and dialogs is left to browser default", async function () {
    var env = createEnv({ magpie: true });
    env.load();
    assert(env.el("multica-edit-drawer").hidden && env.el("magpie-edit-drawer").hidden, "drawers did not start hidden");
    assert(!env.unsavedDialog.open && !env.magpieDialog.open && !env.dialog.open, "dialogs did not start closed");
    var target = env.el("magpie-query-button");
    target.focus();
    var tab = windowKeydown(env, "Tab", { target: target });
    assert(!tab.defaultPrevented, "Tab with no drawer/dialog open was handled");
    assert(env.focusedId === "magpie-query-button" && env.document.activeElement === target, "Tab with no drawer/dialog open moved focus programmatically");
    var shiftTab = windowKeydown(env, "Tab", { target: target, shiftKey: true });
    assert(!shiftTab.defaultPrevented, "Shift+Tab with no drawer/dialog open was handled");
    assert(env.focusedId === "magpie-query-button" && env.document.activeElement === target, "Shift+Tab with no drawer/dialog open moved focus programmatically");
  });

  // ---- Tools sync (stage D) fixtures and helpers ----

  function syncToolName(tool) {
    if (tool === "dsh") { return "DSH"; }
    if (tool === "codex") { return "Codex"; }
    if (tool === "claude") { return "Claude Code"; }
    return tool || "";
  }

  function syncSourceView(extra) {
    var source = {
      mode: "inherited",
      mode_label: "使用环境配置",
      target: "https://magpie.example",
      key_configured: true,
      key_source: "环境变量",
      key_read_only: false,
      address_valid: true,
      query_ready: true,
      query_at: "2026-12-23T08:00:00Z",
      query_at_text: "12-23 08:00",
      query_at_title: "2026-12-23 08:00:00 UTC",
      query_at_datetime: "2026-12-23T08:00:00Z",
      models_ready: true,
      models_at: "2026-12-23T08:00:00Z",
      models_at_text: "12-23 08:00",
      models_at_title: "2026-12-23 08:00:00 UTC",
      models_at_datetime: "2026-12-23T08:00:00Z",
      models_count: 1
    };
    if (extra) {
      Object.keys(extra).forEach(function (key) { source[key] = extra[key]; });
    }
    return source;
  }

  function syncBaseView(extra) {
    var view = {
      entry: {
        ready: true, blocked: false, kind: "form", key_configured: true, key_read_only: false,
        query_ready: true, models_ready: true, address_valid: true, go_sync: true
      },
      source: syncSourceView(),
      pending: false,
      pending_sync: false,
      scope_confirmed: false,
      models: [{ id: "demo/base", name: "基础模型" }],
      dsh_profiles: ["multica"],
      dsh_profiles_available: true
    };
    if (extra) {
      Object.keys(extra).forEach(function (key) {
        if (key === "source") {
          Object.keys(extra.source).forEach(function (sourceKey) {
            view.source[sourceKey] = extra.source[sourceKey];
          });
        } else {
          view[key] = extra[key];
        }
      });
    }
    return view;
  }

  function syncFilePlan(path, changed, extra) {
    var file = {
      path: path,
      existed: true,
      changed: changed !== false,
      added: 0,
      updated: changed === false ? 0 : 1,
      retained: 0,
      rows: []
    };
    if (extra) {
      Object.keys(extra).forEach(function (key) { file[key] = extra[key]; });
    }
    return file;
  }

  function syncTargetPlan(tool, files, extra) {
    var changed = 0;
    for (var i = 0; i < files.length; i++) {
      if (files[i].changed) { changed++; }
    }
    var target = { tool: tool, files: files, changed_files: changed, key_status: "available" };
    if (extra) {
      Object.keys(extra).forEach(function (key) { target[key] = extra[key]; });
    }
    return target;
  }

  function syncPreviewFixture(targets, extra) {
    var list = targets || [];
    var changes = 0;
    var totalFiles = 0;
    var blocked = false;
    var toolNames = [];
    for (var i = 0; i < list.length; i++) {
      totalFiles += (list[i].files || []).length;
      changes += list[i].changed_files || 0;
      if (list[i].blocked) { blocked = true; }
      toolNames.push(list[i].tool);
    }
    var preview = {
      selection: { targets: toolNames, contents: ["models", "mcp"], default_model: "" },
      targets: list,
      warnings: [],
      key_status: "available",
      source: syncSourceView(),
      changes: changes,
      total_files: totalFiles,
      has_changes: changes > 0,
      blocked: blocked
    };
    if (extra) {
      Object.keys(extra).forEach(function (key) {
        if (key === "selection") {
          Object.keys(extra.selection).forEach(function (selectionKey) {
            preview.selection[selectionKey] = extra.selection[selectionKey];
          });
        } else {
          preview[key] = extra[key];
        }
      });
    }
    return preview;
  }

  function syncClaudeTarget(extra) {
    var target = syncTargetPlan("claude", [
      syncFilePlan("/home/ubuntu/.claude/settings.json", true, {
        updated: 1,
        rows: [{ kind: "mod", label: "ANTHROPIC_AUTH_TOKEN", secret: true }]
      }),
      syncFilePlan("/home/ubuntu/.claude.json", true, {
        updated: 1,
        rows: [{ kind: "mod", label: "mcpServers", new: "4 项" }]
      })
    ]);
    if (extra) {
      Object.keys(extra).forEach(function (key) { target[key] = extra[key]; });
    }
    return target;
  }

  function syncFullPreview() {
    return syncPreviewFixture([
      syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", true, {
        added: 1,
        updated: 0,
        rows: [{ kind: "add", label: "gateway" }]
      })]),
      syncTargetPlan("codex", [syncFilePlan("/home/ubuntu/.codex/config.toml", true, {
        updated: 1,
        rows: [{ kind: "mod", label: "base_url", old: "https://old.example", new: "https://magpie.example" }]
      })]),
      syncClaudeTarget()
    ], { selection: { targets: ["dsh", "codex", "claude"], contents: ["mcp"], default_model: "" } });
  }

  function syncTwoToolPreview() {
    return syncPreviewFixture([
      syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", true, {
        added: 1,
        updated: 0,
        rows: [{ kind: "add", label: "gateway" }]
      })]),
      syncTargetPlan("codex", [syncFilePlan("/home/ubuntu/.codex/config.toml", true, {
        updated: 1,
        rows: [{ kind: "mod", label: "base_url", old: "https://old.example", new: "https://magpie.example" }]
      })])
    ], { selection: { targets: ["dsh", "codex"], contents: ["mcp"], default_model: "" } });
  }

  function syncPreviewResponse(preview, token, extra) {
    var data = { preview: preview };
    if (token) { data.confirm_token = token; }
    if (extra) {
      Object.keys(extra).forEach(function (key) { data[key] = extra[key]; });
    }
    return { status: 200, data: data };
  }

  function syncReconcileView(extra) {
    var view = {
      at: "2026-12-23T08:30:00Z",
      at_text: "12-23 08:30",
      at_title: "2026-12-23 08:30:00 UTC",
      at_datetime: "2026-12-23T08:30:00Z",
      trigger: "startup",
      status: "ok",
      reason: "",
      next_step: "",
      action: "",
      summary: "已完成，无需变更",
      items: [],
      warnings: [],
      running: false
    };
    if (extra) {
      Object.keys(extra).forEach(function (key) { view[key] = extra[key]; });
    }
    return view;
  }

  function syncClaudeMCPView(extra) {
    var view = {
      synced: true,
      lost: false,
      message: "",
      next_step: "",
      action: ""
    };
    if (extra) {
      Object.keys(extra).forEach(function (key) { view[key] = extra[key]; });
    }
    return view;
  }

  function syncSteps(pairs) {
    var steps = [];
    for (var i = 0; i < pairs.length; i++) {
      steps.push({
        step: i + 1,
        tool: pairs[i].tool,
        name: syncToolName(pairs[i].tool),
        status: pairs[i].status,
        detail: pairs[i].detail || ""
      });
    }
    return steps;
  }

  function syncOperationObject(id, status, steps, result) {
    var op = {
      id: id,
      kind: "sync",
      status: status,
      steps: steps || [],
      created_at: "2026-12-23T08:30:00Z",
      updated_at: "2026-12-23T08:30:00Z"
    };
    if (result) { op.result = result; }
    return op;
  }

  function syncApplyRunning(id, tools) {
    var pairs = [];
    for (var i = 0; i < tools.length; i++) {
      pairs.push({ tool: tools[i], status: "pending" });
    }
    return {
      status: 200,
      data: { operation_id: id, operation: syncOperationObject(id, "running", syncSteps(pairs)) }
    };
  }

  function syncToolLabel(tool) {
    if (tool === "dsh") { return "DSH"; }
    if (tool === "codex") { return "Codex"; }
    if (tool === "claude") { return "Claude Code"; }
    return tool;
  }

  function syncItemDescription(item) {
    var name = syncToolLabel(item.tool);
    if (item.result === "pending") {
      return "连接中断，没有收到写入结果。请先核对工具文件，不要立即重试。";
    }
    if (item.result === "written") {
      if (item.tool === "claude") {
        var desc = "回读通过 · 生效未验证。运行中的任务没有中断，重启 " + name + " 后生效。";
        if (!item.files || item.files.length) {
          var files = item.files || ["/home/ubuntu/.claude/settings.json", "/home/ubuntu/.claude.json"];
          var shown = [];
          for (var i = 0; i < files.length; i++) {
            var index = String(files[i]).indexOf("/.claude");
            if (index !== -1) { shown.push("~" + String(files[i]).slice(index)); }
          }
          if (shown.length) { desc += "已写入明文 Key：" + shown.join("、") + "。"; }
          for (var j = 0; j < shown.length; j++) {
            if (/\.claude\.json$/.test(shown[j])) { desc += "容器内的 MCP 文件在容器重建后会丢失。"; break; }
          }
        }
        return desc;
      }
      var desc = "回读通过 · 配置已写入。";
      if (item.key_status === "available") {
        return desc + "任务密钥可用。运行中的任务没有中断，重启 " + name + " 后生效。";
      }
      desc += "任务密钥不可用。";
      if (item.key_detail) {
        var detail = String(item.key_detail);
        if (!/[。！？]$/.test(detail)) { detail += "。"; }
        desc += "原因：" + detail;
      }
      return desc + "请重新同步工具配置。运行中的任务没有中断，重启 " + name + " 后生效。";
    }
    if (item.result === "unchanged") {
      if (item.tool === "dsh" || item.tool === "codex") {
        var unchanged = "配置已写入；内容已是最新，文件没有改动。";
        if (item.key_status === "available") { return unchanged + "任务密钥可用。"; }
        unchanged += "任务密钥不可用。";
        if (item.key_detail) {
          var unchangedDetail = String(item.key_detail);
          if (!/[。！？]$/.test(unchangedDetail)) { unchangedDetail += "。"; }
          unchanged += "原因：" + unchangedDetail;
        }
        return unchanged + "请重新同步工具配置。";
      }
      return "内容已是最新，文件没有改动。";
    }
    if (item.result === "skipped") {
      return "暂不能写入，文件没有改动。";
    }
    if (item.result === "blocked") { return "暂不能写入，文件没有改动。"; }
    if (item.result === "unwritten") { return "写入失败。文件没有改动。"; }
    if (item.result === "recovered") { return "写入中途失败，已改动的原文件已恢复。"; }
    if (item.result === "restore_failed") { return "恢复失败，原文件没能恢复。"; }
    return "";
  }

  function syncItemNextStep(item) {
    if (item.result === "blocked") {
      return "修正后重新预览，或取消选择 " + syncToolLabel(item.tool) + "。";
    }
    if (item.result === "unwritten" || item.result === "recovered") {
      return "请检查目录权限、磁盘空间或文件占用情况后重试。";
    }
    if (item.result === "restore_failed") {
      return "请根据恢复失败的文件路径手动恢复原文件。";
    }
    return "";
  }

  function syncItemResult(tool, result, extra) {
    var item = { tool: tool, result: result, key_status: "available" };
    if (extra) {
      Object.keys(extra).forEach(function (key) { item[key] = extra[key]; });
    }
    if (!item.description) {
      item.description = syncItemDescription(item);
    }
    if (!item.next_step) {
      item.next_step = syncItemNextStep(item);
    }
    return item;
  }

  function syncDoneOperation(id, items, status) {
    var pairs = [];
    for (var i = 0; i < items.length; i++) {
      pairs.push({ tool: items[i].tool, status: items[i].result, detail: items[i].reason || "" });
    }
    var result = { status: status || "written", targets: items };
    return {
      status: 200,
      data: syncOperationObject(id, "done", syncSteps(pairs), result)
    };
  }

  function syncScriptedEnv(options) {
    options = options || {};
    var env = createEnv({ sync: options.sync || true });
    env.syncPreviews = 0;
    env.currentPreview = null;
    var fallbackPreview = function () {
      var preview = options.previewFixture ? options.previewFixture() : syncFullPreview();
      return preview;
    };
    env.respond = function (req) {
      if (req.path === "/api/sync" && req.method === "GET") {
        var view = options.view ? options.view(req) : syncBaseView();
        return { status: 200, data: view };
      }
      if (req.path === "/api/sync/preview" && req.method === "POST") {
        if (options.preview) {
          var handled = options.preview(req, env);
          if (handled) { return handled; }
        }
        var preview = env.currentPreview || fallbackPreview();
        if (req.body.confirm_token) {
          return syncPreviewResponse(preview, req.body.confirm_token, { unchanged: true });
        }
        env.currentPreview = preview;
        env.syncPreviews++;
        return syncPreviewResponse(preview, "sync-token-" + env.syncPreviews);
      }
      if (req.path === "/api/sync/apply" && req.method === "POST") {
        if (options.apply) { return options.apply(req, env); }
        return syncApplyRunning("op-sync-1", ["dsh", "codex", "claude"]);
      }
      if (req.path.indexOf("/api/sync/operations/") === 0) {
        if (options.poll) { return options.poll(req, env); }
        var id = req.path.slice("/api/sync/operations/".length);
        return syncDoneOperation(id, [syncItemResult("dsh", "written"), syncItemResult("codex", "written")]);
      }
      if (req.path === "/api/sync/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { cancelled: true } };
      }
      if (options.other) {
        var other = options.other(req, env);
        if (other) { return other; }
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };
    return env;
  }

  function syncSelect(env, targets, contents) {
    ["dsh", "codex", "claude"].forEach(function (tool) {
      env.el("sync-target-" + tool).checked = targets.indexOf(tool) !== -1;
    });
    ["models", "mcp"].forEach(function (content) {
      env.el("sync-content-" + content).checked = contents.indexOf(content) !== -1;
    });
    env.el("sync-content-models").dispatchEvent({ type: "change" });
  }

  async function syncPreviewAndCheck(env) {
    env.el("sync-preview-button").click();
    await env.flush();
    env.el("sync-check-scope").click();
    await env.flush();
  }

  // ---- Tools sync (stage D) scenarios ----

  function syncCollect(root, out) {
    out = out || [];
    if (!root) { return out; }
    out.push(root);
    var children = root.children || [];
    for (var i = 0; i < children.length; i++) {
      syncCollect(children[i], out);
    }
    return out;
  }

  function syncHasAttr(root, name, value) {
    var nodes = syncCollect(root);
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].getAttribute && nodes[i].getAttribute(name) === value) {
        return true;
      }
    }
    return false;
  }

  scenario("sync first entry preselects nothing and preview reasons follow order", async function () {
    var env = createEnv({ sync: true });
    env.respond = function () { return { status: 404, data: {} }; };
    env.load();
    var tools = ["dsh", "codex", "claude"];
    var contents = ["models", "mcp"];
    var i;
    for (i = 0; i < tools.length; i++) {
      assert(!env.el("sync-target-" + tools[i]).checked, "target " + tools[i] + " preselected on first entry");
    }
    for (i = 0; i < contents.length; i++) {
      assert(!env.el("sync-content-" + contents[i]).checked, "content " + contents[i] + " preselected on first entry");
    }
    assert(!env.el("sync-change-default").checked, "default model toggle preselected on first entry");
    assert(env.el("sync-default-model").value === "", "default model preselected on first entry");
    assert(!env.el("sync-default-row").hidden, "default model row hidden on first entry");
    assert(env.el("sync-default-model").disabled, "default model select enabled without toggle");
    assert(env.el("sync-scope-note").hidden, "scope note visible before first confirmation");
    assert(env.el("sync-preview-button").disabled, "preview button enabled without selection");
    assert(env.el("sync-scope-reason").textContent === "请至少选择一款工具。", "empty target reason: " + env.el("sync-scope-reason").textContent);

    env.el("sync-target-dsh").checked = true;
    env.el("sync-target-dsh").dispatchEvent({ type: "change" });
    assert(env.el("sync-scope-reason").textContent === "请至少选择一类同步内容。", "empty content reason: " + env.el("sync-scope-reason").textContent);
    assert(env.el("sync-preview-button").disabled, "preview enabled without content");

    env.el("sync-content-mcp").checked = true;
    env.el("sync-content-mcp").dispatchEvent({ type: "change" });
    assert(env.el("sync-scope-reason").textContent === "预览不会写入文件。", "ready reason: " + env.el("sync-scope-reason").textContent);
    assert(!env.el("sync-preview-button").disabled, "preview stayed disabled with MCP only");
    assert(env.el("sync-default-row").hidden, "MCP-only did not hide the default model row");
    assert(env.el("sync-default-model").disabled, "MCP-only enabled the default model select");

    env.el("sync-content-mcp").checked = false;
    env.el("sync-content-models").checked = true;
    env.el("sync-content-models").dispatchEvent({ type: "change" });
    assert(!env.el("sync-default-row").hidden, "models content did not show the default model row");
    assert(env.el("sync-scope-reason").textContent === "预览不会写入文件。", "models ready reason: " + env.el("sync-scope-reason").textContent);

    env.el("sync-change-default").checked = true;
    env.el("sync-change-default").dispatchEvent({ type: "change" });
    assert(env.el("sync-scope-reason").textContent === "请选择要切换到的默认模型。", "missing default model reason: " + env.el("sync-scope-reason").textContent);
    assert(env.el("sync-preview-button").disabled, "preview enabled without chosen default model");
    assert(!env.el("sync-default-model").disabled, "default model select stayed disabled after toggle");

    env.el("sync-default-model").value = "demo/base";
    env.el("sync-default-model").dispatchEvent({ type: "change" });
    assert(env.el("sync-scope-reason").textContent === "预览不会写入文件。", "chosen default model reason: " + env.el("sync-scope-reason").textContent);
    assert(!env.el("sync-preview-button").disabled, "preview stayed disabled with chosen default model");

    env.el("sync-content-models").checked = false;
    env.el("sync-content-mcp").checked = true;
    env.el("sync-content-mcp").dispatchEvent({ type: "change" });
    assert(env.el("sync-default-row").hidden, "switching back to MCP-only did not hide the default row");
    assert(env.el("sync-default-model").disabled, "switching back to MCP-only enabled the default select");
    assert(!env.el("sync-preview-button").disabled, "MCP-only selection disabled preview");
  });

  scenario("sync preview requires query and models snapshot", async function () {
    var env = createEnv({ sync: { queryReady: false, modelsReady: false } });
    env.respond = function () { return { status: 404, data: {} }; };
    env.load();
    env.el("sync-target-dsh").checked = true;
    env.el("sync-content-models").checked = true;
    env.el("sync-content-models").dispatchEvent({ type: "change" });
    assert(env.el("sync-scope-reason").textContent === "正在自动查询密钥，请稍候。", "no-query reason: " + env.el("sync-scope-reason").textContent);
    assert(env.el("sync-preview-button").disabled, "preview enabled before query");

    var env2 = createEnv({ sync: { queryReady: true, modelsReady: false } });
    env2.respond = function () { return { status: 404, data: {} }; };
    env2.load();
    env2.el("sync-target-dsh").checked = true;
    env2.el("sync-content-models").checked = true;
    env2.el("sync-content-models").dispatchEvent({ type: "change" });
    assert(env2.el("sync-scope-reason").textContent === "正在自动刷新模型目录，请稍候或只同步 MCP。", "no-models reason: " + env2.el("sync-scope-reason").textContent);
    assert(env2.el("sync-preview-button").disabled, "preview enabled without models snapshot");
    env2.el("sync-content-models").checked = false;
    env2.el("sync-content-mcp").checked = true;
    env2.el("sync-content-mcp").dispatchEvent({ type: "change" });
    assert(env2.el("sync-scope-reason").textContent === "预览不会写入文件。", "MCP-only reason without models: " + env2.el("sync-scope-reason").textContent);
    assert(!env2.el("sync-preview-button").disabled, "MCP-only did not allow preview without models snapshot");
  });

  scenario("sync preview renders cards, diff rows, blocked notice and back cancels token", async function () {
    var blockedCodex = {
      tool: "codex",
      blocked: true,
      blocked_class: "parse",
      blocked_path: "/home/ubuntu/.codex/config.toml",
      blocked_reason: "无法解析",
      changed_files: 0,
      files: [{
        path: "/home/ubuntu/.codex/config.toml", existed: true, changed: false, blocked: true,
        refusal: { class: "parse", path: "/home/ubuntu/.codex/config.toml", reason: "无法解析" }
      }]
    };
    var dsh = syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", true, {
      added: 1, updated: 0, retained: 2,
      rows: [
        { kind: "add", label: "gateway" },
        { kind: "mod", label: "base_url", old: "https://old.example", new: "https://magpie.example" },
        { kind: "mod", label: "api_key", secret: true }
      ]
    })], { key_status: "verification_required" });
    var preview = syncPreviewFixture([dsh, blockedCodex, syncClaudeTarget()], {
      selection: { targets: ["dsh", "codex", "claude"], contents: ["mcp"], default_model: "" }
    });
    var env = syncScriptedEnv({ previewFixture: function () { return preview; } });
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    var previewReqs = env.requestsTo("/api/sync/preview");
    assert(previewReqs.length === 1, "preview request count = " + previewReqs.length);
    assert(previewReqs[0].body.targets.join(",") === "dsh,codex,claude", "preview targets body = " + JSON.stringify(previewReqs[0].body));
    assert(previewReqs[0].body.contents.join(",") === "mcp", "preview contents body = " + JSON.stringify(previewReqs[0].body));
    assert(previewReqs[0].body.default_model === "", "preview default model body = " + JSON.stringify(previewReqs[0].body));
    assert(env.el("sync-step-scope").hidden && !env.el("sync-step-preview").hidden, "preview step not shown");
    assertContains(env.el("sync-preview-summary").textContent, "https://magpie.example · DSH、Codex、Claude Code · MCP · 保留默认模型", "preview summary");
    var notice = env.el("sync-preview-notice");
    assert(!notice.hidden, "blocked notice stayed hidden");
    assertContains(notice.textContent, "Codex 暂不能写入：~/.codex/config.toml 无法解析。", "blocked notice reason");
    assertContains(notice.textContent, "可以取消选择 Codex，或修复后重新预览；DSH、Claude Code 不受影响。", "blocked notice unaffected tools");
    var cards = env.el("sync-preview-cards");
    var cardsText = cards.textContent;
    assert(cards.children.length === 3, "preview cards = " + cards.children.length);
    var expected = [
      "DSH", "Codex", "Claude Code",
      "1 个文件有变化", "暂不能写入",
      "~/.dsh/profiles/multica/cordis.patch.yml", "容器内用户配置", "仅容器内",
      "新增 1", "新增　gateway", "https://old.example → https://magpie.example",
      "凭据将更新（明文）",
      "任务密钥可用性：需重新同步。请在配置同步页重新预览并写入 DSH、Codex，回读通过后新启动的任务才会取得密钥。",
      "将写入明文 Key：~/.claude/settings.json、~/.claude.json。容器内的 MCP 文件在容器重建后会丢失。"
    ];
    for (var j = 0; j < expected.length; j++) {
      assertContains(cardsText, expected[j], "preview card copy[" + j + "]=" + expected[j]);
    }
    assertNotContains(cardsText, "待授权", "Claude preview card still shows pending authorization badge");
    assert(syncHasAttr(cards, "data-sync-blocked", "true"), "blocked file row missing data-sync-blocked");
    assert(syncHasAttr(cards, "data-sync-refusal", "parse"), "blocked file row missing refusal tag");
    assert(env.el("sync-preview-bar-text").textContent === "2 款工具 · 3 个文件有变化；另有 1 款暂不能写入。预览不会写入文件。部分工具的任务密钥需重新核对。", "preview bar text: " + env.el("sync-preview-bar-text").textContent);
    assert(!env.el("sync-check-scope").hidden && !env.el("sync-check-scope").disabled, "check scope button not available");

    env.el("sync-back-scope").click();
    await env.flush();
    assert(!env.el("sync-step-scope").hidden && env.el("sync-step-preview").hidden, "back did not return to scope");
    var cancels = env.requestsTo("/api/sync/confirm/cancel");
    assert(cancels.length === 1, "back did not cancel the preview token: " + cancels.length);
    assert(cancels[0].body.confirm_token === "sync-token-1", "cancel used wrong token: " + JSON.stringify(cancels[0].body));
    assert(env.el("sync-preview-cards").textContent === "", "back did not clear preview cards");
  });

  scenario("sync preview marks deferred Codex catalog as generated on write", async function () {
    var codex = syncTargetPlan("codex", [
      syncFilePlan("/home/ubuntu/.codex/config.toml", true, {
        updated: 1,
        rows: [{ kind: "mod", label: "base_url", old: "https://old.example", new: "https://magpie.example" }]
      }),
      syncFilePlan("/home/ubuntu/.codex/models.json", true, {
        existed: false, added: 0, updated: 0, generate_on_write: true, note: "写入时生成"
      })
    ]);
    var preview = syncPreviewFixture([codex], { selection: { targets: ["codex"], contents: ["models", "mcp"], default_model: "" } });
    var env = syncScriptedEnv({ previewFixture: function () { return preview; } });
    env.load();
    syncSelect(env, ["codex"], ["models", "mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    var cards = env.el("sync-preview-cards");
    var text = cards.textContent;
    assertContains(text, "~/.codex/models.json", "deferred catalog path");
    assertContains(text, "新增", "deferred catalog new tag");
    assertContains(text, "写入时生成", "deferred catalog note");
    assert(!syncHasAttr(cards, "data-sync-blocked", "true"), "deferred catalog marked blocked");
    var deferredRow = null;
    var nodes = syncCollect(cards);
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].getAttribute && nodes[i].getAttribute("data-sync-file") === "/home/ubuntu/.codex/models.json") {
        deferredRow = nodes[i];
      }
    }
    assert(deferredRow !== null, "deferred catalog file row missing");
    assertContains(deferredRow.textContent, "新增", "deferred row tag");
    assertContains(deferredRow.textContent, "写入时生成", "deferred row note");
    assert(!deferredRow.textContent || deferredRow.textContent.indexOf("有变化") === -1, "deferred catalog showed generic changed tag");
  });

  scenario("sync preview with no changes hides confirm button", async function () {
    var preview = syncPreviewFixture([
      syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", false)])
    ], { selection: { targets: ["dsh"], contents: ["mcp"], default_model: "" } });
    var env = syncScriptedEnv({
      preview: function (req) {
        if (req.path === "/api/sync/preview" && req.method === "POST" && !req.body.confirm_token) {
          return syncPreviewResponse(preview, "");
        }
        return null;
      }
    });
    env.load();
    syncSelect(env, ["dsh"], ["mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    assert(env.el("sync-preview-bar-text").textContent === "所选工具都已是最新，没有需要写入的变化。", "no-change bar text: " + env.el("sync-preview-bar-text").textContent);
    assert(env.el("sync-check-scope").hidden && env.el("sync-check-scope").disabled, "confirm button visible with no changes");
    assertContains(env.el("sync-preview-cards").textContent, "已是最新", "no-change card badge");
    assertContains(env.el("sync-preview-cards").textContent, "内容已是最新，文件没有改动。", "no-change card note");
    env.el("sync-back-scope").click();
    await env.flush();
    assert(env.requestsTo("/api/sync/confirm/cancel").length === 0, "no-change preview canceled a token");
  });

  scenario("sync unchanged recheck rotates token and cancels previous token first", async function () {
    var env = syncScriptedEnv({
      preview: function (req) {
        if (req.path === "/api/sync/preview" && req.method === "POST") {
          if (!req.body.confirm_token) {
            return syncPreviewResponse(syncFullPreview(), "sync-token-1");
          }
          return syncPreviewResponse(syncFullPreview(), "sync-token-2", { unchanged: true });
        }
        return null;
      }
    });
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["models", "mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    env.el("sync-check-scope").click();
    await env.flush();
    var checkReqs = env.requestsTo("/api/sync/preview");
    assert(checkReqs.length === 2 && checkReqs[1].body.confirm_token === "sync-token-1", "check token = " + JSON.stringify(checkReqs));
    assert(env.syncDialog.open, "rotated unchanged check did not open confirm dialog");
    var cancels = env.requestsTo("/api/sync/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "sync-token-1", "old token was not canceled before storing rotated token: " + JSON.stringify(cancels));
    env.el("sync-confirm-back").click();
    await env.flush();
    var afterBack = env.requestsTo("/api/sync/confirm/cancel");
    assert(afterBack.length === 2 && afterBack[1].body.confirm_token === "sync-token-2", "rotated token not canceled on back: " + JSON.stringify(afterBack));
    assert(!env.syncDialog.open, "back did not close rotated-token dialog");
  });

  scenario("sync 核对写入范围 unchanged opens confirm and changed re-previews", async function () {
    var env = syncScriptedEnv();
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    var first = env.requestsTo("/api/sync/preview");
    assert(first.length === 1, "initial preview requests = " + first.length);
    assert(first[0].body.confirm_token === undefined, "initial preview unexpectedly sent confirm_token");
    env.el("sync-check-scope").click();
    await env.flush();
    var checked = env.requestsTo("/api/sync/preview");
    assert(checked.length === 2, "check did not re-post preview: " + checked.length);
    assert(checked[1].body.confirm_token === "sync-token-1", "check re-post token = " + JSON.stringify(checked[1].body));
    assert(checked[1].body.targets.join(",") === "dsh,codex,claude", "check targets = " + JSON.stringify(checked[1].body));
    assert(checked[1].body.contents.join(",") === "mcp", "check contents = " + JSON.stringify(checked[1].body));
    assert(env.syncDialog.open, "unchanged check did not open confirm dialog");
    assert(env.el("shell").hasAttribute("inert"), "confirm dialog did not set shell inert");
    assert(env.focusedId === "sync-confirm-back", "default focus = " + env.focusedId);
    assert(!env.el("sync-step-preview").hidden, "preview step left visible state behind dialog");
    assert(env.el("sync-step-result").hidden, "result step shown behind dialog");
    env.el("sync-confirm-back").click();
    await env.flush();
    assert(!env.syncDialog.open, "back did not close confirm dialog");
    assert(!env.el("shell").hasAttribute("inert"), "back did not release shell inert");
    var cancels = env.requestsTo("/api/sync/confirm/cancel");
    assert(cancels.length === 1, "back cancel requests = " + cancels.length);
    assert(cancels[0].body.confirm_token === "sync-token-1", "back cancel token = " + JSON.stringify(cancels[0].body));
    assert(!env.el("sync-step-preview").hidden && env.el("sync-step-scope").hidden, "back did not stay on preview");

    var changedMessage = "来源或文件有变化，已重新预览，请核对。";
    var changedPreview = syncPreviewFixture([
      syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", true, {
        added: 1, updated: 0, retained: 1, rows: [{ kind: "add", label: "gateway" }]
      })]),
      syncTargetPlan("codex", [syncFilePlan("/home/ubuntu/.codex/config.toml", false)]),
      syncTargetPlan("claude", [
        syncFilePlan("/home/ubuntu/.claude/settings.json", false),
        syncFilePlan("/home/ubuntu/.claude.json", false)
      ])
    ], { selection: { targets: ["dsh", "codex", "claude"], contents: ["mcp"], default_model: "" } });
    var tokenChecks = 0;
    var env2 = syncScriptedEnv({
      preview: function (req) {
        if (req.path === "/api/sync/preview" && req.method === "POST" && req.body.confirm_token) {
          tokenChecks++;
          if (tokenChecks === 1) {
            return syncPreviewResponse(changedPreview, "sync-token-b", { message: changedMessage });
          }
          return syncPreviewResponse(changedPreview, req.body.confirm_token, { unchanged: true });
        }
        return null;
      }
    });
    env2.load();
    syncSelect(env2, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env2);
    assert(!env2.syncDialog.open, "changed check opened confirm dialog");
    assert(!env2.el("shell").hasAttribute("inert"), "changed check left shell inert");
    assert(!env2.el("sync-step-preview").hidden && env2.el("sync-step-scope").hidden, "changed check did not stay on preview");
    assert(env2.el("sync-preview-bar-text").textContent === changedMessage, "changed bar message: " + env2.el("sync-preview-bar-text").textContent);
    assertContains(env2.el("sync-preview-cards").textContent, "内容已是最新，文件没有改动。", "changed preview did not render new cards");
    var env2Reqs = env2.requestsTo("/api/sync/preview");
    assert(env2Reqs.length === 2, "changed preview request count = " + env2Reqs.length);
    assert(env2Reqs[0].body.confirm_token === undefined && env2Reqs[1].body.confirm_token === "sync-token-1", "changed check tokens = " + JSON.stringify(env2Reqs));
    assert(!env2.el("sync-check-scope").hidden && !env2.el("sync-check-scope").disabled, "check button unavailable after changed preview");
    env2.el("sync-check-scope").click();
    await env2.flush();
    var env2After = env2.requestsTo("/api/sync/preview");
    assert(env2After.length === 3, "second check request count = " + env2After.length);
    assert(env2After[2].body.confirm_token === "sync-token-b", "second check did not use new token: " + JSON.stringify(env2After[2].body));
    assert(env2.syncDialog.open, "second unchanged check did not open dialog");
    env2.el("sync-confirm-back").click();
    await env2.flush();
    var env2Cancels = env2.requestsTo("/api/sync/confirm/cancel");
    assert(env2Cancels.length === 2 && env2Cancels[0].body.confirm_token === "sync-token-1" && env2Cancels[1].body.confirm_token === "sync-token-b", "changed token was not canceled: " + JSON.stringify(env2Cancels));
    assert(!env2.syncDialog.open && !env2.el("shell").hasAttribute("inert"), "second dialog back did not clean up");
  });

  scenario("sync preview expired 409 automatically re-previews", async function () {
    var fresh = 0;
    var env = syncScriptedEnv({
      preview: function (req) {
        if (req.path === "/api/sync/preview" && req.method === "POST") {
          if (req.body.confirm_token) {
            return { status: 409, data: { code: "confirm_expired", error: "确认已过期，请重新预览。" } };
          }
          fresh++;
          if (fresh === 2) {
            return syncPreviewResponse(syncTwoToolPreview(), "sync-token-2");
          }
        }
        return null;
      }
    });
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    env.el("sync-check-scope").click();
    await env.flush();
    var reqs = env.requestsTo("/api/sync/preview");
    assert(reqs.length === 3, "expired check preview requests = " + reqs.length + " " + JSON.stringify(reqs));
    assert(reqs[0].body.confirm_token === undefined, "first request token = " + JSON.stringify(reqs[0].body));
    assert(reqs[1].body.confirm_token === "sync-token-1", "expired check token = " + JSON.stringify(reqs[1].body));
    assert(reqs[2].body.confirm_token === undefined, "auto re-preview unexpectedly sent token: " + JSON.stringify(reqs[2].body));
    assert(reqs[2].body.targets.join(",") === "dsh,codex,claude", "auto re-preview selection = " + JSON.stringify(reqs[2].body));
    assert(!env.syncDialog.open, "expired check opened confirm dialog");
    assert(!env.el("shell").hasAttribute("inert"), "expired check left shell inert");
    assert(!env.el("sync-step-preview").hidden && env.el("sync-step-scope").hidden, "expired check left preview step");
    assert(env.el("sync-preview-bar-text").textContent === "确认已过期，已重新预览，请核对。", "expired check message: " + env.el("sync-preview-bar-text").textContent);
    assert(env.el("sync-preview-cards").children.length === 2, "fresh preview cards = " + env.el("sync-preview-cards").children.length);
    assert(!env.el("sync-check-scope").hidden && !env.el("sync-check-scope").disabled, "check unavailable after automatic re-preview");
    env.el("sync-back-scope").click();
    await env.flush();
    var cancels = env.requestsTo("/api/sync/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "sync-token-2", "fresh token not canceled: " + JSON.stringify(cancels));
  });

  scenario("sync confirm writes Claude without separate consent", async function () {
    var env = syncScriptedEnv();
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env);
    assert(env.syncDialog.open, "dialog not open for confirm test");
    assert(env.elements["sync-claude-consent"] === undefined, "separate Claude consent block rendered");
    assert(env.elements["sync-claude-checkbox"] === undefined, "separate Claude consent checkbox rendered");
    assertContains(env.el("sync-confirm-range").textContent, "https://magpie.example · DSH、Codex、Claude Code · MCP · 保留默认模型", "confirm range");
    assert(env.el("sync-confirm-files").textContent === "写入 DSH、Codex、Claude Code 的 4 个文件。不中断运行中的任务，重启工具后生效。", "confirm files: " + env.el("sync-confirm-files").textContent);
    assert(env.el("sync-confirm-blocked").hidden, "confirm blocked hidden text shown");
    assert(env.el("sync-confirm-impact").textContent === "写入 3 款工具的 4 个文件。", "impact: " + env.el("sync-confirm-impact").textContent);
    assert(env.el("sync-confirm-submit").textContent === "确认写入 3 款工具 →", "submit: " + env.el("sync-confirm-submit").textContent);
    assert(!env.el("sync-confirm-submit").disabled, "submit disabled with writable targets");
    var prevented = env.syncDialog.pressEscape();
    assert(prevented, "dialog Esc was not prevented");
    await env.flush();
    await env.advance(0);
    assert(!env.syncDialog.open, "Esc did not close confirm dialog");
    assert(!env.el("shell").hasAttribute("inert"), "Esc did not release shell inert");
    assert(!env.el("sync-step-preview").hidden && env.el("sync-step-scope").hidden, "Esc did not return to preview");
    var cancels = env.requestsTo("/api/sync/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "sync-token-1", "Esc cancel: " + JSON.stringify(cancels));

    var twoTarget = syncScriptedEnv({ previewFixture: function () { return syncTwoToolPreview(); } });
    twoTarget.load();
    syncSelect(twoTarget, ["dsh", "codex"], ["mcp"]);
    await syncPreviewAndCheck(twoTarget);
    assert(twoTarget.syncDialog.open, "two-tool dialog not open");
    assert(twoTarget.el("sync-confirm-impact").textContent === "写入 2 款工具的 2 个文件。", "two-tool impact: " + twoTarget.el("sync-confirm-impact").textContent);
    assert(twoTarget.el("sync-confirm-submit").textContent === "确认写入 2 款工具 →", "two-tool submit: " + twoTarget.el("sync-confirm-submit").textContent);
    assert(!twoTarget.el("sync-confirm-submit").disabled, "two-tool submit disabled");
    twoTarget.syncDialog.nativeClose();
    await twoTarget.flush();
    assert(!twoTarget.syncDialog.open, "native close did not close confirm dialog");
    assert(!twoTarget.el("shell").hasAttribute("inert"), "native close did not release shell inert");
    var twoCancels = twoTarget.requestsTo("/api/sync/confirm/cancel");
    assert(twoCancels.length === 1 && twoCancels[0].body.confirm_token === "sync-token-1", "native close cancel: " + JSON.stringify(twoCancels));

    var claudePreview = syncPreviewFixture([syncClaudeTarget()], {
      selection: { targets: ["claude"], contents: ["mcp"], default_model: "" }
    });
    var claudeEnv = syncScriptedEnv({ previewFixture: function () { return claudePreview; } });
    claudeEnv.load();
    syncSelect(claudeEnv, ["claude"], ["mcp"]);
    await syncPreviewAndCheck(claudeEnv);
    assert(claudeEnv.syncDialog.open, "Claude-only dialog not open");
    assert(claudeEnv.el("sync-confirm-impact").textContent === "写入 1 款工具的 2 个文件。", "Claude-only impact: " + claudeEnv.el("sync-confirm-impact").textContent);
    assert(!claudeEnv.el("sync-confirm-submit").disabled, "Claude-only submit disabled");
    assert(claudeEnv.el("sync-confirm-submit").textContent === "确认写入 1 款工具 →", "Claude-only submit: " + claudeEnv.el("sync-confirm-submit").textContent);
  });

  scenario("sync apply double click writes once with inert dialog and progress result", async function () {
    var polls = 0;
    var env = syncScriptedEnv({
      poll: function (req) {
        polls++;
        var id = req.path.slice("/api/sync/operations/".length);
        if (polls === 1) {
          return { status: 200, data: syncOperationObject(id, "running", syncSteps([
            { tool: "dsh", status: "writing" },
            { tool: "codex", status: "pending" },
            { tool: "claude", status: "pending" }
          ])) };
        }
        return syncDoneOperation(id, [
          syncItemResult("dsh", "written"),
          syncItemResult("codex", "written"),
          syncItemResult("claude", "written")
        ]);
      }
    });
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env);
    assert(env.syncDialog.open, "dialog not open before apply");
    env.el("sync-confirm-submit").click();
    env.el("sync-confirm-submit").click();
    await env.flush();
    var applies = env.requestsTo("/api/sync/apply");
    assert(applies.length === 1, "double click issued apply " + applies.length + " times");
    assert(applies[0].body.confirm_token === "sync-token-1", "apply token = " + JSON.stringify(applies[0].body));
    assert(applies[0].body.claude_consent === undefined, "apply body = " + JSON.stringify(applies[0].body));
    assert(env.syncDialog.open, "dialog closed while writing");
    assert(env.el("sync-confirm-title").textContent === "正在写入…", "writing title: " + env.el("sync-confirm-title").textContent);
    assert(env.el("sync-confirm-static").hidden, "static confirm content visible while writing");
    assert(!env.el("sync-confirm-writing").hidden, "writing block hidden while writing");
    assert(env.el("sync-confirm-back").disabled, "back enabled while writing");
    assert(env.el("sync-confirm-submit").disabled, "submit enabled while writing");
    assert(env.el("shell").hasAttribute("inert"), "shell not inert while writing");
    assertContains(env.el("sync-write-steps").textContent, "DSH写入中…", "initial write step DSH");
    assertContains(env.el("sync-write-steps").textContent, "Codex等待", "initial write step Codex");
    assertContains(env.el("sync-write-steps").textContent, "Claude Code等待", "initial write step Claude");
    assert(env.requestsTo("/api/sync/operations/op-sync-1").length === 1, "immediate poll count = " + env.requestsTo("/api/sync/operations/op-sync-1").length);
    env.syncDialog.pressEscape();
    windowKeydown(env, "Escape", { target: env.el("body") });
    env.el("sync-confirm-back").click();
    env.el("sync-confirm-submit").click();
    await env.flush();
    assert(env.syncDialog.open, "writing dialog closed from Esc/buttons");
    assert(env.requestsTo("/api/sync/apply").length === 1, "inert writing dialog issued another apply");
    assert(env.requestsTo("/api/sync/operations/op-sync-1").length === 1, "inert writing dialog triggered extra poll: " + env.requestsTo("/api/sync/operations/op-sync-1").length);
    assert(env.el("sync-step-result").hidden, "result shown before polling completed");
    await env.advance(500);
    assert(polls === 2, "poll count after advance = " + polls);
    assert(!env.syncDialog.open, "done operation did not close dialog");
    assert(!env.el("shell").hasAttribute("inert"), "done operation left shell inert");
    assert(!env.el("sync-step-result").hidden && env.el("sync-step-scope").hidden && env.el("sync-step-preview").hidden, "result step not shown");
    assert(env.el("sync-result-body").children.length === 3, "result rows = " + env.el("sync-result-body").children.length);
    var resultText = env.el("sync-result-body").textContent;
    assertContains(resultText, "DSH", "result DSH");
    assertContains(resultText, "Codex", "result Codex");
    assertContains(resultText, "Claude Code", "result Claude");
    assertContains(resultText, "已写入", "result written badge");
    assertContains(resultText, "回读通过", "result readback copy");
    assertContains(resultText, "容器内的 MCP 文件在容器重建后会丢失。", "result Claude container note");
    assert(env.el("sync-result-bar-text").textContent === "DSH 已写入；Codex 已写入；Claude Code 已写入", "result bar: " + env.el("sync-result-bar-text").textContent);
    assert(env.el("sync-result-refresh").hidden, "refresh visible on settled result");
    assert(env.el("sync-result-retry").hidden, "retry visible on written result");
    assertContains(env.el("sync-title-line").textContent, "3 款已写入", "header result summary");
    assert(env.el("sync-page").getAttribute("data-scope-confirmed") === "true", "scope not confirmed after result");
    assert(!env.el("sync-scope-note").hidden, "scope note hidden after result");
    assert(env.requestsTo("/api/sync/confirm/cancel").length === 0, "applied token canceled");
  });

  scenario("sync apply 409 another write keeps dialog open with error", async function () {
    var env = syncScriptedEnv({
      apply: function () {
        return { status: 409, data: { error: "另一个操作正在进行，请稍后重试。" } };
      }
    });
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env);
    env.el("sync-confirm-submit").click();
    await env.flush();
    assert(env.requestsTo("/api/sync/apply").length === 1, "apply count = " + env.requestsTo("/api/sync/apply").length);
    assert(env.syncDialog.open, "busy 409 closed confirm dialog");
    assert(env.el("sync-confirm-title").textContent === "确认写入工具配置？", "busy 409 changed title: " + env.el("sync-confirm-title").textContent);
    assert(!env.el("sync-confirm-static").hidden && env.el("sync-confirm-writing").hidden, "busy 409 did not restore static confirm view");
    assert(!env.el("sync-confirm-error").hidden, "busy 409 error hidden");
    assert(env.el("sync-confirm-error").textContent === "另一个操作正在进行，请稍后重试。", "busy 409 error: " + env.el("sync-confirm-error").textContent);
    assert(!env.el("sync-confirm-back").disabled, "busy 409 left back disabled");
    assert(!env.el("sync-confirm-submit").disabled, "busy 409 left submit disabled");
    assert(env.el("sync-confirm-submit").textContent === "确认写入 3 款工具 →", "busy 409 submit text: " + env.el("sync-confirm-submit").textContent);
    assert(env.el("sync-step-result").hidden, "busy 409 showed result step");
    assert(env.el("shell").hasAttribute("inert"), "busy 409 dropped shell inert");
    assert(env.requestsTo("/api/sync/preview").length === 2, "busy 409 unexpectedly re-previewed: " + env.requestsTo("/api/sync/preview").length);
    env.el("sync-confirm-back").click();
    await env.flush();
    var cancels = env.requestsTo("/api/sync/confirm/cancel");
    assert(cancels.length === 1 && cancels[0].body.confirm_token === "sync-token-1", "busy 409 back did not cancel retained token: " + JSON.stringify(cancels));
    assert(!env.syncDialog.open && !env.el("shell").hasAttribute("inert"), "busy 409 back did not close dialog");
  });

  scenario("sync apply stale 409 and 403 re-preview with messages", async function () {
    var fresh = 0;
    var previewB = syncPreviewFixture([
      syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", true, {
        added: 1, updated: 0, retained: 1, rows: [{ kind: "add", label: "gateway" }]
      })]),
      syncTargetPlan("codex", [syncFilePlan("/home/ubuntu/.codex/config.toml", false)]),
      syncTargetPlan("claude", [
        syncFilePlan("/home/ubuntu/.claude/settings.json", false),
        syncFilePlan("/home/ubuntu/.claude.json", false)
      ])
    ], { selection: { targets: ["dsh", "codex", "claude"], contents: ["mcp"], default_model: "" } });
    var env = syncScriptedEnv({
      apply: function () {
        return { status: 409, data: { code: "sync_changed", error: "来源或文件有变化，请重新预览。" } };
      },
      preview: function (req) {
        if (req.path === "/api/sync/preview" && req.method === "POST" && !req.body.confirm_token) {
          fresh++;
          if (fresh === 2) {
            return syncPreviewResponse(previewB, "sync-token-2");
          }
        }
        return null;
      }
    });
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env);
    env.el("sync-confirm-submit").click();
    await env.flush();
    assert(env.requestsTo("/api/sync/apply").length === 1, "stale 409 apply count = " + env.requestsTo("/api/sync/apply").length);
    assert(!env.syncDialog.open, "stale 409 kept confirm dialog open");
    assert(!env.el("shell").hasAttribute("inert"), "stale 409 left shell inert");
    assert(!env.el("sync-step-preview").hidden && env.el("sync-step-scope").hidden, "stale 409 did not return to preview");
    assert(env.el("sync-preview-bar-text").textContent === "来源或文件有变化，已重新预览，请核对。", "stale 409 bar text: " + env.el("sync-preview-bar-text").textContent);
    assertContains(env.el("sync-preview-cards").textContent, "已是最新", "stale 409 did not render fresh preview");
    var staleReqs = env.requestsTo("/api/sync/preview");
    assert(staleReqs.length === 3, "stale 409 preview requests = " + staleReqs.length);
    assert(staleReqs[1].body.confirm_token === "sync-token-1", "stale 409 check token = " + JSON.stringify(staleReqs[1].body));
    assert(staleReqs[2].body.confirm_token === undefined, "stale 409 re-preview sent token: " + JSON.stringify(staleReqs[2].body));
    assert(staleReqs[2].body.targets.join(",") === "dsh,codex,claude", "stale 409 re-preview selection = " + JSON.stringify(staleReqs[2].body));
    assert(!env.el("sync-check-scope").hidden && !env.el("sync-check-scope").disabled, "stale 409 check unavailable after re-preview");
    env.el("sync-back-scope").click();
    await env.flush();
    var staleCancels = env.requestsTo("/api/sync/confirm/cancel");
    assert(staleCancels.length === 1 && staleCancels[0].body.confirm_token === "sync-token-2", "stale 409 fresh token not canceled: " + JSON.stringify(staleCancels));

    var env2 = syncScriptedEnv({
      apply: function () {
        return { status: 403, data: { code: "confirm_invalid", error: "确认已失效，请重新预览。" } };
      }
    });
    env2.load();
    syncSelect(env2, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env2);
    env2.el("sync-confirm-submit").click();
    await env2.flush();
    assert(env2.requestsTo("/api/sync/apply").length === 1, "403 apply count = " + env2.requestsTo("/api/sync/apply").length);
    assert(!env2.syncDialog.open, "403 kept confirm dialog open");
    assert(!env2.el("shell").hasAttribute("inert"), "403 left shell inert");
    assert(!env2.el("sync-step-preview").hidden && env2.el("sync-step-scope").hidden, "403 did not return to preview");
    assert(env2.el("sync-preview-bar-text").textContent === "确认已失效，已重新预览，请核对。", "403 server reason bar text: " + env2.el("sync-preview-bar-text").textContent);
    var forbiddenReqs = env2.requestsTo("/api/sync/preview");
    assert(forbiddenReqs.length === 3, "403 preview requests = " + forbiddenReqs.length);
    assert(forbiddenReqs[2].body.confirm_token === undefined, "403 re-preview sent token: " + JSON.stringify(forbiddenReqs[2].body));
    assert(!env2.el("sync-check-scope").hidden && !env2.el("sync-check-scope").disabled, "403 check unavailable after re-preview");
    env2.el("sync-back-scope").click();
    await env2.flush();
    var forbiddenCancels = env2.requestsTo("/api/sync/confirm/cancel");
    assert(forbiddenCancels.length === 1 && forbiddenCancels[0].body.confirm_token === "sync-token-2", "403 fresh token not canceled: " + JSON.stringify(forbiddenCancels));

    var env3 = syncScriptedEnv({
      apply: function () {
        return { status: 409, data: { code: "confirm_expired", error: "确认已过期，请重新预览。" } };
      }
    });
    env3.load();
    syncSelect(env3, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env3);
    env3.el("sync-confirm-submit").click();
    await env3.flush();
    assert(!env3.syncDialog.open, "expired apply kept confirm dialog open");
    assert(env3.el("sync-preview-bar-text").textContent === "确认已过期，已重新预览，请核对。", "expired apply bar text: " + env3.el("sync-preview-bar-text").textContent);
    assert(env3.requestsTo("/api/sync/preview").length === 3, "expired apply re-preview count = " + env3.requestsTo("/api/sync/preview").length);
  });

  scenario("sync polling failure retries once then three failures show pending and refresh", async function () {
    var polls = 0;
    var settledView = syncBaseView({
      scope_confirmed: true,
      pending_sync: false,
      last_sync: {
        at: "2026-12-23T08:31:00Z",
        at_text: "12-23 08:31",
        at_title: "2026-12-23 08:31:00 UTC",
        at_datetime: "2026-12-23T08:31:00Z",
        status: "written",
        pending: false,
        written_count: 2,
        items: [syncItemResult("dsh", "written"), syncItemResult("codex", "written")]
      }
    });
    var fallbackPendingView = syncBaseView({
      scope_confirmed: true,
      pending_sync: false,
      last_sync: {
        at: "2026-12-23T08:31:00Z",
        at_text: "12-23 08:31",
        at_title: "2026-12-23 08:31:00 UTC",
        at_datetime: "2026-12-23T08:31:00Z",
        status: "pending",
        pending: true,
        targets: ["dsh", "codex"],
        items: []
      }
    });
    var viewReads = 0;
    var env = syncScriptedEnv({
      previewFixture: function () { return syncTwoToolPreview(); },
      view: function () {
        viewReads++;
        return viewReads === 1 ? fallbackPendingView : settledView;
      },
      poll: function (req) {
        polls++;
        var id = req.path.slice("/api/sync/operations/".length);
        if (polls === 1) {
          return { status: 500, data: { error: "temporary" } };
        }
        if (polls === 2) {
          return { status: 200, data: syncOperationObject(id, "running", syncSteps([
            { tool: "dsh", status: "writing" },
            { tool: "codex", status: "pending" }
          ])) };
        }
        return { status: 500, data: { error: "still unavailable" } };
      }
    });
    env.load();
    syncSelect(env, ["dsh", "codex"], ["mcp"]);
    await syncPreviewAndCheck(env);
    env.el("sync-confirm-submit").click();
    await env.flush();
    assert(polls === 1, "initial poll count = " + polls);
    assert(env.syncDialog.open, "single failure closed confirm dialog");
    assert(env.el("sync-step-result").hidden, "single failure showed result step");
    await env.advance(500);
    assert(polls === 2, "second poll count = " + polls);
    assert(env.syncDialog.open, "successful running poll closed dialog");
    assert(env.el("sync-step-result").hidden, "running poll showed result step");
    await env.advance(500);
    assert(polls === 3 && env.syncDialog.open && env.el("sync-step-result").hidden, "first consecutive failure after success was not retried: polls=" + polls);
    await env.advance(500);
    assert(polls === 4 && env.syncDialog.open && env.el("sync-step-result").hidden, "second consecutive failure was not retried: polls=" + polls);
    await env.advance(500);
    assert(polls === 5, "third failure did not stop polling: polls=" + polls);
    assert(!env.syncDialog.open, "pending result did not close confirm dialog");
    assert(!env.el("shell").hasAttribute("inert"), "pending result left shell inert");
    assert(!env.el("sync-step-result").hidden && env.el("sync-step-scope").hidden && env.el("sync-step-preview").hidden, "pending result step not shown");
    assert(env.el("sync-result-body").children.length === 2, "pending result rows = " + env.el("sync-result-body").children.length);
    var pendingText = env.el("sync-result-body").textContent;
    assertContains(pendingText, "结果待核实", "pending result badge");
    assertContains(pendingText, "连接中断，没有收到写入结果。请先核对工具文件，不要立即重试。", "pending result description");
    assert(env.el("sync-result-bar-text").textContent === "结果待核实", "pending bar text: " + env.el("sync-result-bar-text").textContent);
    assert(env.el("sync-result-bar").getAttribute("data-result-pending") === "true", "pending bar attr");
    assert(!env.el("sync-result-refresh").hidden && !env.el("sync-result-refresh").disabled, "refresh hidden on pending result");
    assert(env.el("sync-result-refresh").textContent === "刷新结果", "refresh label: " + env.el("sync-result-refresh").textContent);
    assert(env.el("sync-result-retry").hidden, "retry visible on pending result");
    assert(env.el("sync-page").getAttribute("data-scope-confirmed") === "true", "pending result did not confirm scope");
    assert(!env.el("sync-scope-note").hidden, "pending result hid scope note");
    assertContains(env.el("sync-title-line").textContent, "结果待核实", "pending header line");
    await env.advance(2000);
    assert(polls === 5, "polling continued after pending result: " + polls);
    env.el("sync-result-refresh").click();
    await env.flush();
    assert(env.requestsTo("/api/sync").length === 1, "refresh did not fetch sync view");
    var fallbackRows = env.el("sync-result-body").children;
    assert(fallbackRows.length === 2, "fallback pending rows = " + fallbackRows.length);
    for (var fr = 0; fr < fallbackRows.length; fr++) {
      assert(fallbackRows[fr].children.length === 4, "fallback pending row should have four cells");
      var fallbackDescription = fallbackRows[fr].children[2].textContent;
      assert(fallbackDescription && fallbackDescription.length > 0, "fallback pending description cell is empty");
      assert(fallbackDescription === "正在写入，等待结果。", "fallback pending description = " + fallbackDescription);
    }
    assert(env.el("sync-result-bar").getAttribute("data-result-pending") === "true", "fallback pending attr");
    assert(!env.el("sync-result-refresh").hidden, "fallback pending hid refresh");
    env.el("sync-result-refresh").click();
    await env.flush();
    assert(env.requestsTo("/api/sync").length === 2, "second refresh did not fetch sync view");
    var settledText = env.el("sync-result-body").textContent;
    assertContains(settledText, "已写入", "refreshed result not written: " + settledText);
    assertNotContains(settledText, "结果待核实", "refreshed result still pending");
    assert(env.el("sync-result-bar-text").textContent === "DSH 已写入；Codex 已写入", "refreshed bar text: " + env.el("sync-result-bar-text").textContent);
    assert(env.el("sync-result-bar").getAttribute("data-result-pending") === "false", "refreshed pending attr");
    assert(env.el("sync-result-refresh").hidden, "refresh still visible after settled result");
    assertContains(env.el("sync-title-line").textContent, "上次同步 12-23 08:31 · ", "refreshed header line: " + env.el("sync-title-line").textContent);
    assertContains(env.el("sync-title-line").textContent, "2 款已写入", "refreshed header line: " + env.el("sync-title-line").textContent);
    assert(env.el("sync-page").getAttribute("data-scope-confirmed") === "true", "refresh lost scope confirmation");
    assert(!env.el("sync-scope-note").hidden, "refresh hid scope note");
    assert(!env.el("shell").hasAttribute("inert") && !env.syncDialog.open, "refresh left dialog/inert");
  });

  scenario("sync polling 401 stops without redirect and shows login notice", async function () {
    var polls = 0;
    var env = syncScriptedEnv({
      previewFixture: function () { return syncTwoToolPreview(); },
      poll: function () {
        polls++;
        return { status: 401, data: { error: "unauthorized" } };
      }
    });
    env.load();
    syncSelect(env, ["dsh", "codex"], ["mcp"]);
    await syncPreviewAndCheck(env);
    env.el("sync-confirm-submit").click();
    await env.flush();
    assert(polls === 1, "401 poll count = " + polls + " requests=" + env.requests.map(function (r) { return r.method + " " + r.path; }).join(","));
    assert(env.assigns.length === 0 && env.reloads === 0, "polling 401 redirected: assigns=" + JSON.stringify(env.assigns) + " reloads=" + env.reloads);
    assert(env.syncDialog.open, "polling 401 closed confirm dialog");
    assert(!env.el("sync-confirm-writing").hidden, "polling 401 hid writing block");
    assert(!env.el("sync-write-notice").hidden, "polling 401 notice hidden");
    assert(env.el("sync-write-notice").textContent === "登录已失效，已停止自动刷新；请重新登录后查看结果。", "polling 401 notice: " + env.el("sync-write-notice").textContent);
    assert(!env.el("sync-confirm-back").disabled, "polling 401 left back disabled");
    assert(env.el("sync-confirm-submit").disabled, "polling 401 enabled submit");
    assert(env.el("sync-step-result").hidden, "polling 401 showed result step");
    await env.advance(2000);
    assert(polls === 1, "polling continued after 401: " + polls);
    env.el("sync-confirm-back").click();
    await env.flush();
    assert(!env.syncDialog.open, "401 notice back did not close dialog");
    assert(!env.el("shell").hasAttribute("inert"), "401 notice back did not release inert");
    assert(!env.el("sync-step-preview").hidden && env.el("sync-step-scope").hidden, "401 notice back did not return to preview");
    assert(env.requestsTo("/api/sync/confirm/cancel").length === 0, "401 notice back canceled a cleared token");
    assert(env.assigns.length === 0, "401 notice back redirected");
  });

  scenario("sync confirm dialog Tab loop traps focus", async function () {
    var env = syncScriptedEnv();
    env.load();
    syncSelect(env, ["dsh", "codex", "claude"], ["mcp"]);
    await syncPreviewAndCheck(env);
    assert(env.syncDialog.open, "confirm dialog not open for focus trap");
    assertDrawerFocusLoop(env, "sync-confirm-dialog", [
      "sync-confirm-back", "sync-confirm-submit"
    ]);
    assert(env.syncDialog.open, "focus loop closed the confirm dialog");
    assert(env.el("shell").hasAttribute("inert"), "focus loop dropped shell inert");
    assert(env.el("sync-confirm-back").disabled === false, "focus loop left back disabled");
    assert(env.el("sync-confirm-submit").disabled === false, "focus loop left submit disabled");
  });

  scenario("sync Claude preview notes actual changed files without separate consent", async function () {
    var onlySettings = syncTargetPlan("claude", [
      syncFilePlan("/home/ubuntu/.claude/settings.json", true, {
        updated: 1,
        rows: [{ kind: "mod", label: "ANTHROPIC_AUTH_TOKEN", secret: true }]
      }),
      syncFilePlan("/home/ubuntu/.claude.json", false)
    ]);
    var settingsPreview = syncPreviewFixture([onlySettings], {
      selection: { targets: ["claude"], contents: ["mcp"], default_model: "" }
    });
    var env = syncScriptedEnv({ previewFixture: function () { return settingsPreview; } });
    env.load();
    syncSelect(env, ["claude"], ["mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    var cardText = env.el("sync-preview-cards").textContent;
    assertContains(cardText, "将写入明文 Key：~/.claude/settings.json。", "Claude settings-only preview list");
    assertNotContains(cardText, "容器内的 MCP 文件在容器重建后会丢失。", "Claude settings-only preview container note");
    assertNotContains(cardText, "待授权", "Claude settings-only preview shows 待授权");
    env.el("sync-check-scope").click();
    await env.flush();
    assert(env.syncDialog.open, "Claude settings-only check did not open dialog");
    assert(env.el("sync-confirm-impact").textContent === "写入 1 款工具的 1 个文件。", "Claude settings-only impact: " + env.el("sync-confirm-impact").textContent);
    assert(!env.el("sync-confirm-submit").disabled, "Claude settings-only submit disabled");
    assert(env.elements["sync-claude-consent"] === undefined && env.elements["sync-claude-checkbox"] === undefined, "separate Claude consent controls rendered");

    var both = syncClaudeTarget();
    var bothPreview = syncPreviewFixture([both], {
      selection: { targets: ["claude"], contents: ["mcp"], default_model: "" }
    });
    var env2 = syncScriptedEnv({ previewFixture: function () { return bothPreview; } });
    env2.load();
    syncSelect(env2, ["claude"], ["mcp"]);
    env2.el("sync-preview-button").click();
    await env2.flush();
    var bothText = env2.el("sync-preview-cards").textContent;
    assertContains(bothText, "将写入明文 Key：~/.claude/settings.json、~/.claude.json。", "Claude both-files preview list");
    assertContains(bothText, "容器内的 MCP 文件在容器重建后会丢失。", "Claude both-files preview container note");
  });

  scenario("sync preview format-only and unlisted diff rows", async function () {
    var formatOnly = syncTargetPlan("dsh", [
      syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", true, {
        added: 0, updated: 0, retained: 0, rows: []
      })
    ]);
    var unlisted = syncTargetPlan("codex", [
      syncFilePlan("/home/ubuntu/.codex/config.toml", true, {
        added: 100, updated: 0, rows: [{ kind: "add", label: "gateway" }], unlisted_rows: 20
      })
    ]);
    var preview = syncPreviewFixture([formatOnly, unlisted], {
      selection: { targets: ["dsh", "codex"], contents: ["mcp"], default_model: "" }
    });
    var env = syncScriptedEnv({ previewFixture: function () { return preview; } });
    env.load();
    syncSelect(env, ["dsh", "codex"], ["mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    var cards = env.el("sync-preview-cards");
    var nodes = syncCollect(cards);
    var formatNode = null;
    var unlistedNode = null;
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].getAttribute && nodes[i].getAttribute("data-sync-file") === "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml") {
        formatNode = nodes[i];
      }
      if (nodes[i].getAttribute && nodes[i].getAttribute("data-sync-file") === "/home/ubuntu/.codex/config.toml") {
        unlistedNode = nodes[i];
      }
    }
    assert(formatNode !== null && unlistedNode !== null, "preview file nodes missing");
    assertContains(formatNode.textContent, "仅格式变化", "format-only tag");
    assertContains(formatNode.textContent, "条目内容相同，只统一格式和顺序。", "format-only note");
    assertNotContains(formatNode.textContent, "有变化", "format-only generic changed tag");
    assertContains(unlistedNode.textContent, "差异行只列出前 80 项，另有 20 项未列出；新增、更新、删除的数量是完整的。", "unlisted diff note");
  });

  scenario("sync preview bar counts writable tools and hides all-blocked check", async function () {
    var blockedCodex = {
      tool: "codex",
      blocked: true,
      blocked_class: "parse",
      blocked_path: "/home/ubuntu/.codex/config.toml",
      blocked_reason: "无法解析",
      changed_files: 0,
      files: [{
        path: "/home/ubuntu/.codex/config.toml", existed: true, changed: false, blocked: true,
        refusal: { class: "parse", path: "/home/ubuntu/.codex/config.toml", reason: "无法解析" }
      }]
    };
    var unchangedDsh = syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", false)]);
    var mixed = syncPreviewFixture([unchangedDsh, blockedCodex], {
      selection: { targets: ["dsh", "codex"], contents: ["mcp"], default_model: "" }
    });
    var env = syncScriptedEnv({ previewFixture: function () { return mixed; } });
    env.load();
    syncSelect(env, ["dsh", "codex"], ["mcp"]);
    env.el("sync-preview-button").click();
    await env.flush();
    assert(env.el("sync-preview-bar-text").textContent === "1 款工具已是最新；另有 1 款暂不能写入。", "mixed unchanged and blocked bar: " + env.el("sync-preview-bar-text").textContent);
    assert(env.el("sync-check-scope").hidden && env.el("sync-check-scope").disabled, "mixed unchanged check button visible");

    var blockedClaude = {
      tool: "claude",
      blocked: true,
      blocked_class: "unwritable",
      blocked_path: "/home/ubuntu/.claude/settings.json",
      blocked_reason: "目录不可写",
      changed_files: 0,
      files: [{
        path: "/home/ubuntu/.claude/settings.json", existed: true, changed: false, blocked: true,
        refusal: { class: "unwritable", path: "/home/ubuntu/.claude/settings.json", reason: "目录不可写" }
      }]
    };
    var blockedDsh = {
      tool: "dsh",
      blocked: true,
      blocked_class: "credential_conflict",
      blocked_path: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml",
      blocked_reason: "凭据冲突",
      changed_files: 0,
      files: [{
        path: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", existed: true, changed: false, blocked: true,
        refusal: { class: "credential_conflict", path: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", reason: "已有凭据会发送到新地址" }
      }]
    };
    var allBlocked = syncPreviewFixture([blockedCodex, blockedClaude, blockedDsh], {
      selection: { targets: ["codex", "claude", "dsh"], contents: ["mcp"], default_model: "" }
    });
    var env2 = syncScriptedEnv({ previewFixture: function () { return allBlocked; } });
    env2.load();
    syncSelect(env2, ["codex", "claude", "dsh"], ["mcp"]);
    env2.el("sync-preview-button").click();
    await env2.flush();
    assert(env2.el("sync-preview-bar-text").textContent === "所选工具都暂不能写入，没有可以写入的内容。", "all blocked bar: " + env2.el("sync-preview-bar-text").textContent);
    assert(env2.el("sync-check-scope").hidden && env2.el("sync-check-scope").disabled, "all blocked check button visible");
    var nodes = syncCollect(env2.el("sync-preview-cards"));
    var sawWarn = false;
    var sawConflict = false;
    var sawBlockedBadge = false;
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].getAttribute && nodes[i].getAttribute("data-sync-refusal") === "parse") {
        assert(nodes[i].className.indexOf("tag warn") !== -1, "parse refusal tag class = " + nodes[i].className);
        sawWarn = true;
      }
      if (nodes[i].getAttribute && nodes[i].getAttribute("data-sync-refusal") === "credential_conflict") {
        assert(nodes[i].className.indexOf("tag conflict") !== -1, "credential refusal tag class = " + nodes[i].className);
        sawConflict = true;
      }
      if (nodes[i].className === "badge warn" && nodes[i].textContent === "暂不能写入") {
        sawBlockedBadge = true;
      }
    }
    assert(sawWarn, "parse refusal tag missing");
    assert(sawConflict, "credential conflict refusal tag missing");
    assert(sawBlockedBadge, "blocked preview badge should be warn");
  });

  scenario("sync result badges and server descriptions with separate next step", async function () {
    var preview = syncPreviewFixture([syncClaudeTarget()], {
      selection: { targets: ["claude"], contents: ["mcp"], default_model: "" }
    });
    var blockedDescription = "暂不能写入，文件没有改动。原因：~/.codex/config.toml 无法解析（array is incomplete）。";
    var env = syncScriptedEnv({
      previewFixture: function () { return preview; },
      poll: function (req) {
        return syncDoneOperation("op-sync-1", [
          syncItemResult("dsh", "restore_failed", {
            description: "恢复失败，原文件没能恢复。原因：~/.dsh/profiles/multica/cordis.patch.yml 回读不一致。",
            next_step: "请根据恢复失败的文件路径手动恢复原文件。"
          }),
          syncItemResult("codex", "blocked", {
            description: blockedDescription,
            next_step: "修正后重新预览，或取消选择 Codex。",
            reason: "cannot parse /home/ubuntu/.codex/config.toml: array is incomplete"
          }),
          syncItemResult("claude", "recovered", {
            description: "写入中途失败，已改动的原文件已恢复。原因：~/.claude/settings.json 回读不一致。",
            next_step: "请检查目录权限、磁盘空间或文件占用情况后重试。"
          })
        ], "partial");
      }
    });
    env.load();
    syncSelect(env, ["claude"], ["mcp"]);
    await syncPreviewAndCheck(env);
    env.el("sync-confirm-submit").click();
    await env.flush();
    await env.advance(500);
    var rows = env.el("sync-result-body").children;
    assert(rows.length === 3, "result rows = " + rows.length);
    var texts = env.el("sync-result-body").textContent;
    assertContains(texts, blockedDescription, "server blocked description");
    assertContains(texts, "修正后重新预览，或取消选择 Codex。", "separate blocked next step");
    assertContains(texts, "写入中途失败，已改动的原文件已恢复。原因：~/.claude/settings.json 回读不一致。", "server recovered description");
    assertNotContains(texts, "/home/ubuntu", "absolute path leaked in result");
    assertNotContains(texts, "cannot parse", "raw English reason rendered in result");
    var dshRow = rows[0];
    var codexRow = rows[1];
    var claudeRow = rows[2];
    assert(dshRow.children.length === 4 && codexRow.children.length === 4 && claudeRow.children.length === 4, "result rows should have four cells");
    assert(codexRow.children[1].children[0].className === "badge warn", "blocked result badge class = " + codexRow.children[1].children[0].className);
    assert(claudeRow.children[1].children[0].className === "badge warn", "recovered result badge class = " + claudeRow.children[1].children[0].className);
    assert(dshRow.children[1].children[0].className === "badge err", "restore_failed result badge class = " + dshRow.children[1].children[0].className);
    assert(codexRow.children[3].textContent === "修正后重新预览，或取消选择 Codex。", "codex next step cell: " + codexRow.children[3].textContent);
    assert(claudeRow.children[2].textContent === "写入中途失败，已改动的原文件已恢复。原因：~/.claude/settings.json 回读不一致。", "claude recovered description cell: " + claudeRow.children[2].textContent);
    assert(claudeRow.children[3].textContent === "请检查目录权限、磁盘空间或文件占用情况后重试。", "claude recovered next step cell: " + claudeRow.children[3].textContent);
  });

  scenario("sync auto source refresh displays server time text and datetime on load", async function () {
    var view = syncBaseView({
      source: {
        query_ready: true,
        query_at: "2026-12-24T01:15:00Z",
        query_at_text: "12-24 01:15",
        query_at_title: "2026-12-24 01:15:00 UTC",
        query_at_datetime: "2026-12-24T01:15:00Z",
        models_ready: true,
        models_at: "2026-12-24T01:15:00Z",
        models_at_text: "12-24 01:15",
        models_at_title: "2026-12-24 01:15:00 UTC",
        models_at_datetime: "2026-12-24T01:15:00Z",
        models_count: 1
      },
      last_sync: {
        status: "written",
        at: "2026-12-24T01:15:00Z",
        at_text: "12-24 01:15",
        at_title: "2026-12-24 01:15:00 UTC",
        at_datetime: "2026-12-24T01:15:00Z"
      }
    });
    var env = syncScriptedEnv({
      sync: { queryReady: false, modelsReady: false, autoRefresh: true },
      view: function () { return view; },
      other: function (req) {
        if (req.path === "/api/magpie/key/query" && req.method === "POST") {
          return { status: 200, data: { ok: true, query: { at: "2026-12-24 09:15 UTC+8", at_text: "12-24 01:15", at_title: "2026-12-24 01:15:00 UTC", at_datetime: "2026-12-24T01:15:00Z" } } };
        }
        return null;
      }
    });
    env.load();
    await env.flush();
    assert(env.requestsTo("/api/magpie/key/query").length === 1, "auto source refresh did not trigger query: " + env.requestsTo("/api/magpie/key/query").length);
    var after = env.el("sync-source-key").textContent;
    assertContains(after, "可调用", "source key after auto query: " + after);
    assertContains(after, "12-24 01:15", "source time text after auto query: " + after);
    var times = syncCollect(env.el("sync-source-key")).filter(function (node) { return node.tagName === "TIME"; });
    assert(times.length === 1 && times[0].getAttribute("datetime") === "2026-12-24T01:15:00Z", "source time datetime preserved: " + (times.length ? times[0].getAttribute("datetime") : "missing"));
    var header = env.el("sync-title-line");
    assertContains(header.textContent, "上次同步 12-24 01:15", "header last sync text: " + header.textContent);
    var headerTimes = syncCollect(header).filter(function (node) { return node.tagName === "TIME"; });
    assert(headerTimes.length === 1 && headerTimes[0].getAttribute("datetime") === "2026-12-24T01:15:00Z", "header last sync datetime: " + (headerTimes.length ? headerTimes[0].getAttribute("datetime") : "missing"));
  });

  scenario("sync page resumes polling a running operation on load", async function () {
    var env = createEnv({ sync: { operationId: "op-resume", operationRunning: true } });
    env.respond = function (req) {
      if (req.path === "/api/sync/operations/op-resume" && req.method === "GET") {
        return syncDoneOperation("op-resume", [syncItemResult("dsh", "written")]);
      }
      return { status: 404, data: {} };
    };
    env.load();
    assert(env.requestsTo("/api/sync/operations/op-resume").length === 1, "resumed poll request count = " + env.requestsTo("/api/sync/operations/op-resume").length);
    await env.flush();
    assert(!env.el("sync-step-result").hidden && env.el("sync-step-scope").hidden, "resumed operation result step not shown");
    assertContains(env.el("sync-result-body").textContent, "已写入", "resumed operation result body");
  });

  scenario("sync source card reconcile states copy retry and preview buttons", async function () {
    var env = createEnv({ sync: { reconcile: syncReconcileView({
      status: "partial",
      action: "retry",
      summary: "未完成：DSH 文件被写入占用",
      next_step: "请检查目录权限后重试核对。",
      warnings: ["默认模型 demo/base 不在已保存模型快照中，本次未切换默认模型。"]
    }) } });
    env.respond = function () { return { status: 404, data: {} }; };
    env.load();
    assert(env.el("sync-page").getAttribute("data-reconcile-status") === "partial", "page reconcile status attr");
    assert(env.el("sync-page").getAttribute("data-reconcile-action") === "retry", "page reconcile action attr");
    assert(env.el("sync-reconcile").getAttribute("data-reconcile-status") === "partial", "block reconcile status attr");
    assert(env.el("sync-reconcile").getAttribute("data-reconcile-action") === "retry", "block reconcile action attr");
    assertContains(env.el("sync-reconcile-summary").textContent, "未完成：DSH 文件被写入占用", "reconcile summary");
    assert(env.el("sync-reconcile-label").textContent === "重启自动核对", "reconcile label");
    assert(!env.el("sync-reconcile-next").hidden, "reconcile next step hidden");
    assertContains(env.el("sync-reconcile-next").textContent, "请检查目录权限后重试核对。", "reconcile next step");
    assert(!env.el("sync-reconcile-retry").hidden, "retry button hidden for retry action");
    assert(!env.el("sync-reconcile-retry").disabled, "retry button disabled for retry action");
    assert(env.el("sync-reconcile-retry").textContent === "重试核对", "retry button text");
    assert(env.el("sync-reconcile-preview").hidden, "preview button shown for retry action");
    assert(env.el("sync-reconcile-preview").disabled, "preview button enabled for retry action");
    assertContains(env.el("sync-reconcile-warnings").textContent, "默认模型 demo/base 不在已保存模型快照中，本次未切换默认模型。", "reconcile warning");

    var envPreview = createEnv({ sync: { reconcile: syncReconcileView({
      at: "",
      at_text: "",
      status: "skipped",
      action: "preview",
      summary: "已跳过：连接已变更，请到配置同步页重新预览确认。",
      next_step: "请重新预览并确认范围。"
    }) } });
    envPreview.respond = function () { return { status: 404, data: {} }; };
    envPreview.load();
    assert(envPreview.el("sync-reconcile-retry").hidden, "retry hidden for preview action");
    assert(envPreview.el("sync-reconcile-retry").disabled, "retry enabled for preview action");
    assert(!envPreview.el("sync-reconcile-preview").hidden, "preview hidden for preview action");
    assert(!envPreview.el("sync-reconcile-preview").disabled, "preview disabled for preview action");
    envPreview.el("sync-reconcile-preview").click();
    await envPreview.flush();
    assert(!envPreview.el("sync-step-scope").hidden, "preview action did not show scope step");
    assert(envPreview.el("sync-step-preview").hidden, "preview action unexpectedly opened preview step");
    assert(envPreview.requests.length === 0, "preview action issued requests: " + envPreview.requests.length);
    ["dsh", "codex", "claude"].forEach(function (tool) {
      assert(!envPreview.el("sync-target-" + tool).checked, "preview action auto-checked " + tool);
    });
    assert(!envPreview.syncDialog.open, "preview action opened confirm dialog");

    var envNonTakeover = createEnv({ sync: { reconcile: syncReconcileView({
      at: "",
      at_text: "",
      status: "skipped",
      action: "",
      summary: "仅接管模式自动核对"
    }) } });
    envNonTakeover.respond = function () { return { status: 404, data: {} }; };
    envNonTakeover.load();
    assert(envNonTakeover.el("sync-reconcile-summary").textContent === "仅接管模式自动核对", "non-takeover reconcile summary");
    assert(envNonTakeover.el("sync-reconcile-retry").hidden && envNonTakeover.el("sync-reconcile-preview").hidden, "non-takeover action buttons shown");
  });

  scenario("sync reconcile retry prevents double click and polls to terminal", async function () {
    var retryPosts = 0;
    var polls = 0;
    var runningView = syncReconcileView({
      status: "running",
      running: true,
      trigger: "manual_retry",
      action: "",
      summary: "正在核对…"
    });
    var terminalView = syncReconcileView({
      status: "ok",
      trigger: "manual_retry",
      action: "",
      summary: "DSH 已补齐变更，Codex 已是最新"
    });
    var env = syncScriptedEnv({
      sync: { reconcile: syncReconcileView({ status: "partial", action: "retry", summary: "未完成：DSH 写入失败", next_step: "重试核对" }) },
      view: function () {
        polls++;
        return syncBaseView({ reconcile: polls === 1 ? runningView : terminalView });
      },
      other: function (req) {
        if (req.path === "/api/sync/reconcile-retry" && req.method === "POST") {
          retryPosts++;
          return { status: 200, data: { status: "running", reconcile: runningView } };
        }
        return null;
      }
    });
    env.load();
    var button = env.el("sync-reconcile-retry");
    button.click();
    button.click();
    await env.flush();
    assert(retryPosts === 1, "double click retried " + retryPosts + " times");
    assert(button.disabled, "retry button not disabled while pending");
    assert(polls === 1, "reconcile polling did not start immediately: " + polls);
    assertContains(env.el("sync-reconcile-summary").textContent, "正在核对…", "running reconcile summary");
    await env.advance(1000);
    assert(polls === 2, "reconcile polling advanced count = " + polls);
    assertContains(env.el("sync-reconcile-summary").textContent, "DSH 已补齐变更", "terminal reconcile summary");
    assert(env.el("sync-reconcile-retry").hidden, "terminal retry button should hide without retry action");
    assert(env.el("sync-reconcile-retry").disabled, "terminal retry button should disable");
    await env.advance(5000);
    assert(polls === 2, "reconcile polling continued after terminal: " + polls);
  });

  scenario("sync reconcile retry 409 conflict shows copy and re-enables", async function () {
    var retryPosts = 0;
    var env = syncScriptedEnv({
      sync: { reconcile: syncReconcileView({ status: "partial", action: "retry", summary: "未完成：DSH 写入失败" }) },
      other: function (req) {
        if (req.path === "/api/sync/reconcile-retry" && req.method === "POST") {
          retryPosts++;
          return { status: 409, data: { code: "operation_conflict", error: "另一个操作正在进行，请稍后重试。" } };
        }
        return null;
      }
    });
    env.load();
    var button = env.el("sync-reconcile-retry");
    button.click();
    await env.flush();
    assert(retryPosts === 1, "retry conflict post count = " + retryPosts);
    assert(!env.el("sync-reconcile-error").hidden, "retry conflict error hidden");
    assert(env.el("sync-reconcile-error").textContent === "另一个操作正在进行，请稍后重试。", "retry conflict error copy: " + env.el("sync-reconcile-error").textContent);
    assert(!button.disabled, "retry button stayed disabled after conflict");
    assert(env.requestsTo("/api/sync").length === 0, "retry conflict unexpectedly started polling");
  });

  scenario("sync reconcile running polls on refresh and resumes after pageshow", async function () {
    var polls = 0;
    var runningView = syncReconcileView({ status: "running", running: true, trigger: "startup", summary: "正在核对…" });
    var terminalView = syncReconcileView({ status: "unchanged", trigger: "startup", summary: "已完成，无需变更" });
    var env = syncScriptedEnv({
      sync: { reconcile: runningView },
      view: function () {
        polls++;
        return syncBaseView({ reconcile: polls === 1 ? runningView : terminalView });
      }
    });
    env.load();
    assert(polls === 1, "running SSR page did not start immediate poll: " + polls);
    assert(env.el("sync-page").getAttribute("data-reconcile-running") === "true", "running attr missing");
    await env.flush();
    assertContains(env.el("sync-reconcile-summary").textContent, "正在核对…", "running poll summary");
    env.window.dispatchEvent({ type: "pagehide" });
    await env.advance(1000);
    assert(polls === 1, "pagehide did not stop reconcile polling: " + polls);
    env.window.dispatchEvent({ type: "pageshow", persisted: true });
    await env.flush();
    assert(polls === 2, "pageshow did not resume reconcile polling: " + polls);
    assertContains(env.el("sync-reconcile-summary").textContent, "已完成，无需变更", "terminal reconciled summary");
    assert(env.el("sync-page").getAttribute("data-reconcile-running") === "false", "running attr not cleared");
    await env.advance(5000);
    assert(polls === 2, "reconcile polling continued after terminal: " + polls);
  });

  scenario("sync Claude MCP loss hint preview does not auto-check or write", async function () {
    var message = "容器重建后，Claude Code 的容器内 MCP 配置已丢失，需要重新同步。";
    var nextStep = "勾选 Claude Code 的 MCP 并重新预览确认。";
    var env = createEnv({ sync: {
      claudeMCP: syncClaudeMCPView({ synced: true, lost: true, message: message, next_step: nextStep, action: "preview" }),
      reconcile: syncReconcileView({ at: "", at_text: "", status: "skipped", action: "preview", summary: "已跳过：连接已变更，请到配置同步页重新预览确认。", next_step: "请重新预览确认。" })
    } });
    env.respond = function () { return { status: 404, data: {} }; };
    env.load();
    assert(env.el("sync-page").getAttribute("data-claude-mcp-lost") === "true", "page claude mcp lost attr");
    assert(!env.el("sync-claude-warning-top").hidden, "top claude warning hidden");
    assert(!env.el("sync-claude-warning").hidden, "source claude warning hidden");
    assert(env.el("sync-claude-warning-message-top").textContent === message, "top claude warning message");
    assert(env.el("sync-claude-warning-message").textContent === message, "source claude warning message");
    assert(env.el("sync-claude-warning-next-top").textContent === nextStep, "top claude warning next step");
    assert(env.el("sync-claude-warning-next").textContent === nextStep, "source claude warning next step");
    ["dsh", "codex", "claude"].forEach(function (tool) {
      assert(!env.el("sync-target-" + tool).checked, "claude loss prechecked " + tool);
    });
    var beforeRequests = env.requests.length;
    env.el("sync-claude-preview").click();
    env.el("sync-claude-preview-top").click();
    env.el("sync-reconcile-preview").click();
    await env.flush();
    assert(env.requests.length === beforeRequests, "claude loss preview issued requests: " + env.requests.length);
    assert(env.requestsTo("/api/sync/preview").length === 0, "claude loss preview called preview API");
    assert(env.requestsTo("/api/sync/apply").length === 0, "claude loss preview called apply API");
    assert(!env.syncDialog.open, "claude loss preview opened confirm dialog");
    assert(!env.el("sync-step-scope").hidden, "claude loss preview did not land on scope step");
    ["dsh", "codex", "claude"].forEach(function (tool) {
      assert(!env.el("sync-target-" + tool).checked, "claude loss preview auto-checked " + tool);
    });
  });

  scenario("multica login failed operation shows inline progress and step-specific retries", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm" && req.method === "POST") {
        return loginConfirmResponse("inline-token");
      }
      if (req.path === "/api/multica/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login" && req.method === "POST") {
        return { status: 202, data: { operation_id: "op-inline", operation: { steps: [] } } };
      }
      if (req.path === "/api/multica/operations/op-inline") {
        return {
          status: 200,
          data: {
            id: "op-inline",
            kind: "login",
            status: "failed",
            steps: [
              { step: 1, name: "登录并写入 profile", status: "failed", failure: { class: "网络不可达或证书错误", reason: "超时", next_step: "重试登录" } },
              { step: 2, name: "查询工作区", status: "failed", failure: { class: "网络不可达或证书错误", reason: "超时", next_step: "重试查询" } },
              { step: 3, name: "启动 daemon", status: "failed", failure: { class: "超时", reason: "超时", next_step: "重试启动" } }
            ],
            message: "登录失败，可分别重试失败步骤。"
          }
        };
      }
      if (req.path === "/api/multica/daemon/start" && req.method === "POST") {
        return { status: 200, data: { ok: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assert(!env.el("login-progress").hidden, "inline login progress stayed hidden after operation");
    assert(!env.el("retry-login").hidden, "failed login step did not offer retry-login");
    assert(!env.el("retry-workspace").hidden, "failed workspace step did not offer retry-workspace");
    assert(!env.el("retry-daemon").hidden, "failed daemon step did not offer retry-daemon");
    assert(env.el("login-edit-connection").hidden, "network failure incorrectly offered edit connection");
    env.el("retry-daemon").click();
    await env.flush();
    assert(env.requestsTo("/api/multica/daemon/start").length === 1, "retry-daemon did not call daemon start");
    assert(env.requestsTo("/api/multica/login").length === 1, "retry-daemon repeated login step");
  });

  scenario("multica credential rejection guides to edit connection inline", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/login/confirm" && req.method === "POST") {
        return loginConfirmResponse("reject-token");
      }
      if (req.path === "/api/multica/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/login" && req.method === "POST") {
        return { status: 202, data: { operation_id: "op-reject", operation: { steps: [] } } };
      }
      if (req.path === "/api/multica/operations/op-reject") {
        return {
          status: 200,
          data: {
            id: "op-reject",
            kind: "login",
            status: "failed",
            steps: [
              { step: 1, name: "登录并写入 profile", status: "failed", failure: { class: "凭据被拒", reason: "401", next_step: "修改连接" } }
            ],
            message: "凭据被拒。"
          }
        };
      }
      return { status: 404, data: {} };
    };
    env.load();
    await openLoginRound(env);
    env.el("confirm-ok").click();
    await env.flush();
    assert(env.el("retry-login").hidden, "credential rejection still offered retry login");
    assert(!env.el("login-edit-connection").hidden, "credential rejection did not offer edit connection");
    env.el("login-edit-connection").click();
    assert(!env.el("multica-edit-drawer").hidden, "edit connection button did not open drawer");
  });

  scenario("multica more menu toggles and Escape closes it", async function () {
    var env = createEnv();
    env.load();
    assert(env.el("more-menu").hidden, "more menu started open");
    env.el("open-more").click();
    assert(!env.el("more-menu").hidden, "more menu did not open");
    assert(env.el("open-more").getAttribute("aria-expanded") === "true", "more menu aria-expanded not true");
    var prevented = false;
    env.window.dispatchEvent({ type: "keydown", key: "Escape", preventDefault: function () { prevented = true; } });
    assert(env.el("more-menu").hidden, "Escape did not close more menu");
    assert(env.el("open-more").getAttribute("aria-expanded") === "false", "more menu aria-expanded not reset");
    assert(prevented, "Escape closing more menu did not prevent default");
  });

  scenario("multica workspace query failure shows inline requery", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/workspaces/query" && req.method === "POST") {
        return { status: 200, data: { failure: { class: "网络不可达或证书错误", reason: "无法连接", next_step: "稍后重试" } } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("workspace-query").click();
    await env.flush();
    assertContains(env.el("workspace-error").textContent, "网络不可达或证书错误", "workspace failure class missing");
    assert(env.el("workspace-query").textContent === "重新查询", "workspace query button did not change to 重新查询");
    assert(env.el("workspace-overview-empty").textContent === "工作区查询失败，可点击「重新查询」重试。",
      "workspace query failure did not update the overview placeholder");
  });

  scenario("multica workspace query HTTP error updates overview placeholder", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/workspaces/query" && req.method === "POST") {
        return { status: 502, data: { error: "工作区查询失败，请稍后重试。" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("workspace-overview-empty").textContent = "尚未查询到工作区。";
    env.el("workspace-query").click();
    await env.flush();
    assertContains(env.el("workspace-error").textContent, "工作区查询失败，请稍后重试。", "workspace HTTP error message missing");
    assert(env.el("workspace-overview-empty").textContent === "工作区查询失败，可点击「重新查询」重试。",
      "workspace HTTP failure did not update overview placeholder");
    assert(env.el("overview-workspaces").textContent === "", "overview block unexpectedly rewritten");
  });

  scenario("multica workspace preview from unset shows 未设置 and confirms change", async function () {
    var env = createEnv();
    env.respond = function (req) {
      if (req.path === "/api/multica/workspaces/preview" && req.method === "POST") {
        return { status: 200, data: { old: "", new: "ws-ops", changed: true, confirm_token: "ws-ops-token" } };
      }
      if (req.path === "/api/multica/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      if (req.path === "/api/multica/workspaces/change" && req.method === "POST") {
        return { status: 200, data: { ok: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    env.el("workspace-select").value = "ws-ops";
    env.el("workspace-change").click();
    await env.flush();
    assert(env.dialog.open, "workspace preview confirm dialog not open");
    assertContains(env.el("confirm-body").textContent, "原工作区：未设置", "workspace preview did not label an unset default workspace");
    assertContains(env.el("confirm-body").textContent, "新工作区：ws-ops", "workspace preview new value missing");
    env.el("confirm-ok").click();
    await env.flush();
    var changes = env.requestsTo("/api/multica/workspaces/change");
    assert(changes.length === 1 && changes[0].body.workspace === "ws-ops" && changes[0].body.confirm_token === "ws-ops-token",
      "workspace change did not submit confirmed workspace and token");
    assert(env.reloads === 1, "workspace change did not reload after success");
  });

  scenario("multica device name edit validates, previews, cancels, and surfaces saved restart failure", async function () {
    var env = createEnv();
    var previewCount = 0;
    var saveCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/device-name/preview" && req.method === "POST") {
        previewCount++;
        return {
          status: 200,
          data: {
            old: "dev-test",
            new: req.body.name,
            changed: true,
            restart_required: true,
            confirm_token: "device-token-" + previewCount,
            impact: "保存后将重启 daemon 以应用新的设备名称，正在运行的任务可能中断。"
          }
        };
      }
      if (req.path === "/api/multica/device-name/save" && req.method === "POST") {
        saveCount++;
        return {
          status: 409,
          data: {
            error: "设备名称已保存，但 daemon 重启失败：合成重启失败",
            failure: { class: "systemd 失败", reason: "合成重启失败", next_step: "稍后重试" },
            saved: true
          }
        };
      }
      if (req.path === "/api/multica/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { status: "cancelled", cancelled: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var view = env.el("device-name-view");
    var form = env.el("device-name-form");
    var input = env.el("device-name-input");
    assert(form.hidden && !view.hidden, "device name edit form started open");
    env.el("device-name-edit").click();
    assert(view.hidden && !form.hidden, "edit icon did not open device name form");
    assert(env.focusedId === "device-name-input", "device name form did not focus input");
    assert(input.value === "dev-test", "device name input did not load current name");

    input.value = "   ";
    form.dispatchEvent({ type: "submit" });
    await env.flush();
    assertContains(env.el("device-name-error").textContent, "请输入设备名称", "empty device name was not rejected inline");
    assert(previewCount === 0, "empty device name requested preview");

    input.value = "new-device";
    form.dispatchEvent({ type: "submit" });
    await env.flush(80);
    assert(previewCount === 1, "device name preview request missing");
    var previews = env.requestsTo("/api/multica/device-name/preview");
    assert(previews[0].body.name === "new-device", "device name preview payload wrong");
    assert(env.dialog.open, "device name confirm dialog did not open");
    assertContains(env.el("confirm-body").textContent, "原设备名称：dev-test", "device name old label missing");
    assertContains(env.el("confirm-body").textContent, "新设备名称：new-device", "device name new label missing");
    assertNotContains(env.el("confirm-body").textContent, "重启 daemon", "device restart impact duplicated in confirm body");
    assertContains(env.el("confirm-warning").textContent, "保存后将重启 daemon", "device restart warning missing");
    assertContains(env.el("confirm-warning").textContent, "正在运行的任务可能中断", "device restart warning detail missing");

    env.el("confirm-cancel").click();
    await env.flush(80);
    assert(saveCount === 0 && env.reloads === 0, "cancelled device name change saved");
    assert(env.requestsTo("/api/multica/confirm/cancel").length === 1, "device name cancel did not release token");

    form.dispatchEvent({ type: "submit" });
    await env.flush(80);
    assert(previewCount === 2, "device name preview after cancel missing");
    env.el("confirm-ok").click();
    await env.flush(120);
    var saves = env.requestsTo("/api/multica/device-name/save");
    assert(saves.length === 1, "device name save request missing");
    assert(saves[0].body.name === "new-device" && saves[0].body.confirm_token === "device-token-2", "device name save payload wrong");
    assertContains(env.el("device-name-error").textContent, "设备名称已保存", "saved restart failure message missing");
    assert(env.reloads === 0, "saved restart failure reloaded immediately");
    await env.advance(1200);
    assert(env.reloads === 1, "saved restart failure did not reload after delay");
  });

  scenario("multica device name edit Escape resets and confirmed save reloads", async function () {
    var env = createEnv();
    var previewCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/device-name/preview" && req.method === "POST") {
        previewCount++;
        if (previewCount === 1) {
          return { status: 400, data: { error: "设备名称未变化。" } };
        }
        return {
          status: 200,
          data: { old: "dev-test", new: req.body.name, changed: true, restart_required: false, confirm_token: "device-save-token", impact: "保存后将在下次启动 daemon 时使用新的设备名称。" }
        };
      }
      if (req.path === "/api/multica/device-name/save" && req.method === "POST") {
        return { status: 200, data: { ok: true } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var view = env.el("device-name-view");
    var form = env.el("device-name-form");
    var input = env.el("device-name-input");
    env.el("device-name-edit").click();
    input.value = "discarded";
    input.dispatchEvent({ type: "keydown", key: "Escape" });
    assert(form.hidden && !view.hidden, "Escape did not close device name form");
    assert(input.value === "dev-test", "Escape did not reset device name draft");
    assert(env.focusedId === "device-name-edit", "Escape did not return focus to edit button");

    env.el("device-name-edit").click();
    input.value = "dev-test";
    form.dispatchEvent({ type: "submit" });
    await env.flush(80);
    assertContains(env.el("device-name-error").textContent, "设备名称未变化", "device name preview error missing");
    assert(!env.dialog.open && !form.hidden && env.reloads === 0, "failed preview closed form or reloaded");

    input.value = "renamed-device";
    form.dispatchEvent({ type: "submit" });
    await env.flush(80);
    assert(env.dialog.open, "device name confirm dialog did not open for save");
    assertContains(env.el("confirm-body").textContent, "下次启动", "stopped daemon impact missing from confirm body");
    assert(env.el("confirm-warning").hidden, "stopped daemon confirm warning shown unexpectedly");
    env.el("confirm-ok").click();
    await env.flush(120);
    var saves = env.requestsTo("/api/multica/device-name/save");
    assert(saves.length === 1 && saves[0].body.name === "renamed-device" && saves[0].body.confirm_token === "device-save-token", "device name save payload wrong");
    assert(env.reloads === 1, "successful device name save did not reload");
  });

  function harnessSyncEnv() {
    var env = createEnv({});
    var page = env.el("sync-page", "MAIN");
    page.setAttribute("data-harness-flow", "true");
    page.setAttribute("data-entry-kind", "form");
    var root = env.el("harness-sync-root", "DIV");
    root.setAttribute("data-entry-kind", "form");
    root.setAttribute("data-native-mode", "0");
    var tabs = [
      env.el("harness-sync-step-tab-preview", "LI"),
      env.el("harness-sync-step-tab-confirm", "LI"),
      env.el("harness-sync-step-tab-result", "LI")
    ];
    var tabNames = ["preview", "confirm", "result"];
    tabs.forEach(function (tab, index) { tab.setAttribute("data-harness-sync-step", tabNames[index]); });
    root.querySelectorAll = function (selector) {
      return selector === "[data-harness-sync-step]" ? tabs : [];
    };
    env.el("harness-sync-loading", "DIV");
    env.el("harness-sync-loading-title", "STRONG");
    env.el("harness-sync-error", "P").hidden = true;
    env.el("harness-sync-error-text", "SPAN");
    env.el("harness-sync-error-retry", "BUTTON").textContent = "重试";
    env.el("harness-sync-uncompared", "DIV").hidden = true;
    env.el("harness-sync-uncompared-summary", "SPAN");
    env.el("harness-sync-uncompared-list", "UL");
    env.el("harness-sync-uncompared-retry", "BUTTON");
    env.el("harness-sync-step-preview", "SECTION");
    env.el("harness-sync-step-confirm", "SECTION").hidden = true;
    env.el("harness-sync-step-result", "SECTION").hidden = true;
    env.el("harness-sync-step-confirm-sub", "SPAN").textContent = "无需执行";
    env.el("harness-sync-step-confirm-sub").hidden = true;
    env.el("harness-sync-step-result-sub", "SPAN").textContent = "无需执行";
    env.el("harness-sync-step-result-sub").hidden = true;
    env.el("harness-sync-diff-card", "ARTICLE");
    env.el("harness-sync-diff-head", "HEADER");
    env.el("harness-sync-diff-table-wrap", "DIV");
    env.el("harness-sync-diff-body", "TBODY");
    env.el("harness-sync-diff-count", "SPAN");
    env.el("harness-sync-preview-summary", "P");
    env.el("harness-sync-preview-warning", "DIV").hidden = true;
    env.el("harness-sync-preview-hint-text", "SPAN");
    env.el("harness-sync-clean", "DIV").hidden = true;
    env.el("harness-sync-clean-title", "H2");
    env.el("harness-sync-clean-icon", "SPAN");
    env.el("harness-sync-clean-icon-use", "USE").setAttribute("href", "#i-check");
    env.el("harness-sync-unchanged-wrap", "DETAILS").hidden = true;
    env.el("harness-sync-unchanged-label", "SPAN");
    env.el("harness-sync-unchanged-count", "SPAN");
    env.el("harness-sync-unchanged-list", "UL");
    env.el("harness-sync-preview-actions", "DIV");
    env.el("harness-sync-preview-bar-text", "SPAN");
    env.el("harness-sync-to-confirm", "BUTTON");
    env.el("harness-sync-repreview", "BUTTON");
    env.el("harness-sync-scope-open", "BUTTON");
    env.el("harness-sync-scope-open-clean", "BUTTON");
    env.el("harness-sync-confirm-summary", "P");
    env.el("harness-sync-confirm-files", "UL");
    env.el("harness-sync-claude-warning", "DIV").hidden = true;
    env.el("harness-sync-claude-warning-files", "UL");
    env.el("harness-sync-rebuild-note-text", "SPAN");
    env.el("harness-sync-confirm-error", "P").hidden = true;
    env.el("harness-sync-confirm-progress", "DIV").hidden = true;
    env.el("harness-sync-confirm-progress-text", "P");
    env.el("harness-sync-confirm-submit", "BUTTON");
    env.el("harness-sync-back-preview", "BUTTON");
    env.el("harness-sync-result-body", "TBODY");
    env.el("harness-sync-result-badge", "SPAN");
    env.el("harness-sync-result-summary", "P");
    env.el("harness-sync-result-partial", "DIV").hidden = true;
    env.el("harness-sync-result-next", "DIV");
    env.el("harness-sync-result-next-text", "P");
    env.el("harness-sync-result-stats", "P");
    env.el("harness-sync-result-summary", "H2");
    env.el("harness-sync-result-time", "SPAN");
    env.el("harness-sync-result-banner", "DIV");
    env.el("harness-sync-result-unchanged", "DETAILS").hidden = true;
    env.el("harness-sync-result-unchanged-count", "SPAN");
    env.el("harness-sync-result-unchanged-list", "UL");
    env.el("harness-sync-result-retry", "BUTTON").hidden = true;
    env.el("harness-sync-result-again", "BUTTON");
    var scopeDialog = env.el("harness-sync-scope-drawer", "DIALOG");
    env.el("harness-sync-scope-warning", "DIV");
    env.el("harness-sync-scope-warning-title", "STRONG");
    env.el("harness-sync-scope-warning-text", "SPAN");
    env.el("harness-sync-scope-subtitle", "P");
    env.el("harness-sync-scope-error", "P").hidden = true;
    env.el("harness-sync-scope-selected", "SPAN");
    env.el("harness-sync-scope-restore", "BUTTON");
    env.el("harness-sync-scope-cancel", "BUTTON");
    env.el("harness-sync-scope-apply", "BUTTON");
    env.el("harness-sync-scope-change-default", "INPUT");
    env.el("harness-sync-scope-default-model", "SELECT");
    var targetNodes = ["dsh", "codex", "claude"].map(function (tool) {
      var node = env.el("harness-scope-target-" + tool, "INPUT");
      node.setAttribute("data-harness-scope-target", "");
      node.value = tool;
      node.checked = true;
      return node;
    });
    var contentNodes = ["models", "mcp"].map(function (content) {
      var node = env.el("harness-scope-content-" + content, "INPUT");
      node.setAttribute("data-harness-scope-content", "");
      node.value = content;
      node.checked = true;
      return node;
    });
    scopeDialog.querySelectorAll = function (selector) {
      if (selector === "[data-harness-scope-target]") { return targetNodes; }
      if (selector === "[data-harness-scope-content]") { return contentNodes; }
      return [];
    };
    scopeDialog.querySelector = function () { return null; };
    return env;
  }

  function harnessSyncPreviewFixture(path) {
    return {
      selection: { targets: ["dsh", "codex", "claude"], contents: ["models", "mcp"], default_model: "", change_default_model: false },
      targets: [
        {
          tool: "dsh", changed_files: 1, files: [{
            path: path, existed: true, changed: true, added: 0, updated: 1, removed: 0, retained: 1
          }]
        },
        { tool: "codex", changed_files: 0, files: [] },
        { tool: "claude", changed_files: 0, files: [] }
      ],
      warnings: [],
      has_changes: true,
      changes: 1,
      total_files: 1,
      blocked: false
    };
  }

  function harnessSyncResponder(env, state) {
    return function (req) {
      if (req.path === "/api/sync" && req.method === "GET") {
        return { status: 200, data: { confirmed_scope: state.confirmedScope || { targets: ["dsh", "codex", "claude"], contents: ["models", "mcp"] } } };
      }
      if (req.path === "/api/magpie/key/query" && req.method === "POST") {
        if (state.keyMode === "timeout") return { hang: true };
        if (state.keyMode === "server-error") return { status: 502, data: { error: "key gateway unavailable" } };
        if (state.keyMode === "ok-false") return { status: 200, data: { ok: false, failure: { class: "服务端错误", reason: "Magpie 网关返回了服务端错误。" } } };
        return { status: 200, data: { ok: true } };
      }
      if (req.path === "/api/magpie/models/refresh" && req.method === "POST") {
        if (state.modelsMode === "5xx") return { status: 502, data: { error: "models upstream unavailable" } };
        if (state.modelsMode === "ok-false") return { status: 200, data: { ok: false, failure: { class: "服务端错误", reason: "Magpie 网关返回了服务端错误。" } } };
        return { status: 200, data: { ok: true } };
      }
      if (req.path === "/api/sync/preview" && req.method === "POST") {
        if (state.previewFailure) return { status: 409, data: state.previewFailure };
        state.previewCalls++;
        return {
          status: 200,
          data: { preview: state.preview || harnessSyncPreviewFixture(state.previewPath), confirm_token: "harness-token-" + state.previewCalls }
        };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };
  }

  scenario("harness sync key query timeout marks uncompared items, blocks confirm, and retries with new snapshot", async function () {
    var env = harnessSyncEnv();
    var state = {
      keyMode: "timeout",
      modelsMode: "ok",
      previewCalls: 0,
      previewPath: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml"
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.advance(15000);
    assert(env.requestsTo("/api/sync/preview").length === 0, "preview was requested despite key query timeout");
    assert(!env.el("harness-sync-uncompared").hidden, "uncompared panel stayed hidden after key timeout");
    assertContains(env.el("harness-sync-uncompared-list").textContent, "DSH · 任务密钥状态", "key timeout uncompared entry missing DSH");
    assertContains(env.el("harness-sync-uncompared-list").textContent, "Codex · 任务密钥状态", "key timeout uncompared entry missing Codex");
    assertContains(env.el("harness-sync-uncompared-list").textContent, "请求超时", "key timeout reason missing");
    assert(env.el("harness-sync-step-preview").hidden, "preview panel visible while uncompared");
    assert(env.el("harness-sync-step-confirm").hidden, "confirm panel visible while uncompared");
    assert(env.el("harness-sync-to-confirm").hidden, "confirm entry stayed available for uncompared preview");
    assert(env.el("harness-sync-diff-body").children.length === 0, "stale diff rendered while source uncompared");

    state.keyMode = "ok";
    state.previewPath = "/home/ubuntu/.codex/config.toml";
    env.el("harness-sync-uncompared-retry").click();
    await env.flush(120);
    var previewReqs = env.requestsTo("/api/sync/preview");
    assert(previewReqs.length === 1, "retry did not request preview once: " + previewReqs.length);
    assert(previewReqs[0].body.targets.join(",") === "dsh,codex,claude", "retry preview targets = " + JSON.stringify(previewReqs[0].body));
    assert(previewReqs[0].body.contents.join(",") === "models,mcp", "retry preview contents = " + JSON.stringify(previewReqs[0].body));
    assert(env.el("harness-sync-uncompared").hidden, "uncompared panel stayed visible after successful retry");
    assert(!env.el("harness-sync-step-preview").hidden, "preview panel hidden after retry");
    assert(!env.el("harness-sync-to-confirm").hidden, "confirm entry hidden after successful retry");
    assertContains(env.el("harness-sync-diff-body").textContent, "~/.codex/config.toml", "retry did not render diff from the new snapshot");
    assertNotContains(env.el("harness-sync-diff-body").textContent, "cordis.patch.yml", "stale diff path remained after retry");
  });

  scenario("harness sync models 5xx marks uncompared items, blocks confirm, and retries with new snapshot", async function () {
    var env = harnessSyncEnv();
    var state = {
      keyMode: "ok",
      modelsMode: "5xx",
      previewCalls: 0,
      previewPath: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml"
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    assert(env.requestsTo("/api/sync/preview").length === 0, "preview was requested despite models refresh 5xx");
    assert(!env.el("harness-sync-uncompared").hidden, "uncompared panel stayed hidden after models 5xx");
    assertContains(env.el("harness-sync-uncompared-list").textContent, "DSH · 模型和网关", "models 5xx uncompared entry missing DSH");
    assertContains(env.el("harness-sync-uncompared-list").textContent, "models upstream unavailable", "models 5xx reason missing");
    assert(env.el("harness-sync-step-confirm").hidden, "confirm panel visible while models uncompared");
    assert(env.el("harness-sync-to-confirm").hidden, "confirm entry stayed available for models uncompared");
    assert(env.el("harness-sync-diff-body").children.length === 0, "stale diff rendered while models uncompared");

    state.modelsMode = "ok";
    state.previewPath = "/home/ubuntu/.codex/config.toml";
    env.el("harness-sync-uncompared-retry").click();
    await env.flush(120);
    var previewReqs = env.requestsTo("/api/sync/preview");
    assert(previewReqs.length === 1, "retry did not request preview once: " + previewReqs.length);
    assert(env.el("harness-sync-uncompared").hidden, "uncompared panel stayed visible after models retry");
    assert(!env.el("harness-sync-step-preview").hidden, "preview panel hidden after models retry");
    assertContains(env.el("harness-sync-diff-body").textContent, "~/.codex/config.toml", "models retry did not render new snapshot diff");
    assertNotContains(env.el("harness-sync-diff-body").textContent, "cordis.patch.yml", "stale models diff path remained after retry");
  });

  scenario("harness sync backend source failure 409 marks uncompared and clears old confirmation", async function () {
    var env = harnessSyncEnv();
    var state = {
      keyMode: "ok",
      modelsMode: "ok",
      previewCalls: 0,
      previewPath: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml",
      previewFailure: { error: "Magpie 网关返回了服务端错误。", failure: { class: "服务端错误", reason: "Magpie 网关返回了服务端错误。" } }
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    assert(env.requestsTo("/api/sync/preview").length === 1, "initial preview not requested");
    assert(!env.el("harness-sync-uncompared").hidden, "uncompared panel stayed hidden after preview source 409");
    assertContains(env.el("harness-sync-uncompared-list").textContent, "DSH · 模型和网关", "preview 409 uncompared entry missing");
    assert(env.el("harness-sync-to-confirm").hidden, "confirm entry stayed available after source 409");

    state.previewFailure = null;
    state.previewPath = "/home/ubuntu/.codex/config.toml";
    env.el("harness-sync-uncompared-retry").click();
    await env.flush(120);
    assert(env.requestsTo("/api/sync/preview").length === 2, "retry did not re-preview after source 409");
    assert(env.el("harness-sync-uncompared").hidden, "uncompared panel stayed visible after source retry");
    assertContains(env.el("harness-sync-diff-body").textContent, "~/.codex/config.toml", "source retry did not show new preview");
  });

  scenario("harness sync only Claude MCP lists only ~/.claude.json in plaintext warning", async function () {
    var env = harnessSyncEnv();
    var state = {
      keyMode: "ok",
      modelsMode: "ok",
      previewCalls: 0,
      preview: {
        selection: { targets: ["claude"], contents: ["mcp"], default_model: "", change_default_model: false },
        targets: [{
          tool: "claude", changed_files: 1, files: [
            { path: "/home/ubuntu/.claude/settings.json", existed: true, changed: false, added: 0, updated: 0, removed: 0 },
            { path: "/home/ubuntu/.claude.json", existed: true, changed: true, added: 0, updated: 1, removed: 0 }
          ]
        }],
        warnings: [], has_changes: true, changes: 1, total_files: 2, blocked: false
      }
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    assert(!env.el("harness-sync-claude-warning").hidden, "claude warning hidden for MCP plaintext file");
    assert(env.el("harness-sync-claude-warning-files").children.length === 1,
      "claude warning should list only the changed plaintext file, got " + env.el("harness-sync-claude-warning-files").children.length);
    assertContains(env.el("harness-sync-claude-warning-files").textContent, "~/.claude.json", "MCP plaintext file missing");
    assertContains(env.el("harness-sync-claude-warning-files").textContent, "MCP 认证头", "MCP plaintext label missing");
    assertNotContains(env.el("harness-sync-claude-warning-files").textContent, "settings.json", "unchanged settings file still listed");
    assertNotContains(env.el("harness-sync-claude-warning-files").textContent, "网关密钥", "unchanged settings key label still listed");
    assert(env.el("harness-sync-rebuild-note-text").textContent === "下次重建时不会自动恢复任何工具；DSH、Codex 和 Claude Code 均需手动同步。",
      "confirm rebuild note mismatch: " + env.el("harness-sync-rebuild-note-text").textContent);
    assertContains(env.el("harness-sync-preview-hint-text").textContent, "MCP 已纳入比对。",
      "MCP-only preview hint did not describe the selected scope");
    assertNotContains(env.el("harness-sync-preview-hint-text").textContent, "模型与网关",
      "MCP-only preview hint still claimed models were included");
  });

  scenario("harness sync preview hint follows selected contents", async function () {
    var env = harnessSyncEnv();
    var state = {
      keyMode: "ok",
      modelsMode: "ok",
      previewCalls: 0,
      previewPath: "/home/ubuntu/.codex/config.toml"
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    assertContains(env.el("harness-sync-preview-hint-text").textContent, "模型与网关、MCP 均已纳入比对。",
      "full-scope preview hint mismatch");

    state.preview = harnessSyncPreviewFixture("/home/ubuntu/.codex/config.toml");
    state.preview.selection.contents = ["models"];
    env.el("harness-sync-repreview").click();
    await env.flush(120);
    assertContains(env.el("harness-sync-preview-hint-text").textContent, "模型与网关已纳入比对。",
      "models-only preview hint mismatch");
    assertNotContains(env.el("harness-sync-preview-hint-text").textContent, "MCP 均已纳入比对",
      "models-only preview hint still claimed MCP was included");

    state.preview = harnessSyncPreviewFixture("/home/ubuntu/.codex/config.toml");
    state.preview.selection.contents = ["mcp"];
    env.el("harness-sync-repreview").click();
    await env.flush(120);
    assertContains(env.el("harness-sync-preview-hint-text").textContent, "MCP 已纳入比对。",
      "MCP-only preview hint mismatch");
    assertNotContains(env.el("harness-sync-preview-hint-text").textContent, "模型与网关",
      "MCP-only preview hint still claimed models and gateway were included");
  });

  scenario("harness sync preview and confirm keep diff counts and file roles consistent", async function () {
    var env = harnessSyncEnv();
    var preview = syncPreviewFixture([
      syncTargetPlan("dsh", [syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", true, {
        added: 10,
        updated: 1,
        rows: [
          { kind: "add", label: "模型 gateway/one" },
          { kind: "add", label: "模型 gateway/two" },
          { kind: "add", label: "模型 gateway/three" },
          { kind: "add", label: "模型 gateway/four" },
          { kind: "mod", label: "模型 gateway/one · 上下文窗口" }
        ]
      })]),
      syncTargetPlan("codex", [
        syncFilePlan("/home/ubuntu/.codex/models.json", true, {
          added: 2,
          updated: 0,
          rows: [
            { kind: "add", label: "模型 gateway/two" },
            { kind: "add", label: "模型 gateway/four" }
          ]
        }),
        syncFilePlan("/home/ubuntu/.codex/config.toml", true, {
          added: 12,
          updated: 1,
          rows: [
            { kind: "add", label: "默认模型" },
            { kind: "add", label: "模型提供方" },
            { kind: "add", label: "MCP magpie-hub" }
          ]
        })
      ])
    ], {
      selection: { targets: ["dsh", "codex"], contents: ["models", "mcp"], default_model: "" },
      source: syncSourceView({ models_count: 4 })
    });
    var state = {
      keyMode: "ok",
      modelsMode: "ok",
      previewCalls: 0,
      preview: preview
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);

    var diffRows = env.el("harness-sync-diff-body").children;
    assert(diffRows.length === 3, "expected 3 preview rows, got " + diffRows.length);
    var dshDiff = diffRows[0].children[3].textContent;
    assertContains(dshDiff, "0 个模型 → 4 个模型", "DSH model transition mismatch");
    assertContains(dshDiff, "新增 10 项，更新 1 项", "DSH diff counts should use generic items");
    assertNotContains(dshDiff, "10 个模型", "DSH diff counts claimed all items were models");

    var modelsDiff = diffRows[1].children[3].textContent;
    assertContains(modelsDiff, "2 个模型 → 4 个模型", "models.json model transition mismatch");
    assertContains(modelsDiff, "新增 2 项", "models.json diff counts should use generic items");

    var configDiff = diffRows[2].children[3].textContent;
    assertContains(configDiff, "更新配置内容", "config.toml should not be summarized by model count");
    assertNotContains(configDiff, "个模型 →", "config.toml diff headline still claimed a model transition");
    assertContains(configDiff, "新增 12 项，更新 1 项", "config.toml diff counts should use generic items");

    env.el("harness-sync-to-confirm").click();
    await env.flush();
    var confirmRows = env.el("harness-sync-confirm-files").children;
    assert(confirmRows.length === 3, "expected 3 confirm rows, got " + confirmRows.length);
    var dshConfirm = confirmRows[0].children[3].textContent;
    assertContains(dshConfirm, "模型目录", "DSH patch confirm type mismatch");
    assertContains(dshConfirm, "新增 10 项，更新 1 项", "DSH confirm counts mismatch");
    assertNotContains(dshConfirm, "10 个模型", "DSH confirm still said 10 models");

    var modelsConfirm = confirmRows[1].children[3].textContent;
    assertContains(modelsConfirm, "模型目录", "models.json confirm type mismatch");
    assertContains(modelsConfirm, "新增 2 项", "models.json confirm counts mismatch");
    assertNotContains(modelsConfirm, "2 个模型", "models.json confirm still said 2 models");

    var configConfirm = confirmRows[2].children[3].textContent;
    assertContains(configConfirm, "配置文件", "config.toml confirm type mismatch");
    assertContains(configConfirm, "新增 12 项，更新 1 项", "config.toml confirm counts mismatch");
    assertNotContains(configConfirm, "12 个模型", "config.toml confirm still said 12 models");
  });

  scenario("harness sync hides Claude plaintext warning when no Claude plaintext file is written", async function () {
    var env = harnessSyncEnv();
    var state = {
      keyMode: "ok",
      modelsMode: "ok",
      previewCalls: 0,
      previewPath: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml",
      preview: {
        selection: { targets: ["dsh", "claude"], contents: ["models", "mcp"], default_model: "", change_default_model: false },
        targets: [
          { tool: "dsh", changed_files: 1, files: [{ path: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", existed: true, changed: true, added: 0, updated: 1, removed: 0, retained: 1 }] },
          { tool: "claude", changed_files: 0, files: [
            { path: "/home/ubuntu/.claude/settings.json", existed: true, changed: false, added: 0, updated: 0, removed: 0 },
            { path: "/home/ubuntu/.claude.json", existed: true, changed: false, added: 0, updated: 0, removed: 0 }
          ] }
        ],
        warnings: [], has_changes: true, changes: 1, total_files: 3, blocked: false
      }
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    assert(env.el("harness-sync-claude-warning").hidden, "claude warning shown without changed Claude plaintext files");
    assert(env.el("harness-sync-claude-warning-files").children.length === 0, "stale claude warning rows remained");
    assert(env.el("harness-sync-rebuild-note-text").textContent === "下次重建时将自动恢复 DSH；Codex 和 Claude Code 需手动同步。",
      "confirm rebuild note mismatch without Codex: " + env.el("harness-sync-rebuild-note-text").textContent);
  });

  scenario("harness sync scope warning tracks auto-recovery tools and keeps drawer copy consistent", async function () {
    var env = harnessSyncEnv();
    var state = {
      keyMode: "ok",
      modelsMode: "ok",
      previewCalls: 0,
      confirmedScope: { targets: ["dsh", "codex", "claude"], contents: ["models", "mcp"] },
      previewPath: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml"
    };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    env.el("harness-sync-scope-open").click();
    await env.flush();

    var claudeBox = env.el("harness-scope-target-claude", "INPUT");
    claudeBox.checked = false;
    claudeBox.dispatchEvent({ type: "change" });
    assert(env.el("harness-sync-scope-warning").hidden, "warning shown when only Claude was removed from auto-recovery");
    assertContains(env.el("harness-sync-scope-subtitle").textContent, "下次重建时将自动恢复 DSH 和 Codex；Claude Code 需手动同步。",
      "drawer subtitle did not describe actual auto-recovery scope");

    var codexBox = env.el("harness-scope-target-codex", "INPUT");
    codexBox.checked = false;
    codexBox.dispatchEvent({ type: "change" });
    assert(!env.el("harness-sync-scope-warning").hidden, "warning hidden after dropping Codex from auto-recovery");
    assert(env.el("harness-sync-scope-warning-title").textContent === "下次重建的自动恢复范围将缩小",
      "scope warning title mismatch: " + env.el("harness-sync-scope-warning-title").textContent);
    assertContains(env.el("harness-sync-scope-warning-text").textContent, "只自动恢复 DSH", "scope warning missing remaining auto-recovery tool");
    assertContains(env.el("harness-sync-scope-warning-text").textContent, "Codex 不会自动恢复", "scope warning missing dropped tool");
    assertContains(env.el("harness-sync-scope-subtitle").textContent, "下次重建时将自动恢复 DSH；Codex 和 Claude Code 需手动同步。",
      "drawer subtitle mismatch after dropping Codex");
    assert(!env.el("harness-sync-scope-restore").hidden, "restore button hidden while auto-recovery scope shrunk");

    env.el("harness-sync-scope-restore").click();
    assert(env.el("harness-scope-target-codex", "INPUT").checked, "restore did not re-check Codex");
    assert(env.el("harness-scope-target-claude", "INPUT").checked, "restore did not re-check Claude");
    assert(env.el("harness-sync-scope-warning").hidden, "warning remained after restoring previous scope");
  });

  scenario("harness sync result simplifies Claude description and reuses recovery scope copy", async function () {
    var env = harnessSyncEnv();
    var base = harnessSyncResponder(env, {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0,
      preview: {
        selection: { targets: ["dsh", "claude"], contents: ["models", "mcp"], default_model: "", change_default_model: false },
        source: syncSourceView({ models_count: 3 }),
        targets: [
          { tool: "dsh", changed_files: 1, files: [{ path: "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", existed: true, changed: true, added: 0, updated: 1, removed: 0, retained: 1 }] },
          { tool: "claude", changed_files: 2, files: [
            { path: "/home/ubuntu/.claude/settings.json", existed: true, changed: true, added: 0, updated: 1, removed: 0 },
            { path: "/home/ubuntu/.claude.json", existed: true, changed: true, added: 0, updated: 1, removed: 0 }
          ] }
        ],
        warnings: [], has_changes: true, changes: 3, total_files: 3, blocked: false
      }
    });
    env.respond = function (req) {
      if (req.path === "/api/sync/apply" && req.method === "POST") {
        return { status: 200, data: { operation_id: "op-sync-1" } };
      }
      if (req.path === "/api/sync/operations/op-sync-1" && req.method === "GET") {
        return {
          status: 200,
          data: {
            id: "op-sync-1", status: "done",
            result: {
              status: "done",
              targets: [
                { tool: "dsh", result: "written", key_status: "available", files: ["/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml"], description: "DSH 配置已写入。" },
                { tool: "claude", result: "written", key_status: "available", files: ["/home/ubuntu/.claude/settings.json", "/home/ubuntu/.claude.json"], description: "已写入明文 Key：~/.claude/settings.json、~/.claude.json。回读通过 · 生效未验证。运行新进程后才会读取密钥。" }
              ]
            }
          }
        };
      }
      return base(req);
    };
    env.load();
    await env.flush(120);
    env.el("harness-sync-to-confirm").click();
    env.el("harness-sync-confirm-submit").click();
    await env.flush(200);
    var claudeRow = env.el("harness-sync-result-body").children[1];
    assert(claudeRow && claudeRow.getAttribute("data-harness-result-tool") === "claude", "claude result row missing");
    var configText = claudeRow.children[3].textContent;
    assertContains(configText, "3 个模型 · 4 项 MCP", "claude result should show both model and MCP counts when both are written");
    assertContains(configText, "明文密钥已写入，实际生效情况未验证", "claude result simplification missing");
    assertNotContains(configText, "settings.json", "claude result repeated file paths");
    assertNotContains(configText, "运行新进程", "claude result kept verbose server description");
    assert(env.el("harness-sync-result-next-text").textContent === "下次重建时将自动恢复 DSH；Codex 和 Claude Code 需手动同步。",
      "result next text mismatch: " + env.el("harness-sync-result-next-text").textContent);
  });

  scenario("harness sync 403 confirm_invalid re-previews once without the old token", async function () {
    var env = harnessSyncEnv();
    var base = harnessSyncResponder(env, {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.codex/config.toml"
    });
    var previewBodies = [];
    env.respond = function (req) {
      if (req.path === "/api/sync/preview" && req.method === "POST") {
        previewBodies.push(req.body);
        if (req.body.confirm_token) {
          return { status: 403, data: { code: "confirm_invalid", error: "确认已失效，请重新预览。" } };
        }
        return {
          status: 200,
          data: { preview: harnessSyncPreviewFixture("/home/ubuntu/.codex/config.toml"), confirm_token: "fresh-token-" + previewBodies.length }
        };
      }
      return base(req);
    };
    env.load();
    await env.flush(120);
    assert(previewBodies.length === 1 && !previewBodies[0].confirm_token, "initial preview should not carry a confirm token");
    env.el("harness-sync-scope-open").click();
    await env.flush();
    env.el("harness-sync-scope-apply").click();
    await env.flush(200);
    assert(previewBodies.length === 3, "403 confirm_invalid should re-preview once, got " + previewBodies.length + " preview calls");
    assert(previewBodies[1].confirm_token === "fresh-token-1", "scope re-preview did not carry the active token");
    assert(!previewBodies[2].confirm_token, "auto retry still carried the invalid token");
    assert(env.el("harness-sync-error").hidden, "error banner shown after successful confirm_invalid retry");
    assert(!env.el("harness-sync-step-preview").hidden, "preview panel hidden after successful confirm_invalid retry");
    assert(!env.el("harness-sync-to-confirm").hidden, "confirm entry hidden after successful confirm_invalid retry");
    assertContains(env.el("harness-sync-preview-warning").textContent, "确认已失效", "confirm_invalid retry warning missing");
  });

  scenario("harness sync error state keeps retry entry and limits invalid-token retries", async function () {
    var env = harnessSyncEnv();
    var base = harnessSyncResponder(env, {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.codex/config.toml"
    });
    var previewBodies = [];
    var failNoToken = false;
    env.respond = function (req) {
      if (req.path === "/api/sync/preview" && req.method === "POST") {
        previewBodies.push(req.body);
        if (req.body.confirm_token) {
          return { status: 403, data: { code: "confirm_invalid", error: "确认已失效，请重新预览。" } };
        }
        if (failNoToken) {
          return { status: 403, data: { code: "confirm_invalid", error: "确认已失效，请重新预览。" } };
        }
        return {
          status: 200,
          data: { preview: harnessSyncPreviewFixture("/home/ubuntu/.codex/config.toml"), confirm_token: "fresh-token-" + previewBodies.length }
        };
      }
      return base(req);
    };
    env.load();
    await env.flush(120);
    env.el("harness-sync-scope-open").click();
    await env.flush();
    failNoToken = true;
    env.el("harness-sync-scope-apply").click();
    await env.flush(200);
    assert(previewBodies.length === 3, "invalid token should auto retry at most once, got " + previewBodies.length + " preview calls");
    assert(!env.el("harness-sync-error").hidden, "error banner stayed hidden after failed retry");
    assertContains(env.el("harness-sync-error-text").textContent, "确认已失效", "error banner message missing");
    assert(env.el("harness-sync-step-preview").hidden, "preview panel visible in error state");
    assert(env.el("harness-sync-error-retry").hidden === false, "error banner lost its retry button");
    assertContains(env.el("harness-sync-error-retry").textContent, "重试", "error retry button label mismatch");

    failNoToken = false;
    env.el("harness-sync-error-retry").click();
    await env.flush(200);
    assert(previewBodies.length === 4, "error retry button did not start a new preview");
    assert(!previewBodies[3].confirm_token, "error retry should drop the old confirm token");
    assert(env.el("harness-sync-error").hidden, "error banner stayed visible after retry succeeded");
    assert(!env.el("harness-sync-step-preview").hidden, "preview panel stayed hidden after retry succeeded");
  });

  scenario("harness sync MCP-only result omits model count and shows MCP summary", async function () {
    var env = harnessSyncEnv();
    var preview = {
      selection: { targets: ["claude"], contents: ["mcp"], default_model: "", change_default_model: false },
      source: syncSourceView({ models_count: 3 }),
      targets: [{
        tool: "claude", changed_files: 1, files: [
          { path: "/home/ubuntu/.claude/settings.json", existed: true, changed: false, added: 0, updated: 0, removed: 0 },
          { path: "/home/ubuntu/.claude.json", existed: true, changed: true, added: 0, updated: 1, removed: 0 }
        ]
      }],
      warnings: [], has_changes: true, changes: 1, total_files: 2, blocked: false
    };
    var base = harnessSyncResponder(env, { keyMode: "ok", modelsMode: "ok", previewCalls: 0, preview: preview });
    env.respond = function (req) {
      if (req.path === "/api/sync/apply" && req.method === "POST") {
        return { status: 200, data: { operation_id: "op-sync-mcp" } };
      }
      if (req.path === "/api/sync/operations/op-sync-mcp" && req.method === "GET") {
        return {
          status: 200,
          data: {
            id: "op-sync-mcp", status: "done",
            result: {
              status: "done",
              targets: [
                { tool: "claude", result: "written", key_status: "available", files: ["/home/ubuntu/.claude.json"], description: "已写入明文 Key：~/.claude.json。回读通过 · 生效未验证。运行新进程后才会读取密钥。" }
              ]
            }
          }
        };
      }
      return base(req);
    };
    env.load();
    await env.flush(120);
    env.el("harness-sync-to-confirm").click();
    env.el("harness-sync-confirm-submit").click();
    await env.flush(200);
    var claudeRow = env.el("harness-sync-result-body").children[0];
    assert(claudeRow && claudeRow.getAttribute("data-harness-result-tool") === "claude", "claude result row missing");
    var filesText = claudeRow.children[2].textContent;
    var configText = claudeRow.children[3].textContent;
    assertContains(filesText, "~/.claude.json", "MCP result file column missing written file");
    assertContains(configText, "4 项 MCP", "MCP-only result summary missing MCP count");
    assertNotContains(configText, "3 个模型", "MCP-only result summary still showed model count");
    assertNotContains(configText, "个模型", "MCP-only result summary still mentioned models");
    assertContains(configText, "明文密钥已写入，实际生效情况未验证", "MCP-only Claude description mismatch");
  });

  function harnessSyncNoDiffFixture(extra) {
    var preview = syncPreviewFixture([
      syncTargetPlan("dsh", [
        syncFilePlan("/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml", false),
        syncFilePlan("/home/ubuntu/.dsh/profiles/multica/mcp.yml", false),
        syncFilePlan("/home/ubuntu/.dsh/cordis.patch.yml", false)
      ]),
      syncTargetPlan("codex", [
        syncFilePlan("/home/ubuntu/.codex/config.toml", false),
        syncFilePlan("/home/ubuntu/.codex/models.json", false),
        syncFilePlan("/home/ubuntu/.codex/auth.json", false)
      ]),
      syncTargetPlan("claude", [
        syncFilePlan("/home/ubuntu/.claude/settings.json", false),
        syncFilePlan("/home/ubuntu/.claude.json", false),
        syncFilePlan("/home/ubuntu/.claude/mcp.json", false)
      ])
    ], {
      selection: { targets: ["dsh", "codex", "claude"], contents: ["models", "mcp"], default_model: "", change_default_model: false },
      source: syncSourceView({ models_count: 2 })
    });
    if (extra) preview = extra(preview) || preview;
    return preview;
  }

  scenario("harness sync no-diff collapses empty table and marks later steps skipped", async function () {
    var env = harnessSyncEnv();
    var state = { keyMode: "ok", modelsMode: "ok", previewCalls: 0, preview: harnessSyncNoDiffFixture() };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    assert(!env.el("harness-sync-clean").hidden, "no-diff conclusion stayed hidden");
    assert(env.el("harness-sync-clean-title").textContent === "当前范围内的配置已是最新，无需同步",
      "no-diff conclusion mismatch: " + env.el("harness-sync-clean-title").textContent);
    assert(env.el("harness-sync-diff-head").hidden, "diff header stayed visible with no changes");
    assert(env.el("harness-sync-diff-table-wrap").hidden, "empty diff table stayed visible with no changes");
    assert(env.el("harness-sync-diff-body").children.length === 0, "no-diff preview rendered diff rows");
    assert(env.el("harness-sync-to-confirm").hidden, "confirm entry stayed available with no changes");
    assert(env.el("harness-sync-preview-actions").hidden, "preview action bar stayed visible with no changes");
    assert(!env.el("harness-sync-scope-open-clean").disabled, "adjust-scope entry disabled in no-diff state");
    assert(!env.el("harness-sync-step-confirm-sub").hidden, "confirm step skip label hidden");
    assert(env.el("harness-sync-step-confirm-sub").textContent === "无需执行", "confirm skip label mismatch");
    assert(!env.el("harness-sync-step-result-sub").hidden, "result step skip label hidden");
    assert(env.el("harness-sync-step-result-sub").textContent === "无需执行", "result skip label mismatch");
    assert(env.el("harness-sync-step-tab-confirm").getAttribute("aria-disabled") === "true", "confirm step not marked disabled");
    assert(env.el("harness-sync-step-tab-result").getAttribute("aria-disabled") === "true", "result step not marked disabled");

    var wrap = env.el("harness-sync-unchanged-wrap");
    assert(!wrap.hidden, "unchanged files entry hidden with 9 unchanged files");
    assert(env.el("harness-sync-unchanged-count").textContent === "9", "unchanged count mismatch: " + env.el("harness-sync-unchanged-count").textContent);
    assert(env.el("harness-sync-unchanged-label").textContent === "查看未变化的文件", "collapsed unchanged label mismatch");
    var groups = env.el("harness-sync-unchanged-list").children;
    assert(groups.length === 3, "unchanged files not grouped by tool, got " + groups.length);
    var pathCount = 0;
    for (var i = 0; i < groups.length; i++) pathCount += groups[i].children[1].children.length;
    assert(pathCount === 9, "unchanged group path count = " + pathCount);
    assertContains(groups[0].children[0].textContent, "DSH", "first unchanged group missing DSH label");
    assertContains(env.el("harness-sync-unchanged-list").textContent, "~/.codex/config.toml", "unchanged paths missing codex config");

    wrap.open = true;
    wrap.dispatchEvent({ type: "toggle" });
    assert(env.el("harness-sync-unchanged-label").textContent === "收起未变化的文件（9）",
      "expanded unchanged label mismatch: " + env.el("harness-sync-unchanged-label").textContent);
    assert(env.el("harness-sync-unchanged-count").hidden, "unchanged count badge stayed visible when expanded");
    wrap.open = false;
    wrap.dispatchEvent({ type: "toggle" });
    assert(env.el("harness-sync-unchanged-label").textContent === "查看未变化的文件", "collapse did not restore unchanged label");
    assert(!env.el("harness-sync-unchanged-count").hidden, "unchanged count badge stayed hidden when collapsed");
  });

  scenario("harness sync re-preview shows comparing state and handles 0 to diff to 0", async function () {
    var env = harnessSyncEnv();
    var state = { keyMode: "ok", modelsMode: "ok", previewCalls: 0, preview: harnessSyncNoDiffFixture() };
    var deferredPreview = null;
    var base = harnessSyncResponder(env, state);
    env.respond = function (req) {
      if (req.path === "/api/sync/preview" && req.method === "POST" && deferredPreview) {
        var d = deferredPreview;
        deferredPreview = null;
        state.previewCalls++;
        return d(req);
      }
      return base(req);
    };
    env.load();
    await env.flush(120);
    assert(!env.el("harness-sync-clean").hidden, "initial no-diff state missing");

    deferredPreview = function () { return { defer: true }; };
    var previewCallsBefore = env.requestsTo("/api/sync/preview").length;
    env.el("harness-sync-repreview").click();
    await env.flush(120);
    var pending = env.requestsTo("/api/sync/preview");
    assert(pending.length === previewCallsBefore + 1, "re-preview did not request preview once");
    var lastReq = pending[pending.length - 1];
    assert(!env.el("harness-sync-loading").hidden, "loading card hidden while comparing");
    assert(env.el("harness-sync-loading-title").textContent === "正在比对…",
      "comparing loading label mismatch: " + env.el("harness-sync-loading-title").textContent);
    assert(env.el("harness-sync-step-preview").hidden, "preview panel stayed visible while comparing");
    assert(env.el("harness-sync-step-confirm-sub").hidden, "skip label stayed visible while comparing");
    assert(env.el("harness-sync-repreview").disabled, "re-preview button not disabled while comparing");
    env.el("harness-sync-repreview").click();
    await env.flush(80);
    assert(env.requestsTo("/api/sync/preview").length === previewCallsBefore + 1, "duplicate preview submitted while comparing");

    lastReq.resolve(200, { preview: harnessSyncPreviewFixture("/home/ubuntu/.codex/config.toml"), confirm_token: "token-diff" });
    await env.flush(120);
    assert(env.el("harness-sync-loading").hidden, "loading card stayed visible after diff preview");
    assert(env.el("harness-sync-clean").hidden, "no-diff conclusion stayed visible with changes");
    assert(!env.el("harness-sync-diff-head").hidden, "diff header hidden with changes");
    assert(!env.el("harness-sync-diff-table-wrap").hidden, "diff table hidden with changes");
    assert(env.el("harness-sync-diff-body").children.length === 1, "diff row not rendered");
    assert(!env.el("harness-sync-to-confirm").hidden, "confirm entry hidden with changes");
    assert(env.el("harness-sync-step-confirm-sub").hidden, "skip label visible with changes");
    assert(!env.el("harness-sync-repreview").disabled, "re-preview button stayed disabled after success");

    deferredPreview = function () { return { defer: true }; };
    env.el("harness-sync-repreview").click();
    await env.flush(120);
    pending = env.requestsTo("/api/sync/preview");
    pending[pending.length - 1].resolve(500, { error: "比对失败，请稍后重试。" });
    await env.flush(120);
    assert(!env.el("harness-sync-error").hidden, "error banner hidden after failed compare");
    assertContains(env.el("harness-sync-error-text").textContent, "比对失败", "compare failure reason missing");
    assert(env.el("harness-sync-step-preview").hidden, "preview panel visible after failed compare");
    assert(env.el("harness-sync-step-confirm-sub").hidden, "skip label visible after failed compare");
    assertContains(env.el("harness-sync-error-retry").textContent, "重试", "error retry label missing");

    deferredPreview = function () { return { defer: true }; };
    env.el("harness-sync-error-retry").click();
    await env.flush(120);
    pending = env.requestsTo("/api/sync/preview");
    pending[pending.length - 1].resolve(200, { preview: harnessSyncNoDiffFixture(), confirm_token: "" });
    await env.flush(120);
    assert(env.el("harness-sync-error").hidden, "error banner stayed visible after successful retry");
    assert(!env.el("harness-sync-clean").hidden, "no-diff conclusion missing after retry");
    assert(env.el("harness-sync-diff-table-wrap").hidden, "diff table visible after returning to no-diff");
    assert(env.el("harness-sync-to-confirm").hidden, "confirm entry visible after returning to no-diff");
    assert(!env.el("harness-sync-step-confirm-sub").hidden, "skip label hidden after returning to no-diff");
    assert(env.el("harness-sync-unchanged-count").textContent === "9", "unchanged count not restored after retry");
  });

  scenario("harness sync reload with confirmed empty scope skips auto preview and keeps scope entry", async function () {
    var env = harnessSyncEnv();
    env.el("harness-sync-root", "DIV").setAttribute("data-scope-confirmed", "true");
    ["dsh", "codex", "claude"].forEach(function (tool) {
      env.el("harness-scope-target-" + tool, "INPUT").checked = false;
    });
    ["models", "mcp"].forEach(function (content) {
      env.el("harness-scope-content-" + content, "INPUT").checked = false;
    });
    var state = {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0,
      confirmedScope: { targets: [], contents: [] }
    };
    var base = harnessSyncResponder(env, state);
    env.respond = function (req) {
      if (req.path === "/api/sync/preview" && req.method === "POST") {
        var body = req.body || {};
        if (!(body.targets || []).length && !(body.contents || []).length) {
          return { status: 400, data: { error: "请至少选择一个工具。" } };
        }
      }
      return base(req);
    };
    env.load();
    await env.flush(150);
    assert(env.requestsTo("/api/sync/preview").length === 0, "confirmed empty scope auto-sent preview");
    assert(env.el("harness-sync-error").hidden, "confirmed empty scope fell into root error");
    assert(env.el("harness-sync-loading").hidden, "loading stayed visible on confirmed empty scope");
    assert(!env.el("harness-sync-clean").hidden, "confirmed empty scope clean card hidden");
    assert(env.el("harness-sync-clean-title").textContent === "请选择比对范围",
      "confirmed empty scope title mismatch: " + env.el("harness-sync-clean-title").textContent);
    assertContains(env.el("harness-sync-scope-open-clean").className, "primary",
      "confirmed empty scope adjust-scope entry not highlighted");
    env.el("harness-sync-scope-open-clean").click();
    await env.flush();
    var dsh = env.el("harness-scope-target-dsh", "INPUT");
    var models = env.el("harness-scope-content-models", "INPUT");
    assert(dsh.checked === false && models.checked === false, "confirmed empty scope reload kept stale checkbox selection");
    assert(env.el("harness-sync-scope-apply").disabled === true, "empty scope apply should stay disabled until selection");
    dsh.checked = true;
    dsh.dispatchEvent({ type: "change" });
    models.checked = true;
    models.dispatchEvent({ type: "change" });
    assert(env.el("harness-sync-scope-apply").disabled === false, "scope apply stayed disabled after selecting tool and content");
    state.preview = harnessSyncNoDiffFixture(function (preview) {
      preview.selection = { targets: ["dsh"], contents: ["models"], default_model: "", change_default_model: false };
      preview.targets = [];
      return preview;
    });
    env.el("harness-sync-scope-apply").click();
    await env.flush(150);
    var reqs = env.requestsTo("/api/sync/preview");
    assert(reqs.length === 1, "scope apply did not send preview after empty reload: " + reqs.length);
    assert(reqs[0].body.targets.join(",") === "dsh", "scope apply targets = " + JSON.stringify(reqs[0].body.targets));
    assert(reqs[0].body.contents.join(",") === "models", "scope apply contents = " + JSON.stringify(reqs[0].body.contents));
    assert(env.el("harness-sync-error").hidden, "valid scope preview after empty reload failed");
  });

  scenario("harness sync empty scope prompts and highlights adjust-scope", async function () {
    var env = harnessSyncEnv();
    var state = { keyMode: "ok", modelsMode: "ok", previewCalls: 0, preview: harnessSyncNoDiffFixture() };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    env.el("harness-sync-scope-open-clean").click();
    await env.flush();
    ["dsh", "codex", "claude"].forEach(function (tool) {
      var box = env.el("harness-scope-target-" + tool, "INPUT");
      box.checked = false;
      box.dispatchEvent({ type: "change" });
    });
    assert(env.el("harness-sync-scope-error").textContent === "请选择比对范围",
      "empty scope prompt mismatch: " + env.el("harness-sync-scope-error").textContent);
    assert(!env.el("harness-sync-scope-error").hidden, "empty scope prompt hidden");
    var scopeApply = env.el("harness-sync-scope-apply");
    assert(scopeApply.disabled === true, "empty target scope should disable re-preview");
    assert(scopeApply.getAttribute("aria-disabled") === "true", "empty target scope aria-disabled mismatch");
    var previewCallsBefore = env.requestsTo("/api/sync/preview").length;
    if (!scopeApply.disabled) scopeApply.click();
    await env.flush(80);
    assert(env.requestsTo("/api/sync/preview").length === previewCallsBefore, "empty scope still requested preview");

    state.preview = harnessSyncNoDiffFixture(function (preview) {
      preview.selection = { targets: [], contents: ["models", "mcp"], default_model: "", change_default_model: false };
      preview.targets = [];
      return preview;
    });
    env.el("harness-sync-repreview").click();
    await env.flush(120);
    assert(env.el("harness-sync-clean-title").textContent === "请选择比对范围",
      "empty scope result title mismatch: " + env.el("harness-sync-clean-title").textContent);
    assertContains(env.el("harness-sync-scope-open-clean").className, "primary", "adjust-scope entry not highlighted for empty scope");
    assert(env.el("harness-sync-unchanged-wrap").hidden, "unchanged entry shown for empty scope");
    assert(env.el("harness-sync-to-confirm").hidden, "confirm entry shown for empty scope");
  });

  scenario("harness sync empty scope shows warning icon instead of success check", async function () {
    var env = harnessSyncEnv();
    var state = { keyMode: "ok", modelsMode: "ok", previewCalls: 0, preview: harnessSyncNoDiffFixture() };
    env.respond = harnessSyncResponder(env, state);
    env.load();
    await env.flush(120);
    assert(env.el("harness-sync-clean-icon-use").getAttribute("href") === "#i-check",
      "no-diff state should keep success check icon: " + env.el("harness-sync-clean-icon-use").getAttribute("href"));
    assertNotContains(env.el("harness-sync-clean-icon").className, "is-warn", "no-diff state marked as warning");

    state.preview = harnessSyncNoDiffFixture(function (preview) {
      preview.selection = { targets: [], contents: ["models", "mcp"], default_model: "", change_default_model: false };
      preview.targets = [];
      return preview;
    });
    env.el("harness-sync-repreview").click();
    await env.flush(120);
    assert(env.el("harness-sync-clean-title").textContent === "请选择比对范围",
      "empty scope result title mismatch: " + env.el("harness-sync-clean-title").textContent);
    var iconUse = env.el("harness-sync-clean-icon-use").getAttribute("href");
    assert(iconUse !== "#i-check", "empty scope kept success check icon");
    assert(iconUse === "#i-alert", "empty scope icon should be warning alert: " + iconUse);
    assertContains(env.el("harness-sync-clean-icon").className, "is-warn", "empty scope icon not styled as warning");
    assertContains(env.el("harness-sync-scope-open-clean").className, "primary", "adjust-scope entry not highlighted for empty scope");

    state.preview = harnessSyncNoDiffFixture();
    env.el("harness-sync-repreview").click();
    await env.flush(120);
    assert(env.el("harness-sync-clean-icon-use").getAttribute("href") === "#i-check",
      "success check icon not restored after returning to no-diff");
    assertNotContains(env.el("harness-sync-clean-icon").className, "is-warn", "warning style stayed after returning to no-diff");
  });

  function harnessMCPAllConfirmedPreviewFixture() {
    return {
      selection: {
        targets: ["dsh"], contents: ["models", "mcp"], mcp_mode: "all",
        mcp_services: [{ name: "magpie-web-search" }, { name: "example-docs" }]
      },
      targets: [{ tool: "dsh", changed_files: 0, files: [] }],
      warnings: [], has_changes: false, changes: 0, total_files: 0, blocked: false,
      scope_changed: true, confirmable: true
    };
  }

  function harnessMCPEmptyTargetScopeOnlyPreview() {
    return {
      selection: {
        targets: [], contents: [], mcp_mode: "custom", mcp_services: [], mcp_cleanup: []
      },
      targets: [],
      cleanup: [{
        id: "dsh|/home/ubuntu/.dsh/cordis.patch.yml|magpie-web-search",
        tool: "dsh", file: "/home/ubuntu/.dsh/cordis.patch.yml",
        service: "magpie-web-search", title: "网页搜索",
        deletable: true, selected: false
      }],
      warnings: [], has_changes: false, changes: 0, total_files: 0, blocked: false,
      scope_changed: true, scope_only: true, confirmable: true
    };
  }

  scenario("harness sync clearing all MCP keeps re-preview available for cleanup and scope-only", async function () {
    var env = harnessSyncMCPEnv();
    var state = {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.dsh/cordis.patch.yml",
      refreshScope: harnessMCPScopeFixture(),
      preview: harnessMCPAllConfirmedPreviewFixture()
    };
    env.respond = harnessSyncMCPResponder(env, state);
    env.load();
    await env.flush(150);
    env.el("harness-sync-scope-open").click();
    await env.flush(150);
    env.el("harness-sync-mcp-clear").click();
    var apply = env.el("harness-sync-scope-apply");
    assert(apply.disabled === false, "clearing MCP disabled re-preview for cleanup/scope-only");
    assert(apply.getAttribute("aria-disabled") === "false", "clearing MCP aria-disabled=true");
    var before = env.requestsTo("/api/sync/preview").length;
    apply.click();
    await env.flush(150);
    var reqs = env.requestsTo("/api/sync/preview");
    assert(reqs.length === before + 1, "clearing MCP did not request preview");
    var body = reqs[reqs.length - 1].body;
    assert(body.mcp_mode === "custom", "cleared MCP preview mode = " + body.mcp_mode);
    assert((body.mcp_services || []).length === 0, "cleared MCP preview services = " + JSON.stringify(body.mcp_services));
  });

  scenario("harness sync empty target scope keeps MCP scope-only re-preview available", async function () {
    var env = harnessSyncMCPEnv();
    var state = {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.dsh/cordis.patch.yml",
      refreshScope: harnessMCPScopeFixture(),
      preview: harnessMCPAllConfirmedPreviewFixture()
    };
    env.respond = harnessSyncMCPResponder(env, state);
    env.load();
    await env.flush(150);
    env.el("harness-sync-scope-open").click();
    await env.flush(150);
    ["dsh", "codex", "claude"].forEach(function (tool) {
      var box = env.el("harness-scope-target-" + tool, "INPUT");
      box.checked = false;
      box.dispatchEvent({ type: "change" });
    });
    assert(env.el("harness-sync-scope-error").textContent === "请选择比对范围",
      "empty target prompt mismatch: " + env.el("harness-sync-scope-error").textContent);
    var apply = env.el("harness-sync-scope-apply");
    assert(apply.disabled === true, "plain empty target scope should disable re-preview");
    env.el("harness-sync-mcp-clear").click();
    assert(apply.disabled === false, "MCP scope change blocked by disabled when no target tools selected");
    assert(apply.getAttribute("aria-disabled") === "false", "MCP scope-only re-preview aria-disabled=true");
    state.preview = harnessMCPEmptyTargetScopeOnlyPreview();
    var before = env.requestsTo("/api/sync/preview").length;
    apply.click();
    await env.flush(150);
    var reqs = env.requestsTo("/api/sync/preview");
    assert(reqs.length === before + 1, "empty target MCP scope-only change did not request preview");
    var body = reqs[reqs.length - 1].body;
    assert((body.targets || []).length === 0, "empty target preview expanded targets: " + JSON.stringify(body.targets));
    assert(body.mcp_mode === "custom", "empty target preview mcp_mode = " + body.mcp_mode);
    assert((body.mcp_services || []).length === 0, "empty target preview mcp_services = " + JSON.stringify(body.mcp_services));
    assert(env.el("harness-sync-clean-title").textContent === "仅改变恢复范围，配置文件保持不变",
      "empty target scope-only title mismatch: " + env.el("harness-sync-clean-title").textContent);
    assert(env.el("harness-sync-scope-error").hidden, "scope-only empty target kept empty-scope error");
    assert(env.el("harness-sync-to-confirm").hidden === false, "scope-only empty target confirm entry hidden");
  });

  function harnessPageEnv(tool, displayName) {
    var env = createEnv({});
    var page = env.el("harness-page", "MAIN");
    env.el("harness-refresh-error", "P").hidden = true;
    env.el("harness-refresh-all", "BUTTON");
    var card = env.el("harness-card-" + tool, "ARTICLE");
    card.setAttribute("data-harness-tool", tool);
    card.setAttribute("data-tool-name", displayName);
    card.setAttribute("data-package", "@example/" + tool);
    card.setAttribute("data-current", "2.1.0");
    card.setAttribute("data-latest", "2.2.0");
    card.setAttribute("data-previous", "2.0.0");
    card.setAttribute("data-initial", "2.0.0");

    function button(name, selector) {
      var btn = env.el(name, "BUTTON");
      btn.closest = function (query) {
        return query === selector ? card : null;
      };
      return btn;
    }
    var manage = button("harness-manage-" + tool, "[data-harness-tool]");
    var upgrade = button("harness-upgrade-" + tool, "[data-harness-tool]");
    var detail = button("harness-detail-" + tool, "[data-harness-tool]");
    var daemonRestartButton = env.el("harness-daemon-restart-" + tool, "BUTTON");
    page.querySelectorAll = function (selector) {
      if (selector === "[data-harness-manage]") return [manage];
      if (selector === "[data-harness-upgrade]") return [upgrade];
      if (selector === "[data-harness-detail]") return [detail];
      if (selector === "[data-harness-daemon-restart]") return [daemonRestartButton];
      return [];
    };
    env.el("harness-daemon-confirm-body");
    env.el("harness-daemon-confirm-error").hidden = true;
    env.el("harness-daemon-confirm-cancel", "BUTTON");
    env.el("harness-daemon-confirm-ok", "BUTTON");
    env.daemonDialog = new FakeDialog(env, "harness-daemon-confirm-dialog");
    env.elements["harness-daemon-confirm-dialog"] = env.daemonDialog;

    var drawer = new FakeDialog(env, "harness-version-drawer");
    env.elements["harness-version-drawer"] = drawer;
    env.el("harness-version-tool-name", "SPAN");
    env.el("harness-version-current-value", "STRONG");
    env.el("harness-version-current-line", "CODE");
    env.el("harness-version-compat", "P").hidden = true;
    env.el("harness-version-list", "DIV");
    env.el("harness-version-error", "P").hidden = true;
    env.el("harness-version-search", "INPUT");
    env.el("harness-version-prerelease", "INPUT");
    env.el("harness-version-refresh", "BUTTON");
    env.el("harness-version-more", "BUTTON").hidden = true;
    env.el("harness-upgrade-impact-text", "P");
    env.el("harness-upgrade-impact-route", "P");
    env.el("harness-version-steps", "OL").hidden = true;
    env.el("harness-version-progress-detail", "P");
    env.el("harness-version-confirm", "BUTTON").disabled = true;
    env.el("harness-version-cancel", "BUTTON");
    env.el("harness-version-rollback", "BUTTON").hidden = true;
    env.el("harness-version-initial", "BUTTON").hidden = true;
    env.el("harness-version-close", "BUTTON");
    var detailDrawer = new FakeDialog(env, "harness-detail-drawer");
    env.elements["harness-detail-drawer"] = detailDrawer;
    env.el("harness-detail-close", "BUTTON");
    env.el("harness-detail-subtitle", "P");
    env.el("harness-detail-panel-" + tool, "SECTION").hidden = true;
    env.drawer = drawer;
    env.detailDrawer = detailDrawer;
    return env;
  }

  function harnessPageResponder(env) {
    return function (req) {
      if (req.path.indexOf("/api/harness/versions?") === 0 && req.method === "GET") {
        var match = /[?&]tool=([^&]+)/.exec(req.path);
        var tool = match ? decodeURIComponent(match[1]) : "";
        if (tool === "dsh" || tool === "codex" || tool === "claude") {
          var card = env.elements["harness-card-" + tool];
          var current = card ? (card.getAttribute("data-current") || "") : "2.1.0";
          var latest = card ? (card.getAttribute("data-latest") || "") : "2.2.0";
          var previous = card ? (card.getAttribute("data-previous") || "") : "2.0.0";
          var initial = card ? (card.getAttribute("data-initial") || "") : "2.0.0";
          return {
            status: 200,
            data: {
              tool: tool,
              package: "@example/" + tool,
              current_version: current,
              latest_version: latest,
              previous_version: previous,
              initial_version: initial,
              versions: [
                { version: "2.2.0", latest: latest === "2.2.0" },
                { version: "2.1.5" },
                { version: "2.1.0", current: current === "2.1.0" },
                { version: "2.0.0", previous: previous === "2.0.0", initial: initial === "2.0.0" }
              ]
            }
          };
        }
      }
      if (req.path === "/api/harness/version/apply" && req.method === "POST") {
        return {
          status: 200,
          data: {
            ok: true,
            tool: req.body.tool,
            version: req.body.version,
            steps: [
              { key: "prepare", status: "ok" },
              { key: "verify", status: "ok" },
              { key: "switch", status: "ok" },
              { key: "entry", status: "ok" }
            ]
          }
        };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };
  }

  function harnessPageApplyFailure(env, responder) {
    var base = harnessPageResponder(env);
    env.respond = function (req) {
      if (req.path === "/api/harness/version/apply" && req.method === "POST") {
        return responder(req);
      }
      return base(req);
    };
  }

  function harnessVersionRequests(env, tool) {
    return env.requests.filter(function (req) {
      return req.method === "GET" && req.path.indexOf("/api/harness/versions?tool=" + tool) === 0;
    });
  }

  scenario("harness startup jump opens the record and cards work without a banner", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    var page = env.el("harness-page", "MAIN");
    var baseQuery = page.querySelectorAll;
    var jump = env.el("harness-startup-jump", "BUTTON");
    var record = env.el("harness-startup-record", "DETAILS");
    record.open = false;
    var scrolled = 0;
    record.scrollIntoView = function () { scrolled += 1; };
    page.querySelectorAll = function (selector) {
      if (selector === "[data-harness-startup-jump]") return [jump];
      return baseQuery(selector);
    };
    env.respond = harnessPageResponder(env);
    env.load();
    jump.click();
    assert(record.open === true, "startup jump did not open the startup record");
    assert(scrolled === 1, "startup jump did not scroll to the startup record");

    // No-change startup records hide the banner server-side; card actions must
    // still initialize when the optional jump element is absent.
    var noBanner = harnessPageEnv("claude", "Claude Code");
    noBanner.respond = harnessPageResponder(noBanner);
    noBanner.load();
    noBanner.el("harness-manage-claude").click();
    await noBanner.flush(80);
    assert(noBanner.drawer.open, "harness cards stopped working without a startup banner");
  });

  scenario("harness version drawer opens, titles from data-tool-name, and lists versions", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    env.respond = harnessPageResponder(env);
    env.load();
    env.el("harness-manage-claude").click();
    await env.flush(80);

    assert(env.drawer.open, "version drawer did not open from manage button");
    assert(harnessVersionRequests(env, "claude").length === 1, "stable tool should not probe prerelease versions");
    assert(env.el("harness-version-prerelease").checked === false, "stable tool should not auto-check prerelease");
    assert(env.el("harness-version-tool-name").textContent === "Claude Code",
      "drawer title did not use data-tool-name: " + env.el("harness-version-tool-name").textContent);
    assertContains(env.el("harness-version-current-line").textContent, "2.1.0", "current version line missing");
    assertContains(env.el("harness-version-current-line").textContent, "@example/claude", "package line missing");
    assert(env.el("harness-version-current-value").textContent === "2.1.0", "large current version missing");
    var rows = env.el("harness-version-list").children;
    assert(rows.length === 4, "version list rendered " + rows.length + " rows");
    assert(rows[0].getAttribute("role") === "radio", "version row should be a radio row");
    assert(rows[0].children[0].className === "harness-version-radio", "version radio circle missing");
    assertContains(rows[0].children[1].textContent, "latest", "latest tag missing");
    assertContains(rows[0].children[1].textContent, "最新", "latest accessible tag missing");
    assertContains(rows[0].children[2].textContent, "在线安装", "latest status missing");
    assertContains(rows[2].children[1].textContent, "当前版本", "current tag missing");
    assertContains(rows[2].children[2].textContent, "可重装", "current status missing");
    assertContains(rows[3].children[1].textContent, "镜像初始版", "initial tag missing");
    assertContains(rows[3].children[2].textContent, "离线可用", "initial status missing");
    for (var ri = 0; ri < rows.length; ri++) {
      for (var ci = 0; ci < rows[ri].children.length; ci++) {
        assert(rows[ri].children[ci].tagName !== "BUTTON", "version row should not contain per-row action button");
      }
    }

    rows[1].click();
    await env.flush();
    assert(env.el("harness-version-confirm").disabled === false, "confirm stayed disabled after selecting explicit version");
    assertContains(rows[1].className, "on", "selected row should be highlighted");
    assertContains(env.el("harness-upgrade-impact-text").textContent, "2.1.5", "impact text did not mention selected version");
    assertContains(env.el("harness-upgrade-impact-route").textContent, "2.1.0", "impact route missing current version");
    assertContains(env.el("harness-upgrade-impact-route").textContent, "2.1.5", "impact route missing target version");
    assertContains(env.el("harness-version-confirm").textContent, "确认切换至 2.1.5", "switch confirm label mismatch");
    env.el("harness-version-confirm").click();
    await env.flush(80);
    var applies = env.requestsTo("/api/harness/version/apply");
    assert(applies.length === 1, "apply request count = " + applies.length);
    assert(applies[0].body.tool === "claude" && applies[0].body.version === "2.1.5" && applies[0].body.action === "switch",
      "explicit version apply body = " + JSON.stringify(applies[0].body));
  });

  scenario("harness upgrade button preselects latest and submits upgrade action", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    env.respond = harnessPageResponder(env);
    env.load();
    env.el("harness-upgrade-claude").click();
    await env.flush(80);

    assert(env.drawer.open, "version drawer did not open from upgrade button");
    assert(env.el("harness-version-tool-name").textContent === "Claude Code", "upgrade drawer title mismatch");
    assert(env.el("harness-version-confirm").disabled === false, "latest version was not preselected for upgrade");
    assertContains(env.el("harness-upgrade-impact-text").textContent, "2.2.0", "upgrade impact did not mention latest");
    assertContains(env.el("harness-version-confirm").textContent, "确认升级至 2.2.0", "upgrade confirm label mismatch");
    assertContains(env.el("harness-upgrade-impact-route").textContent, "2.2.0", "upgrade route missing target");
    env.el("harness-version-confirm").click();
    await env.flush(80);
    var applies = env.requestsTo("/api/harness/version/apply");
    assert(applies.length === 1, "upgrade apply request count = " + applies.length);
    assert(applies[0].body.tool === "claude" && applies[0].body.version === "2.2.0" && applies[0].body.action === "upgrade",
      "upgrade apply body = " + JSON.stringify(applies[0].body));
  });

  scenario("harness DSH prerelease-only drawer auto-checks prerelease and shows empty hint after uncheck", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    var card = env.el("harness-card-dsh");
    card.setAttribute("data-current", "0.3.0-rc.5");
    card.setAttribute("data-latest", "0.3.0-rc.6");
    card.setAttribute("data-previous", "0.3.0-rc.4");
    card.setAttribute("data-initial", "0.3.0-rc.4");
    env.respond = function (req) {
      if (req.path.indexOf("/api/harness/versions?tool=dsh") === 0 && req.method === "GET") {
        var includePre = req.path.indexOf("include_prerelease=1") !== -1;
        return {
          status: 200,
          data: {
            tool: "dsh",
            package: "@example/dsh",
            current_version: "0.3.0-rc.5",
            latest_version: "0.3.0-rc.6",
            previous_version: "0.3.0-rc.4",
            initial_version: "0.3.0-rc.4",
            include_prerelease: includePre,
            versions: includePre ? [
              { version: "0.3.0-rc.6", latest: true },
              { version: "0.3.0-rc.5", current: true },
              { version: "0.3.0-rc.4", previous: true, initial: true }
            ] : []
          }
        };
      }
      return harnessPageResponder(env)(req);
    };
    env.load();
    env.el("harness-upgrade-dsh").click();
    await env.flush(120);

    var queries = harnessVersionRequests(env, "dsh");
    assert(queries.length === 2, "prerelease-only tool should probe prereleases once: " + queries.length);
    assert(queries[0].path.indexOf("include_prerelease") === -1, "first version query should use default stable scope");
    assert(queries[1].path.indexOf("include_prerelease=1") !== -1, "probe query should request prereleases");
    assert(env.el("harness-version-prerelease").checked === true, "prerelease-only tool did not auto-check prerelease toggle");
    var rows = env.el("harness-version-list").children;
    assert(rows.length === 3, "prerelease probe did not render versions: " + rows.length);
    assertContains(rows[0].children[1].textContent, "0.3.0-rc.6", "latest prerelease missing after probe");
    assertContains(rows[0].children[1].textContent, "最新", "latest badge missing after probe");
    assert(env.el("harness-version-confirm").disabled === false, "preselected latest was lost after prerelease probe");

    env.el("harness-version-prerelease").checked = false;
    env.el("harness-version-prerelease").dispatchEvent({ type: "change" });
    await env.flush(120);
    assert(env.el("harness-version-prerelease").checked === false, "unchecking prerelease should not auto-check again");
    assert(harnessVersionRequests(env, "dsh").length === 3, "uncheck should load stable list without probing again");
    assertContains(env.el("harness-version-list").textContent, "含预发布版本", "empty list should hint prerelease versions");
  });

  scenario("harness DSH drawer marks versions incompatible with current Multica plugin", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    var card = env.el("harness-card-dsh");
    card.setAttribute("data-current", "0.3.0-rc.5");
    card.setAttribute("data-latest", "0.4.1-alpha.1");
    card.setAttribute("data-previous", "0.3.0-rc.4");
    card.setAttribute("data-initial", "0.3.0-rc.4");
    env.respond = function (req) {
      if (req.path.indexOf("/api/harness/versions?tool=dsh") === 0 && req.method === "GET") {
        return {
          status: 200,
          data: {
            tool: "dsh",
            package: "@example/dsh",
            current_version: "0.3.0-rc.5",
            latest_version: "0.4.1-alpha.1",
            previous_version: "0.3.0-rc.4",
            initial_version: "0.3.0-rc.4",
            compatibility: {
              plugin: "@multica-ai/dsh-runtime",
              plugin_version: "0.2.1-private.1",
              requirement: ">=0.2.2-rc.1 <0.3.0",
              current_version: "0.3.0-rc.5",
              current_compatible: true,
              message: "@multica-ai/dsh-runtime@0.2.1-private.1 要求 DSH 版本 >=0.2.2-rc.1 <0.3.0，当前版本兼容。"
            },
            versions: [
              { version: "0.4.1-alpha.1", latest: true, compatible: false, compatibility_note: "与当前 Multica DSH 插件不兼容（要求 >=0.2.2-rc.1 <0.3.0）" },
              { version: "0.3.0-rc.6", compatible: true },
              { version: "0.3.0-rc.5", current: true, compatible: true }
            ]
          }
        };
      }
      return harnessPageResponder(env)(req);
    };
    env.load();
    env.el("harness-upgrade-dsh").click();
    await env.flush(120);

    var compat = env.el("harness-version-compat");
    assert(compat.hidden === false, "compatibility note stayed hidden");
    assertContains(compat.textContent, "@multica-ai/dsh-runtime@0.2.1-private.1", "compat note missing plugin label");
    assertContains(compat.textContent, ">=0.2.2-rc.1 <0.3.0", "compat note missing requirement");
    var rows = env.el("harness-version-list").children;
    assert(rows.length === 3, "DSH version rows = " + rows.length);
    assert(rows[0].getAttribute("data-version-compatible") === "false", "incompatible row missing flag");
    assertContains(rows[0].className, "incompatible", "incompatible row missing class");
    assertContains(rows[0].textContent, "不兼容", "incompatible row missing badge");
    assertContains(rows[0].textContent, "不兼容当前插件", "incompatible row missing status");
    assert(rows[1].getAttribute("data-version-compatible") === "true", "compatible row flagged incompatible");
    assert(env.el("harness-version-confirm").disabled === true, "preselected incompatible version should disable confirm");
    assertContains(env.el("harness-upgrade-impact-text").textContent, "不兼容", "impact text did not warn incompatibility");

    rows[1].click();
    await env.flush();
    assert(env.el("harness-version-confirm").disabled === false, "selecting compatible version kept confirm disabled");
    assertContains(env.el("harness-version-confirm").textContent, "0.3.0-rc.6", "compatible selection did not update confirm label");
  });

  scenario("harness detail link opens right-side detail drawer and closes", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    env.el("harness-detail-panel-claude").hidden = true;
    env.respond = harnessPageResponder(env);
    env.load();
    env.el("harness-detail-claude").click();
    assert(env.detailDrawer.open, "detail drawer did not open from detail link");
    assert(env.el("harness-detail-panel-claude").hidden === false, "detail panel stayed hidden");
    assertContains(env.el("harness-detail-subtitle").textContent, "Claude Code", "detail subtitle missing tool name");
    assert(env.el("harness-detail-claude").getAttribute("aria-expanded") === "true", "detail link aria-expanded not true");
    env.el("harness-detail-close").click();
    await env.flush();
    assert(!env.detailDrawer.open, "detail drawer did not close");
    assert(env.el("harness-detail-claude").getAttribute("aria-expanded") === "false", "detail link aria-expanded not reset");
  });

  scenario("harness template keeps paths and config files in detail drawer only", async function () {
    var template = loadHarnessTemplate();
    var forbidden = [
      "harness-path-section",
      "运行与配置路径",
      "<dt>CLI</dt>",
      "任务入口 · wrapper",
      "data-harness-daemon-runtime",
      "data-cli-path",
      "data-task-entry"
    ];
    for (var fi = 0; fi < forbidden.length; fi++) {
      assertNotContains(template, forbidden[fi], "harness template should not render main-card path content");
    }
    var required = [
      'id="harness-detail-drawer"',
      "<h4>完整调用链</h4>",
      "<dt>CLI 入口</dt>",
      "<dt>任务入口</dt>",
      "<h4>任务发现状态</h4>",
      "<h4>配置文件</h4>",
      'data-harness-detail-daemon="{{.ID}}"',
      'data-harness-detail-dep="{{.Name}}"',
      "harness-detail-files",
      'data-harness-tool="{{.ID}}"',
      'data-harness-current="{{.ID}}"',
      'data-harness-manage="{{.ID}}"',
      'data-harness-upgrade="{{.ID}}"',
      'data-harness-detail="{{.ID}}"'
    ];
    for (var ri = 0; ri < required.length; ri++) {
      assertContains(template, required[ri], "harness template missing detail or card action");
    }
  });

  scenario("harness cards keep detail drawer and version actions for all tools", async function () {
    var cases = [
      { id: "dsh", name: "DSH", installed: true },
      { id: "codex", name: "Codex", installed: true },
      { id: "claude", name: "Claude Code", installed: false }
    ];
    for (var ci = 0; ci < cases.length; ci++) {
      var item = cases[ci];
      var env = harnessPageEnv(item.id, item.name);
      var card = env.el("harness-card-" + item.id);
      if (!item.installed) {
        card.setAttribute("data-current", "");
        card.setAttribute("data-latest", "");
        card.setAttribute("data-previous", "");
        card.setAttribute("data-initial", "");
      }
      env.respond = harnessPageResponder(env);
      env.load();

      env.el("harness-detail-" + item.id).click();
      assert(env.detailDrawer.open, item.id + " detail drawer did not open");
      assert(env.el("harness-detail-panel-" + item.id).hidden === false, item.id + " detail panel stayed hidden");
      assert(!env.drawer.open, item.id + " detail click opened version drawer");
      assertContains(env.el("harness-detail-subtitle").textContent, item.name, item.id + " detail subtitle missing tool name");
      env.el("harness-detail-close").click();
      await env.flush();
      assert(!env.detailDrawer.open, item.id + " detail drawer did not close");
      assert(env.el("harness-detail-" + item.id).getAttribute("aria-expanded") === "false", item.id + " detail link aria-expanded not reset");

      env.el("harness-manage-" + item.id).click();
      await env.flush(80);
      assert(env.drawer.open, item.id + " manage button did not open version drawer");
      assert(harnessVersionRequests(env, item.id).length === 1, item.id + " manage action did not load versions");
      assert(env.el("harness-version-tool-name").textContent === item.name, item.id + " drawer title mismatch");
      assert(env.el("harness-version-current-value").textContent === (item.installed ? "2.1.0" : "未安装"),
        item.id + " version current value mismatch");
      assert(env.el("harness-version-list").children.length === 4, item.id + " version list row count mismatch");
      assert(env.el("harness-version-confirm").disabled === true, item.id + " manage action should not preselect a switch");
      env.el("harness-version-close").click();
      await env.flush();
      assert(!env.drawer.open, item.id + " version drawer did not close");

      env.el("harness-upgrade-" + item.id).click();
      await env.flush(80);
      assert(env.drawer.open, item.id + " upgrade button did not open version drawer");
      assert(harnessVersionRequests(env, item.id).length === 2, item.id + " upgrade action did not load versions");
      if (item.installed) {
        assert(env.el("harness-version-confirm").disabled === false, item.id + " upgrade did not preselect latest");
        assertContains(env.el("harness-version-confirm").textContent, "确认升级至 2.2.0", item.id + " upgrade confirm label mismatch");
      } else {
        assert(env.el("harness-version-current-value").textContent === "未安装", item.id + " uninstalled upgrade current mismatch");
        assert(env.el("harness-version-confirm").disabled === true, item.id + " uninstalled card should not preselect missing latest");
      }
    }
  });

  scenario("harness switch failure with ok:false keeps drawer open, shows error, and does not reload", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    harnessPageApplyFailure(env, function (req) {
      return {
        status: 200,
        data: {
          ok: false,
          tool: req.body.tool,
          version: req.body.version,
          error: "下载或校验安装包失败：安装包完整性校验失败",
          steps: [
            { key: "prepare", status: "ok", detail: "目标版本 2.1.5" },
            { key: "verify", status: "failed", detail: "安装包完整性校验失败" },
            { key: "switch", status: "pending" },
            { key: "entry", status: "pending" }
          ]
        }
      };
    });
    env.load();
    env.el("harness-manage-claude").click();
    await env.flush(80);
    var rows = env.el("harness-version-list").children;
    rows[1].click();
    await env.flush();
    env.el("harness-version-confirm").click();
    await env.flush(80);
    await env.advance(1000);

    assert(env.drawer.open, "switch failure closed the drawer");
    assert(!env.el("harness-version-error").hidden, "switch failure error stayed hidden");
    assertContains(env.el("harness-version-error").textContent, "安装包完整性校验失败", "switch failure error text missing");
    assertContains(env.el("harness-version-progress-detail").textContent, "安装包完整性校验失败", "switch failure progress text missing error");
    assertNotContains(env.el("harness-version-progress-detail").textContent, "版本切换完成", "switch failure reported completion");
    assert(env.reloads === 0, "switch failure reloaded the page");
    assert(env.el("harness-version-steps").children[1].getAttribute("data-version-step-status") === "failed",
      "switch failure did not render failed verify step");
    var failedStep = env.el("harness-version-steps").children[1];
    assert(failedStep.children[0].className === "harness-step-dot", "version step dot class missing: " + failedStep.children[0].className);
    assert(failedStep.children[0].textContent === "2", "version step dot number mismatch: " + failedStep.children[0].textContent);
    assert(failedStep.children[1].className === "harness-step-label", "version step label class missing: " + failedStep.children[1].className);
    assert(failedStep.children[1].textContent === "校验", "version step label mismatch: " + failedStep.children[1].textContent);
    assertContains(failedStep.children[2].className, "badge", "version step status badge missing");
    assert(env.el("harness-version-confirm").disabled === false, "switch failure did not re-enable confirm");
    assert(env.el("harness-version-search").disabled === false, "switch failure did not re-enable search");
    assert(env.el("harness-version-prerelease").disabled === false, "switch failure did not re-enable prerelease toggle");
  });

  scenario("harness upgrade failure with ok:false keeps drawer open, shows error, and does not reload", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    harnessPageApplyFailure(env, function () {
      return {
        status: 200,
        data: {
          ok: false,
          error: "查询最新版本失败：registry 不可用",
          steps: [
            { key: "prepare", status: "failed", detail: "查询最新版本失败：registry 不可用" },
            { key: "verify", status: "pending" },
            { key: "switch", status: "pending" },
            { key: "entry", status: "pending" }
          ]
        }
      };
    });
    env.load();
    env.el("harness-upgrade-claude").click();
    await env.flush(80);
    env.el("harness-version-confirm").click();
    await env.flush(80);
    await env.advance(1000);

    assert(env.drawer.open, "upgrade failure closed the drawer");
    assert(!env.el("harness-version-error").hidden, "upgrade failure error stayed hidden");
    assertContains(env.el("harness-version-error").textContent, "registry 不可用", "upgrade failure error text missing");
    assertContains(env.el("harness-version-progress-detail").textContent, "registry 不可用", "upgrade failure progress text missing error");
    assertNotContains(env.el("harness-version-progress-detail").textContent, "版本切换完成", "upgrade failure reported completion");
    assert(env.reloads === 0, "upgrade failure reloaded the page");
    var applies = env.requestsTo("/api/harness/version/apply");
    assert(applies.length === 1 && applies[0].body.action === "upgrade", "upgrade failure did not submit upgrade action");
    assert(env.el("harness-version-confirm").disabled === false, "upgrade failure did not re-enable confirm");
  });

  scenario("harness rollback and restore_initial failures with ok:false show errors without reload", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    env.el("harness-card-claude").setAttribute("data-initial", "1.9.0");
    var actions = [];
    harnessPageApplyFailure(env, function (req) {
      actions.push(req.body.action);
      if (req.body.action === "rollback") {
        return {
          status: 200,
          data: {
            ok: false,
            error: "回退失败：上一版本不可用",
            steps: [
              { key: "prepare", status: "failed", detail: "上一版本不可用" },
              { key: "verify", status: "pending" },
              { key: "switch", status: "pending" },
              { key: "entry", status: "pending" }
            ]
          }
        };
      }
      return {
        status: 200,
        data: {
          ok: false,
          error: "恢复镜像初始版失败：初始版本不可用",
          steps: [
            { key: "prepare", status: "failed", detail: "初始版本不可用" },
            { key: "verify", status: "pending" },
            { key: "switch", status: "pending" },
            { key: "entry", status: "pending" }
          ]
        }
      };
    });
    env.load();
    env.el("harness-manage-claude").click();
    await env.flush(80);
    var rollback = env.el("harness-version-rollback");
    var initial = env.el("harness-version-initial");
    assert(rollback.hidden === false, "rollback button should be visible");
    assert(initial.hidden === false, "restore initial button should be visible");

    rollback.click();
    await env.flush(80);
    assert(env.drawer.open, "rollback failure closed the drawer");
    assertContains(env.el("harness-version-error").textContent, "回退失败", "rollback failure error missing");
    assertContains(env.el("harness-version-progress-detail").textContent, "回退失败", "rollback failure progress missing error");
    assertNotContains(env.el("harness-version-progress-detail").textContent, "版本切换完成", "rollback failure reported completion");
    assert(env.reloads === 0, "rollback failure reloaded the page");

    initial.click();
    await env.flush(80);
    await env.advance(1000);
    assert(env.drawer.open, "restore_initial failure closed the drawer");
    assertContains(env.el("harness-version-error").textContent, "恢复镜像初始版失败", "restore_initial failure error missing");
    assertContains(env.el("harness-version-progress-detail").textContent, "恢复镜像初始版失败", "restore_initial failure progress missing error");
    assertNotContains(env.el("harness-version-progress-detail").textContent, "版本切换完成", "restore_initial failure reported completion");
    assert(env.reloads === 0, "restore_initial failure reloaded the page");
    assert(actions.join(",") === "rollback,restore_initial", "rollback/restore actions = " + actions.join(","));
    assert(rollback.disabled === false && initial.disabled === false, "rollback/restore buttons stayed disabled after failure");
  });

  scenario("harness daemon restart prepares, confirms with the token, and reloads", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    var base = harnessPageResponder(env);
    env.respond = function (req) {
      if (req.path === "/api/multica/daemon/restart/prepare" && req.method === "POST") {
        return { status: 200, data: { confirm_token: "harness-daemon-token", impact: "将重启 Multica daemon，正在运行的任务可能中断。" } };
      }
      if (req.path === "/api/multica/daemon/restart" && req.method === "POST") {
        return { status: 200, data: { ok: true } };
      }
      return base(req);
    };
    env.load();
    env.el("harness-daemon-restart-claude").click();
    await env.flush(80);
    var prepares = env.requestsTo("/api/multica/daemon/restart/prepare");
    assert(prepares.length === 1, "daemon restart did not prepare a confirmation");
    assert(env.daemonDialog.open, "daemon restart confirmation dialog did not open");
    assertContains(env.el("harness-daemon-confirm-body").textContent, "将重启 Multica daemon", "daemon restart impact missing");
    assert(env.el("harness-daemon-confirm-error").hidden, "daemon restart dialog error shown before confirmation");

    env.el("harness-daemon-confirm-ok").click();
    await env.flush(120);
    var confirms = env.requestsTo("/api/multica/daemon/restart");
    assert(confirms.length === 1, "daemon restart did not send the confirmed request");
    assert(confirms[0].body.confirm_token === "harness-daemon-token", "daemon restart token mismatch: " + JSON.stringify(confirms[0].body));
    assert(env.reloads === 1, "successful daemon restart did not reload the page");
    assert(!env.daemonDialog.open, "daemon restart dialog stayed open after success");
  });

  scenario("harness daemon restart cancel returns the token and leaves the daemon untouched", async function () {
    var env = harnessPageEnv("claude", "Claude Code");
    var base = harnessPageResponder(env);
    var prepareCount = 0;
    env.respond = function (req) {
      if (req.path === "/api/multica/daemon/restart/prepare" && req.method === "POST") {
        prepareCount++;
        return { status: 200, data: { confirm_token: "cancel-token-" + prepareCount, impact: "将重启当前 daemon。" } };
      }
      if (req.path === "/api/multica/confirm/cancel" && req.method === "POST") {
        return { status: 200, data: { cancelled: true } };
      }
      return base(req);
    };
    env.load();
    env.el("harness-daemon-restart-claude").click();
    await env.flush(80);
    assert(env.daemonDialog.open, "daemon restart dialog did not open before cancel");
    env.el("harness-daemon-confirm-cancel").click();
    await env.flush(80);
    assert(!env.daemonDialog.open, "daemon restart dialog stayed open after cancel");
    var cancels = env.requestsTo("/api/multica/confirm/cancel");
    assert(cancels.length === 1, "daemon restart cancel did not release the token");
    assert(cancels[0].body.confirm_token === "cancel-token-1", "daemon restart cancel token mismatch");
    assert(env.requestsTo("/api/multica/daemon/restart").length === 0, "cancelled daemon restart still restarted");
    assert(env.reloads === 0, "cancelled daemon restart reloaded the page");

    env.el("harness-daemon-restart-claude").click();
    await env.flush(80);
    assert(env.daemonDialog.open && prepareCount === 2, "daemon restart could not be prepared again after cancel");
    env.daemonDialog.pressEscape();
    await env.flush(80);
    assert(!env.daemonDialog.open, "Escape did not dismiss the daemon restart dialog");
    assert(env.requestsTo("/api/multica/confirm/cancel").length === 2, "Escape did not cancel the second token");
  });

  scenario("harness daemon restart is blocked on a read-only page and surfaces failed confirmation", async function () {
    var readonly = harnessPageEnv("claude", "Claude Code");
    readonly.el("harness-page", "MAIN").setAttribute("data-readonly", "true");
    readonly.respond = harnessPageResponder(readonly);
    readonly.load();
    readonly.el("harness-daemon-restart-claude").click();
    await readonly.flush(80);
    assert(readonly.requestsTo("/api/multica/daemon/restart/prepare").length === 0, "read-only harness page still requested daemon restart");
    assert(!readonly.daemonDialog.open, "read-only harness page opened the daemon restart dialog");
    assertContains(readonly.el("harness-refresh-error").textContent, "当前只读", "read-only daemon restart error missing");

    var failing = harnessPageEnv("claude", "Claude Code");
    var base = harnessPageResponder(failing);
    failing.respond = function (req) {
      if (req.path === "/api/multica/daemon/restart/prepare" && req.method === "POST") {
        return { status: 200, data: { confirm_token: "fail-token", impact: "将重启当前 daemon。" } };
      }
      if (req.path === "/api/multica/daemon/restart" && req.method === "POST") {
        return { status: 500, data: { error: "daemon restart failed" } };
      }
      return base(req);
    };
    failing.load();
    failing.el("harness-daemon-restart-claude").click();
    await failing.flush(80);
    failing.el("harness-daemon-confirm-ok").click();
    await failing.flush(120);
    assert(failing.reloads === 0, "failed daemon restart reloaded the page");
    assert(failing.daemonDialog.open, "failed daemon restart closed the dialog without explaining");
    assertContains(failing.el("harness-daemon-confirm-error").textContent, "daemon restart failed", "daemon restart failure not shown");
    assertContains(failing.el("harness-daemon-confirm-error").textContent, "请取消后重新发起", "daemon restart failure recovery hint missing");
    assert(failing.el("harness-daemon-confirm-ok").disabled, "daemon restart confirm stayed enabled after failure");
  });

  function dshBundleUploadEnv() {
    var env = harnessPageEnv("dsh", "DSH");
    var input = env.el("harness-dsh-bundle-input", "INPUT");
    var label = env.el("harness-dsh-bundle-label", "LABEL");
    label.classList = { add: function () {}, remove: function () {} };
    input.closest = function (selector) { return selector === "label" ? label : null; };
    env.el("harness-dsh-bundle-error", "P").hidden = true;
    env.el("harness-dsh-bundle-status", "P").hidden = true;
    env.dshInput = input;
    return env;
  }

  scenario("harness DSH bundle upload posts multipart with CSRF and reloads on success", async function () {
    var env = dshBundleUploadEnv();
    env.respond = function (req) {
      if (req.path === "/api/harness/dsh/bundle" && req.method === "POST") {
        return {
          status: 200,
          data: {
            ok: true,
            saved: true,
            installed: true,
            message: "已保存 DSH runtime bundle 并初始化 DSH profile（multica）。",
            profile: { state: "ok", ok: true }
          }
        };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };
    env.load();
    var file = new File(["dsh-bundle-bytes"], "dsh-runtime.tgz", { type: "application/gzip" });
    env.dshInput.files = [file];
    env.dshInput.dispatchEvent({ type: "change" });
    await env.flush(80);

    var uploads = env.requestsTo("/api/harness/dsh/bundle");
    assert(uploads.length === 1, "bundle upload request count = " + uploads.length);
    assert(uploads[0].method === "POST", "bundle upload method = " + uploads[0].method);
    assert(uploads[0].headers["X-CSRF-Token"] === "csrf-test-value", "bundle upload missing CSRF header");
    assert(uploads[0].body._raw && typeof uploads[0].body._raw.get === "function", "bundle upload did not send multipart FormData");
    var sent = uploads[0].body._raw.get("bundle");
    assert(sent && sent.name === "dsh-runtime.tgz", "bundle upload filename missing");
    assertContains(env.el("harness-dsh-bundle-status").textContent, "已保存 DSH runtime bundle", "bundle upload success message missing");
    assert(env.el("harness-dsh-bundle-error").hidden, "bundle upload error shown on success");
    assert(env.dshInput.disabled === false && env.dshInput.value === "", "bundle input not reset after upload");
    assert(env.reloads === 0, "bundle upload reloaded before status became visible");
    await env.advance(900);
    assert(env.reloads === 1, "bundle upload success did not reload the page");
  });

  scenario("harness DSH bundle upload shows errors and keeps init failures visible", async function () {
    var env = dshBundleUploadEnv();
    env.respond = function (req) {
      if (req.path === "/api/harness/dsh/bundle" && req.method === "POST") {
        return { status: 400, data: { error: "DSH runtime bundle 无效：包名是 @other/runtime，需要 @multica-ai/dsh-runtime" } };
      }
      return { status: 404, data: { error: "unexpected" } };
    };
    env.load();
    env.dshInput.files = [new File(["bad"], "bad.tgz")];
    env.dshInput.dispatchEvent({ type: "change" });
    await env.flush(80);
    assertContains(env.el("harness-dsh-bundle-error").textContent, "包名是 @other/runtime", "bundle upload validation error missing");
    assert(env.el("harness-dsh-bundle-status").hidden, "bundle upload status shown on validation error");
    assert(env.dshInput.disabled === false && env.dshInput.value === "", "bundle input stuck after validation error");
    await env.advance(1000);
    assert(env.reloads === 0, "failed bundle upload reloaded the page");

    var initFail = dshBundleUploadEnv();
    initFail.respond = function (req) {
      if (req.path === "/api/harness/dsh/bundle" && req.method === "POST") {
        return {
          status: 200,
          data: {
            ok: true,
            saved: true,
            installed: false,
            init_error: "缺少 DSH profile：未找到 package.json",
            message: "bundle 已保存，但初始化 DSH profile 失败：缺少 DSH profile：未找到 package.json",
            profile: { state: "missing", ok: false }
          }
        };
      }
      return { status: 404, data: { error: "unexpected" } };
    };
    initFail.load();
    initFail.dshInput.files = [new File(["good"], "dsh-runtime.tgz")];
    initFail.dshInput.dispatchEvent({ type: "change" });
    await initFail.flush(80);
    assertContains(initFail.el("harness-dsh-bundle-error").textContent, "bundle 已保存，但初始化 DSH profile 失败", "bundle init failure not shown");
    assert(initFail.el("harness-dsh-bundle-status").hidden, "bundle init failure status should be treated as error");
    await initFail.advance(1000);
    assert(initFail.reloads === 0, "bundle init failure reloaded and hid the error");
  });

  scenario("harness ready DSH profile section is absent without breaking init", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    env.load();
    await env.flush(40);
    assert(!env.elements["harness-dsh-bundle-input"], "ready DSH page still rendered the profile upload section");
    assert(!env.elements["harness-dsh-bundle-error"], "ready DSH page still rendered the profile error node");
    assert(env.reloads === 0, "ready DSH page reloaded unexpectedly");
  });

  scenario("harness dependency repair posts CSRF and reloads on success", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    var button = env.el("harness-deps-repair", "BUTTON");
    env.el("harness-deps-repair-error", "P").hidden = true;
    env.el("harness-deps-repair-status", "P").hidden = true;
    env.respond = function (req) {
      if (req.path === "/api/harness/deps/repair" && req.method === "POST") {
        return { status: 200, data: { ok: true, changed: true, message: "已自动修复依赖，可继续安装或切换组件。" } };
      }
      return { status: 404, data: { error: "unexpected" } };
    };
    env.load();
    button.click();
    await env.flush(80);
    var repairs = env.requestsTo("/api/harness/deps/repair");
    assert(repairs.length === 1, "dependency repair request count = " + repairs.length);
    assert(repairs[0].method === "POST", "dependency repair method = " + repairs[0].method);
    assert(repairs[0].headers["X-CSRF-Token"] === "csrf-test-value", "dependency repair missing CSRF header");
    assert(button.disabled === true, "dependency repair button stayed enabled while running");
    assert(env.el("harness-deps-repair-error").hidden, "dependency repair error shown on success");
    assertContains(env.el("harness-deps-repair-status").textContent, "已自动修复依赖", "dependency repair success message missing");
    assert(env.reloads === 0, "dependency repair reloaded before status became visible");
    await env.advance(900);
    assert(env.reloads === 1, "dependency repair success did not reload the page");
  });

  scenario("harness dependency repair failure stays visible and re-enables retry", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    var button = env.el("harness-deps-repair", "BUTTON");
    env.el("harness-deps-repair-error", "P").hidden = true;
    env.el("harness-deps-repair-status", "P").hidden = true;
    env.respond = function (req) {
      if (req.path === "/api/harness/deps/repair" && req.method === "POST") {
        return {
          status: 200,
          data: {
            ok: false,
            changed: false,
            message: "自动修复未完成：pnpm 仍不可用；可重试、手动将 bin 目录加入 ~/.config/multica-web/env 的 PATH，或配置 MULTICA_NPM_BUNDLE / MULTICA_PNPM_BUNDLE 指向离线 tgz。"
          }
        };
      }
      return { status: 404, data: { error: "unexpected" } };
    };
    env.load();
    button.click();
    await env.flush(80);
    assert(button.disabled === false, "dependency repair button stuck disabled after failure");
    assert(env.el("harness-deps-repair-status").hidden, "dependency repair status shown on failure");
    assertContains(env.el("harness-deps-repair-error").textContent, "pnpm 仍不可用", "dependency repair failure message missing");
    assertContains(env.el("harness-deps-repair-error").textContent, "MULTICA_PNPM_BUNDLE", "dependency repair fallback hint missing");
    await env.advance(1000);
    assert(env.reloads === 0, "failed dependency repair reloaded the page");
  });

  scenario("harness dependency repair waits beyond four minutes for final JSON", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    var button = env.el("harness-deps-repair", "BUTTON");
    env.el("harness-deps-repair-error", "P").hidden = true;
    env.el("harness-deps-repair-status", "P").hidden = true;
    var pending = [];
    env.respond = function (req) {
      if (req.path === "/api/harness/deps/repair" && req.method === "POST") {
        pending.push(req);
        return { defer: true };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };
    env.load();
    button.click();
    await env.flush(80);
    assert(pending.length === 1, "dependency repair request missing");
    await env.advance(250000);
    assert(button.disabled === true, "dependency repair gave up before the five-minute client window");
    assert(env.el("harness-deps-repair-error").hidden, "dependency repair showed timeout error while still waiting");
    pending[0].resolve(200, { ok: true, changed: true, message: "已自动修复依赖，可继续安装或切换组件。" });
    await env.flush(80);
    assert(button.disabled === true, "dependency repair button re-enabled before success handling");
    assertContains(env.el("harness-deps-repair-status").textContent, "已自动修复依赖", "long repair success message missing");
    assert(env.el("harness-deps-repair-error").hidden, "long repair success showed error");
    await env.advance(900);
    assert(env.reloads === 1, "long dependency repair success did not reload the page");
  });

  scenario("harness live data fills placeholders, surfaces failure, and retries", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    var page = env.el("harness-page", "MAIN");
    var depsCard = env.el("harness-deps-card", "SECTION");
    depsCard.setAttribute("data-deps-needs-repair", "false");
    depsCard.setAttribute("data-deps-pending", "true");
    var overall = env.el("harness-deps-overall", "SPAN");
    overall.textContent = "加载中…";
    var repair = env.el("harness-deps-repair", "BUTTON");
    repair.hidden = true;
    env.el("harness-deps-repair-error", "P").hidden = true;
    env.el("harness-deps-repair-status", "P").hidden = true;
    var liveError = env.el("harness-live-error", "DIV");
    liveError.hidden = true;
    env.el("harness-live-error-text", "SPAN");
    var retry = env.el("harness-live-retry", "BUTTON");
    var detectedAt = env.el("harness-detected-at", "TIME");
    var card = env.el("harness-card-dsh", "ARTICLE");
    card.setAttribute("data-version-pending", "true");
    var current = env.el("harness-current-dsh", "STRONG");
    current.textContent = "加载中…";
    env.el("harness-detail-current-dsh", "DD").textContent = "加载中…";
    env.el("harness-detail-initial-dsh", "DD").textContent = "加载中…";

    var depItems = [];
    function depItem(name) {
      var item = env.el("harness-dep-" + name, "DIV");
      var status = env.el("harness-dep-status-" + name, "SPAN");
      var path = env.el("harness-dep-path-" + name, "CODE");
      var detail = env.el("harness-dep-detail-" + name, "P");
      var hint = env.el("harness-dep-hint-" + name, "P");
      item.statusEl = status;
      item.querySelector = function (sel) {
        if (sel === "[data-harness-dep-status]") return status;
        if (sel === "[data-harness-dep-path]") return path;
        if (sel === "[data-harness-dep-detail]") return detail;
        if (sel === "[data-harness-dep-hint]") return hint;
        return null;
      };
      depItems.push(item);
      return item;
    }
    depItem("node");
    depItem("npm");
    depItem("pnpm");
    depItem("corepack");
    var baseQuery = page.querySelectorAll;
    page.querySelectorAll = function (sel) {
      if (sel === "[data-harness-dep]") return depItems;
      if (sel === "[data-harness-detail-dep]") return [];
      if (sel === "[data-harness-detail-daemon]") return [];
      return baseQuery(sel);
    };

    var failLive = true;
    env.respond = function (req) {
      if (req.path === "/api/harness" && req.method === "GET") {
        if (failLive) return { status: 500, data: { error: "synthetic failure" } };
        return {
          status: 200,
          data: {
            generated_at: "2026-12-31T08:00:00Z",
            dependencies: [
              { name: "node", required: true, state: "ok", available: true, version: "24.0.0", display: "/opt/node/bin/node" },
              { name: "npm", required: true, state: "ok", available: true, version: "11.8.0" },
              { name: "pnpm", required: true, state: "ok", available: true, version: "10.34.10" },
              { name: "corepack", required: false, state: "missing", available: false }
            ],
            tools: [{
              id: "dsh", name: "DSH", install_source: "镜像预装",
              initial_version: "2.0.0", current_version: "2.1.0", latest_version: "2.2.0",
              previous_version: "2.0.0", latest_known: true, version_pending: false,
              daemon_runtime: { pending: false, daemon_running: false, checked: false, needs_restart: false }
            }]
          }
        };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };

    env.load();
    await env.flush(80);
    assert(page.getAttribute("data-harness-live-state") === "failed", "failed live load state = " + page.getAttribute("data-harness-live-state"));
    assert(liveError.hidden === false, "live failure banner stayed hidden");
    assertContains(env.el("harness-live-error-text").textContent, "加载失败", "live failure banner missing failure text");
    assert(retry.disabled === false, "live retry stayed disabled after failure");
    assertContains(overall.textContent, "加载失败", "dependency overall did not show failure");
    assertContains(current.textContent, "加载失败", "version placeholder did not show failure");
    assertContains(depItems[0].statusEl.textContent, "加载失败", "dependency item did not show failure");

    failLive = false;
    retry.click();
    await env.flush(80);
    assert(page.getAttribute("data-harness-live-state") === "ready", "ready live load state = " + page.getAttribute("data-harness-live-state"));
    assert(liveError.hidden === true, "live failure banner did not hide after retry");
    assert(retry.disabled === false, "live retry stuck disabled after success");
    assertContains(overall.textContent, "依赖就绪", "dependency overall not filled after retry");
    assert(depsCard.getAttribute("data-deps-pending") === "false", "deps pending flag not cleared");
    assert(depsCard.getAttribute("data-deps-needs-repair") === "false", "deps repair flag wrong after fill");
    assertContains(depItems[0].statusEl.textContent, "可用 · 24.0.0", "node dependency status not filled");
    assertContains(depItems[3].statusEl.textContent, "未检测到", "corepack dependency status not filled");
    assert(current.textContent === "2.1.0", "current version not filled: " + current.textContent);
    assert(env.el("harness-detail-current-dsh").textContent === "2.1.0", "detail current version not filled");
    assert(env.el("harness-detail-initial-dsh").textContent === "2.0.0", "detail initial version not filled");
    assert(detectedAt.textContent.length > 0, "detected timestamp not filled");
    assert(detectedAt.getAttribute("datetime") === "2026-12-31T08:00:00Z", "detected timestamp datetime not filled");
    assert(repair.hidden === true, "repair button stayed visible when dependencies are healthy");
  });

  scenario("harness live data fills the detail drawer and resets/fails its placeholders", async function () {
    var env = harnessPageEnv("dsh", "DSH");
    var page = env.el("harness-page", "MAIN");
    var detailDrawer = env.detailDrawer;
    env.el("harness-live-error", "DIV").hidden = true;
    env.el("harness-live-error-text", "SPAN");
    var retry = env.el("harness-live-retry", "BUTTON");

    var drawerDepStatus = env.el("drawer-dep-status", "SPAN");
    var drawerDepPath = env.el("drawer-dep-path", "CODE");
    drawerDepPath.hidden = true;
    var drawerDepDetail = env.el("drawer-dep-detail", "SPAN");
    drawerDepDetail.hidden = true;
    var drawerDep = env.el("drawer-detail-dep-node", "DIV");
    drawerDep.setAttribute("data-harness-detail-dep", "node");
    drawerDep.querySelector = function (sel) {
      if (sel === "[data-harness-detail-dep-status]") return drawerDepStatus;
      if (sel === "[data-harness-detail-dep-path]") return drawerDepPath;
      if (sel === "[data-harness-detail-dep-detail]") return drawerDepDetail;
      return null;
    };

    var drawerDaemonStatus = env.el("drawer-daemon-status", "SPAN");
    var drawerDaemonPath = env.el("drawer-daemon-path", "CODE");
    var drawerDaemonVersion = env.el("drawer-daemon-version", "SPAN");
    var drawerDaemonPending = env.el("drawer-daemon-pending", "SPAN");
    var drawerDaemonEmpty = env.el("drawer-daemon-empty", "SPAN");
    var drawerDaemonMessage = env.el("drawer-daemon-message", "DD");
    var drawerDaemonMessageRow = env.el("drawer-daemon-message-row", "DIV");
    var drawerDaemonHint = env.el("drawer-daemon-hint", "DD");
    var drawerDaemonHintRow = env.el("drawer-daemon-hint-row", "DIV");
    var drawerDaemonWarning = env.el("drawer-daemon-warning", "DIV");
    drawerDaemonWarning.hidden = true;
    var drawerRestart = env.el("drawer-daemon-restart", "BUTTON");
    var drawerDaemon = env.el("drawer-daemon-section", "SECTION");
    drawerDaemon.setAttribute("data-harness-detail-daemon", "dsh");
    drawerDaemon.setAttribute("data-harness-daemon-pending", "true");
    drawerDaemon.querySelector = function (sel) {
      if (sel === "[data-harness-daemon-status]") return drawerDaemonStatus;
      if (sel === "[data-harness-daemon-path]") return drawerDaemonPath;
      if (sel === "[data-harness-daemon-version]") return drawerDaemonVersion;
      if (sel === "[data-harness-daemon-pending]") return drawerDaemonPending;
      if (sel === "[data-harness-daemon-empty]") return drawerDaemonEmpty;
      if (sel === "[data-harness-daemon-message]") return drawerDaemonMessage;
      if (sel === "[data-harness-daemon-message-row]") return drawerDaemonMessageRow;
      if (sel === "[data-harness-daemon-hint]") return drawerDaemonHint;
      if (sel === "[data-harness-daemon-hint-row]") return drawerDaemonHintRow;
      if (sel === "[data-harness-daemon-warning]") return drawerDaemonWarning;
      if (sel === "[data-harness-daemon-restart]") return drawerRestart;
      return null;
    };
    detailDrawer.querySelectorAll = function (sel) {
      if (sel === "[data-harness-detail-dep]") return [drawerDep];
      if (sel === "[data-harness-detail-daemon]") return [drawerDaemon];
      if (sel === "[data-harness-daemon-restart]") return [drawerRestart];
      return [];
    };

    var failLive = true;
    env.respond = function (req) {
      if (req.path === "/api/harness" && req.method === "GET") {
        if (failLive) return { status: 500, data: { error: "synthetic failure" } };
        return {
          status: 200,
          data: {
            generated_at: "2026-12-31T08:00:00Z",
            dependencies: [
              { name: "node", required: true, state: "ok", available: true, version: "24.0.0", display: "/opt/node/bin/node", detail: "Node.js 运行时" },
              { name: "npm", required: true, state: "ok", available: true, version: "11.8.0" }
            ],
            tools: [{
              id: "dsh", name: "DSH", install_source: "镜像预装",
              initial_version: "2.0.0", current_version: "2.1.0", latest_version: "2.2.0",
              previous_version: "2.0.0", latest_known: true, version_pending: false,
              daemon_runtime: {
                pending: false, daemon_running: true, checked: true, registered: false,
                needs_restart: true, path_display: "/opt/dsh/bin/dsh", version: "1.0.0",
                message: "daemon 尚未注册 DSH 运行时。", hint: "重启 daemon 后生效。"
              }
            }]
          }
        };
      }
      return { status: 404, data: { error: "unexpected " + req.method + " " + req.path } };
    };

    env.load();
    await env.flush(80);
    assertContains(drawerDepStatus.textContent, "加载失败", "drawer dependency did not show failure");
    assertContains(drawerDaemonStatus.textContent, "加载失败", "drawer daemon status did not show failure");
    assertContains(drawerDaemonPending.textContent, "加载失败", "drawer daemon pending did not show failure");
    assertContains(drawerDaemonMessage.textContent, "加载失败", "drawer daemon message did not show failure");
    assert(drawerDepPath.hidden === true && drawerDepPath.textContent === "", "drawer dependency path was not cleared on failure");
    assert(drawerDaemonPath.hidden === true && drawerDaemonPath.textContent === "", "drawer daemon path was not cleared on failure");
    assert(drawerDaemonWarning.hidden === true, "drawer daemon warning stayed visible on failure");
    assert((drawerRestart.listeners.click || []).length > 0, "drawer daemon restart button was not bound during init");

    failLive = false;
    retry.click();
    assertContains(drawerDepStatus.textContent, "加载中…", "drawer dependency did not reset before retry fetch");
    assertContains(drawerDaemonStatus.textContent, "加载中…", "drawer daemon status did not reset before retry fetch");
    assertContains(drawerDaemonPending.textContent, "加载中…", "drawer daemon pending did not reset before retry fetch");
    assert(drawerDaemonPending.hidden === false, "drawer daemon pending stayed hidden after reset");
    assert(drawerDaemonWarning.hidden === true, "drawer daemon warning stayed visible after reset");
    await env.flush(80);

    assertContains(drawerDepStatus.textContent, "可用 · 24.0.0", "drawer dependency status was not filled");
    assert(drawerDepPath.textContent === "/opt/node/bin/node" && drawerDepPath.hidden === false, "drawer dependency path was not filled");
    assert(drawerDepDetail.textContent === "Node.js 运行时" && drawerDepDetail.hidden === false, "drawer dependency detail was not filled");
    assertContains(drawerDaemonStatus.textContent, "未注册为运行时", "drawer daemon status was not filled");
    assert(drawerDaemonPath.textContent === "/opt/dsh/bin/dsh" && drawerDaemonPath.hidden === false, "drawer daemon path was not filled");
    assert(drawerDaemonVersion.textContent === " · 1.0.0" && drawerDaemonVersion.hidden === false, "drawer daemon version was not filled");
    assert(drawerDaemonPending.hidden === true, "drawer daemon pending stayed visible after fill");
    assert(drawerDaemonEmpty.hidden === true, "drawer daemon empty marker stayed visible after fill");
    assert(drawerDaemonMessage.textContent === "daemon 尚未注册 DSH 运行时。" && drawerDaemonMessageRow.hidden === false, "drawer daemon message was not filled");
    assert(drawerDaemonHint.textContent === "重启 daemon 后生效。" && drawerDaemonHintRow.hidden === false, "drawer daemon hint was not filled");
    assert(drawerDaemonWarning.hidden === false, "drawer daemon warning did not appear");
    assert(drawerRestart.disabled === false, "drawer daemon restart button should be enabled");
    assert(drawerDaemon.getAttribute("data-harness-daemon-pending") === "false", "drawer daemon pending attribute not cleared");
  });

  scenario("sidebar version shows v prefix and manual update check reports states", async function () {
    var env = createEnv({ webVersion: true });
    var checks = 0;
    var pendingCheck = null;
    env.respond = function (req) {
      if (req.path === "/api/web/version" && req.method === "GET") {
        return { status: 200, data: { version_label: "v1.0.8", version_known: true, latest_version: "1.0.8", update_available: false, native_mode: true } };
      }
      if (req.path === "/api/web/upgrade-result/consume" && req.method === "POST") {
        return { status: 200, data: { ok: true, result: null } };
      }
      if (req.path === "/api/web/version/check" && req.method === "POST") {
        checks++;
        if (checks === 1) {
          return { defer: true };
        }
        if (checks === 2) {
          return { status: 200, data: { ok: true, view: { version_label: "v1.0.8", latest_version: "1.0.8", update_available: false, native_mode: true } } };
        }
        if (checks === 3) {
          return { status: 200, data: { ok: false, error: "检查更新超时", view: { version_label: "v1.0.8", latest_version: "1.0.8", update_available: false, native_mode: true } } };
        }
        return { reject: new Error("synthetic network down") };
      }
      return { status: 404, data: {} };
    };
    var originalFetch = env.fetch;
    env.fetch = function (path, init) {
      var promise = originalFetch(path, init);
      if (path === "/api/web/version/check" && checks === 1) {
        pendingCheck = env.requests[env.requests.length - 1];
      }
      return promise;
    };
    env.load();
    await env.flush();
    var line = env.el("web-version-line");
    var checkBtn = env.el("web-check-btn");
    var status = env.el("web-check-status");
    var upgradeBtn = env.el("web-upgrade-btn");
    assert(line.textContent === "v1.0.8", "sidebar version should omit Web prefix: " + line.textContent);
    assert(upgradeBtn.hidden, "upgrade button should start hidden without an update");
    checkBtn.click();
    await env.flush();
    assert(checks === 1, "first check click did not issue a request");
    assert(checkBtn.disabled, "check button not disabled while checking");
    assertContains(status.textContent, "正在检查更新", "checking status missing");
    checkBtn.click();
    await env.flush();
    assert(checks === 1, "click while checking triggered a duplicate request");
    pendingCheck.resolve(200, { ok: true, view: { version_label: "v1.0.8", latest_version: "1.0.9", update_available: true, native_mode: true } });
    await env.flush();
    assert(!checkBtn.disabled, "check button stayed disabled after result");
    assertContains(status.textContent, "发现新版本 v1.0.9", "update available feedback missing: " + status.textContent);
    assertContains(upgradeBtn.textContent, "升级至 v1.0.9", "upgrade button not linked to discovered version: " + upgradeBtn.textContent);
    assert(!upgradeBtn.hidden, "upgrade button stayed hidden after update discovered");
    checkBtn.click();
    await env.flush();
    assertContains(status.textContent, "已是最新版本", "up-to-date feedback missing: " + status.textContent);
    assert(upgradeBtn.hidden, "upgrade button stayed visible when already up to date");
    checkBtn.click();
    await env.flush();
    assertContains(status.textContent, "检查更新失败", "check failure feedback missing: " + status.textContent);
    assertContains(status.textContent, "检查更新超时", "check failure reason missing: " + status.textContent);
    checkBtn.click();
    await env.flush();
    assertContains(status.textContent, "检查更新失败，请稍后重试", "network failure feedback missing: " + status.textContent);
    assert(!checkBtn.disabled, "check button stayed disabled after network failure");
  });


  function harnessSyncMCPEnv() {
    var env = harnessSyncEnv();
    var root = env.el("harness-sync-root", "DIV");
    root.setAttribute("data-mcp-scope", JSON.stringify({
      status: "unqueried", mode: "all", groups: [], selected_count: 0, total_count: 0, hub_reported: false
    }));
    env.el("harness-sync-scope-mcp-meta", "SPAN");
    env.el("harness-sync-mcp-panel", "DIV");
    env.el("harness-sync-mcp-mode-all", "BUTTON");
    env.el("harness-sync-mcp-mode-custom", "BUTTON");
    env.el("harness-sync-mcp-clear", "BUTTON");
    env.el("harness-sync-mcp-mode-hint", "P");
    env.el("harness-sync-mcp-status", "P").hidden = true;
    env.el("harness-sync-mcp-failure", "DIV").hidden = true;
    env.el("harness-sync-mcp-failure-title", "STRONG");
    env.el("harness-sync-mcp-failure-text", "SPAN");
    env.el("harness-sync-mcp-retry", "BUTTON");
    env.el("harness-sync-mcp-groups", "DIV");
    env.el("harness-sync-mcp-empty", "P").hidden = true;
    env.el("harness-sync-mcp-stale-note", "P").hidden = true;
    env.el("harness-sync-mcp-extra-note", "P").hidden = true;
    env.el("harness-sync-mcp-stopped", "DIV").hidden = true;
    env.el("harness-sync-mcp-restore", "BUTTON");
    env.el("harness-sync-cleanup-card", "SECTION").hidden = true;
    env.el("harness-sync-cleanup-delete-count", "SPAN");
    env.el("harness-sync-cleanup-retain-count", "SPAN");
    env.el("harness-sync-cleanup-warning", "P").hidden = true;
    env.el("harness-sync-cleanup-body", "TBODY");
    env.el("harness-sync-cleanup-note", "P");
    env.el("harness-sync-confirm-scope-row", "DIV").hidden = true;
    env.el("harness-sync-confirm-scope-names", "SPAN");
    env.el("harness-sync-confirm-cleanup", "SECTION").hidden = true;
    env.el("harness-sync-confirm-cleanup-title", "H4");
    env.el("harness-sync-confirm-cleanup-body", "TBODY");
    env.el("harness-sync-confirm-retain", "SECTION").hidden = true;
    env.el("harness-sync-confirm-retain-title", "H4");
    env.el("harness-sync-confirm-retain-text", "P");
    env.el("harness-sync-confirm-bar-text", "SPAN");
    return env;
  }

  function harnessSyncMCPResponder(env, state) {
    var base = harnessSyncResponder(env, state);
    return function (req) {
      if (req.path === "/api/sync/preview" && req.method === "POST") {
        var previewBody = req.body || {};
        var hasMCPChange = (!!previewBody.mcp_mode) ||
          (previewBody.mcp_services && previewBody.mcp_services.length > 0) ||
          (previewBody.mcp_cleanup && previewBody.mcp_cleanup.length > 0);
        if ((!previewBody.targets || !previewBody.targets.length) && !hasMCPChange) {
          return { status: 400, data: { error: "请至少选择一个工具。" } };
        }
      }
      if (req.path === "/api/sync" && req.method === "GET") {
        return {
          status: 200,
          data: {
            confirmed_scope: {
              targets: ["dsh"], contents: ["models", "mcp"], mcp_mode: "all",
              mcp_services: [{ name: "magpie-web-search" }, { name: "example-docs" }]
            },
            mcp_scope: state.pageScope || null
          }
        };
      }
      if (req.path === "/api/sync/mcp/refresh" && req.method === "POST") {
        state.refreshCalls = (state.refreshCalls || 0) + 1;
        return { status: 200, data: { ok: true, mcp_scope: state.refreshScope } };
      }
      return base(req);
    };
  }

  function findHarnessNode(node, attr, value) {
    if (!node) return null;
    if (node.getAttribute && node.getAttribute(attr) === value) return node;
    var children = node.children || [];
    for (var i = 0; i < children.length; i++) {
      var found = findHarnessNode(children[i], attr, value);
      if (found) return found;
    }
    return null;
  }

  function harnessMCPScopeFixture() {
    return {
      status: "ready", mode: "all", selected_count: 2, total_count: 2, hub_reported: true,
      groups: [
        { key: "builtin", label: "内置服务", options: [
          { key: "magpie-web-search", name: "magpie-web-search", title: "网页搜索", path: "/mcp/magpie/web-search", group: "builtin", checked: true },
          { key: "magpie-image-gen", name: "magpie-image-gen", title: "图片生成", path: "/mcp/magpie/image", group: "builtin", checked: true, disabled: true, reason: "服务路径不可用" }
        ] },
        { key: "external", label: "已登录的外部服务", options: [
          { key: "example-docs", name: "example-docs", title: "Example Docs", path: "/mcp/proxy/example-docs", group: "external", checked: true }
        ] }
      ]
    };
  }

  scenario("harness sync MCP drawer refreshes, renders groups, and sends custom selection", async function () {
    var env = harnessSyncMCPEnv();
    var state = {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.dsh/cordis.patch.yml",
      refreshScope: harnessMCPScopeFixture(),
      preview: {
        selection: {
          targets: ["dsh"], contents: ["models", "mcp"], mcp_mode: "all",
          mcp_services: [{ name: "magpie-web-search" }, { name: "example-docs" }]
        },
        targets: [{ tool: "dsh", changed_files: 0, files: [] }],
        warnings: [], has_changes: false, changes: 0, total_files: 0, blocked: false,
        scope_changed: true, confirmable: true
      }
    };
    env.respond = harnessSyncMCPResponder(env, state);
    env.load();
    await env.flush(150);
    env.el("harness-sync-scope-open").click();
    await env.flush(150);
    assert(state.refreshCalls === 1, "opening the drawer did not refresh MCP scope");
    var groups = env.el("harness-sync-mcp-groups");
    assert(groups.children.length === 2, "MCP groups not rendered: " + groups.children.length);
    assertContains(groups.textContent, "内置服务", "builtin group label missing");
    assertContains(groups.textContent, "网页搜索", "builtin option missing");
    assertContains(groups.textContent, "服务路径不可用", "disabled reason missing");
    assert(env.el("harness-sync-scope-mcp-meta").textContent === "已选 2 / 2", "MCP row count mismatch: " + env.el("harness-sync-scope-mcp-meta").textContent);
    var disabledBox = findHarnessNode(groups, "data-harness-mcp-checkbox", "magpie-image-gen");
    assert(disabledBox && disabledBox.disabled && !disabledBox.checked, "disabled MCP option should be unchecked and disabled");
    env.el("harness-sync-mcp-mode-custom").click();
    var webBox = findHarnessNode(env.el("harness-sync-mcp-groups"), "data-harness-mcp-checkbox", "magpie-web-search");
    assert(webBox && webBox.checked, "custom mode lost checked option");
    webBox.checked = false;
    webBox.dispatchEvent({ type: "change" });
    await env.flush(20);
    assert(env.el("harness-sync-scope-mcp-meta").textContent === "已选 1 / 2", "MCP meta after uncheck = " + env.el("harness-sync-scope-mcp-meta").textContent);
    env.el("harness-sync-scope-apply").click();
    await env.flush(120);
    var previewReqs = env.requestsTo("/api/sync/preview");
    assert(previewReqs.length >= 2, "apply did not issue a preview request");
    var body = previewReqs[previewReqs.length - 1].body;
    assert(body.mcp_mode === "custom", "preview body mcp_mode = " + body.mcp_mode);
    assert(body.mcp_services.join(",") === "example-docs", "preview body mcp_services = " + JSON.stringify(body.mcp_services));
    assert(body.mcp_cleanup && body.mcp_cleanup.length === 0, "preview body mcp_cleanup = " + JSON.stringify(body.mcp_cleanup));
  });

  scenario("harness sync cleanup preview renders single-item checkboxes and re-previews selection", async function () {
    var env = harnessSyncMCPEnv();
    var state = {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.dsh/cordis.patch.yml",
      refreshScope: harnessMCPScopeFixture(),
      preview: {
        selection: {
          targets: ["dsh"], contents: ["models", "mcp"], mcp_mode: "custom",
          mcp_services: [{ name: "magpie-web-search" }], mcp_cleanup: []
        },
        targets: [{ tool: "dsh", changed_files: 0, files: [] }],
        warnings: [], has_changes: false, changes: 0, total_files: 0, blocked: false,
        scope_changed: true, confirmable: true,
        cleanup: [
          { id: "dsh|/home/ubuntu/.dsh/cordis.patch.yml|magpie-vision", tool: "dsh", file: "/home/ubuntu/.dsh/cordis.patch.yml", service: "magpie-vision", title: "视觉理解", deletable: true, selected: false },
          { id: "dsh|/home/ubuntu/.dsh/cordis.patch.yml|magpie-hub", tool: "dsh", file: "/home/ubuntu/.dsh/cordis.patch.yml", service: "magpie-hub", title: "Magpie Hub", deletable: false, selected: false, reason: "上次同步后已被修改，保留本地配置" }
        ]
      }
    };
    env.respond = harnessSyncMCPResponder(env, state);
    env.load();
    await env.flush(200);
    assert(!env.el("harness-sync-cleanup-card").hidden, "cleanup card stayed hidden");
    assert(env.el("harness-sync-cleanup-delete-count").textContent === "0", "cleanup delete count should start at 0");
    assert(env.el("harness-sync-cleanup-retain-count").textContent === "2", "cleanup retain count mismatch");
    var body = env.el("harness-sync-cleanup-body");
    assert(body.children.length === 2, "cleanup rows = " + body.children.length);
    assertContains(body.textContent, "已取消 · 受管且未修改", "deletable row status missing");
    assertContains(body.textContent, "已失效 · 用户已修改", "modified row status missing");
    assertContains(body.textContent, "仅保留", "non-deletable row badge missing");
    var checkbox = findHarnessNode(body, "data-harness-cleanup-checkbox", "dsh|/home/ubuntu/.dsh/cordis.patch.yml|magpie-vision");
    assert(checkbox && !checkbox.checked && !checkbox.disabled, "cleanup checkbox missing or not unchecked");
    checkbox.checked = true;
    checkbox.dispatchEvent({ type: "change" });
    await env.flush(200);
    var previewReqs = env.requestsTo("/api/sync/preview");
    assert(previewReqs.length >= 2, "cleanup selection did not re-preview");
    var last = previewReqs[previewReqs.length - 1].body;
    assert(last.mcp_cleanup && last.mcp_cleanup.length === 1 && last.mcp_cleanup[0] === "dsh|/home/ubuntu/.dsh/cordis.patch.yml|magpie-vision",
      "cleanup re-preview body = " + JSON.stringify(last));
  });

  function harnessConfirmedMCPScopeFixture() {
    return {
      status: "ready", mode: "custom", selected_count: 3, total_count: 6, hub_reported: true,
      groups: [
        { key: "builtin", label: "内置服务", options: [
          { key: "magpie-web-search", name: "magpie-web-search", title: "网页搜索", path: "/mcp/magpie/web-search", group: "builtin", checked: true },
          { key: "magpie-image-gen", name: "magpie-image-gen", title: "图片生成", path: "/mcp/magpie/image", group: "builtin", checked: false },
          { key: "magpie-vision", name: "magpie-vision", title: "视觉理解", path: "/mcp/magpie/vision", group: "builtin", checked: true },
          { key: "magpie-memory", name: "magpie-memory", title: "记忆", path: "/mcp/magpie/memory", group: "builtin", checked: false }
        ] },
        { key: "external", label: "已登录的外部服务", options: [
          { key: "example-docs", name: "example-docs", title: "Example Docs", path: "/mcp/proxy/example-docs", group: "external", checked: true }
        ] },
        { key: "hub", label: "Hub", options: [
          { key: "magpie-hub", name: "magpie-hub", title: "Magpie Hub", path: "/mcp/magpie/hub", group: "hub", checked: false }
        ] }
      ]
    };
  }

  scenario("harness sync re-entry uses confirmed target, content, and MCP selection", async function () {
    var env = harnessSyncMCPEnv();
    var root = env.el("harness-sync-root", "DIV");
    root.setAttribute("data-scope-confirmed", "true");
    root.setAttribute("data-mcp-scope", JSON.stringify(harnessConfirmedMCPScopeFixture()));
    env.el("harness-scope-target-claude", "INPUT").checked = false;
    env.el("harness-scope-content-models", "INPUT").checked = false;
    env.el("harness-scope-content-mcp", "INPUT").checked = true;
    var state = {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.claude.json",
      preview: {
        selection: {
          targets: ["dsh", "codex"], contents: ["mcp"], mcp_mode: "custom",
          mcp_services: [{ name: "magpie-web-search" }, { name: "magpie-vision" }, { name: "example-docs" }]
        },
        targets: [{ tool: "dsh", changed_files: 0, files: [] }, { tool: "codex", changed_files: 0, files: [] }],
        warnings: [], has_changes: false, changes: 0, total_files: 0, blocked: false
      }
    };
    env.respond = harnessSyncMCPResponder(env, state);
    env.load();
    await env.flush(200);
    var previewReqs = env.requestsTo("/api/sync/preview");
    assert(previewReqs.length === 1, "initial preview request count = " + previewReqs.length);
    var body = previewReqs[0].body;
    assert(body.targets.join(",") === "dsh,codex", "initial preview expanded targets: " + JSON.stringify(body.targets));
    assert(body.contents.join(",") === "mcp", "initial preview expanded contents: " + JSON.stringify(body.contents));
    assert(body.mcp_mode === "custom", "initial preview mcp_mode = " + body.mcp_mode);
    assert(body.mcp_services.length === 3, "initial preview mcp_services = " + JSON.stringify(body.mcp_services));
    assert(body.mcp_services.indexOf("magpie-web-search") >= 0 && body.mcp_services.indexOf("magpie-vision") >= 0 && body.mcp_services.indexOf("example-docs") >= 0,
      "initial preview lost confirmed MCP services: " + JSON.stringify(body.mcp_services));
    assert(env.el("harness-sync-scope-mcp-meta").textContent === "已选 3 / 6", "MCP row count after re-entry = " + env.el("harness-sync-scope-mcp-meta").textContent);
  });

  async function harnessMCPDiffHeadline(services, existed) {
    var env = harnessSyncMCPEnv();
    var state = {
      keyMode: "ok", modelsMode: "ok", previewCalls: 0, previewPath: "/home/ubuntu/.claude.json",
      preview: {
        selection: {
          targets: ["claude"], contents: ["mcp"], mcp_mode: "custom",
          mcp_services: services.map(function (name) { return { name: name }; })
        },
        targets: [{ tool: "claude", changed_files: 1, files: [{
          path: "/home/ubuntu/.claude.json", existed: existed, changed: true,
          added: services.length * 3, updated: 0, removed: 0
        }] }],
        warnings: [], has_changes: true, changes: 1, total_files: 1, blocked: false
      }
    };
    env.respond = harnessSyncMCPResponder(env, state);
    env.load();
    await env.flush(200);
    return env.el("harness-sync-diff-body").textContent;
  }

  scenario("harness sync MCP diff row shows actual selected service count", async function () {
    var three = await harnessMCPDiffHeadline(["magpie-web-search", "magpie-vision", "magpie-hub"], false);
    assertContains(three, "无配置 → 3 项 MCP", "new MCP diff headline missing selected count: " + three);
    assertNotContains(three, "4 项 MCP", "new MCP diff headline kept hardcoded four: " + three);
    var zero = await harnessMCPDiffHeadline([], true);
    assertContains(zero, "0 项 MCP", "existing MCP diff headline missing zero count: " + zero);
    assertNotContains(zero, "4 项 MCP", "existing MCP diff headline kept hardcoded four: " + zero);
  });

  async function main() {
    var failures = 0;
    for (var i = 0; i < scenarios.length; i++) {
      try {
        await scenarios[i].fn();
        if (typeof print === "function") {
          print("PASS: " + scenarios[i].name);
        } else {
          console.log("PASS: " + scenarios[i].name);
        }
      } catch (err) {
        failures++;
        var msg = "FAIL: " + scenarios[i].name + ": " + (err && err.message ? err.message + "\n" + (err.stack || "") : err);
        if (typeof print === "function") {
          print(msg);
        } else {
          console.error(msg);
        }
      }
    }
    if (failures > 0) {
      if (typeof quit === "function") {
        quit(1);
      } else {
        process.exitCode = 1;
      }
      return;
    }
    if (typeof print === "function") {
      print("PASS: frontend harness complete (" + scenarios.length + " scenarios)");
    } else {
      console.log("PASS: frontend harness complete (" + scenarios.length + " scenarios)");
    }
  }

  main().catch(function (err) {
    if (typeof print === "function") {
      print("FAIL: harness crashed: " + (err && err.stack ? err.stack : err));
      quit(1);
      return;
    }
    console.error("FAIL: harness crashed: " + (err && err.stack ? err.stack : err));
    process.exitCode = 1;
  });
})();
