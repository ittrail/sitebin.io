// Sitebin edit page: unlock with the edit password, then manage files,
// settings, domains and the site's lifecycle.
"use strict";

const $ = (id) => document.getElementById(id);

const editID = location.pathname.split("/").filter(Boolean).pop();
const pwKey = "sb-pw-" + editID;
let sitePw = sessionStorage.getItem(pwKey) || "";
let site = null; // last payload from the server

// ---- helpers ----

function fmtBytes(n) {
  if (n < 1024) return n + " B";
  const units = ["KB", "MB", "GB"];
  let u = -1;
  do { n /= 1024; u++; } while (n >= 1024 && u < units.length - 1);
  return n.toFixed(n >= 10 ? 0 : 1) + " " + units[u];
}

let toastTimer;
function toast(msg, isErr) {
  const el = $("toast");
  el.textContent = msg;
  el.classList.toggle("err", !!isErr);
  el.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.classList.remove("show"), 3200);
}

// authHeaders are sent with every API call. X-Sitebin-Session asks the server
// to honour the browser's account session: a signed-in owner needs no edit
// password. A page on another origin cannot send this header, which is what
// makes that safe (see sessionStanding in internal/httpapi/server.go).
function authHeaders() {
  return { "X-Edit-Password": sitePw, "X-Sitebin-Session": "1" };
}

// startDownload hands a download to the browser itself. The page's
// credential travels in headers, which a plain link cannot carry, so the page
// asks for a one-minute, single-use link (POST …/download-link) and opens it:
// the browser's download bar shows the transfer at once and writes the ZIP to
// disk as the server packs it, instead of this tab holding every byte first.
// The file name comes from the server's Content-Disposition.
async function startDownload(path) {
  const { url } = await api("POST", "/download-link", { path });
  const a = document.createElement("a");
  a.href = url;
  a.download = "";
  document.body.appendChild(a);
  a.click();
  a.remove();
}

async function api(method, path, body, isForm) {
  const headers = authHeaders();
  if (body && !isForm) headers["Content-Type"] = "application/json";
  const res = await fetch("/api/sites/" + editID + path, {
    method,
    headers,
    body: body ? (isForm ? body : JSON.stringify(body)) : undefined,
  });
  let data = {};
  try { data = await res.json(); } catch {}
  if (!res.ok) throw Object.assign(new Error(data.error || res.statusText), { status: res.status, accountURL: data.account_url, serverError: data.error || "" });
  return data;
}

// ask puts a question whose yes changes or deletes something. The workspace
// has its own dialog; the classic page asks the browser. WS is a top-level
// const of the workspace's shell.js: visible to this script, but not a
// property of window.
async function ask(title, body, ok) {
  if (typeof WS !== "undefined" && typeof WS.confirm === "function") return WS.confirm(title, body, ok, true);
  return window.confirm(title + "\n\n" + body);
}

// ---- a running A/B test ----
//
// The site payload's ab_test says what the site is in a running test, and is
// absent otherwise: role "a", the test runs on it; role "b", it is the other
// version. It never says which site the other one is. With ending set, version
// B is being taken over, and that broke off. Then every visitor of the tested
// site gets version B from its own site, unless the test is paused as well.

const TEST_NOTE = {
  a: {
    running: "An A/B test runs on this site. Some of its visitors see version B, which is another site.",
    paused: "The A/B test on this site is paused. Nobody sees version B for now.",
    "ending, running": "The A/B test on this site is being ended with version B, and that is not finished: version B's files may be here already, some or all of them. Until it is, every visitor sees version B, straight from its own site. Finish it in the Analytics tab, under A/B test.",
    "ending, paused": "The A/B test on this site is being ended with version B, and that is not finished: version B's files may be here already, some or all of them. The test is paused as well, so whoever can open this site sees the files that are on it now. Finish it in the Analytics tab, under A/B test.",
  },
  b: {
    running: "This site is version B of a running A/B test. Some visitors of another site see these files: a change here reaches them at once and counts in the result.",
    paused: "This site is version B of an A/B test that is paused. Once it goes on, some visitors of another site see these files.",
    "ending, running": "Another site is taking over this site's files as version B of its A/B test, and that is not finished: it still needs this site. Until it is, every visitor of that site sees these files, and a change here reaches them at once.",
    "ending, paused": "Another site is taking over this site's files as version B of its A/B test, and that is not finished: it still needs this site. The test is paused as well, so a change here reaches nobody there for now.",
  },
};
const VERSION_B_DELETE = "This site is version B of a running test. Visitors will see version A only.";
const VERSION_B_NEEDED = "Another site is taking over this site's files as version B of its test, and that is not finished. Without this site it cannot be finished, and that site may be left with a mix of both versions' files.";
const VERSION_B_REPLACE = "This site is version B of a running test. Its visitors will see the new files, and the result will mix both. " +
  "If the new files have no start page, visitors will see version A only.";
const VERSION_B_REPLACE_NEEDED = "Another site is taking over this site's files as version B of its test, and that is not finished. It will get the new files instead, and its visitors may see them at once. " +
  "If the new files have no start page, it cannot be finished.";

function renderTestNote() {
  const part = site.ab_test;
  const text = (part && TEST_NOTE[part.role] && TEST_NOTE[part.role][(part.ending ? "ending, " : "") + part.state]) || "";
  $("test-note").textContent = text;
  $("test-note").classList.toggle("hidden", !text);
}

// refreshTestNote reads ab_test again, and nothing else, so that what is being
// typed into the page stays: a test starts, pauses and ends without this page.
async function refreshTestNote() {
  let fresh;
  try { fresh = await api("GET", ""); } catch { return; } // keep what is known
  site.ab_test = fresh.ab_test;
  renderTestNote();
}

// asVersionB is what to ask before something that concerns all files of version
// B: runs while its test runs right now, needed while they are being taken over,
// and "" otherwise.
async function asVersionB(runs, needed) {
  await refreshTestNote();
  const part = site.ab_test;
  if (!part || part.role !== "b") return "";
  return part.ending ? needed : part.state === "running" ? runs : "";
}

// versionBQuestion is what a delete of the site is asked with once more, or "".
// The account's pages ask the same (versionBQuestion there).
function versionBQuestion() { return asVersionB(VERSION_B_DELETE, VERSION_B_NEEDED); }

// versionBReplaceQuestion is what every control that replaces all files of the
// site has to ask first, or "".
function versionBReplaceQuestion() { return asVersionB(VERSION_B_REPLACE, VERSION_B_REPLACE_NEEDED); }

// ---- tabs ----
//
// The page below the header is a row of tabs. The bar renders its buttons
// itself, so adding a tab is two things: one panel element in edit.html
// (`<div class="tabpanel hidden" id="panel-NAME" role="tabpanel"
// aria-labelledby="tab-NAME">`) and one registration call:
//
//   tabs.register({ id: "git", label: "Git", panel: $("panel-git"),
//                   onShow() { ... } });
//
// - id: the tab's name and its URL hash, "#git" or "#git/anything". The hash's
//   first segment picks the tab; an unknown or empty one, and "#dir=...",
//   pick "live". "#analytics..." is reserved for a tab with id "analytics".
//   A tab owns the rest of its hash (it may replaceState within "#id/...").
// - onShow: runs on EVERY showing, including the first from the hash at page
//   load. Only the active tab's onShow runs at load; a tab decides itself
//   whether to reload. Not called for a tab that is not shown.
// - hash (optional): a function returning the hash to restore when the tab
//   is shown by a click ("#id" by default). Live uses it for "#dir=...".
//
// Register before unlock() runs (it calls tabs.start()); a tab registered
// later is added and shown at once if the hash names it. The bar is
// hidden while only one tab exists. tabs.show(id, {push}) switches (push
// adds a history entry, false replaces the current one; without opts the URL
// is left alone), tabs.fromHash() follows the URL (back/forward).
// Keyboard: Left/Right/Home/End move focus along the bar, Enter or Space
// activates the focused tab; aria-selected and tabindex follow the active one.
const tabs = {
  list: [],
  active: "",
  started: false,

  register(t) {
    this.list.push(t);
    this.render();
    if (this.started && this.idFromHash() === t.id) this.show(t.id);
  },

  // idFromHash is the registered tab the URL names, "live" when none.
  idFromHash() {
    const m = /^#([^\/=&?#]*)/.exec(location.hash);
    const id = m ? m[1] : "";
    return id && id !== "live" && this.list.some((t) => t.id === id) ? id : "live";
  },

  start() {
    this.started = true;
    this.fromHash();
  },

  fromHash() { this.show(this.idFromHash()); },

  show(id, opts) {
    const t = this.list.find((x) => x.id === id) || this.list[0];
    if (!t) return;
    const was = this.active;
    this.active = t.id;
    if (opts && typeof opts.push === "boolean" && was !== t.id) {
      // Switching by click: the URL follows. Live puts back the folder it
      // last showed; a tab already inside its own "#id/..." keeps that.
      let hash = t.hash ? t.hash() : "#" + t.id;
      if (!t.hash && (location.hash === hash || location.hash.startsWith(hash + "/"))) hash = location.hash;
      if (location.hash !== hash) {
        const url = location.pathname + location.search + hash;
        if (opts.push) history.pushState(null, "", url); else history.replaceState(null, "", url);
      }
    }
    for (const x of this.list) x.panel.classList.toggle("hidden", x.id !== t.id);
    this.render();
    if (t.onShow) t.onShow(t);
  },

  render() {
    const bar = $("tabs");
    const focused = bar.contains(document.activeElement) ? document.activeElement.id : "";
    bar.classList.toggle("hidden", this.list.length < 2);
    bar.textContent = "";
    for (const t of this.list) {
      const b = document.createElement("button");
      b.type = "button";
      b.className = "tab";
      b.id = "tab-" + t.id;
      b.setAttribute("role", "tab");
      b.setAttribute("aria-controls", t.panel.id);
      b.setAttribute("aria-selected", String(t.id === this.active));
      b.tabIndex = t.id === this.active ? 0 : -1;
      b.textContent = t.label;
      b.addEventListener("click", () => this.show(t.id, { push: true }));
      b.addEventListener("keydown", (e) => {
        const i = this.list.indexOf(t), n = this.list.length;
        let j = -1;
        if (e.key === "ArrowRight") j = (i + 1) % n;
        else if (e.key === "ArrowLeft") j = (i + n - 1) % n;
        else if (e.key === "Home") j = 0;
        else if (e.key === "End") j = n - 1;
        if (j < 0) return;
        e.preventDefault();
        bar.children[j].focus();
      });
      bar.appendChild(b);
    }
    if (focused && $(focused)) $(focused).focus(); // the bar is rebuilt; keep the keyboard's place
  },
};

// Live is every card the page always had; it owns "#dir=..." (see dirFromHash).
tabs.register({
  id: "live", label: "Live", panel: $("panel-live"),
  hash: () => dirHash(cwd),
  onShow() { // renders as it always did; the stats poll resumes here
    if (wantStats() && !ctStatsTimer && !ctStatsBusy && !document.hidden) scheduleStats(0);
  },
});

// ---- unlock flow ----

function unlock() {
  $("lock").classList.add("hidden");
  // A locked site answers only this read: every other call would be refused,
  // so the editor is not shown at all — only why.
  if (site.locked) {
    showHeld(site.locked);
    return;
  }
  $("app").classList.remove("hidden");
  render();
  // The Git tab shows when Git works here, or when only the plan lacks it
  // (the tab then carries the upgrade notice).
  if (site.git_available && !tabs.list.some((t) => t.id === "git")) {
    tabs.register({ id: "git", label: "Git", panel: $("panel-git"), onShow() { gitTab.show(); } });
  }
  // The Analytics tab likewise: shown when analytics works here, or when
  // only the plan lacks it (stored data stays readable, with the notice).
  if (site.analytics_available && !tabs.list.some((t) => t.id === "analytics")) {
    tabs.register({ id: "analytics", label: "Analytics", panel: $("panel-analytics"), onShow() { analyticsTab.show(); } });
  }
  // The Backups tab: shown when the instance's snapshots can be read here.
  if (site.backups_available && typeof backupsTab === "object" && !tabs.list.some((t) => t.id === "backups")) {
    tabs.register({ id: "backups", label: "Backups", panel: $("panel-backups"), onShow() { backupsTab.show(); } });
  }
  tabs.start();
  loadDir(dirFromHash());
  loadForms();
}

$("lockform").addEventListener("submit", async (e) => {
  e.preventDefault();
  sitePw = $("lockpw").value;
  if (!sitePw) return;
  try {
    site = await api("GET", "");
    sessionStorage.setItem(pwKey, sitePw);
    unlock();
  } catch (err) {
    $("lockerr").textContent = err.status >= 500 ? serverDown(err) :
      err.status === 429 ? "Too many attempts — wait a moment." : "Wrong password — check your claim ticket.";
  }
});

// serverDown is what a 5xx shows: the server's own message (the JSON body's
// error), or a generic one -- never the bare status text of an empty body
// ("Internal Server Error", "Bad Gateway").
function serverDown(err) {
  return err.serverError || "The server could not answer, try again in a minute.";
}

// boot opens the site without asking whenever it can: for its signed-in
// owner (the session), or with a password this tab already entered. Only
// otherwise does the lock screen appear.
(async function boot() {
  try {
    site = await api("GET", "");
    unlock();
  } catch (err) {
    if (err.status >= 500) {
      // The server could not answer: that says nothing about the password,
      // so keep it and do not show the lock screen.
      $("app").classList.add("hidden");
      $("lock").classList.add("hidden");
      const m = $("boot-error");
      m.textContent = serverDown(err);
      m.classList.remove("hidden");
      return;
    }
    if (sitePw) {
      sessionStorage.removeItem(pwKey);
      sitePw = "";
    }
    if (err.accountURL) {
      $("lock-account-link").href = err.accountURL;
      $("lock-account").classList.remove("hidden");
    }
    $("lock").classList.remove("hidden");
    $("lockpw").focus();
  }
})();

function showHeld(lock) {
  $("held-site").textContent = site.name ? site.name + " · " + site.id : site.id;
  if (lock.deleted) {
    showDeleted(lock);
    return;
  }
  document.title = "Locked — Sitebin";
  let text = "The operator locked this site on " + new Date(lock.at).toLocaleString() + ".";
  if (lock.reason) text += " Reason: " + lock.reason + ".";
  text += " It is not served to anyone, and it cannot be changed, downloaded or deleted while the lock is in place.";
  $("held-text").textContent = text;
  $("held").classList.remove("hidden");
}

// showDeleted is the page of a site whose delete could not remove everything:
// what is left, and a button that tries again.
function showDeleted(lock) {
  document.title = "Deleted — Sitebin";
  $("held").querySelector("h1").textContent = "This site was deleted";
  const text = (reason) => "It is not served to anyone, but " + (reason || "some of its files are still here") +
    ". Sitebin tries again by itself. If this stays, tell the operator of this Sitebin what is in the way.";
  $("held-text").textContent = text(lock.reason);
  const b = document.createElement("button");
  b.className = "btn";
  b.type = "button";
  b.textContent = "Try again now";
  b.addEventListener("click", async () => {
    b.disabled = true;
    try {
      await api("DELETE", "");
      showGone();
    } catch (err) {
      b.disabled = false;
      toast(err.message, true);
    }
  });
  $("held-text").after(b);
  $("held").classList.remove("hidden");
}

// showGone replaces the page once the site is deleted.
function showGone() {
  sessionStorage.removeItem(pwKey);
  document.body.innerHTML =
    '<div class="lockwrap"><div class="card"><h1>Site deleted</h1>' +
    '<p style="color:var(--ink-dim)">All files and URLs are gone. ' +
    '<a href="/">Publish something new</a>.</p></div></div>';
}

// ---- rendering ----

function render() {
  // The name, when there is one, is the heading; the view id then moves into
  // the meta line, so the page still says which site this is.
  $("site-id").textContent = site.name || site.id;
  document.title = "Manage " + (site.name || site.id) + " — Sitebin";
  // Where the site is served first: its generated address, unless that is
  // off or redirects to one of its domains.
  $("view-link").href = site.primary_url || site.view_url;
  let meta = (site.name ? site.id + " · " : "") + "created " + new Date(site.created_at).toLocaleString() +
    " · updated " + new Date(site.updated_at).toLocaleString();
  if (typeof site.views === "number") {
    meta += " · " + site.views + (site.views === 1 ? " view" : " views");
    if (site.last_seen) meta += " (last " + new Date(site.last_seen).toLocaleString() + ")";
  }
  $("site-meta").textContent = meta;

  // An admin manages the site for its owner. Hiding is cosmetic: the API
  // refuses the owner-only actions anyway.
  const admin = site.role === "admin";
  $("admin-banner").classList.toggle("hidden", !admin);
  $("admin-shared-by").textContent = admin ? "Shared by " + (site.shared_by || "the owner") : "";
  $("expiry-opt").classList.toggle("hidden", admin);
  $("danger-zone").classList.toggle("hidden", admin);
  renderTestNote();

  renderFiles();

  const pct = Math.min(100, (site.usage.bytes / site.usage.max_bytes) * 100);
  $("usage-fill").style.width = pct + "%";
  // bytes counts the files and the Git repository together (they share the
  // cap); with a repository, the note names both parts.
  const gitB = site.usage.git_bytes || 0;
  const used = gitB > 0
    ? "Files " + fmtBytes(Math.max(0, site.usage.bytes - gitB)) + " · Git " + fmtBytes(gitB) + " · of " + fmtBytes(site.usage.max_bytes)
    : fmtBytes(site.usage.bytes) + " of " + fmtBytes(site.usage.max_bytes);
  $("usage-note").textContent =
    used + " · " + site.usage.files + (site.usage.max_files ? "/" + site.usage.max_files : "") + " files";
  // The plan caps what all the owner's sites hold together; only the owner
  // is told (account_max_bytes is absent for anyone else).
  const acctMax = site.usage.account_max_bytes || 0;
  $("usage-account").classList.toggle("hidden", !acctMax);
  if (acctMax) {
    const acct = site.usage.account_bytes || 0;
    $("usage-account").textContent = "Your account: " + fmtBytes(acct) + " of " + fmtBytes(acctMax) + " in use across all your sites" +
      (acct >= acctMax ? " — full: delete files or sites, or upgrade" : "");
  }

  // name: never overwrite what is being typed (a container site re-renders
  // on a timer while it starts)
  if (document.activeElement !== $("e-name")) $("e-name").value = site.name || "";
  $("clear-name").classList.toggle("hidden", !site.name);

  renderTags();

  // mode + entry
  const ct = site.container || {};
  $("mode-container").classList.toggle("hidden", !ct.available && site.mode !== "container");
  $("mode-sub").textContent = "Web server serves files as-is. File viewer lists the files by folder and shows each one in the browser." +
    (ct.available ? " Container runs the project that sitebin-container-compose.yaml declares." : "");
  document.querySelector(`input[name=emode][value=${site.mode}]`).checked = true;
  $("card-container").classList.toggle("hidden", site.mode !== "container");
  $("dns-container").classList.toggle("hidden", site.mode !== "container");
  if (site.mode === "container") renderContainer();
  $("entrywrap").classList.toggle("hidden", site.mode !== "viewer");
  $("spawrap").classList.toggle("hidden", site.mode !== "webserver");
  $("e-spa").checked = !!site.spa_fallback;
  // The not-found page: a web server site without the SPA fallback, which
  // never answers 404 for a path.
  $("closed-note").classList.toggle("hidden", !site.closed);
  $("startpage-note").classList.toggle("hidden", !site.start_page_missing);
  $("notfoundwrap").classList.toggle("hidden", site.mode !== "webserver" || !!site.spa_fallback);
  if (document.activeElement !== $("e-notfound")) $("e-notfound").value = site.not_found_page || "";
  $("clear-notfound").classList.toggle("hidden", !site.not_found_page);
  $("notfound-status").textContent = site.not_found_serves
    ? "Visitors see " + site.not_found_serves + " for an address that does not exist."
    : "Visitors see Sitebin's not-found page." +
      (site.not_found_page ? " " + site.not_found_page + " does not exist yet." : "");
  // A container site's upstream sends its own cache headers.
  $("cachewrap").classList.toggle("hidden", site.mode === "container");
  if (document.activeElement !== $("e-cache")) $("e-cache").value = site.cache || "auto";
  if (document.activeElement !== $("e-cacherules")) $("e-cacherules").value = cacheRulesText(site.cache_rules);
  if (site.mode === "viewer") {
    const sel = $("entry-file");
    sel.innerHTML = "";
    // "" opens the viewer on its file list; a file opens first otherwise.
    const list = document.createElement("option");
    list.value = "";
    list.textContent = "File list (all files)";
    if (!site.entry_file) list.selected = true;
    sel.appendChild(list);
    for (const f of site.files) {
      const opt = document.createElement("option");
      opt.value = f.path;
      opt.textContent = f.path;
      if (f.path === site.entry_file) opt.selected = true;
      sel.appendChild(opt);
    }
  }

  // access
  $("viewpw-status").textContent = site.view_password_protected
    ? "Protection is on — visitors need the password."
    : "This site is public.";
  $("clear-viewpw").classList.toggle("hidden", !site.view_password_protected);
  $("e-webdav").checked = site.webdav_enabled;
  $("davinfo").classList.toggle("hidden", !site.webdav_enabled || !site.webdav_url);
  if (site.webdav_url) {
    $("dav-url").textContent = site.webdav_url;
    // Windows/macOS built-in WebDAV clients won't send Basic auth over plain HTTP.
    $("dav-http-note").classList.toggle("hidden", !site.webdav_url.startsWith("http://"));
  }

  // FTP (only shown when the instance has FTP enabled)
  $("ftp-opt").classList.toggle("hidden", !site.ftp_available);
  $("e-ftp").checked = site.ftp_enabled;
  $("ftpinfo").classList.toggle("hidden", !site.ftp_enabled || !site.ftp_url);
  if (site.ftp_url) $("ftp-url").textContent = site.ftp_url;

  const capped = site.expiry_cap_days > 0;
  if (site.expires_at) {
    const d = new Date(site.expires_at);
    $("e-expires").value = new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
    let note = "";
    if (capped) {
      note = site.expiry_renews
        ? " — this plan's sites always have an expiry, renewed to the full term on every change. Set your own date here and it stops renewing."
        : " — this plan's sites always have an expiry. You can bring the date forward, but not push it back.";
    }
    $("expiry-status").textContent = "Expires " + d.toLocaleString() + note;
  } else {
    $("e-expires").value = "";
    $("expiry-status").textContent = "No expiry — the site stays up.";
  }
  $("clear-expiry").classList.toggle("hidden", capped);

  // domains: verified ones serve or redirect; pending ones show the record
  // that proves them. The generated address leads the list once there is a
  // domain it could give way to.
  const dr = $("domainrows");
  dr.innerHTML = "";
  const pending = site.pending_domains || [];
  const isCt = site.mode === "container";
  // A container site has one generated address per HTTP port, always shown:
  // they are the app's addresses before any domain is.
  if (isCt) {
    for (const a of site.addresses || []) dr.appendChild(portAddressRow(a));
    if (!(site.addresses || []).length) {
      const none = document.createElement("div");
      none.className = "domainrow";
      none.style.color = "var(--ink-faint)";
      none.textContent = "No address yet: list the ports your services speak HTTP on under http: in " +
        "sitebin-container-compose.yaml, and each gets one here once the project starts.";
      dr.appendChild(none);
    }
  }
  if (!site.custom_domains.length && !pending.length) {
    const none = document.createElement("div");
    none.className = "domainrow";
    none.style.color = "var(--ink-faint)";
    none.textContent = "No custom domains yet.";
    dr.appendChild(none);
  }
  const va = site.view_address || { mode: "serve" };
  if (!isCt && (site.custom_domains.length || va.mode !== "serve")) dr.appendChild(viewAddressRow());
  // The port a new domain serves, when the app has more than one.
  const addTarget = $("e-domain-target");
  const ports = isCt ? (site.addresses || []).map((a) => a.endpoint) : [];
  if (addTarget.dataset.ports !== ports.join(",")) {
    addTarget.innerHTML = "";
    for (const p of ports) {
      const o = document.createElement("option");
      o.value = p;
      o.textContent = "serves " + p;
      addTarget.appendChild(o);
    }
    addTarget.dataset.ports = ports.join(",");
  }
  addTarget.classList.toggle("hidden", ports.length < 2);
  for (const p of pending) {
    const row = document.createElement("div");
    row.className = "domainrow pending";
    const name = document.createElement("span");
    name.className = "d";
    name.textContent = p.domain;
    const tag = document.createElement("span");
    tag.className = "sub";
    tag.textContent = "pending verification";
    const rec = document.createElement("div");
    rec.className = "dnshint";
    rec.style.flexBasis = "100%";
    const txt = document.createElement("div");
    txt.append("Prove you control it with a TXT record: ");
    const n = document.createElement("code"); n.textContent = p.txt_name;
    const v = document.createElement("code"); v.textContent = p.txt_value;
    txt.append(n, " = ", v);
    rec.append(txt);
    if (p.cname_target) {
      const cn = document.createElement("div");
      cn.append("or a CNAME: ");
      const c = document.createElement("code"); c.textContent = p.domain;
      const t = document.createElement("code"); t.textContent = p.cname_target;
      cn.append(c, " \u2192 ", t);
      rec.append(cn);
    }
    const last = lastCheck(p);
    if (last) rec.append(last);
    const note = document.createElement("div");
    note.textContent = recheckNote() + " A claim that never verifies is dropped after 7 days.";
    rec.append(note);
    const check = checkNowButton(p.domain);
    const rm = document.createElement("button");
    rm.className = "btn small";
    rm.textContent = "Remove";
    rm.addEventListener("click", async () => {
      try {
        site = await api("DELETE", "/domains/" + encodeURIComponent(p.domain));
        render();
        toast("Removed " + p.domain);
      } catch (err) { toast(err.message, true); }
    });
    row.append(name, tag, check, rm, rec);
    const pw = (site.domain_warnings || {})[p.domain];
    if (pw) row.append(warnNote(pw));
    dr.appendChild(row);
  }
  const redirects = site.domain_redirects || {};
  for (const d of site.custom_domains) {
    const row = document.createElement("div");
    row.className = "domainrow rulerow";
    const name = document.createElement("span");
    name.className = "d";
    name.textContent = d;
    const zone = (site.zone_domains || {})[d];
    if (zone) {
      // Held through the owner's own zone: no record of its own needed.
      const via = document.createElement("span");
      via.className = "via";
      via.textContent = "via zone " + zone;
      name.append(" ", via);
    }
    // Held through another of the owner's projects on the same host.
    const proof = (site.domain_proofs || {})[d];
    if (proof) {
      const via = document.createElement("span");
      via.className = "via";
      via.textContent = "via your other projects on " + d.split("/")[0];
      via.title = "Attached because another of your projects on this domain holds it by its own DNS record";
      name.append(" ", via);
    }
    row.append(name);
    // A redirect is one hop: its target serves the site itself, so a domain
    // something redirects to cannot redirect, and a redirecting domain is
    // no target.
    const r = redirects[d];
    const source = redirectSource(d);
    // On a container site a domain serves one of the app's ports, and only a
    // domain serving a declared port can be redirected to.
    const tgt = (site.domain_targets || {})[d];
    let targets = site.custom_domains.filter((t) => t !== d && !redirects[t] && (!isCt || servesPort(t)));
    if (source && !r) {
      const via = document.createElement("span");
      via.className = "via";
      via.textContent = "\u2190 " + source;
      via.title = source + " redirects here";
      name.append(" ", via);
      targets = [];
    }
    if (isCt || (!source && (r || targets.length)) || (source && r)) {
      row.append(ruleControls({
        label: d, value: r ? r.to : isCt ? (tgt ? "port:" + tgt.endpoint : "") : "", code: r && r.code, targets,
        serves: isCt ? portServes(tgt) : null,
        save: async (to, code) => {
          if (isCt && to === "") { render(); return; }
          if (to.startsWith("port:")) {
            const ep = to.slice(5);
            if (r) site = await api("DELETE", "/domains/" + encodeURIComponent(d) + "/redirect");
            if (!tgt || tgt.endpoint !== ep) site = await api("PUT", "/domains/" + encodeURIComponent(d) + "/target", { endpoint: ep });
            render();
            toast(d + " serves " + ep);
            return;
          }
          site = to === ""
            ? await api("DELETE", "/domains/" + encodeURIComponent(d) + "/redirect")
            : await api("PUT", "/domains/" + encodeURIComponent(d) + "/redirect", { to, code });
          render();
          toast(to === "" ? d + " serves the site" : d + " redirects to " + to);
        },
      }));
    }
    const remove = async () => {
      try {
        site = await api("DELETE", "/domains/" + encodeURIComponent(d));
        render();
        toast("Removed " + d);
      } catch (err) { toast(err.message, true); }
    };
    const deps = ((site.domain_dependents || {})[d] || [])
      .concat((site.domain_dependents_hidden || []).includes(d) ? ["another site of the owner"] : []);
    // Other projects on this host hold it through this one: a second click,
    // and the note below says what removing it means for them.
    const rm = deps.length ? armedButton("Remove", "Click again to remove", remove) : smallButton("Remove", remove);
    row.append(rm);
    if (deps.length) {
      row.append(warnNote(deps.join(", ") + (deps.length > 1 ? " hold" : " holds") + " this domain through " + d +
        ". Without it, they need a DNS record of their own within 3 days, or they are detached."));
    }
    const warning = (site.domain_warnings || {})[d];
    if (warning) row.append(warnNote(warning));
    if (proof) row.append(ownRecordHint(d, proof));
    if (r && !r.in_effect) {
      row.append(ruleNote(r.to + " is not serving the site right now, so " + d + " serves it meanwhile."));
    }
    if (isCt && !r && !tgt) {
      row.append(warnNote(d + " serves no port yet: pick one."));
    } else if (isCt && !r && !tgt.declared) {
      row.append(warnNote("the compose file no longer declares " + tgt.endpoint + ", so " + d +
        " serves nothing: point it at another port."));
    }
    dr.appendChild(row);
  }
  $("dns-target").textContent = site.dns_target;
}

// ownRecordHint is the TXT record that keeps an address held through its
// host working on its own, with a button to check for it.
function ownRecordHint(d, proof) {
  const rec = document.createElement("div");
  rec.className = "dnshint";
  rec.style.flexBasis = "100%";
  const txt = document.createElement("div");
  txt.append("To keep it working on its own, add a TXT record: ");
  const n = document.createElement("code"); n.textContent = proof.txt_name;
  const v = document.createElement("code"); v.textContent = proof.txt_value;
  txt.append(n, " = ", v, " ");
  txt.append(smallButton("Check its own record", async () => {
    try {
      site = await api("POST", "/domains", { domain: d });
      render();
      toast((site.domain_proofs || {})[d] ? "No record of its own yet for " + d : d + " now holds by its own record");
    } catch (err) { toast(err.message, true); }
  }));
  rec.append(txt);
  return rec;
}

// servesPort reports whether a container site's domain serves a port its
// compose file declares — the only domains a redirect may point at.
function servesPort(d) {
  const t = (site.domain_targets || {})[d];
  return !!(t && t.declared);
}

// portServes is the "serves …" choices of a container site's domain: every
// port the compose file declares, plus the stored one if it no longer is.
function portServes(tgt) {
  const out = (site.addresses || []).map((a) => ["port:" + a.endpoint, "serves " + a.endpoint]);
  if (tgt && !tgt.declared) out.push(["port:" + tgt.endpoint, "serves " + tgt.endpoint + " (gone)"]);
  if (!tgt) out.unshift(["", "serves no port yet"]);
  return out;
}

// portAddressRow is the generated address of one HTTP port of a container
// site, which serves that port, is off, or redirects to a domain that serves.
function portAddressRow(a) {
  const row = document.createElement("div");
  row.className = "domainrow rulerow";
  const name = document.createElement("span");
  name.className = "d";
  const link = document.createElement("a");
  link.href = a.url;
  link.target = "_blank";
  link.rel = "noopener";
  link.textContent = a.url.replace(/^https?:\/\//, "").replace(/\/$/, "");
  const tag = document.createElement("span");
  tag.className = "via";
  tag.textContent = "generated · " + a.endpoint;
  name.append(link, " ", tag);
  const value = a.mode === "off" ? "off" : a.mode === "redirect" ? a.to : "";
  const redirects = site.domain_redirects || {};
  row.append(name, ruleControls({
    label: "the address of " + a.endpoint, value, code: a.code, allowOff: true,
    serves: [["", "serves " + a.endpoint]],
    targets: site.custom_domains.filter((d) => !redirects[d] && servesPort(d)),
    save: async (to, code) => {
      const body = to === "" ? { mode: "serve", endpoint: a.endpoint } : to === "off" ? { mode: "off", endpoint: a.endpoint } :
        { mode: "redirect", to, code, endpoint: a.endpoint };
      site = await api("PUT", "/view-address", body);
      render();
      toast(to === "" ? "The address of " + a.endpoint + " serves it" :
        to === "off" ? "The address of " + a.endpoint + " is off" : "The address of " + a.endpoint + " redirects to " + to);
    },
  }));
  if (a.mode !== "serve" && !a.in_effect) {
    row.append(ruleNote(a.mode === "off"
      ? "no custom domain serves " + a.endpoint + " right now, so this address keeps serving it."
      : a.to + " is not serving right now, so this address keeps serving " + a.endpoint + "."));
  }
  return row;
}

function warnNote(text) {
  const n = document.createElement("div");
  n.className = "rulenote";
  n.textContent = text;
  return n;
}

// ---- addresses: redirects and the generated address ----

const redirectCodes = [
  [301, "301 · permanent"],
  [302, "302 · temporary"],
  [307, "307 · temporary, same method"],
  [308, "308 · permanent, same method"],
];

// redirectSource names what redirects to domain d, or "".
function redirectSource(d) {
  const from = Object.entries(site.domain_redirects || {}).filter(([, r]) => r.to === d).map(([f]) => f).sort();
  if (site.mode === "container") {
    for (const a of site.addresses || []) {
      if (a.mode === "redirect" && a.to === d) from.push("the address of " + a.endpoint);
    }
  } else {
    const va = site.view_address || {};
    if (va.mode === "redirect" && va.to === d) from.push("the generated address");
  }
  return from.join(", ");
}

// ruleControls is an address's two dropdowns: what it does -- serves the site,
// is off (the generated address only), or redirects to one of the targets --
// and with which status code. A change is saved at once through save(value,
// code), value being "", "off" or a domain.
function ruleControls(opts) {
  const box = document.createElement("span");
  box.className = "rule";
  const target = document.createElement("select");
  target.setAttribute("aria-label", "What " + opts.label + " does");
  const add = (value, text) => {
    const o = document.createElement("option");
    o.value = value;
    o.textContent = text;
    target.appendChild(o);
  };
  for (const [value, text] of opts.serves || [["", "serves the site"]]) add(value, text);
  if (opts.allowOff) add("off", "off · not served");
  const targets = opts.targets.slice();
  // A stored target that can no longer be chosen stays visible as what it is.
  if (opts.value && opts.value !== "off" && !targets.includes(opts.value)) targets.push(opts.value);
  for (const t of targets) add(t, "→ " + t);
  target.value = opts.value;
  const code = document.createElement("select");
  code.setAttribute("aria-label", "Status code of the redirect from " + opts.label);
  for (const [c, text] of redirectCodes) {
    const o = document.createElement("option");
    o.value = String(c);
    o.textContent = text;
    code.appendChild(o);
  }
  code.value = String(opts.code || 301);
  const sync = () => code.classList.toggle("hidden", target.value === "" || target.value === "off" || target.value.startsWith("port:"));
  sync();
  const save = async () => {
    target.disabled = code.disabled = true;
    try {
      await opts.save(target.value, Number(code.value));
    } catch (err) {
      toast(err.message, true);
      render();
    }
  };
  target.addEventListener("change", () => { sync(); save(); });
  code.addEventListener("change", save);
  box.append(target, code);
  return box;
}

function ruleNote(text) {
  const n = document.createElement("div");
  n.className = "rulenote";
  n.textContent = "Not in effect: " + text;
  return n;
}

// viewAddressRow is the site's generated address, which serves the site, is
// off, or redirects to one of its domains that serves it.
function viewAddressRow() {
  const row = document.createElement("div");
  row.className = "domainrow rulerow";
  const name = document.createElement("span");
  name.className = "d";
  name.textContent = site.view_url.replace(/^https?:\/\//, "").replace(/\/$/, "");
  const tag = document.createElement("span");
  tag.className = "via";
  tag.textContent = "generated address";
  name.append(" ", tag);
  const va = site.view_address || { mode: "serve" };
  const value = va.mode === "off" ? "off" : va.mode === "redirect" ? va.to : "";
  const redirects = site.domain_redirects || {};
  row.append(name, ruleControls({
    label: "the generated address", value, code: va.code, allowOff: true,
    targets: site.custom_domains.filter((d) => !redirects[d]),
    save: async (to, code) => {
      const body = to === "" ? { mode: "serve" } : to === "off" ? { mode: "off" } : { mode: "redirect", to, code };
      site = await api("PUT", "/view-address", body);
      render();
      toast(to === "" ? "The generated address serves the site" :
        to === "off" ? "The generated address is off" : "The generated address redirects to " + to);
    },
  }));
  if (va.mode !== "serve" && !va.in_effect) {
    row.append(ruleNote(va.mode === "off"
      ? "no custom domain serves the site right now, so this address keeps serving it."
      : va.to + " is not serving the site right now, so this address keeps serving it."));
  }
  return row;
}

// checkNowButton asks the server to look the claim's record up again, now.
// The answer says what the check found; the server rate-limits it per claim.
function checkNowButton(domain) {
  const b = document.createElement("button");
  b.className = "btn small";
  b.textContent = "Check now";
  b.addEventListener("click", async () => {
    b.disabled = true;
    try {
      site = await api("POST", "/domains", { domain });
      render();
      if (site.custom_domains.includes(domain)) {
        toast("Verified " + domain);
      } else {
        const p = (site.pending_domains || []).find((x) => x.domain === domain);
        toast("Not verified yet: " + (p && p.check_result ? p.check_result : "the record is not visible"));
      }
    } catch (err) { toast(err.message, true); b.disabled = false; }
  });
  return b;
}

// lastCheck says when a pending claim was last looked up and what that found,
// or nothing before its first check.
function lastCheck(p) {
  if (!p.check_result) return null;
  const d = document.createElement("div");
  d.className = "lastcheck";
  let when = "";
  if (p.checked_at) {
    when = " (" + new Date(p.checked_at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) + ")";
  }
  d.textContent = "Last check" + when + ": " + p.check_result;
  return d;
}

// recheckNote says how often the instance checks pending domains itself.
function recheckNote() {
  const m = site.domain_recheck_minutes;
  return m ? "Checked automatically every " + m + (m === 1 ? " minute." : " minutes.") : "Checked automatically every few minutes.";
}

// ---- containers ----

// What a project's owner is told about its databases. The server sends only
// the words; one this page does not know is not shown.
const DB_NOTES = {
  "persisted-settings": "Variables saved with SET PERSIST are not loaded. Put each setting into the service's command or into a file in /etc/mysql/conf.d.",
  "own-replication": "This project replicates a database by itself. Sitebin leaves its MySQL databases as they are and keeps no live copy of them on the other servers; their files are copied. If your replica stands still with \"Cannot replicate GTID-transaction when @@GLOBAL.GTID_MODE = OFF\", run SET GLOBAL gtid_mode=OFF_PERMISSIVE; on your replica, then START REPLICA; No row is lost.",
  "not-innodb": "A database has tables that are not InnoDB, so it has no live copy on the other servers. Change those tables to InnoDB; the settings for a live copy go with the project's next start.",
  "no-account": "The database did not accept the account for its live copy. If it has a password policy, allow long random passwords, then restart the project.",
  "init-connect": "The database's init_connect statement fails for the account of its live copy. Change the statement so that every account can run it.",
  "events-off": "Some scheduled events stayed switched off when another server took over. Check them and switch on the ones you need with ALTER EVENT ... ENABLE.",
};

let ctPoll;
function renderContainer() {
  const ct = site.container;
  const st = $("ct-status");
  st.textContent = ct.enabled ? ct.status : "stopped";
  st.className = "ctstatus " + (ct.enabled ? ct.status : "stopped");
  $("ct-start").classList.toggle("hidden", ct.enabled && ct.status !== "error");
  $("ct-stop").classList.toggle("hidden", !ct.enabled);
  $("ct-restart").classList.toggle("hidden", !ct.enabled);

  const msg = $("ct-message");
  msg.classList.toggle("hidden", !ct.message);
  msg.classList.toggle("note", ct.status !== "error");
  msg.textContent = ct.message || "";

  const box = $("ct-services");
  box.innerHTML = "";
  for (const word of ct.notes || []) {
    if (!Object.hasOwn(DB_NOTES, word)) continue;
    const note = document.createElement("div");
    note.className = "ctmsg note";
    note.textContent = DB_NOTES[word];
    box.appendChild(note);
  }
  if (!ct.services.length) {
    const empty = document.createElement("div");
    empty.className = "ctsvc";
    empty.style.color = "var(--ink-faint)";
    empty.textContent = ct.status === "error" ? "Nothing is running." :
      "Nothing has started yet. Add sitebin-container-compose.yaml to the site's root.";
    box.appendChild(empty);
  }
  for (const s of ct.services) {
    const row = document.createElement("div");
    row.className = "ctsvc";
    const head = document.createElement("div");
    head.className = "head";
    const name = document.createElement("span"); name.className = "name"; name.textContent = s.name;
    const img = document.createElement("span"); img.className = "img"; img.textContent = s.image;
    const state = document.createElement("span"); state.className = "state " + (s.state || ""); state.textContent = s.state || "—";
    head.append(name, img, state);
    if (s.egress) {
      const f = document.createElement("span"); f.className = "flag"; f.textContent = "egress";
      head.append(f);
    }
    row.append(head);
    if (s.ports && s.ports.length) {
      // Each HTTP port, its generated address, and the domains serving it;
      // the domain card below is where they are changed.
      const maps = document.createElement("div");
      maps.className = "maps";
      for (const port of s.ports) {
        const ep = s.name + ":" + port;
        const line = document.createElement("div");
        line.append("http :" + port);
        const a = (site.addresses || []).find((x) => x.endpoint === ep);
        if (a) {
          const link = document.createElement("a");
          link.href = a.url; link.target = "_blank"; link.rel = "noopener";
          link.textContent = a.url.replace(/\/$/, "");
          line.append(" ← ", link);
        }
        const doms = Object.entries(site.domain_targets || {})
          .filter(([d, t]) => t.endpoint === ep && site.custom_domains.includes(d)).map(([d]) => d).sort();
        if (doms.length) line.append(", " + doms.join(", "));
        maps.append(line);
      }
      row.append(maps);
    }
    if (s.volumes && s.volumes.length) {
      const v = document.createElement("div");
      v.className = "vols";
      v.textContent = "volumes: " + s.volumes.join(", ");
      row.append(v);
    }
    const use = document.createElement("div");
    use.className = "usage hidden";
    use.dataset.svc = s.name;
    row.append(use);
    box.append(row);
  }
  const web = document.createElement("div");
  web.className = "usage proj hidden";
  web.id = "ct-web";
  box.append(web);
  if (statsRunning()) {
    if (wantStats() && !ctStatsTimer && !ctStatsBusy) scheduleStats(Math.max(0, statsEvery - (Date.now() - ctStatsAt)));
  } else {
    // Stopped, starting or failed: nothing it showed is true any more.
    clearTimeout(ctStatsTimer);
    ctStatsTimer = null;
    ctStats = null;
  }
  paintUsage();

  const sel = $("ct-logsvc");
  const current = sel.value;
  sel.innerHTML = "";
  for (const s of ct.services) {
    const o = document.createElement("option");
    o.value = o.textContent = s.name;
    if (s.name === current) o.selected = true;
    sel.append(o);
  }
  $("ct-logrow").classList.toggle("hidden", !ct.services.length);

  clearTimeout(ctPoll);
  if (ct.enabled && ct.status === "starting") {
    ctPoll = setTimeout(async () => {
      try { site = await api("GET", ""); render(); } catch {}
    }, 4000);
  }
}

// ---- container usage: memory, CPU, processes and public traffic, as the
// runtime last measured them, refreshed while the project runs and the tab
// is visible. Public traffic is the visitors' and the internet's, never what
// the project's services exchange with each other.

const statsEvery = 10000;
let ctStats = null, ctStatsAt = 0, ctStatsTimer = null, ctStatsBusy = false;

// statsRunning: the project is running, so its numbers are true.
function statsRunning() {
  const ct = site && site.container;
  return site && site.mode === "container" && ct && ct.enabled && ct.status === "running";
}

// wantStats: and the Live tab, the only one that shows them, is open -- no
// polling behind another tab.
function wantStats() { return tabs.active === "live" && statsRunning(); }

function scheduleStats(delay) {
  clearTimeout(ctStatsTimer);
  ctStatsTimer = setTimeout(loadStats, delay);
}

async function loadStats() {
  ctStatsTimer = null;
  if (!wantStats() || document.hidden) return; // visibilitychange starts it again
  ctStatsBusy = true;
  try {
    const st = await api("GET", "/containers/stats");
    if (wantStats()) { // a Stop while it was on its way: drop it
      ctStats = st;
      ctStatsAt = Date.now();
      paintUsage();
    }
  } catch {} finally { ctStatsBusy = false; }
  if (wantStats()) scheduleStats(statsEvery);
}

document.addEventListener("visibilitychange", () => {
  if (!document.hidden && wantStats() && !ctStatsTimer && !ctStatsBusy) scheduleStats(0);
});

// fmtUsageBytes writes sizes as the server does (store.HumanBytes), so the
// edit page and the admin console show the same figures.
function fmtUsageBytes(n) {
  n = Math.round(n);
  if (n < 1024) return n + " B";
  const units = ["KB", "MB", "GB", "TB"];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
  return n.toFixed(n >= 100 ? 0 : 1) + " " + units[i];
}
function fmtRate(n) { return n == null ? "—" : fmtUsageBytes(n) + "/s"; }
function fmtCPU(c) {
  if (c == null) return "—";
  if (c > 0 && c < 0.01) return "<0.01";
  return String(Math.round(c * 100) / 100);
}
function traffic(inB, outB) {
  const t = document.createElement("span");
  t.title = "Public traffic: the visitors and the internet, not the project's own services";
  t.textContent = "↓ " + fmtRate(inB) + " ↑ " + fmtRate(outB);
  return t;
}

function paintUsage() {
  const box = $("ct-services");
  if (!box) return;
  const by = {};
  for (const s of (ctStats && ctStats.services) || []) by[s.name] = s;
  for (const el of box.querySelectorAll(".usage[data-svc]")) {
    const u = by[el.dataset.svc];
    el.classList.toggle("hidden", !u);
    el.textContent = "";
    if (!u) continue;
    const mem = document.createElement("span");
    mem.textContent = "RAM " + fmtUsageBytes(u.memory_bytes) + (u.memory_limit_bytes ? " / " + fmtUsageBytes(u.memory_limit_bytes) : "");
    if (u.memory_limit_bytes && u.memory_bytes / u.memory_limit_bytes >= 0.9) mem.className = "hot";
    const cpu = document.createElement("span");
    cpu.textContent = "CPU " + fmtCPU(u.cpu) + (u.cpu_limit ? " / " + fmtCPU(u.cpu_limit) : "");
    if (u.cpu != null && u.cpu_limit && u.cpu / u.cpu_limit >= 0.9) cpu.className = "hot";
    const pids = document.createElement("span");
    pids.textContent = u.pids + (u.pids_limit ? " / " + u.pids_limit : "") + " processes";
    el.append(mem, " · ", cpu, " · ", pids, " · ", traffic(u.in_bps, u.out_bps));
  }
  const web = $("ct-web");
  if (web) {
    const w = ctStats && ctStats.web;
    web.classList.toggle("hidden", !w);
    web.textContent = "";
    if (w) web.append("Web traffic of the project (several services serve HTTP): ", traffic(w.in_bps, w.out_bps));
  }
}

async function containerAction(action, okMsg) {
  try {
    site = await api("POST", "/containers/" + action);
    render();
    toast(okMsg);
  } catch (err) { toast(err.message, true); }
}
$("ct-start").addEventListener("click", () => containerAction("start", "Starting…"));
$("ct-restart").addEventListener("click", () => containerAction("restart", "Restarting…"));
$("ct-stop").addEventListener("click", () => containerAction("stop", "Stopped"));
$("ct-logs").addEventListener("click", async () => {
  const svc = $("ct-logsvc").value;
  if (!svc) return;
  try {
    const res = await fetch("/api/sites/" + editID + "/containers/" + encodeURIComponent(svc) + "/logs?tail=200", {
      headers: authHeaders(),
    });
    const text = await res.text();
    if (!res.ok) {
      let m = text;
      try { m = JSON.parse(text).error; } catch {}
      throw new Error(m || "could not read the log");
    }
    const pre = $("ct-log");
    pre.textContent = text || "(no output yet)";
    pre.classList.remove("hidden");
    pre.scrollTop = pre.scrollHeight;
  } catch (err) { toast(err.message, true); }
});

function encodePath(p) {
  return p.split("/").map(encodeURIComponent).join("/");
}
function rawURL(p) {
  const base = site.view_url.replace(/\/$/, "");
  return base + (site.mode === "viewer" ? "/_raw/" : "/") + encodePath(p);
}

// ---- folder browser ----
//
// The Files card shows one folder at a time, from GET /dir: sub-folders
// first, then files, at most DIR_SHOW of them until "Show more". The folder
// is kept in the URL fragment, so the browser's back button and a reload
// work too.

const DIR_SHOW = 15;
let cwd = "";             // the folder shown, "" for the top
let dirEntries = [];      // its entries
let dirTruncated = false; // the server cut a huge folder
let dirLoaded = false;
let dirShowAll = false;
let dirSeq = 0;           // the latest listing asked for; older answers are dropped
let dirWanted = "";       // the folder that latest listing asked for
let dirFocus = null;      // what to focus after the next render: "crumb" or "more"

function joinPath(dir, name) { return dir ? dir + "/" + name : name; }
function parentOf(dir) { return dir.includes("/") ? dir.slice(0, dir.lastIndexOf("/")) : ""; }
function dirHash(dir) { return dir ? "#dir=" + encodePath(dir) : ""; }

function dirFromHash() {
  const m = /^#dir=(.*)$/.exec(location.hash);
  if (!m) return "";
  try { return decodeURIComponent(m[1]); } catch { return ""; }
}

// syncHash makes the URL name the folder actually shown.
function syncHash() {
  if (tabs.active !== "live") return; // another tab owns the URL
  const hash = dirHash(cwd);
  if (location.hash !== hash) history.replaceState(null, "", location.pathname + location.search + hash);
}

async function loadDir(dir) {
  const seq = ++dirSeq;
  dirWanted = dir;
  let d;
  try {
    d = await api("GET", "/dir?path=" + encodeURIComponent(dir));
  } catch (err) {
    if (seq !== dirSeq) return;
    // The folder is gone (deleted, replaced): show the nearest one that is left.
    if (err.status === 404 && dir) return loadDir(parentOf(dir));
    toast(err.message, true);
    dirFocus = null; // nothing new was shown; a later render must not move focus
    // Nothing shown yet (a reload of a folder that cannot be opened): show
    // the top. Otherwise stay where we are, and say so in the URL.
    if (!dirLoaded && dir) return loadDir("");
    syncHash();
    return;
  }
  if (seq !== dirSeq) return; // a later click asked for another folder
  if (d.path !== cwd) dirShowAll = false;
  cwd = d.path;
  dirEntries = d.entries || [];
  dirTruncated = !!d.truncated;
  dirLoaded = true;
  syncHash();
  renderFiles();
}

function openDir(dir) {
  const hash = dirHash(dir);
  if (location.hash !== hash) history.pushState(null, "", location.pathname + location.search + hash);
  dirShowAll = false;
  dirFocus = "crumb";
  loadDir(dir);
}

// The drop hint names the folder plain files go into; a replace-all acts on
// the whole site.
function renderDropHint() {
  $("drop-into").textContent = cwd && !$("replace-all").checked ? " into " + cwd + "/" : "";
}

// refreshDir reloads the folder last asked for — not only the one shown, so
// a mutation finishing while a folder click is still loading does not undo
// the click.
function refreshDir() { return loadDir(dirWanted); }

window.addEventListener("popstate", () => {
  if (!site) return;
  tabs.fromHash();
  if (tabs.active === "live") loadDir(dirFromHash());
});

function renderFiles() {
  const total = site.usage.files;
  $("file-count").textContent = total + " file" + (total === 1 ? "" : "s");
  renderDropHint();

  // Back + breadcrumbs: files / app / node_modules
  const crumbs = $("crumbs");
  crumbs.innerHTML = "";
  const back = document.createElement("button");
  back.type = "button";
  back.className = "btn small";
  back.textContent = "\u2190 Back";
  back.disabled = !cwd;
  back.addEventListener("click", () => openDir(parentOf(cwd)));
  const trail = document.createElement("span");
  trail.className = "trail";
  const parts = cwd ? cwd.split("/") : [];
  const crumb = (label, dir, here) => {
    const el = document.createElement(here ? "span" : "button");
    el.textContent = label;
    if (here) {
      el.className = "here";
      el.setAttribute("aria-current", "location");
      el.tabIndex = -1; // focusable after navigating, so focus is not lost
    } else {
      el.type = "button";
      el.addEventListener("click", () => openDir(dir));
    }
    return el;
  };
  trail.appendChild(crumb("files", "", parts.length === 0));
  parts.forEach((part, i) => {
    const sep = document.createElement("span");
    sep.className = "sep";
    sep.textContent = "/";
    trail.append(sep, crumb(part, parts.slice(0, i + 1).join("/"), i === parts.length - 1));
  });
  crumbs.append(back, trail);

  const rows = $("filerows");
  rows.innerHTML = "";
  const note = (text) => {
    const tr = document.createElement("tr");
    const td = document.createElement("td");
    td.colSpan = 3;
    td.className = "fnote";
    td.textContent = text;
    tr.appendChild(td);
    rows.appendChild(tr);
    return td;
  };
  if (!dirLoaded) { note("Loading\u2026"); return; }
  if (!dirEntries.length) note(cwd ? "This folder is empty." : "No files yet \u2014 drop some below.");
  const shown = dirShowAll ? dirEntries : dirEntries.slice(0, DIR_SHOW);
  const shownRows = shown.map((en) => (en.dir ? dirRow(en) : fileRow(en)));
  for (const tr of shownRows) rows.appendChild(tr);
  if (!dirShowAll && dirEntries.length > DIR_SHOW) {
    const td = note("");
    td.className = "fmore";
    const more = document.createElement("button");
    more.type = "button";
    more.className = "linkbtn";
    more.textContent = "Show " + (dirEntries.length - DIR_SHOW) + " more";
    more.addEventListener("click", () => { dirShowAll = true; dirFocus = "more"; renderFiles(); });
    td.appendChild(more);
  }
  if (dirTruncated) note("Only the first " + dirEntries.length + " entries of this folder are listed.");

  // Keep keyboard focus where the user is: on the folder just opened, or on
  // the first row "Show more" revealed.
  const focus = dirFocus;
  dirFocus = null;
  if (focus === "crumb") crumbs.querySelector(".here").focus();
  if (focus === "more") {
    const first = shownRows[DIR_SHOW] && shownRows[DIR_SHOW].querySelector("a, button");
    if (first) first.focus();
  }
}

function dirRow(en) {
  const tr = document.createElement("tr");
  tr.className = "dirrow";
  const full = joinPath(cwd, en.name);
  const p = document.createElement("td");
  p.className = "fpath";
  const s = document.createElement("td");
  s.className = "fsize";
  const act = document.createElement("td");
  act.className = "fact";
  tr.append(p, s, act);
  if (en.closed) {
    // Its app took its permissions away. Nobody can look inside, so it can
    // only be deleted as a whole.
    p.textContent = en.name + "/";
    s.textContent = "cannot be read";
    act.appendChild(deleteButton(full, "Delete the folder " + full + "?\n\n" +
      "It cannot be read, so Sitebin cannot show what is in it. Everything in it is deleted."));
    return tr;
  }
  const open = document.createElement("button");
  open.type = "button";
  open.className = "dirlink";
  const icon = document.createElement("span");
  icon.className = "icon";
  icon.setAttribute("aria-hidden", "true");
  icon.textContent = "\u25B8";
  open.append(icon, en.name + "/");
  open.addEventListener("click", () => openDir(full));
  p.appendChild(open);
  s.textContent = "folder";
  return tr;
}

// deleteButton deletes the file or the closed folder at full, after asking
// when there is a question.
function deleteButton(full, question) {
  const del = document.createElement("button");
  del.className = "btn small danger";
  del.textContent = "Delete";
  del.addEventListener("click", async () => {
    if (question && !window.confirm(question)) return;
    try {
      site = await api("DELETE", "/files/" + encodePath(full));
      render();
      refreshDir();
      toast("Deleted " + full);
    } catch (err) { toast(err.message, true); }
  });
  return del;
}

function fileRow(en) {
  const full = joinPath(cwd, en.name);
  const tr = document.createElement("tr");
  const p = document.createElement("td");
  p.className = "fpath";
  if (site.mode === "container") {
    // A container site serves its app, not its files: there is no URL.
    p.textContent = en.name;
  } else {
    const link = document.createElement("a");
    link.href = rawURL(full);
    link.target = "_blank";
    link.rel = "noopener";
    link.textContent = en.name;
    p.appendChild(link);
  }
  const s = document.createElement("td");
  s.className = "fsize";
  s.textContent = fmtBytes(en.size || 0);
  const act = document.createElement("td");
  act.className = "fact";
  if (isEditable(full)) {
    const ed = document.createElement("button");
    ed.className = "btn small";
    ed.textContent = "Edit";
    ed.addEventListener("click", () => openEditor(full));
    act.appendChild(ed);
  }
  const del = deleteButton(full);
  del.style.marginLeft = "6px";
  act.appendChild(del);
  tr.append(p, s, act);
  return tr;
}

// ---- settings actions ----

async function put(body, okMsg) {
  try {
    site = await api("PUT", "", body);
    refreshDir();
    render();
    if (okMsg) toast(okMsg);
    return true;
  } catch (err) {
    toast(err.message, true);
    render(); // restore actual state
    return false;
  }
}

function saveName() {
  const v = $("e-name").value.trim();
  if (v === (site.name || "")) return;
  put({ name: v }, v ? "Named " + v : "Name removed");
}
$("save-name").addEventListener("click", saveName);
$("e-name").addEventListener("keydown", (e) => {
  if (e.key === "Enter") { e.preventDefault(); saveName(); }
});
$("clear-name").addEventListener("click", () => {
  $("e-name").value = "";
  put({ name: "" }, "Name removed");
});

// ---- tags ----
// tagDraft is the list being edited; null when it equals the saved one.
let tagDraft = null;

function sameTags(a, b) {
  return a.length === b.length && a.every((t, i) => t === b[i]);
}

// The server merges case duplicates and sorts, so "unsaved" ignores both.
function tagKey(list) {
  return list.map((t) => t.toLowerCase()).sort().join("\n");
}

function renderTags() {
  const saved = site.tags || [];
  if (tagDraft && sameTags(tagDraft, saved)) tagDraft = null;
  const list = tagDraft || saved;
  const box = $("e-tags");
  box.replaceChildren();
  list.forEach((t, i) => {
    const chip = document.createElement("span");
    chip.className = "chip";
    const label = document.createElement("span");
    label.className = "name";
    label.textContent = t;
    const x = document.createElement("button");
    x.type = "button";
    x.className = "x";
    x.textContent = "×";
    x.setAttribute("aria-label", "Remove tag");
    x.addEventListener("click", () => {
      tagDraft = list.filter((_, j) => j !== i);
      renderTags();
    });
    chip.append(label, x);
    box.appendChild(chip);
  });
  box.classList.toggle("hidden", list.length === 0);
  $("save-tags").disabled = tagDraft === null;
  $("tags-unsaved").classList.toggle("hidden",
    tagDraft === null || tagKey(tagDraft) === tagKey(saved));
}

function addTagsFrom(text) {
  const list = (tagDraft || site.tags || []).slice();
  for (const part of text.split(",")) {
    const t = part.trim().replace(/\s+/g, " ");
    if (!t) continue;
    if (list.some((x) => x.toLowerCase() === t.toLowerCase())) continue;
    list.push(t);
  }
  tagDraft = list;
  renderTags();
}

function commitTagInput() {
  const v = $("e-tag").value;
  $("e-tag").value = "";
  addTagsFrom(v);
}

async function saveTags() {
  if ($("e-tag").value.trim()) commitTagInput();
  if (tagDraft === null) return;
  if (await put({ tags: tagDraft }, "Tags saved")) {
    tagDraft = null; // show exactly what the server stored
    renderTags();
  }
}
$("add-tag").addEventListener("click", commitTagInput);
$("save-tags").addEventListener("click", saveTags);
$("e-tag").addEventListener("keydown", (e) => {
  if (e.key === "Enter") { e.preventDefault(); commitTagInput(); }
});
$("e-tag").addEventListener("input", () => {
  const v = $("e-tag").value;
  const i = v.lastIndexOf(",");
  if (i < 0) return;
  $("e-tag").value = v.slice(i + 1);
  addTagsFrom(v.slice(0, i));
});

// The site folders a container project mounts: what the app wrote there —
// a database, keys — is served at the site's addresses again once the site
// leaves Container mode. (The compose file itself never is.) Read from the
// compose file's volumes: entries, so a stopped project names them too.
function foldersFromCompose(text) {
  const out = new Set();
  const add = (v) => {
    const f = v.trim().replace(/^["']|["']$/g, "").split(":")[0];
    if (/^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(f)) out.add(f);
  };
  const lines = text.split(/\r?\n/);
  for (let i = 0; i < lines.length; i++) {
    const m = /^(\s*)volumes:\s*(.*?)\s*(#.*)?$/.exec(lines[i]);
    if (!m) continue;
    if (m[2].startsWith("[")) { m[2].replace(/^\[|\]$/g, "").split(",").forEach(add); continue; }
    for (let j = i + 1; j < lines.length; j++) {
      if (!lines[j].trim() || lines[j].trim().startsWith("#")) continue;
      const item = /^(\s*)-\s*(.+?)\s*(#.*)?$/.exec(lines[j]);
      if (!item || item[1].length <= m[1].length) break;
      add(item[2]);
    }
  }
  return [...out];
}
async function leaveContainerNote() {
  let f = [];
  try {
    const res = await fetch("/api/sites/" + editID + "/content/" + encodePath(site.container.compose_file || "sitebin-container-compose.yaml"), { headers: authHeaders() });
    if (res.ok) f = foldersFromCompose(await res.text());
  } catch {}
  return "The project stops, and the site's files are served at its addresses again" +
    (f.length ? ", the folders the app used included: " + f.join(", ") : ", every folder included") +
    ". Move anything secret or private out first. The compose file itself is never served.";
}

document.querySelectorAll("input[name=emode]").forEach((r) =>
  r.addEventListener("change", async () => {
    if (site.mode === "container" && r.value !== "container" &&
        !window.confirm("Leave Container mode?\n\n" + await leaveContainerNote())) {
      render(); // put the radio back
      return;
    }
    put({ mode: r.value }, "Mode switched to " + r.value);
  }));

$("entry-file").addEventListener("change", (e) =>
  put({ entry_file: e.target.value }, e.target.value
    ? "Viewer now opens " + e.target.value
    : "Viewer now opens on the file list"));

$("set-viewpw").addEventListener("click", () => {
  const v = $("e-viewpw").value;
  if (!v) { toast("Type a password first", true); return; }
  $("e-viewpw").value = "";
  put({ view_password: v }, "View password set");
});
$("clear-viewpw").addEventListener("click", () => put({ view_password: "" }, "Protection removed"));

$("e-webdav").addEventListener("change", (e) =>
  put({ webdav_enabled: e.target.checked }, e.target.checked ? "WebDAV enabled" : "WebDAV disabled"));

$("e-ftp").addEventListener("change", (e) =>
  put({ ftp_enabled: e.target.checked }, e.target.checked ? "FTP enabled" : "FTP disabled"));

$("e-spa").addEventListener("change", (e) =>
  put({ spa_fallback: e.target.checked }, e.target.checked ? "SPA fallback on" : "SPA fallback off"));

function saveNotFound() {
  const v = $("e-notfound").value.trim();
  if (v === (site.not_found_page || "")) return;
  put({ not_found_page: v }, v ? "Not-found page: " + v : "Not-found page: automatic");
}
$("save-notfound").addEventListener("click", saveNotFound);
$("e-notfound").addEventListener("keydown", (e) => {
  if (e.key === "Enter") { e.preventDefault(); saveNotFound(); }
});
$("clear-notfound").addEventListener("click", () => {
  $("e-notfound").value = "";
  put({ not_found_page: "" }, "Not-found page: automatic");
});
$("startpage-viewer").addEventListener("click", () => put({ mode: "viewer" }, "Switched to File viewer"));
$("closed-open").addEventListener("click", () => put({ closed: false }, "Visitors see the site again"));

$("e-cache").addEventListener("change", (e) =>
  put({ cache: e.target.value }, "Browser caching: " + e.target.selectedOptions[0].textContent.split(" — ")[0]));

// Cache rules are edited as text, one per line: the pattern, then the policy
// (its last word, so a pattern may hold a space).
function cacheRulesText(rules) {
  return (rules || []).map((r) => r.pattern + " " + r.cache).join("\n");
}

function parseCacheRules(text) {
  const rules = [];
  text.split("\n").forEach((line, i) => {
    line = line.trim();
    if (!line || line.startsWith("#")) return;
    const cut = line.search(/\s+\S+$/);
    if (cut < 0) throw new Error("Line " + (i + 1) + ": write the pattern, then the policy (stable/*.exe immutable)");
    rules.push({ pattern: line.slice(0, cut).trim(), cache: line.slice(cut).trim() });
  });
  return rules;
}

$("save-cacherules").addEventListener("click", () => {
  let rules;
  try { rules = parseCacheRules($("e-cacherules").value); } catch (err) { toast(err.message, true); return; }
  $("e-cacherules").blur();
  put({ cache_rules: rules }, rules.length ? "Cache rules saved (" + rules.length + ")" : "Cache rules removed");
});

$("save-expiry").addEventListener("click", () => {
  const v = $("e-expires").value;
  if (!v) { toast("Pick a date first", true); return; }
  put({ expires_at: new Date(v).toISOString() }, "Expiry saved");
});
$("clear-expiry").addEventListener("click", () => put({ expires_at: null }, "Expiry cleared"));

// ---- uploads ----

async function uploadFiles(files, isZip) {
  const fd = new FormData();
  const replaceAll = $("replace-all").checked;
  // Plain files land in the folder being shown; a zip and a replace-all act on
  // the whole site.
  const into = isZip || replaceAll ? "" : cwd;
  if (isZip) fd.append("zip", files[0], files[0].name);
  else for (const f of files) fd.append("files", f.file || f, joinPath(into, f.path || f.name));
  const replace = replaceAll ? "?replace=true" : "";
  // Only now: the picker's list of files is empty once its handler is done.
  const question = replaceAll ? await versionBReplaceQuestion() : "";
  if (question && !(await ask("Replace all files?", question, "Replace files"))) return;
  try {
    site = await api("POST", "/files" + replace, fd, true);
    $("replace-all").checked = false;
    render();
    refreshDir();
    toast("Files uploaded");
  } catch (err) { toast(err.message, true); }
}

// ---- in-browser editor ----

const EDITABLE = /\.(html?|css|js|mjs|json|md|markdown|txt|svg|xml|csv|tsv|yaml|yml|toml|ini|log|c|cc|cpp|h|go|py|rb|rs|ts|tsx|jsx|sh|conf)$/i;
function isEditable(path) { return EDITABLE.test(path); }

let editingPath = null;
async function openEditor(path) {
  try {
    const res = await fetch("/api/sites/" + editID + "/content/" + encodePath(path), {
      headers: authHeaders(),
    });
    if (!res.ok) {
      const d = await res.json().catch(() => ({}));
      throw new Error(d.error || "could not open file (" + res.status + ")");
    }
    $("editor-text").value = await res.text();
    $("editor-name").textContent = path;
    editingPath = path;
    $("editor-overlay").classList.remove("hidden");
    $("editor-text").focus();
  } catch (err) { toast(err.message, true); }
}

function closeEditor() {
  $("editor-overlay").classList.add("hidden");
  editingPath = null;
}

$("editor-cancel").addEventListener("click", closeEditor);
$("editor-overlay").addEventListener("click", (e) => { if (e.target.id === "editor-overlay") closeEditor(); });
document.addEventListener("keydown", (e) => { if (e.key === "Escape" && !$("editor-overlay").classList.contains("hidden")) closeEditor(); });

$("editor-save").addEventListener("click", async () => {
  if (!editingPath) return;
  const name = editingPath;
  const fd = new FormData();
  fd.append("files", new Blob([$("editor-text").value]), name);
  try {
    site = await api("POST", "/files", fd, true);
    closeEditor();
    render();
    refreshDir();
    toast("Saved " + name);
  } catch (err) { toast(err.message, true); }
});

$("download-zip").addEventListener("click", async (e) => {
  const btn = e.currentTarget;
  if (btn.disabled) return;
  btn.disabled = true;
  try {
    await startDownload("/download");
    toast("Download started — your browser saves the ZIP as it is packed.");
  } catch (err) {
    toast(err.message, true);
  } finally {
    setTimeout(() => { btn.disabled = false; }, 2000);
  }
});

$("replace-all").addEventListener("change", renderDropHint);
$("e-pick-files").addEventListener("click", () => $("e-input-files").click());
$("e-pick-folder").addEventListener("click", () => $("e-input-folder").click());
$("e-pick-zip").addEventListener("click", () => $("e-input-zip").click());
$("e-input-files").addEventListener("change", (e) => {
  const fs = Array.from(e.target.files).map((f) => ({ file: f, path: f.webkitRelativePath || f.name }));
  if (fs.length) uploadFiles(fs);
  e.target.value = "";
});
$("e-input-folder").addEventListener("change", (e) => {
  const fs = Array.from(e.target.files).map((f) => ({ file: f, path: f.webkitRelativePath || f.name }));
  if (fs.length) uploadFiles(fs);
  e.target.value = "";
});
$("e-input-zip").addEventListener("change", (e) => {
  if (e.target.files.length) uploadFiles(e.target.files, true);
  e.target.value = "";
});

const mini = $("dropmini");
["dragenter", "dragover"].forEach((ev) =>
  mini.addEventListener(ev, (e) => { e.preventDefault(); mini.classList.add("dragover"); }));
["dragleave", "drop"].forEach((ev) =>
  mini.addEventListener(ev, (e) => { e.preventDefault(); mini.classList.remove("dragover"); }));
mini.addEventListener("drop", (e) => {
  const files = Array.from(e.dataTransfer.files);
  if (!files.length) return;
  if (files.length === 1 && /\.zip$/i.test(files[0].name)) uploadFiles(files, true);
  else uploadFiles(files.map((f) => ({ file: f, path: f.name })));
});

// ---- domains ----

$("e-add-domain").addEventListener("click", async () => {
  // The host is case-insensitive; a path is not, and is taken as typed (the
  // server refuses one it would have to change). A trailing slash is dropped.
  const d = $("e-domain").value.trim().replace(/^[^/]+/, (h) => h.toLowerCase()).replace(/\/+$/, "");
  if (!d) return;
  const body = { domain: d };
  const target = $("e-domain-target");
  if (!target.classList.contains("hidden") && target.value) body.target = target.value;
  try {
    site = await api("POST", "/domains", body);
    $("e-domain").value = "";
    render();
    if (site.custom_domains.includes(d)) toast("Verified and attached " + d);
    else toast("Claimed " + d + ": create the DNS record shown to verify it");
  } catch (err) { toast(err.message, true); }
});
$("e-domain").addEventListener("keydown", (e) => {
  if (e.key === "Enter") { e.preventDefault(); $("e-add-domain").click(); }
});

// ---- forms ----

let formsData = null;
let editingKey = null;

const FORM_STATUS = {
  pending: ["Awaiting confirmation", "The recipient has an email with a link to confirm. Until then, submissions are refused."],
  active: ["Active", ""],
  stopped: ["Stopped by recipient", "The recipient stopped these emails. Resend the confirmation to ask again."],
  paused: ["Paused — plan limit", "This site's plan allows fewer forms. It resumes when the plan allows it again."],
};

// CONFIRMED_VIA says why an active form needed no confirmation mail: its
// owner's account already held the address (confirmed_via in the listing).
const CONFIRMED_VIA = {
  sign_in: "Confirmed through your account: this is your sign-in address.",
  account: "Confirmed through your account: this address already confirmed another of your forms.",
};

// knownNote is the toast's tail for a form that went live without a mail.
function knownNote(f) {
  return f.confirmed_via === "sign_in"
    ? "active at once, it is your sign-in address"
    : "active at once, " + f.recipient + " already confirmed another of your forms";
}

// ---- a form's webhook ----

const HOOK_STATUS = {
  pending: ["Waiting for the code", "The webhook received a request with a verification code. Enter the code here; until then no submission is posted."],
  active: ["Active", ""],
  stopped: ["Stopped", ""],
  disabled: ["Switched off", "Webhooks are switched off on this instance, so submissions go out by email only."],
};
const HOOK_STOPPED = "The endpoint answered that it is gone (HTTP 410). Send a new code to start it again.";

// Secrets this page was shown, by form key: the server shows each one once.
const hookSecrets = {};

// keepHookSecrets takes the secrets out of an answer that made one.
function keepHookSecrets(data) {
  for (const f of (data && data.forms) || []) if (f.webhook && f.webhook.secret) hookSecrets[f.key] = f.webhook.secret;
}

function deliveryNote(d) {
  if (!d) return "";
  if (d.failed_in_a_row > 0) {
    return (d.failed_in_a_row === 1 ? "The last message was" : "The last " + d.failed_in_a_row + " messages were") +
      " not accepted (" + d.last_error + ") and went out by email only.";
  }
  return d.last_success_at ? "Last delivered " + new Date(d.last_success_at).toLocaleString() + "." : "";
}

// hookCall does one webhook action and shows the forms as they are then.
async function hookCall(f, action, body) {
  let data;
  try {
    data = await api("POST", "/forms/" + f.key + "/webhook/" + action, body);
  } catch (err) {
    if (action === "code") await loadForms(); // an endpoint that is gone stopped it
    throw err;
  }
  keepHookSecrets(data);
  formsData = data;
  renderForms();
}

function hookBlock(f) {
  const h = f.webhook;
  const box = document.createElement("div");
  box.className = "hookrow";
  const [label, statusHint] = HOOK_STATUS[h.status] || [h.status, ""];
  const head = document.createElement("div");
  head.className = "formhead";
  const what = document.createElement("span");
  what.className = "sub";
  what.textContent = "Webhook";
  const tag = document.createElement("span");
  tag.className = "fstatus " + h.status;
  tag.textContent = label;
  const url = document.createElement("span");
  url.className = "fto";
  url.textContent = "→ " + h.url;
  head.append(what, tag, url);
  box.append(head);

  const notes = [h.status === "stopped" ? HOOK_STOPPED : statusHint];
  if (h.status === "active") notes.push(deliveryNote(h.delivery));
  if (h.old_secret_until) notes.push("The old secret stays valid until " + new Date(h.old_secret_until).toLocaleString() + ".");
  for (const text of notes) {
    if (!text) continue;
    const p = document.createElement("div");
    p.className = "sub";
    p.textContent = text;
    box.append(p);
  }

  const secret = hookSecrets[f.key];
  if (secret) {
    const s = document.createElement("div");
    s.className = "hooksecret";
    const p = document.createElement("div");
    p.className = "sub";
    p.textContent = "The webhook's secret. Copy it now: it is not shown again. The receiver checks each request's signature with it.";
    const line = document.createElement("div");
    line.className = "row";
    const code = document.createElement("code");
    code.textContent = secret;
    line.append(code, smallButton("Copy secret", async () => {
      try {
        await navigator.clipboard.writeText(secret);
        toast("Secret copied");
      } catch { toast("Select the secret and copy it", true); }
    }), smallButton("Done", () => { delete hookSecrets[f.key]; renderForms(); }));
    s.append(p, line);
    box.append(s);
  }

  const act = (run, done) => async () => {
    try {
      await run();
      if (done) toast(done);
    } catch (err) { toast(err.message, true); }
  };
  const row = document.createElement("div");
  row.className = "row";
  if (h.status === "pending") {
    const code = document.createElement("input");
    code.type = "text";
    code.placeholder = "Code, e.g. ABCD-EFGH";
    code.setAttribute("aria-label", "Verification code");
    code.autocomplete = "off";
    code.maxLength = 20;
    code.style.maxWidth = "190px";
    const verify = smallButton("Verify", act(() => hookCall(f, "verify", { code: code.value }), "Webhook active"));
    code.addEventListener("keydown", (e) => { if (e.key === "Enter") { e.preventDefault(); verify.click(); } });
    row.append(code, verify, smallButton("Send code again", act(() => hookCall(f, "code"), "Code sent to the webhook")));
  } else if (h.status === "stopped") {
    row.append(smallButton("Send new code", act(() => hookCall(f, "code"), "Code sent to the webhook")));
  } else if (h.status === "active") {
    row.append(
      smallButton("Send test", async () => {
        try {
          const r = await api("POST", "/forms/" + f.key + "/webhook/test");
          await loadForms();
          toast(r.delivered ? "Test delivered (HTTP " + r.http_status + ")" : "Test not delivered: " + r.error, !r.delivered);
        } catch (err) { toast(err.message, true); }
      }),
      armedButton("New secret", "Click again for a new secret", act(() => hookCall(f, "secret"), "New secret: copy it now")),
    );
  }
  row.append(armedButton("Remove webhook", "Click again to remove", act(async () => {
    formsData = await api("PUT", "/forms/" + f.key, { webhook_url: "" });
    delete hookSecrets[f.key];
    renderForms();
  }, "Webhook removed")));
  box.append(row);
  return box;
}

async function loadForms() {
  try {
    formsData = await api("GET", "/forms");
  } catch {
    formsData = null;
  }
  renderForms();
}

function smallButton(label, onClick) {
  const b = document.createElement("button");
  b.className = "btn small";
  b.textContent = label;
  b.addEventListener("click", onClick);
  return b;
}

// armedButton asks for a second click within four seconds before it acts.
function armedButton(label, armedLabel, onConfirm) {
  const b = smallButton(label, async () => {
    if (!b.dataset.armed) {
      b.dataset.armed = "1";
      b.textContent = armedLabel;
      b.classList.add("danger");
      setTimeout(() => {
        delete b.dataset.armed;
        b.textContent = label;
        b.classList.remove("danger");
      }, 4000);
      return;
    }
    await onConfirm();
  });
  return b;
}

function showSnippet(row, snippet) {
  let pre = row.querySelector("pre.snippet");
  if (!pre) {
    pre = document.createElement("pre");
    pre.className = "snippet";
    row.append(pre);
  }
  pre.textContent = snippet;
}

function renderForms() {
  const card = $("card-forms");
  if (!formsData || !formsData.enabled) {
    card.classList.add("hidden");
    return;
  }
  card.classList.remove("hidden");
  $("forms-count").textContent = formsData.used + " of " + formsData.limit;
  $("forms-none").classList.toggle("hidden", formsData.limit > 0 || formsData.forms.length > 0);
  $("form-edit").classList.toggle("hidden", !editingKey && formsData.forms.length >= formsData.limit);
  $("f-files-wrap").classList.toggle("hidden", formsData.max_files === 0);
  $("f-webhook-wrap").classList.toggle("hidden", !formsData.webhooks);

  const rows = $("formrows");
  rows.innerHTML = "";
  for (const f of formsData.forms) {
    const [label, statusHint] = FORM_STATUS[f.status] || [f.status, ""];
    const hint = (f.status === "active" && CONFIRMED_VIA[f.confirmed_via]) || statusHint;
    const row = document.createElement("div");
    row.className = "formrow";
    const head = document.createElement("div");
    head.className = "formhead";
    const name = document.createElement("span");
    name.className = "fname";
    name.textContent = f.name;
    const tag = document.createElement("span");
    tag.className = "fstatus " + f.status;
    tag.textContent = label;
    const to = document.createElement("span");
    to.className = "fto";
    to.textContent = "→ " + f.recipient;
    head.append(name, tag, to);
    row.append(head);
    if (hint) {
      const p = document.createElement("div");
      p.className = "sub";
      p.textContent = hint;
      row.append(p);
    }
    const actions = document.createElement("div");
    actions.className = "row";
    actions.append(
      smallButton("Copy snippet", async () => {
        try {
          await navigator.clipboard.writeText(f.snippet);
          toast("Snippet copied — paste it into a page");
        } catch {
          showSnippet(row, f.snippet);
        }
      }),
      smallButton("Edit", () => startFormEdit(f)),
    );
    if (f.status === "pending" || f.status === "stopped") {
      actions.append(smallButton("Resend confirmation", async () => {
        try {
          formsData = await api("POST", "/forms/" + f.key + "/confirmation");
          renderForms();
          const now = formsData.forms.find((x) => x.key === f.key);
          toast(now && now.status === "active" ? "Confirmed — " + knownNote(now) : "Confirmation sent to " + f.recipient);
        } catch (err) { toast(err.message, true); }
      }));
    }
    actions.append(armedButton("Delete", "Click again to delete", async () => {
      try {
        await api("DELETE", "/forms/" + f.key);
        if (editingKey === f.key) resetFormEditor();
        await loadForms();
        toast("Deleted " + f.name);
      } catch (err) { toast(err.message, true); }
    }));
    row.append(actions);
    if (f.webhook) row.append(hookBlock(f));
    rows.appendChild(row);
  }
}

function startFormEdit(f) {
  editingKey = f.key;
  $("f-name").value = f.name;
  $("f-recipient").value = f.recipient;
  $("f-captcha").checked = f.captcha;
  $("f-files").checked = f.files;
  $("f-redirect").value = f.redirect || "";
  $("f-webhook").value = f.webhook ? f.webhook.url : "";
  $("f-save").textContent = "Save form";
  $("f-cancel").classList.remove("hidden");
  renderForms();
  $("f-name").focus();
}

function resetFormEditor() {
  editingKey = null;
  for (const id of ["f-name", "f-recipient", "f-redirect", "f-webhook"]) $(id).value = "";
  $("f-captcha").checked = false;
  $("f-files").checked = false;
  $("f-save").textContent = "Add form";
  $("f-cancel").classList.add("hidden");
}

$("f-save").addEventListener("click", async () => {
  const body = {
    name: $("f-name").value.trim(),
    recipient: $("f-recipient").value.trim(),
    captcha: $("f-captcha").checked,
    // With attachments off instance-wide the box is hidden, and a stale tick
    // in it would make every save a 400.
    files: formsData.max_files === 0 ? false : $("f-files").checked,
    redirect: $("f-redirect").value.trim(),
  };
  const wasEditing = editingKey;
  const before = new Set(formsData.forms.map((x) => x.key));
  const prev = formsData.forms.find((x) => x.key === wasEditing);
  // Named only when it changes: with webhooks switched off, naming the one a
  // form has would refuse every other change.
  const hook = $("f-webhook").value.trim();
  const hookChanged = formsData.webhooks && hook !== (prev && prev.webhook ? prev.webhook.url : "");
  if (hookChanged) body.webhook_url = hook;
  try {
    formsData = wasEditing
      ? await api("PUT", "/forms/" + wasEditing, body)
      : await api("POST", "/forms", body);
    if (hookChanged && wasEditing) delete hookSecrets[wasEditing];
    keepHookSecrets(formsData);
    resetFormEditor();
    renderForms();
    // The form this save wrote: the edited one, or the one that is new.
    const saved = formsData.forms.find((x) => (wasEditing ? x.key === wasEditing : !before.has(x.key)));
    const asked = !wasEditing || (prev && prev.recipient !== body.recipient);
    if (formsData.warnings && formsData.warnings.length) toast(formsData.warnings[0], true);
    else if (!asked) toast(hookChanged && hook ? "Saved — copy the webhook's secret and enter the code it received" : "Saved");
    else if (saved && saved.status === "active") toast((wasEditing ? "Saved — " : "Added — ") + knownNote(saved));
    else toast((wasEditing ? "Saved — " : "Added — ") + body.recipient + " has an email to confirm");
  } catch (err) { toast(err.message, true); }
});
$("f-cancel").addEventListener("click", () => { resetFormEditor(); renderForms(); });

// ---- danger ----

// gitNote names the site's Git repository, when it has one, in the delete
// confirmation: "... and its Git repository (X)".
function gitNote() {
  const g = site && site.usage && site.usage.git_bytes;
  return g > 0 ? " and its Git repository (" + fmtBytes(g) + ")" : "";
}

let armed = false;
$("delete-site").addEventListener("click", async () => {
  if (!armed) {
    armed = true;
    $("delete-site").textContent = "Click again to delete forever";
    $("delete-hint").textContent = "Really delete " + site.id + gitNote() + "? This cannot be undone.";
    setTimeout(() => {
      armed = false;
      $("delete-site").textContent = "Delete this site";
      $("delete-hint").textContent = "Removes all files, domains and URLs. There is no undo.";
    }, 5000);
    return;
  }
  const question = await versionBQuestion();
  if (question && !(await ask("Delete this site?", question, "Delete site"))) return;
  try {
    await api("DELETE", "");
    showGone();
  } catch (err) {
    if (err.status !== 409) {
      toast(err.message, true);
      return;
    }
    // Deleted, with something left: the page of such a site says what.
    location.reload();
  }
});
