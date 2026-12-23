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
    env.el("action-error");
    env.el("action-status");
    env.el("step-list", "OL");
    env.el("login-empty");
    env.el("workspace-error");
    env.el("workspace-select", "SELECT");
    env.el("workspace-query", "BUTTON");
    env.el("workspace-change", "BUTTON");
    env.el("daemon-error");
    env.el("daemon-start", "BUTTON");
    env.el("daemon-stop", "BUTTON");
    env.el("daemon-restart", "BUTTON");
    env.el("retry-step-1", "BUTTON");
    env.el("retry-step-2", "BUTTON");
    env.el("retry-step-3", "BUTTON");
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
      env.el("magpie-query-button", "BUTTON");
      env.el("magpie-models-button", "BUTTON");
      env.el("magpie-query-result");
      env.el("magpie-models-result");
      env.el("magpie-model-search", "INPUT");
      env.el("magpie-model-search-empty").hidden = true;
      env.el("magpie-title-line", "P").innerHTML = '<i class="led ok"></i>已接管';
      env.el("magpie-status-title-src", "DIV").hidden = true;
      env.el("magpie-status-title-src").innerHTML = '<i class="led ok"></i>已接管';
      var gatewayVersion = env.el("magpie-gateway-version", "B");
      gatewayVersion.textContent = "尚未查询";
      env.el("magpie-top-models", "DIV").hidden = true;
      env.el("magpie-top-models-content");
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

    env.respond = options.respond || function () {
      return { status: 404, data: { error: "unexpected request" } };
    };
    env.fetch = function (path, init) {
      init = init || {};
      var entry = {
        path: path,
        method: init.method || "GET",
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
    env.el("magpie-models-button").click();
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
    env.el("magpie-query-button").click();
    await env.flush();
    assert(body.getAttribute("data-startup-render-status") === "running", "query response did not restore running state");
    assertContains(body.innerHTML, "RUNNING_AFTER_QUERY", "query response did not replace status panel");
    await env.advance(2000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 4, "query response did not restart startup polling");
    await env.advance(4000);
    assert(env.requestsTo("/api/magpie/startup-render").length === 6, "restarted startup polling did not stop after three failures");
    assertContains(body.textContent, "无法连接管理服务，请重试。", "magpie failure notice missing before models refresh");
    env.el("magpie-models-button").click();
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

  scenario("magpie query success syncs top models side and clears it on failure", async function () {
    var env = createEnv({ magpie: true });
    var calls = 0;
    env.respond = function (req) {
      if (req.path === "/api/magpie/key/query") {
        calls++;
        if (calls === 1) {
          return magpieFragmentResponse("<div class=\"magpie-top-models-src\">TOP_NEW</div><p>QUERY_OK</p>", "<p>M</p>", "<p>S</p>");
        }
        return { status: 500, data: { error: "查询失败" } };
      }
      return { status: 404, data: {} };
    };
    env.load();
    var content = env.el("magpie-top-models-content");
    var panel = env.el("magpie-top-models");
    assert(panel.hidden, "top models side did not start hidden without query result");
    content.innerHTML = "TOP_OLD";
    env.el("magpie-query-result").querySelector = function (selector) {
      if (selector !== ".magpie-top-models-src") {
        return null;
      }
      if (env.el("magpie-query-result").innerHTML.indexOf("QUERY_OK") !== -1) {
        return { innerHTML: "TOP_NEW" };
      }
      return null;
    };
    env.el("magpie-query-button").click();
    await env.flush();
    assert(content.innerHTML === "TOP_NEW", "top models side not synced from successful query: " + content.innerHTML);
    assert(!panel.hidden, "top models side not shown after query success");
    env.el("magpie-query-button").click();
    await env.flush();
    assertContains(content.innerHTML, "近 30 天暂无模型使用记录。", "top models side not cleared on query failure");
    assert(panel.hidden, "top models side not hidden after query failure");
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

  scenario("magpie query result updates title gateway version and top models visibility", async function () {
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
              query_html: "<div class=\"magpie-title-src\">QUERY_TITLE</div><div class=\"magpie-gateway-version-src\">v2.0</div><div class=\"magpie-top-models-src\"><div>TOP_NEW</div></div><p>QUERY_OK</p>",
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
    var panel = env.el("magpie-top-models");
    var content = env.el("magpie-top-models-content");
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
      if (selector === ".magpie-top-models-src") {
        return { innerHTML: "<div>TOP_NEW</div>" };
      }
      return null;
    };
    env.el("magpie-query-button").click();
    await env.flush();
    assertContains(titleLine.innerHTML, "密钥「新密钥」", "query success did not update title line");
    assertNotContains(titleLine.innerHTML, "只读", "query title repeated readonly marker in title row");
    assert(version.textContent === "v2.0", "query success did not update gateway version: " + version.textContent);
    assert(!panel.hidden, "query success did not show top models panel");
    assert(content.innerHTML === "<div>TOP_NEW</div>", "query success did not sync top models content");
    env.el("magpie-query-button").click();
    await env.flush();
    assert(titleLine.innerHTML === env.el("magpie-status-title-src").innerHTML, "query failure did not restore title line from status");
    assert(version.textContent === "查询失败", "query failure did not set gateway version to failure: " + version.textContent);
    assert(panel.hidden, "query failure did not hide top models panel");
    assertContains(content.innerHTML, "近 30 天暂无模型使用记录。", "query failure did not reset top models content");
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
    var panel = env.el("magpie-top-models");
    var content = env.el("magpie-top-models-content");
    assert(version.textContent === "尚未查询", "initial gateway version was not 尚未查询: " + version.textContent);
    titleLine.innerHTML = "STALE_TITLE";
    panel.hidden = false;
    content.innerHTML = "STALE_TOP";
    env.el("magpie-query-button").click();
    await env.flush();
    assert(version.textContent === "查询失败", "server failure did not set gateway version to 查询失败: " + version.textContent);
    assert(titleLine.innerHTML === env.el("magpie-status-title-src").innerHTML, "server failure did not restore title line from status");
    assert(panel.hidden, "server failure did not hide top models panel");
    assertContains(content.innerHTML, "近 30 天暂无模型使用记录。", "server failure did not reset top models content");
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
    var panel = env.el("magpie-top-models");
    var content = env.el("magpie-top-models-content");
    titleLine.innerHTML = "STALE_TITLE";
    panel.hidden = false;
    content.innerHTML = "STALE_TOP";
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
      if (selector === ".magpie-top-models-src") {
        return null;
      }
      return null;
    };
    env.el("magpie-query-button").click();
    await env.flush();
    assert(version.textContent === "查询失败", "server failure fragment did not set gateway version to 查询失败: " + version.textContent);
    assert(titleLine.innerHTML === statusTitle.innerHTML, "server failure fragment did not restore the status title line");
    assert(panel.hidden, "server failure fragment did not hide the top models panel");
    assertContains(content.innerHTML, "近 30 天暂无模型使用记录。", "server failure fragment did not reset top models content");
    assert(queryResult.innerHTML === queryHtml, "query result did not keep the server query_html fragment: " + queryResult.innerHTML);
    assertContains(queryResult.innerHTML, 'class="error card"', "server failure fragment missing the server error card");
    assertContains(queryResult.innerHTML, 'data-magpie-retry="query"', "server failure fragment missing retry button");
    assert(statusBody.innerHTML === statusHtml, "status body did not apply the server status_html: " + statusBody.innerHTML);
    assertNotContains(queryResult.innerHTML, "无法连接管理服务", "server failure fragment rendered the local connection error box");
    assertNotContains(statusBody.innerHTML, "无法连接管理服务", "server failure fragment rendered the local status connection error box");
    assert(env.el("magpie-query-button").disabled === false, "query button stayed disabled after server failure fragment");
    assert(env.el("magpie-query-button").textContent === "查询密钥", "query button label not restored after server failure fragment: " + env.el("magpie-query-button").textContent);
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
    var panel = env.el("magpie-top-models");
    var content = env.el("magpie-top-models-content");
    assert(version.textContent === "尚未查询", "initial gateway version was not 尚未查询: " + version.textContent);
    titleLine.innerHTML = "STALE_TITLE";
    panel.hidden = false;
    content.innerHTML = "STALE_TOP";
    env.el("magpie-query-button").click();
    await env.flush();
    assert(version.textContent === "查询失败", "network failure did not set gateway version to 查询失败: " + version.textContent);
    assert(titleLine.innerHTML === env.el("magpie-status-title-src").innerHTML, "network failure did not restore title line from status");
    assert(panel.hidden, "network failure did not hide top models panel");
    assertContains(content.innerHTML, "近 30 天暂无模型使用记录。", "network failure did not reset top models content");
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
        var msg = "FAIL: " + scenarios[i].name + ": " + (err && err.stack ? err.stack : err);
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
