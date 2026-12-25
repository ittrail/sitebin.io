// The A/B test of the Analytics tab: part of this site's visitors get another
// site of its owner (version B) at this site's address, and here the owner
// sets that up, reads what came of it and ends it. Loaded after edit.js,
// which owns api(), authHeaders(), site, editID, startDownload(), refreshDir()
// and render(), and after edit-analytics.js, which shows this pane as one of
// its sections.
//
// DISPLAY SAFETY. Site names, goal names and paths are what somebody typed,
// and the server's sentences quote file names and addresses from the other
// site's pages. All of it enters the DOM through textContent (the el() helper
// below), never through innerHTML. A link goes to a site's edit page on this
// server, or to a site's http(s) address as the server names it.
"use strict";

const abTestPane = (() => {
  const DAY = 86400000;
  const WEEKS = 8; // a test older than this should end
  const FORM_SENT = { type: "event", value: "sitebin:form", name: "A form is sent" };

  // Why a site in the list cannot be version B, in the few words an option
  // has room for. The server's whole sentence is below the list.
  const SHORT = {
    type: "not a plain website", password: "has a view password", owner: "belongs to somebody else",
    trust: "its plan has no tests", locked: "locked", closed: "closed to visitors", expired: "expired", warning: "shows a warning page first",
    start: "no start page", running: "already in a test", unread: "cannot be read right now", node: "cannot be shown right now",
  };

  let box = null;      // where the pane is drawn
  let state = null;    // the site's analytics, as edit-analytics.js read them
  let data = null;     // GET /test
  let sites = null;    // GET /test/candidates, or the error it failed with
  let checked = null;  // the answer to the last check, while it still holds
  let checking = null; // the AbortController of a check on its way
  let again = false;   // "Set up another test" was clicked under an old result
  let turn = 0;        // counts what the pane was asked to show; an older answer is dropped
  let onItsWay = null; // { id, text }: the test whose end was asked for, and what to say until the answer comes
  let news = null;     // what happened while the owner was looking elsewhere
  // What was chosen so far. It outlives a redraw, not the page; the other
  // site's password is asked for again on another visit.
  const draft = { site: "", link: "", password: "", goal: "", path: "", share: 50 };

  // ---- small helpers ----

  function el(tag, cls, ...kids) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    e.append(...kids.filter((k) => k !== null && k !== undefined)); // a string becomes a text node
    return e;
  }

  function button(text, cls, onClick) {
    const b = el("button", "btn small" + (cls ? " " + cls : ""), text);
    b.type = "button";
    if (onClick) b.addEventListener("click", onClick);
    return b;
  }

  function focusOn(e) {
    e.tabIndex = -1;
    e.focus();
  }

  const num = (n) => n.toLocaleString("en");
  const pct = (f) => (f > 0 && f < 0.0005 ? "less than 0.1" : f > 0 ? (f * 100).toFixed(1) : "0") + "%";
  // points is a difference of two rates, without its sign.
  const points = (d) => (Math.abs(d) < 0.0005 ? "less than 0.1" : (Math.abs(d) * 100).toFixed(1));

  function fmtDay(t, zone) {
    const opts = { day: "numeric", month: "short", year: "numeric" };
    try { return new Date(t).toLocaleDateString("en-GB", Object.assign({ timeZone: zone }, opts)); } catch { return new Date(t).toLocaleDateString("en-GB", opts); }
  }
  const tz = () => state.effective_timezone || "UTC";
  const day = (t) => fmtDay(t, tz());
  // localDate is an instant's date in the site's time zone, YYYY-MM-DD.
  function localDate(t) {
    try { return new Date(t).toLocaleDateString("en-CA", { timeZone: tz() }); } catch { return ""; }
  }
  function daysAgo(t) {
    const n = Math.round((Date.parse(localDate(Date.now())) - Date.parse(localDate(t))) / DAY);
    return n > 1 ? n + " days ago" : n === 1 ? "yesterday" : "today";
  }

  const EDIT = location.pathname.replace(/[^\/]*\/?$/, ""); // an edit page's address without the id
  const editPage = (id) => EDIT + encodeURIComponent(id) + "#analytics/test";
  // Without an account the page came in with the edit password.
  const byPassword = () => site.role !== "owner" && site.role !== "admin";
  const running = () => !!data.test && data.test.state !== "ended";
  const canSetUp = () => !data.part_of && !running() && (data.available || data.reason === "analytics");

  // send posts to the test's routes. Its error says whether the server was
  // busy (the same request may work in a moment), refused and for what, or
  // whether no answer of its own came back: then it may still be at work.
  async function send(path, body, signal) {
    let res;
    try {
      res = await fetch("/api/sites/" + editID + path, {
        method: "POST",
        headers: Object.assign(authHeaders(), { "Content-Type": "application/json" }),
        body: JSON.stringify(body),
        signal,
      });
    } catch {
      throw Object.assign(new Error("The server did not answer. Check your connection and try again."), { lost: true });
    }
    const answer = await res.json().catch(() => null);
    if (!answer) throw Object.assign(new Error("The server could not answer. Try again in a minute."), { lost: true });
    if (res.ok) return answer;
    let msg = answer.error || "The server could not answer. Try again in a minute.";
    // Whoever has just typed a password is not helped by "enter it".
    if (body.password && /^Enter the edit password/.test(msg)) msg = "The edit password does not fit version B." + (path === "/test" ? " Check it, and the edit link too." : "");
    throw Object.assign(new Error(msg), {
      status: res.status, busy: res.status === 409 && res.headers.has("Retry-After"), refusals: answer.refusals || null,
    });
  }

  // ask checks or starts a test. Right after a check that was stopped the
  // server can still be busy with it, so one busy answer is not shown.
  async function ask(body, signal) {
    try {
      return await send("/test", body, signal);
    } catch (err) {
      if (!err.busy) throw err;
      await new Promise((r) => setTimeout(r, 1000));
      return send("/test", body, signal);
    }
  }

  // runsAlready shows the test that a check or a start was refused for,
  // because it was started elsewhere. It answers false when this site runs none.
  async function runsAlready(refusals, still) {
    const why = (refusals || []).find((r) => r.code === "running");
    const now = why && await api("GET", "/test").catch(() => null);
    if (!now || !still() || !(now.part_of || (now.test && now.test.state !== "ended"))) return false;
    stopCheck();
    show(now, failed(why.text));
    return true;
  }

  // ---- loading and drawing ----

  async function open(body, analytics) {
    stopCheck();
    box = body;
    state = analytics;
    checked = null;
    again = false;
    await load(news);
    news = null; // whoever opened the section sees it now
  }

  // load reads the test and shows it. note is what has just happened.
  async function load(note) {
    const mine = ++turn;
    try {
      const test = await api("GET", "/test");
      if (mine === turn) await show(test, note, mine);
    } catch (err) {
      if (mine === turn) put(note, tryAgainCard(err.message));
    }
  }

  const tryAgainCard = (text) => el("section", "card", el("p", "inline-status err", text), button("Try again", "", lookAgain));

  async function lookAgain() {
    await load();
    focusOn(box.querySelector("h3, .inline-status"));
  }

  // show draws the pane for test, the server's answer about it. A test that
  // started, paused or ended since the last answer, here or elsewhere, is on
  // the rest of the page too, and the files are others once B's were taken
  // over, or a part of them.
  async function show(test, note, mine = ++turn) {
    const mark = (t) => (t ? [t.id, t.state, t.outcome, t.ending].join(" ") : "");
    const changed = data && mark(data.test) !== mark(test.test);
    data = test;
    if (changed) {
      refreshSite();
      if (test.test && (test.test.outcome === "b" || test.test.ending)) refreshDir();
    }
    if (data.part_of) await refreshTestNote(); // whether that test is paused
    const list = canSetUp() && !byPassword() ? await readSites() : null;
    if (mine !== turn) return;
    sites = list;
    try {
      draw(note);
    } catch (err) { // an answer of a newer server, while this page is an old one
      console.error(err);
      put(note, tryAgainCard("The server's answer could not be shown. Reload the page."));
    }
  }

  async function readSites() {
    try {
      const { sites } = await api("GET", "/test/candidates");
      const label = (s) => (s.name || s.url).toLowerCase();
      return sites.sort((x, y) => y.ok - x.ok || label(x).localeCompare(label(y)));
    } catch (err) { return err; }
  }

  // draw puts the cards in place, with note on top, which gets the focus.
  function draw(note) {
    const parts = [];
    if (data.part_of) parts.push(partOfCard(data.part_of));
    if (data.test) parts.push(testCard(data.test));
    if (running()) parts.push(onItsWay && onItsWay.id === data.test.id ? waitCard() : endCard(data.test));
    else if (canSetUp() && data.test && !again) parts.push(againCard());
    else if (canSetUp()) parts.push(introCard(), ...setUpCards());
    else if (!data.part_of) parts.push(unavailableCard());
    put(note, ...parts);
  }

  // inSight is false while the owner is in another section or another tab.
  const inSight = () => box.isConnected && !box.closest(".hidden");

  // put fills the pane. The note gets the focus, or waits in news until the
  // section is opened again.
  function put(note, ...parts) {
    box.replaceChildren(...(note ? [note] : []), ...parts);
    if (inSight()) {
      news = null;
      if (note) focusOn(note);
    } else if (note) {
      news = note;
    }
  }

  const done = (text) => el("p", "inline-status an-said", text);
  // doneBut is done with what the server found on the way, if anything.
  const doneBut = (text, title, found) => (found.length ? el("div", "", done(text), notices("ctmsg note", title, found)) : done(text));
  const failed = (text) => el("p", "inline-status err an-said", text);
  // noAnswer goes above what the server says now, which may change yet.
  const noAnswer = () => el("div", "inline-status err an-said",
    "The server's answer did not arrive. It may still be at work, so look again in a few minutes before you do anything else. ",
    button("Look again", "", lookAgain));

  // The header, the file list and the activity of the page say what the site
  // is, and a test that started or ended changed that.
  async function refreshSite() {
    try {
      site = await api("GET", "");
      render();
    } catch {}
  }

  // ---- no test ----

  function introCard() {
    return el("section", "card an-empty",
      el("h3", "", "Compare two versions of this site"),
      el("p", "", "Part of your visitors get a second version of this site, at the same address. " +
        "Here you see whether it brings more of them to your goal: a form sent, or a page opened."),
      el("p", "sub", "Version A is this site. Version B is another site of yours that holds the change you want to try, so publish it first. " +
        "Visitors normally keep the version they got. People behind one network address, as in an office, all get the same one."));
  }

  function unavailableCard() {
    const card = data.test ? el("section", "card", el("h3", "", "Another test")) : introCard();
    const n = el("div", "ctmsg note");
    if (data.reason === "plan") {
      const a = el("a", "", "Upgrade your plan");
      const u = data.upgrade_url || "";
      a.href = /^https?:\/\//.test(u) || u.startsWith("/") ? u : "/account";
      n.append(el("strong", "", "Your plan does not include A/B tests. "), a, " to compare two versions of this site.");
    } else {
      n.append(data.text || "A test cannot run on this site right now.");
    }
    card.append(n);
    return card;
  }

  function againCard() {
    const b = button("Set up another test", "", () => {
      again = true;
      draw();
      focusOn(box.querySelector(".an-form h3"));
    });
    return el("section", "card", el("h3", "", "Another test"),
      el("div", "row", b, el("span", "sub", "This result stays here until the next test starts.")));
  }

  // ---- setting one up ----

  function option(value, text, disabled) {
    const o = el("option", "", text);
    o.value = value;
    o.disabled = !!disabled;
    return o;
  }

  // field is a labelled control with its help and a place for what is wrong
  // with it, both read out with the control.
  function field(label, input, help) {
    const l = el("label", "", label);
    l.htmlFor = input.id;
    const err = el("p", "inline-status err an-ferr");
    err.id = input.id + "-err";
    const o = el("div", "opt", l, input);
    const about = [err.id];
    if (help) {
      const h = el("span", "sub", help);
      h.id = input.id + "-help";
      about.unshift(h.id);
      o.append(h);
    }
    input.setAttribute("aria-describedby", about.join(" "));
    o.append(err);
    return o;
  }

  function textInput(id, type, key, placeholder) {
    const i = el("input");
    i.id = id;
    i.type = type;
    i.value = draft[key];
    i.placeholder = placeholder;
    i.autocomplete = "off";
    i.spellcheck = false;
    i.addEventListener("input", () => { draft[key] = i.value; });
    return i;
  }

  // otherFields choose version B: from the account's sites, or by the edit
  // link and password that prove the caller manages it.
  function otherFields() {
    if (byPassword()) {
      return [
        field("Edit link of version B", textInput("ab-link", "text", "link", location.origin + EDIT + "…"),
          "Version B is the site with the change you want to try. Its edit link and password are on its claim ticket."),
        field("Edit password of version B", textInput("ab-password", "password", "password", "")),
      ];
    }
    if (sites instanceof Error) {
      return [el("div", "opt", el("span", "optlabel", "Version B"), el("p", "inline-status err", sites.message),
        el("div", "row", button("Try again", "", lookAgain)))];
    }
    if (!sites.length) {
      const a = el("a", "", "Publish a site");
      a.href = "/";
      return [el("div", "opt", el("span", "optlabel", "Version B"),
        el("p", "", "You have no other site yet that could be version B. ", a, " with the change you want to try, then come back here."))];
    }
    const name = (s) => {
      const at = s.url.replace(/^https?:\/\//, "").replace(/\/$/, "");
      return s.name ? s.name + " · " + at : at;
    };
    if (!sites.some((s) => s.ok && s.edit_id === draft.site)) draft.site = "";
    const sel = el("select", "",
      option("", "Choose a site"),
      ...sites.map((s) => option(s.edit_id, name(s) + (s.ok ? "" : " (" + (SHORT[s.reason] || "not possible") + ")"), !s.ok)));
    sel.id = "ab-site";
    sel.value = draft.site;
    sel.addEventListener("change", () => { draft.site = sel.value; });
    const out = [field("Version B", sel, "Another site of yours, with the change you want to try.")];
    const not = sites.filter((s) => !s.ok);
    if (not.length) {
      const why = el("details", "an-twin",
        el("summary", "", not.length === 1 ? "Why one site cannot be chosen" : "Why " + not.length + " sites cannot be chosen"),
        el("ul", "an-list", ...not.map((s) => el("li", "", el("strong", "", name(s)), ": " + (s.text || "It cannot take part in a test.")))));
      why.open = not.length === sites.length;
      out.push(why);
    }
    return out;
  }

  function goalFields() {
    const saved = data.goals || [];
    const known = ["form", "path", ...saved.map((g) => "saved:" + g.id)];
    if (!known.includes(draft.goal)) draft.goal = saved.length ? "saved:" + saved[0].id : "form";
    const sel = el("select");
    sel.id = "ab-goal";
    if (saved.length) {
      const group = el("optgroup", "", ...saved.map((g) => option("saved:" + g.id, g.name)));
      group.label = "Your goals";
      sel.append(group);
    }
    sel.append(option("form", FORM_SENT.name), option("path", "A page is opened"));
    sel.value = draft.goal;
    const path = field("Path of the page", textInput("ab-path", "text", "path", "/thanks"),
      "The page visitors reach when it worked, such as the thank-you page after an order. * stands for any characters.");
    path.classList.toggle("hidden", draft.goal !== "path");
    sel.addEventListener("change", () => {
      draft.goal = sel.value;
      path.classList.toggle("hidden", draft.goal !== "path");
    });
    return [field("Goal", sel, "What a visitor should do. Both versions are measured by it."), path];
  }

  function shareField() {
    const label = el("span", "optlabel", "Visitors who get version B");
    label.id = "ab-share-label";
    const help = el("span", "sub", "50% gives an answer soonest. With 10% or 20% fewer visitors see the change, and it takes much longer.");
    help.id = "ab-share-help";
    const seg = el("div", "seg", ...[10, 20, 50].map((n) => {
      const r = el("input");
      r.type = "radio";
      r.name = "ab-share";
      r.value = String(n);
      r.checked = draft.share === n;
      r.addEventListener("change", () => { draft.share = n; });
      return el("label", "", r, el("span", "", n + "%"));
    }));
    seg.setAttribute("role", "radiogroup");
    seg.setAttribute("aria-labelledby", label.id);
    seg.setAttribute("aria-describedby", help.id);
    return el("div", "opt", label, seg, help);
  }

  // request is the draft as the server wants it, or null with the fields
  // marked that still need something.
  function request() {
    const wrong = [];
    const need = (id, ok, text) => {
      const input = document.getElementById(id);
      if (!input) return;
      document.getElementById(id + "-err").textContent = ok ? "" : text;
      input.setAttribute("aria-invalid", String(!ok));
      if (!ok) wrong.push(input);
    };
    const body = { share: draft.share };
    if (byPassword()) {
      // An edit link ends in the site's edit id; the id alone will do.
      body.site = draft.link.trim().replace(/[?#].*$/, "").split("/").filter(Boolean).pop() || "";
      body.password = draft.password;
      need("ab-link", body.site, "Enter the edit link of version B.");
      need("ab-password", body.password, "Enter the edit password of version B.");
    } else {
      body.site = draft.site;
      need("ab-site", body.site, "Choose the site that is version B.");
    }
    const path = draft.path.trim();
    need("ab-path", draft.goal !== "path" || path[0] === "/", "Enter the path of the page. It starts with /, as in /thanks.");
    if (draft.goal === "form") body.goal = FORM_SENT;
    else if (draft.goal === "path") body.goal = { type: "path", value: path, name: ("Page " + path).slice(0, 100) };
    else body.goal = { id: draft.goal.slice("saved:".length) };
    if (wrong.length) wrong[0].focus();
    return wrong.length || !body.site ? null : body;
  }

  function stopCheck() {
    if (checking) checking.abort();
    checking = null;
  }

  // setUpCards are the form and, below it, what the check of it said.
  function setUpCards() {
    const usable = byPassword() || (Array.isArray(sites) && sites.some((s) => s.ok));
    const go = el("button", "btn small primary");
    go.type = "submit";
    const status = el("p", "sub");
    status.setAttribute("role", "status");
    const offNote = el("div", "ctmsg note", "Statistics are off for this site, and a test counts with them. Starting one turns them on: " +
      "from then on this site's page views are counted, without cookies and without storing IP addresses. They stay on after the test.");
    const result = el("div");

    function paint() {
      const off = !data.available; // the statistics: the one obstacle that can be cleared here
      offNote.classList.toggle("hidden", !off);
      go.textContent = checking ? "Checking…" : off ? "Turn on statistics and start" : checked ? "Check again" : "Check";
      go.classList.toggle("primary", !checked || off);
      go.disabled = !usable || !!checking;
      status.textContent = checking ? "Looking at both sites and at the statistics. This can take a minute." : "";
      result.replaceChildren(...(checked ? [resultCard(checked, start)] : []));
    }

    function showAnswer(answer) {
      checked = answer;
      paint();
      focusOn(result.querySelector(".inline-status.err") || result.querySelector("h3"));
    }

    async function check() {
      const body = request();
      if (!body || checking) return;
      const mine = checking = new AbortController();
      const look = () => ask(Object.assign({}, body, { check: true }), mine.signal);
      const off = !data.available;
      checked = null;
      paint();
      let res, turnedOn = false;
      try {
        res = await look();
        const others = (res.refusals || []).filter((r) => r.code !== "analytics");
        if (off && checking === mine && others.length) {
          res.refusals = others; // the statistics stay off until a test could run
        } else if (off && checking === mine) {
          state = await analyticsTab.turnOn();
          turnedOn = data.available = true;
          if (checking !== mine) return paint();
          res = await look();
        }
      } catch (err) { res = { error: err }; }
      if (await runsAlready(res.refusals, () => checking === mine)) return;
      if (checking !== mine) return; // something was changed, or the section was left
      checking = null;
      res.turnedOn = turnedOn;
      // Nothing to read first: then "and start" is what happens.
      if (turnedOn && res.ok && !res.warnings.length && !res.forecast) {
        checked = res;
        return start(go);
      }
      showAnswer(res);
    }

    // start starts the test that was checked, from the button b.
    async function start(b) {
      const body = request();
      if (!body) return;
      go.disabled = b.disabled = true;
      b.textContent = "Starting…";
      const read = checked.warnings.map((w) => w.text);
      let now;
      try {
        now = await ask(body);
      } catch (err) {
        if (err.lost) {
          checked = null;
          return load(noAnswer());
        }
        if (await runsAlready(err.refusals, () => true)) return;
        return showAnswer(err.refusals ? { refusals: err.refusals } : Object.assign({}, checked, { error: err }));
      }
      checked = null;
      again = false;
      draft.password = "";
      show(now, doneBut("The test is running. From now on part of your visitors get version B.",
        "Found while starting:", (now.warnings || []).filter((w) => !read.includes(w.text))));
    }

    const form = el("form", "card an-form", el("h3", "", "Set up a test"), ...otherFields(), ...goalFields(), shareField(),
      offNote, el("div", "row", go, status));
    form.noValidate = true; // request() says what is missing, beside the field
    form.addEventListener("submit", (e) => { e.preventDefault(); check(); });
    // What the check said holds for what was checked, so a change drops it.
    form.addEventListener("input", () => {
      if (!checking && !checked) return;
      stopCheck();
      checked = null;
      paint();
      status.textContent = "You changed something, so check again.";
    });
    paint();
    return [form, result];
  }

  function notices(cls, title, list) {
    return el("div", cls, el("strong", "", title), el("ul", "an-list", ...list.map((n) => el("li", "", n.text))));
  }

  // resultCard is what a check, or a start that was refused, has to say.
  function resultCard(r, start) {
    const card = el("section", "card", el("h3", "", r.ok ? "Before you start" : r.refusals ? "This test cannot start yet" : "The check did not finish"));
    if (r.turnedOn) card.append(el("p", "", "Statistics are on now. The test has not started yet."));
    if (r.refusals && r.refusals.length) card.append(notices("ctmsg", "In the way:", r.refusals));
    if (r.ok) {
      card.append(...forecast(r.forecast));
      if (r.warnings.length) card.append(notices("ctmsg note", "Found, and worth a look first:", r.warnings));
      card.append(el("p", "sub", "Visitors who get version B see that site as it is at that moment. Whoever can change it changes what they see."));
    }
    if (r.error) card.append(el("p", "inline-status err", r.error.message));
    if (r.ok) {
      const b = button("Start the test", "primary", () => start(b));
      card.append(el("div", "row", b));
    }
    return card;
  }

  // forecast says how small a difference the test could show, in words.
  function forecast(f) {
    if (!f) {
      return [el("p", "", "No forecast is possible at the moment. The test can start all the same.")];
    }
    const n = Math.round(f.visitors_per_day);
    const now = (n < 1 ? "Less than one visitor a day" : "About " + num(n) + (n === 1 ? " visitor a day" : " visitors a day")) +
      (f.rate > 0 ? ", " + pct(f.rate) + " reach this goal." : ", and none of them reached this goal so far.");
    if (f.detectable === null || f.detectable === undefined) {
      return [el("p", "", now + " Too few visitors for a result: in " + f.weeks + " weeks this test would probably show nothing.")];
    }
    return [
      el("p", "", now + " In " + f.weeks + " weeks this test could show a rise to about " + pct(f.detectable).replace(".0%", "%") + ", not a smaller one."),
      el("p", "sub", "A smaller rise can still be real. The test just could not tell it from chance."),
    ];
  }

  // ---- a test: running, paused or ended ----

  function verdict(r, ended) {
    switch (r.verdict) {
      case "higher": return "B did better: between " + points(r.low) + " and " + points(r.high) + " points higher.";
      case "lower": return "B did worse: between " + points(r.high) + " and " + points(r.low) + " points lower.";
      case "open": return "No difference shown" + (ended ? "" : " yet") + ". B could be anywhere from " + points(r.low) + " points lower to " + points(r.high) + " points higher.";
      default: return "Not enough visitors" + (ended ? "" : " yet") + " to compare.";
    }
  }

  function testCard(t) {
    const ended = t.state === "ended";
    const [word, cls] = { running: ["Running", "active"], paused: ["Paused", "pending"], ended: ["Ended", ""] }[t.state];
    const card = el("section", "card", el("h3", "", "A/B test", el("span", "fstatus " + cls, word)));
    if (t.state === "paused") {
      const n = el("div", "ctmsg note", (t.paused_text || "Version B cannot be shown right now.") + " " + (
        t.ending ? "" : // the text says what visitors get
        t.paused_by === "missing" ? "Everybody gets version A, and this test cannot go on. End it below." :
        t.versions[1].gone && t.paused_by !== "owner" ? "Nobody gets version B, and nothing is counted. Version B was deleted or has another owner now, so the test does not go on by itself." :
        "Until that is solved nobody gets version B and nothing is counted. Then the test goes on by itself."));
      if (t.paused_by === "analytics") {
        n.append(" ", button("Turn on statistics", "", async (e) => {
          e.target.disabled = true;
          try {
            state = await analyticsTab.turnOn();
            load(done("Statistics are on again."));
          } catch (err) { load(failed(err.message)); }
        }));
      }
      card.append(n);
    } else if (!ended && t.ending) {
      card.append(el("div", "ctmsg note", "The take-over of version B is not finished. Until it is, every visitor gets version B, straight from its own site, and nobody is counted."));
    }
    if (ended) {
      card.append(t.ending ? el("div", "ctmsg note", "Version B was not taken over in full: its own site was gone or no longer yours, so nothing more could be copied. " +
        "Unless all files of this site were replaced or restored since, version B's may be missing, some or all of them." +
        (site.backups_available ? " Earlier versions of this site are in the Backups tab for a limited time." : "")) :
        el("p", "", t.outcome === "b" ? "Version B was taken over: its files are this site's files now." : "Version A was kept."));
    } else if (Date.now() - Date.parse(t.started_at) >= WEEKS * 7 * DAY) {
      card.append(el("div", "ctmsg note", "This test has run for " + WEEKS + " weeks. Consider ending it."));
    }

    const r = t.result;
    if (r) {
      card.append(el("p", "an-verdict", verdict(r, ended)));
    } else {
      card.append(el("p", "inline-status err", "The statistics cannot be read right now, so there are no numbers." + (ended ? "" : " The test is not affected, and you can still end it.")));
    }
    card.append(versionTable(t));
    if (r && r.verdict !== "too_few") {
      card.append(el("p", "sub", "The range is where the real difference can reasonably lie, going by the visitors " + (ended ? "of this test. " : "so far. More visitors make it narrower, and you can look as often as you like. ") +
        "One point is the step from 3% to 4%, for example."));
    } else if (r) {
      card.append(el("p", "sub", "A comparison takes 100 visitors in each version, and 10 who reached the goal, in both together."));
    }
    card.append(el("p", "sub", "Visitors are counted per day. Someone who comes back on another day counts again."));
    for (const c of t.changed || []) {
      card.append(el("div", "ctmsg note", "Version " + (c.key === "b" ? "B" : "A") + " was changed on " + day(c.at) +
        ". The numbers mix what it was before and after."));
    }

    const facts = el("dl", "an-facts");
    const fact = (k, ...v) => facts.append(el("dt", "", k), el("dd", "", ...v));
    fact("Goal", ...goalText(t.goal));
    fact("Started", day(t.started_at) + (ended ? "" : ", " + daysAgo(t.started_at)));
    if (ended) fact("Ended", day(t.ended_at));
    if (t.counted_from > localDate(t.started_at)) {
      fact("Counted from", fmtDay(t.counted_from, "UTC") + ". This server has deleted the days before.");
    }
    card.append(facts);
    return card;
  }

  // goalText is the goal's name, and what it counts unless the name says it.
  function goalText(g) {
    if ((g.type === FORM_SENT.type && g.value === FORM_SENT.value) || g.name === "Page " + g.value) return [g.name];
    return [g.name + " ", el("span", "what", el("span", "kind", g.type === "event" ? "Event" : "Page"), el("span", "", g.value))];
  }

  // otherName names version B, for whoever may know which site it is.
  function otherName(v) {
    if (!v.edit_id) return el("span", "", "The other site");
    const a = el("a", "", v.name || (v.url || "").replace(/^https?:\/\//, "").replace(/\/$/, "") || "The other site");
    a.href = editPage(v.edit_id);
    if (!/^https?:\/\//.test(v.url || "")) return a;
    const out = el("a", "an-ext", "↗");
    out.href = v.url;
    out.target = "_blank";
    out.rel = "noopener noreferrer";
    out.title = "Open version B's own address";
    out.setAttribute("aria-label", out.title);
    return el("span", "", a, " ", out);
  }

  // versionTable has a row for each version. The roles repeat what the
  // elements are, because a narrow screen lays the rows out as a grid, and a
  // browser may then no longer take them for a table.
  function versionTable(t) {
    const few = !!t.result && t.result.verdict === "too_few"; // then the rates would be the comparison nobody can make yet
    const cell = (tag, role, ...kids) => {
      const c = el(tag, "", ...kids);
      c.setAttribute("role", role);
      return c;
    };
    const count = (n) => cell("td", "cell", typeof n === "number" ? num(n) : "–");
    const table = cell("table", "table",
      cell("thead", "rowgroup", cell("tr", "row", ...["Version", "Visits", "Visitors", "Reached the goal", "Rate"].map((h) => cell("th", "columnheader", h)))),
      cell("tbody", "rowgroup", ...t.versions.map((v) => {
        const b = v.key === "b";
        return cell("tr", "row",
          cell("th", "rowheader", el("span", "no", b ? "B" : "A"), el("span", "", b ? otherName(v) : "This site", el("span", "sub", v.share + "% of the visitors"))),
          count(v.visits), count(v.visitors), count(v.converted), cell("td", "cell", typeof v.rate === "number" && v.visitors && !few ? pct(v.rate) : "–"));
      })));
    table.className = "an-versions";
    table.setAttribute("aria-label", "What each version has counted");
    return table;
  }

  // ---- ending it ----

  function endCard(t) {
    const b = t.versions[1];
    const card = el("section", "card", el("h3", "", "End the test"));
    // A test cannot be taken up again, so each end asks once more, in place.
    const choice = (label, text, question) => {
      const open = button(label, "", () => {
        for (const x of card.querySelectorAll(".an-sure")) x.remove();
        for (const x of card.querySelectorAll(".an-choice .btn")) x.disabled = false;
        open.disabled = true;
        const panel = question(() => {
          for (const x of card.querySelectorAll(".an-sure")) x.remove(); // perhaps no longer the first one
          open.disabled = false;
          open.focus();
        });
        row.after(panel);
        focusOn(panel.querySelector("h4"));
      });
      const row = el("div", "an-choice", el("p", "sub", text), open);
      return row;
    };
    const unread = t.paused_by === "unread" || t.paused_by === "node";
    // A take-over that broke off: version A cannot be kept any more. It is
    // finished, or, with nothing left to copy from, ended as it is.
    if (t.ending) {
      const there = "Version B's files may be on this site already, some or all of them. ";
      const lost = b.gone || !(b.edit_id || byPassword() || unread);
      card.append(lost ? choice("End the test with version B", there + "Nothing more can be copied, because version B's own site is gone or you do not manage it. The files stay as they are.", sureAsItIs)
        : unread ? el("p", "sub", there + "Its own site cannot be read right now, so the rest cannot be copied. Look again in a few minutes.")
        : choice("Finish taking over version B", there + "This copies them again and ends the test.", sureB));
      return card;
    }
    const cannot = t.paused_by === "missing" ? "Version B was deleted, so it cannot be taken over."
      : b.gone ? "Version B was deleted or has another owner now, so it cannot be taken over."
      : b.edit_id || byPassword() ? ""
      : unread ? "Version B cannot be read right now, so it cannot be taken over. Look again in a few minutes."
      : "You do not manage version B, so you cannot take it over.";
    card.append(choice("Keep version A", "Everybody gets this site again. Version B stays online at its own address.", sureA));
    card.append(cannot ? el("p", "sub", cannot) : choice("Take over version B", "Version B's files replace the files of this site.", sureB));
    return card;
  }

  // waitCard stands in for the two ends while one of them is on its way and
  // the owner has come back from another section.
  function waitCard() {
    const wait = el("p", "sub", onItsWay.text);
    wait.setAttribute("role", "status");
    return el("section", "card", el("h3", "", "End the test"), wait);
  }

  // sure asks before a test ends. busyText is what is shown meanwhile.
  function sure(title, parts, label, cls, busyText, body, cancel) {
    const h = el("h4", "", title);
    h.id = "ab-sure";
    const err = el("p", "inline-status err an-ferr");
    err.setAttribute("role", "alert");
    const wait = el("p", "sub");
    wait.setAttribute("role", "status");
    // rest keeps the other end from being chosen while this one is on its way.
    const rest = (on) => {
      for (const x of group.parentElement.querySelectorAll(".an-choice .btn")) x.disabled = on || x.parentElement === group.previousElementSibling;
    };
    const no = button("Cancel", "", cancel);
    const yes = button(label, cls, async () => {
      const how = body(), mine = onItsWay = { id: data.test.id, text: busyText };
      let ended, e = null;
      yes.disabled = no.disabled = true;
      rest(true);
      err.textContent = "";
      wait.textContent = busyText;
      focusOn(wait); // the button that had it is disabled now
      try {
        ended = await send("/test/end", how);
      } catch (err) { e = err; }
      if (onItsWay === mine) onItsWay = null;
      // An answer that hung this long is about a test that is over by now.
      if (!data.test || data.test.id !== mine.id) return load();
      if (e) {
        if (e.lost) return load(noAnswer());
        // Version B's files would become public, which this question did not
        // say. It is asked again and says it, here or above what holds now.
        if ((e.refusals || []).some((r) => r.code === "make_public")) {
          data.test.versions[1].view_password = true;
          site.view_password_protected = false;
          refreshSite();
          if (!group.isConnected || !inSight()) return load(failed("Nothing was changed. " + PUBLIC));
          rest(false);
          const next = sureB(cancel, how);
          group.replaceWith(next);
          return focusOn(next.querySelector(".an-public"));
        }
        // Refused for good, or broken off, perhaps with a part of the files in
        // place: what this pane shows is no longer true. And with this question
        // out of sight, the answer goes above what holds now.
        if (e.status === 500 || (e.status === 409 && !e.busy) || !group.isConnected || !inSight()) return load(failed(e.message));
        yes.disabled = no.disabled = false;
        rest(false);
        wait.textContent = "";
        err.textContent = e.message;
        yes.focus();
        return;
      }
      const found = ended.warnings || [];
      show(ended, doneBut(how.use === "a" ? "The test has ended. Everybody gets this site again."
        : found.length ? "The test has ended." : "The test has ended. Version B's files are this site's files now.", "Look at this site now:", found));
    });
    const group = el("div", "an-sure" + (cls === "danger" ? " danger" : ""), h, ...parts, err, el("div", "row", yes, no, wait));
    group.setAttribute("role", "group");
    group.setAttribute("aria-labelledby", h.id);
    group.addEventListener("keydown", (e) => {
      if (e.key !== "Escape") return;
      e.stopPropagation(); // the workspace leaves the page on Escape
      if (!no.disabled) cancel();
    });
    return group;
  }

  function sureA(cancel) {
    return sure("End the test and keep version A?",
      [el("p", "", "The result stays here to read. The test cannot be taken up again, only a new one started.")],
      "End the test", "primary", "Ending…", () => ({ use: "a" }), cancel);
  }

  function sureAsItIs(cancel) {
    return sure("End the test with the files as they are?",
      [el("p", "", "Version B's files may be missing, some or all of them. Look at this site first." +
        (site.backups_available ? " Earlier versions of it are in the Backups tab." : " If something is missing, you can also replace all files of this site and end the test then."))],
      "End the test", "primary", "Ending…", () => ({ use: "b" }), cancel);
  }

  const PUBLIC = "Version B has a view password and this site has none, so version B's files become public here.";

  // sureB asks before version B is taken over. refused is what was sent when a
  // first question did not say yet that the files become public.
  function sureB(cancel, refused) {
    const parts = [el("ul", "an-list",
      el("li", "", "All files of this site are deleted, and copies of version B's files take their place."),
      el("li", "", "Version B's settings for a single-page app, missing pages and browser caching come with them."),
      el("li", "", "This site keeps its addresses, forms, statistics, name, admins, edit password and Git repository."),
      el("li", "", "Version B stays online as a site of its own. Delete it yourself when you no longer need it."))];
    const known = data.test.versions[1].view_password && !site.view_password_protected ? { make_public: true } : {};
    const gone = !!data.test.ending; // version A's files, so there is nothing to keep
    if (known.make_public) {
      parts.unshift(el("p", "an-public", el("strong", "", (refused ? "Nothing was changed. " : "") + PUBLIC + (gone ? " Some of them may be public already." : ""))));
    }
    if (!gone && site.backups_available) {
      parts.push(el("p", "", "A snapshot of this site's files is taken first. For two days you can go back to it in the Backups tab."));
    } else if (!gone) {
      const zip = button("Download version A", "", async () => {
        try {
          await startDownload("/download");
          toast("Download started");
        } catch (err) { toast(err.message, true); }
      });
      parts.push(el("p", "", "This server keeps no snapshots, so you cannot undo this here. Download this site's files first."), el("div", "row", zip));
    }
    let password = null;
    if (byPassword()) {
      password = el("input");
      password.id = "ab-end-password";
      password.type = "password";
      password.autocomplete = "off";
      if (refused) password.value = refused.password;
      parts.push(field("Edit password of version B", password));
    }
    return sure("Replace this site's files with version B's?", parts, "Replace the files and end the test", "danger",
      "Copying the files. A large site takes a few minutes, and it goes on if you leave this page.",
      () => ({ use: "b", ...(password ? { password: password.value } : {}), ...known }), cancel);
  }

  // ---- this site is version B ----

  function partOfCard(p) {
    const { state, ending } = site.ab_test || {}, paused = state === "paused";
    const card = el("section", "card", el("h3", "", "This site is version B",
      el("span", "fstatus " + (paused ? "pending" : "active"), paused ? "Paused" : "Running")));
    const whose = p.edit_id ? p.name || "your other site" : "another site";
    card.append(el("p", "", ending ? "The test is being ended with this version, and that is not finished: " + whose + " is still taking over its files. " +
        (paused ? "The test is paused as well, so a change here reaches nobody there for now." : "Until that is done, every visitor of that site gets this one, at that site's address. Whatever you change here, they see at once.")
      : paused ? "It is part of a test that is paused. Once the test goes on, some visitors of " + whose + " get this site again, at that site's address."
      : "It is part of a running test: some visitors of " + whose + " get this site, at that site's address. Whatever you change here, they see at once."));
    if (p.edit_id) {
      const a = el("a", "btn small", "Open the test");
      a.href = editPage(p.edit_id);
      card.append(el("div", "row", a, el("span", "sub", "The result is there, and that is where the test is ended.")));
    } else {
      card.append(el("p", "sub", "Whoever manages that site reads the result and ends the test."));
    }
    return card;
  }

  return { render: open };
})();
