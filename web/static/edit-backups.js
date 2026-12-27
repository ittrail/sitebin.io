// The Backups tab of the edit page (and of the workspace's site page, which
// runs this file too): the versions of the site's files the instance's
// snapshots hold, newest first, each downloadable as a ZIP or restorable.
// Loaded after edit.js, which owns api(), authHeaders(), site, editID, tabs,
// render(), toast(), ask() and versionBReplaceQuestion(). Shown only when the
// site payload says backups_available. Text from the server enters the DOM as
// text only.
"use strict";

const backupsTab = (() => {
  const KIND = { hourly: "Hourly", nightly: "Nightly", predeploy: "Before a deploy", archive: "Backup" };
  // Why a version holds a database only as its files (the reasons of the
  // backup's own markers).
  const FILES_ONLY = {
    "access-denied": "the password in the compose file does not open it",
    "unreachable": "it did not answer",
    "timeout": "it did not finish in time",
    "too-slow": "it takes longer than 10 minutes, and only the nightly backup tries again",
    "incomplete": "the copy lost its end",
    "outdated": "the consistent copy beside it is from an earlier time",
    "restored": "a restore brought its files back without one",
    "too-large": "its copy grew too large",
    "no-room": "the server had too little free disk space",
    "other-folder": "it keeps its data in another folder than its image does",
    "not-here": "the server that made this version did not have all of it",
  };
  let data = null, loading = false, busy = "";

  const el = (tag, attrs, ...kids) => {
    const n = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (k === "class") n.className = v;
      else if (k === "text") n.textContent = v;
      else n.setAttribute(k, v);
    }
    for (const k of kids) if (k != null) n.append(k);
    return n;
  };
  const when = (iso) => new Date(iso).toLocaleString(undefined, { day: "numeric", month: "short", year: "numeric", hour: "2-digit", minute: "2-digit" });
  const panel = () => $("panel-backups");

  // databaseLine says what a version holds of one database.
  function databaseLine(d) {
    const name = "Database “" + d.service + "”: ";
    if (!d.reason) return name + "consistent copy, " + fmtSize(d.bytes || 0);
    if (d.reason === "stopped") return name + "its files, copied while the project was stopped";
    if (d.reason === "not-here") return name + "not complete, because " + FILES_ONLY[d.reason];
    return name + "no consistent copy (" + (FILES_ONLY[d.reason] || "it did not finish its copy") + "), only its files, copied while it was running";
  }

  // databaseWarning is what a restore of a version means for its databases.
  function databaseWarning(dbs) {
    let s = "";
    if (dbs.some((d) => !d.reason)) s += " When it starts, " + (dbs.length > 1 ? "each database with a consistent copy" : "its database") + " is rebuilt from that copy: a large one takes several minutes.";
    if (dbs.some((d) => d.reason === "not-here")) s += " This version does not hold all of " + (dbs.length > 1 ? "a database" : "the database") + ": restoring it loses that data.";
    if (dbs.some((d) => d.reason && d.reason !== "stopped" && d.reason !== "not-here")) s += " This version holds " + (dbs.length > 1 ? "a database" : "the database") + " only as files copied while it was running: check the data afterwards.";
    return s;
  }

  async function load() {
    if (loading) return;
    loading = true;
    try {
      data = await api("GET", "/backups");
    } catch (err) {
      data = { error: err.message || "The backups could not be read." };
    }
    loading = false;
    draw();
  }

  function intro() {
    const s = site || {};
    const box = el("section", { class: "card" },
      el("h3", { text: "Backups" }),
      el("p", { class: "sub", text: "Snapshots of this site’s files: every hour for the last two days, and every night for 30 days. Restoring one replaces the site’s files with those of that time. Settings, addresses, forms, sharing and the Git repository stay as they are." }),
      el("p", { class: "sub", text: "Before a restore, a snapshot of the files as they are now is taken, so a restore can be undone for two days: they are the newest version in this list afterwards." }));
    if (s.mode === "container") {
      box.append(el("p", { class: "sub", text: "The project stops while its files are restored and starts again afterwards. A version with a consistent copy of a MySQL or PostgreSQL database holds what the database server itself exported, and a restore rebuilds the database from it. Any other version holds only the database’s files, which may have been copied in the middle of a write: keep your own export of anything you cannot lose." }));
    }
    return box;
  }

  function draw() {
    const p = panel();
    if (!p) return;
    p.replaceChildren(intro());
    const card = el("section", { class: "card" }, el("h3", { text: "Versions" }));
    p.append(card);
    if (!data) { card.append(el("p", { class: "sub", text: "Loading…" })); return; }
    if (data.error) {
      card.append(el("p", { class: "sub", text: data.error }), el("button", { class: "btn small", type: "button", "data-backups": "reload", text: "Try again" }));
      return;
    }
    const vs = data.versions || [];
    if (!vs.length) {
      card.append(el("p", { class: "sub", text: data.pending ? "The snapshots are still being read. Look again in a few minutes." : "No snapshot holds this site yet. The first one is taken within the hour." }));
      return;
    }
    card.append(el("p", { class: "sub", text: "Backups that hold the same files share one entry, so a new entry appears only after a change." }));
    const tbody = el("tbody");
    for (const v of vs) {
      const label = el("div", null, el("b", { text: when(v.at) }));
      const sub = [KIND[v.kind] || v.kind];
      if (v.current) sub.push("the files now");
      label.append(el("div", { class: "sub", text: sub.join(" · ") }));
      if (v.first && when(v.first) !== when(v.at)) label.append(el("div", { class: "sub", text: "The same files are in every backup since " + when(v.first) + "." }));
      for (const d of v.databases || []) label.append(el("div", { class: "sub", text: databaseLine(d) }));
      const acts = el("td", { class: "vacts" },
        el("button", { class: "btn small", type: "button", "data-backups": "download", "data-snapshot": v.snapshot, text: "Download ZIP" }), " ",
        el("button", { class: "btn small" + (v.current ? "" : " primary"), type: "button", "data-backups": "restore", "data-snapshot": v.snapshot, "data-at": v.at, "data-files": String(v.files), text: "Restore…" }));
      if (busy) acts.querySelectorAll("button").forEach((b) => { b.disabled = true; });
      tbody.append(el("tr", null, el("td", null, label),
        el("td", { class: "sub vsize", text: v.files.toLocaleString("en") + (v.files === 1 ? " file" : " files") + " · " + fmtSize(v.bytes) }),
        acts));
    }
    card.append(el("table", { class: "filetable versions" }, tbody));
    if (data.pending) card.append(el("p", { class: "sub", text: "Some snapshots are still being read; more versions may appear." }));
    if (busy) card.append(el("p", { class: "sub", text: busy }));
  }

  // fmtSize is edit.js's byte formatter when there is one.
  function fmtSize(n) { return typeof fmtBytes === "function" ? fmtBytes(n) : n + " B"; }

  // The browser downloads the version itself (edit.js's startDownload), so
  // it shows at once and never sits in this tab's memory.
  async function download(snap) {
    try {
      await startDownload("/backups/" + encodeURIComponent(snap) + "/download");
      toast("Download started — your browser saves the ZIP as it is packed.");
    } catch (err) { toast(err.message, true); }
  }

  async function restore(snap, at, files) {
    const n = Number(files) || 0;
    const version = ((data && data.versions) || []).find((v) => v.snapshot === snap) || {};
    const question = await versionBReplaceQuestion();
    const ok = await ask("Restore the files of " + when(at) + "?",
      "The site’s files are replaced by the " + n.toLocaleString("en") + (n === 1 ? " file" : " files") + " of that time. A snapshot of the files as they are now is taken first, so you can undo this for two days." +
      (site.mode === "container" ? " The project stops while the files are restored and starts again afterwards." + databaseWarning(version.databases || []) : "") +
      (question ? " " + question : ""),
      "Restore");
    if (!ok) return;
    busy = "Restoring… this can take a minute for a large site.";
    draw();
    try {
      const res = await api("POST", "/backups/" + encodeURIComponent(snap) + "/restore");
      site = res;
      if (typeof render === "function") render();
      toast("Restored the files of " + when(at) + "." + ((res.restored || {}).databases ? " The project rebuilds its database before it starts." : ""));
    } catch (err) {
      toast(err.message, true);
    }
    busy = "";
    data = null;
    load();
  }

  document.addEventListener("click", (e) => {
    const b = e.target.closest("[data-backups]");
    if (!b || !panel() || !panel().contains(b)) return;
    if (b.dataset.backups === "reload") { data = null; draw(); load(); }
    else if (b.dataset.backups === "download") download(b.dataset.snapshot);
    else if (b.dataset.backups === "restore") restore(b.dataset.snapshot, b.dataset.at, b.dataset.files);
  });

  return {
    show() {
      // A reload on every showing: a new snapshot appears every hour.
      if (!busy) { data = null; draw(); load(); }
    },
  };
})();
