// Seeds a throwaway Sitebin instance with invented data and takes the README
// and docs screenshots from it. See README.md in this folder.
//
//   npm run shoot -- [--website <path>] [--blocklist <path>] [--skip-build] [--keep]
//
// Nothing here reads or writes a live service: the instance is a local
// container that is removed at the end, and every picture is checked for real
// or local data before it is written (assertSynthetic).
import { spawnSync } from 'node:child_process';
import { createServer } from 'node:net';
import nodeHttp from 'node:http';
import { randomBytes } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';
import { scenes } from './scenes.mjs';
import * as content from './content.mjs';
import { FIXED_RULES } from './rules.mjs';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(HERE, '..', '..');
const OUT = path.join(REPO, 'docs', 'assets', 'screenshots');
const STAGE = path.join(os.tmpdir(), `sitebin-shots-out-${process.pid}`);

const NAME = 'sitebin-shots';
const VOLUME = 'sitebin-shots-data';
const IMAGE = 'sitebin:screenshots-ee';
const PORT = Number(process.env.SHOTS_PORT || 8095);
// The instance answers on a name that cannot be a real host. Chromium maps it
// to the local port (--host-resolver-rules), so no ":8095" shows in a picture.
const BASE = 'sitebin.example';
const ORIGIN = `http://${BASE}`;
const DEMO_EMAIL = 'demo@example.com';
const ROOT_CACHE = path.join(os.tmpdir(), 'sitebin-shots-root.json');

// ---------- arguments ----------

const argv = process.argv.slice(2);
const flag = (n) => argv.includes(n);
const opt = (n) => { const i = argv.indexOf(n); return i >= 0 ? argv[i + 1] : undefined; };
const opts = {
  website: opt('--website'),
  blocklist: opt('--blocklist'),
  skipBuild: flag('--skip-build'),
  keep: flag('--keep'),
  only: process.env.SHOTS_ONLY ? process.env.SHOTS_ONLY.split(',') : null, // scene names, for development
};

// ---------- small helpers ----------

const log = (...a) => console.log('[shoot]', ...a);
function run(cmd, args, o = {}) {
  const r = spawnSync(cmd, args, { encoding: 'utf8', cwd: o.cwd, env: { ...process.env, MSYS_NO_PATHCONV: '1', ...(o.env || {}) }, input: o.input, maxBuffer: 64 * 1024 * 1024 });
  if (r.error) throw r.error;
  if (!o.allowFail && r.status !== 0) throw new Error(`${cmd} ${args.slice(0, 3).join(' ')} failed (${r.status}): ${(r.stderr || r.stdout || '').slice(-1500)}`);
  return r;
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function cleanup() {
  run('docker', ['rm', '-f', NAME], { allowFail: true });
  run('docker', ['volume', 'rm', '-f', VOLUME], { allowFail: true });
}

// ---------- the blocklist and assertSynthetic ----------

// One regular expression per line, case-insensitive; blank lines and lines
// that start with # are skipped. The rule number is the line number.
function loadBlocklist(file) {
  if (!file) return [];
  const rules = [];
  fs.readFileSync(file, 'utf8').split(/\r?\n/).forEach((line, i) => {
    if (!line.trim() || line.trimStart().startsWith('#')) return;
    try { rules.push({ n: i + 1, re: new RegExp(line, 'i') }); }
    catch (e) { throw new Error(`blocklist line ${i + 1} is not a valid expression`); }
  });
  if (!rules.length) throw new Error('the blocklist holds no rule');
  return rules;
}

// assertSynthetic reads the text and every input value of the page and its
// frames. It throws naming the scene and the rule, never the text that matched.
async function assertSynthetic(page, scene, blocklist) {
  let texts = [];
  for (const frame of page.frames()) {
    try {
      texts.push(await frame.evaluate(() => {
        const vals = [...document.querySelectorAll('input, textarea')].map((e) => e.value || '').join('\n');
        return (document.body ? document.body.innerText : '') + '\n' + vals + '\n' + document.title;
      }));
    } catch { /* a frame that went away */ }
  }
  const bad = checkText(texts.join('\n'), blocklist);
  if (bad) throw new Error(`scene "${scene}": the page shows ${bad}; no picture was written`);
}

// checkText applies every rule to a text and says which one it breaks, by
// name or rule number, never the matched text. SHOTS_DEBUG shows the match of
// the two built-in rules only, never of a blocklist rule.
function checkText(text, blocklist) {
  for (const r of FIXED_RULES) {
    const m = r.re.exec(text);
    if (m && process.env.SHOTS_DEBUG) console.log('[shoot] debug:', JSON.stringify(text.slice(Math.max(0, m.index - 40), m.index + 60)));
    if (m) return r.name;
  }
  const lower = text.toLowerCase();
  const host = os.hostname();
  if (host && lower.includes(host.toLowerCase())) return "this machine's host name";
  const home = os.homedir();
  for (const h of [home, home.split('\\').join('/'), home.split('/').join('\\')]) {
    if (h && lower.includes(h.toLowerCase())) return "this machine's home folder";
  }
  for (const r of blocklist) if (r.re.test(text)) return `text that matches blocklist rule ${r.n}`;
  return null;
}

let BLOCKLIST = [];
// checkFiles runs the same rules over the bytes of every file before it is
// uploaded or committed: a canvas (the PDF viewer), an <img> or an SVG shows
// text that is never in the page's innerText.
function checkFiles(files, label) {
  for (const f of files) {
    for (const enc of ['utf8', 'latin1']) {
      const bad = checkText(Buffer.from(f.data).toString(enc), BLOCKLIST);
      if (bad) throw new Error(`seed file "${f.path}" (${label}) contains ${bad}; nothing was uploaded`);
    }
  }
}

// ---------- the licence and the image ----------

function mint(extra) {
  const r = run('go', ['run', '-tags', 'ee', './e2e/mintlicense', ...extra], { cwd: REPO });
  const h = {};
  for (const line of (r.stdout + r.stderr).split(/\r?\n/)) {
    const m = line.match(/^(ROOT_PUBLIC|ROOT_PRIVATE|LICENSE)=(.+)$/);
    if (m) h[m[1]] = m[2].trim();
  }
  if (!h.LICENSE) throw new Error('mintlicense gave no licence');
  return h;
}

function prepareLicense() {
  log('minting a throwaway licence');
  if (opts.skipBuild) {
    // The image bakes in the root it was built with; mint under that same root.
    if (!fs.existsSync(ROOT_CACHE)) throw new Error('--skip-build needs an image built by an earlier run (no saved root)');
    const saved = JSON.parse(fs.readFileSync(ROOT_CACHE, 'utf8'));
    const h = mint(['--root-private', saved.private, '--holder', 'Example Company', '--plan', 'team']);
    return { root: saved.public, license: h.LICENSE };
  }
  const h = mint(['--holder', 'Example Company', '--plan', 'team']);
  fs.writeFileSync(ROOT_CACHE, JSON.stringify({ public: h.ROOT_PUBLIC, private: h.ROOT_PRIVATE }));
  return { root: h.ROOT_PUBLIC, license: h.LICENSE };
}

function buildImage(root) {
  log('building', IMAGE, '(runs both test suites inside; takes a few minutes)');
  run('docker', ['build', '--build-arg', 'EDITION=enterprise', '--build-arg', `LICENSE_ROOTS=${root}`, '--build-arg', 'VERSION=screenshots', '-t', IMAGE, '.'], { cwd: REPO });
}

// ---------- a small SMTP sink for the form's confirmation mail ----------

function startSink() {
  const mails = [];
  const server = createServer((sock) => {
    let data = false, buf = '', cur = '';
    sock.write('220 sink ready\r\n');
    sock.on('data', (chunk) => {
      buf += chunk.toString('latin1');
      for (;;) {
        if (data) {
          const end = buf.indexOf('\r\n.\r\n');
          if (end < 0) return;
          cur = buf.slice(0, end); buf = buf.slice(end + 5); data = false;
          mails.push(cur); sock.write('250 queued\r\n'); continue;
        }
        const nl = buf.indexOf('\r\n');
        if (nl < 0) return;
        const line = buf.slice(0, nl); buf = buf.slice(nl + 2);
        const cmd = line.slice(0, 4).toUpperCase();
        if (cmd === 'EHLO' || cmd === 'HELO') sock.write('250 sink\r\n');
        else if (cmd === 'DATA') { data = true; sock.write('354 go\r\n'); }
        else if (cmd === 'QUIT') { sock.write('221 bye\r\n'); sock.end(); }
        else sock.write('250 ok\r\n');
      }
    });
    sock.on('error', () => {});
  });
  return new Promise((resolve) => server.listen(0, '0.0.0.0', () => resolve({ server, mails, port: server.address().port })));
}

const qpDecode = (s) => s.replace(/=\r?\n/g, '').replace(/=([0-9A-F]{2})/gi, (_, h) => String.fromCharCode(parseInt(h, 16)));

// ---------- the instance ----------

// A plan that allows everything the screenshots show. Admin is half of the
// console's gate; the other half is SITEBIN_ADMIN_ACCOUNTS.
const TIERS = [{
  id: 'studio', label: 'Studio', max_site_bytes: 104857600, max_files: 2000, max_sites: 50,
  webdav: true, git: true, analytics: true, custom_domains: 3, max_expiry_days: 0, max_forms: 5,
  max_zones: 3, sharing: true, trusted: true, admin: true,
}];

function startInstance(license, smtpPort) {
  cleanup();
  const env = {
    SITEBIN_BASE_DOMAIN: BASE,
    SITEBIN_HTTP_ONLY: 'true',
    SITEBIN_ACCOUNT_MODE: 'tiers',
    SITEBIN_DEFAULT_UI: 'workspace',
    SITEBIN_TIERS: JSON.stringify(TIERS),
    SITEBIN_DEFAULT_TIER: 'studio',
    SITEBIN_ADMIN_ACCOUNTS: DEMO_EMAIL,
    SITEBIN_LICENSE_KEY: license,
    SITEBIN_RATE_AUTH_PER_5MIN: '500',
    SITEBIN_FORMS_SMTP_HOST: 'host.docker.internal',
    SITEBIN_FORMS_SMTP_PORT: String(smtpPort),
    SITEBIN_FORMS_SMTP_FROM: 'noreply@example.com',
    SITEBIN_FORMS_SMTP_TLS: 'false',
    SITEBIN_CLEANUP_INTERVAL: '1h',
  };
  // The pending domain is under .example, which has no delegation, so the
  // instance's DNS check ends in its own neutral text and names no real server.
  // (--dns to an unreachable address was tried: it shows a raw "i/o timeout".)
  const args = ['run', '-d', '--name', NAME, '-p', `127.0.0.1:${PORT}:80`, '-v', `${VOLUME}:/data`, '--add-host', 'host.docker.internal:host-gateway'];
  for (const [k, v] of Object.entries(env)) args.push('-e', `${k}=${v}`);
  args.push(IMAGE);
  run('docker', args);
}

// ---------- HTTP to the instance (host header names the virtual host) ----------

async function http(method, p, { host = BASE, headers = {}, body, cookie, session } = {}) {
  const h = { host, 'sec-fetch-site': 'same-origin', ...headers };
  if (cookie) h.cookie = cookie;
  if (session) h['x-sitebin-session'] = '1';
  let payload = body;
  if (body instanceof FormData) { // node:http needs the encoded body and its boundary
    const rs = new Response(body);
    h['content-type'] = rs.headers.get('content-type');
    payload = Buffer.from(await rs.arrayBuffer());
  }
  if (payload !== undefined) h['content-length'] = Buffer.byteLength(payload);
  return new Promise((resolve, reject) => {
    const req = nodeHttp.request({ host: '127.0.0.1', port: PORT, path: p, method, headers: h }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => {
        const text = Buffer.concat(chunks).toString('utf8');
        resolve({ status: res.statusCode, text, json: () => JSON.parse(text), headers: { getSetCookie: () => [].concat(res.headers['set-cookie'] || []), get: (k) => res.headers[k.toLowerCase()] } });
      });
    });
    req.on('error', reject);
    if (payload !== undefined) req.write(payload);
    req.end();
  });
}
const form = (o) => new URLSearchParams(o).toString();
const FORM = { 'content-type': 'application/x-www-form-urlencoded' };
const JSONH = { 'content-type': 'application/json' };

async function waitUp() {
  for (let i = 0; i < 60; i++) {
    try { if ((await http('GET', '/')).status === 200) return; } catch { /* not yet */ }
    await sleep(700);
  }
  throw new Error('the instance did not come up: ' + run('docker', ['logs', NAME], { allowFail: true }).stdout.slice(-1500));
}

// ---------- seeding ----------

async function seed(ctx, sink) {
  const password = randomBytes(12).toString('hex');
  ctx.password = password;
  ctx.email = DEMO_EMAIL;

  let r = await http('POST', '/account/signup', { headers: FORM, body: form({ email: DEMO_EMAIL, password }) });
  if (r.status !== 303) throw new Error(`sign-up gave ${r.status}`);
  ctx.cookie = r.headers.getSetCookie().map((c) => c.split(';')[0]).join('; ');

  const create = async (files, name) => {
    checkFiles(files, name);
    const fd = new FormData();
    for (const f of files) fd.append('files', new Blob([f.data], { type: f.type }), f.path);
    const res = await http('POST', '/api/sites', { cookie: ctx.cookie, session: true, body: fd });
    if (res.status !== 201) throw new Error(`creating "${name}" gave ${res.status}: ${res.text.slice(0, 200)}`);
    const s = res.json();
    const edit = s.edit_url.split('/e/')[1];
    return { id: s.id, edit, password: s.edit_password, viewUrl: s.view_url, name };
  };
  const put = async (site, patch) => {
    const res = await http('PUT', `/api/sites/${site.edit}`, { cookie: ctx.cookie, session: true, headers: JSONH, body: JSON.stringify(patch) });
    if (res.status >= 300) throw new Error(`updating "${site.name}" gave ${res.status}: ${res.text.slice(0, 200)}`);
  };
  const viewHost = (site) => `${site.id}.${BASE}`;

  log('seeding sites');
  // Created oldest first, so the workspace lists them in a natural order.
  ctx.sites = {};
  ctx.sites.report = await create(content.reportSite(), 'Quarterly report');
  await put(ctx.sites.report, { name: 'Quarterly report, Q3', mode: 'viewer', entry_file: 'report.md' });
  ctx.sites.conf = await create(content.confSite(), 'Lakeside Conf');
  await put(ctx.sites.conf, { name: 'Lakeside Conf 2027' });
  ctx.sites.invoice = await create(content.invoicePdf(), 'Invoice');
  await put(ctx.sites.invoice, { name: 'Invoice 2026-014', mode: 'viewer', entry_file: 'invoice-2026-014.pdf' });
  ctx.sites.docs = await create(content.docsSite(), 'Product docs');
  await put(ctx.sites.docs, { name: 'Example product docs', mode: 'viewer', entry_file: '' });
  ctx.sites.handbook = await create(content.handbookSite(), 'Team handbook');
  await put(ctx.sites.handbook, { name: 'Team handbook', mode: 'viewer', entry_file: 'handbook.md' });
  ctx.sites.embed = await create(content.embedSite(ORIGIN), 'Harbor Studio');
  await put(ctx.sites.embed, { name: 'Harbor Studio: send us your files' });
  // The bakery posts its order form to a form key, so it is created first
  // with a placeholder action and then gets its real key.
  const bakery = await create(content.bakerySite('/_sitebin/forms/pending'), 'Northwind Bakery');
  ctx.sites.bakery = bakery;
  await put(bakery, { name: 'Northwind Bakery' });

  // Tags in two groups, with colours.
  log('seeding tags');
  const tagsPage = await http('GET', '/account/tags', { cookie: ctx.cookie });
  const csrf = (tagsPage.text.match(/name="csrf" value="([^"]+)"/) || [])[1];
  if (!csrf) throw new Error('no CSRF token on the tags page');
  for (const [name, color] of [['Area', 'blue'], ['Stage', 'green']]) {
    const g = await http('POST', '/account/tags/groups', { cookie: ctx.cookie, headers: FORM, body: form({ csrf, name, color }) });
    if (g.status >= 400) throw new Error(`creating tag group ${name} gave ${g.status}`);
  }
  const page2 = await http('GET', '/account/tags', { cookie: ctx.cookie });
  const ids = [...page2.text.matchAll(/action="\/account\/tags\/groups\/([^"\/]+)"/g)].map((m) => m[1]);
  const groupIds = [...new Set(ids)];
  if (groupIds.length < 2) throw new Error('could not find the tag group ids');
  const [areaId, statusId] = groupIds;
  const tag = async (site, t, group) => {
    const res = await http('POST', `/account/sites/${site.id}/tags/add`, { cookie: ctx.cookie, headers: FORM, body: form({ csrf, tag: t, group }) });
    if (res.status >= 400) throw new Error(`tagging "${site.name}" gave ${res.status}`);
  };
  await tag(bakery, 'clients', areaId); await tag(bakery, 'live', statusId);
  await tag(ctx.sites.docs, 'product', areaId); await tag(ctx.sites.docs, 'live', statusId);
  await tag(ctx.sites.handbook, 'internal', areaId); await tag(ctx.sites.handbook, 'live', statusId);
  await tag(ctx.sites.report, 'internal', areaId); await tag(ctx.sites.report, 'draft', statusId);
  await tag(ctx.sites.invoice, 'finance', areaId); await tag(ctx.sites.invoice, 'draft', statusId);
  await tag(ctx.sites.embed, 'clients', areaId); await tag(ctx.sites.embed, 'draft', statusId);
  await tag(ctx.sites.conf, 'events', areaId); await tag(ctx.sites.conf, 'live', statusId);

  // Forms: a confirmed form on the bakery, and the page's action pointed at it.
  log('seeding the form');
  const pw = { 'x-edit-password': bakery.password };
  let res = await http('POST', `/api/sites/${bakery.edit}/forms`, { headers: { ...JSONH, ...pw }, body: JSON.stringify({ name: 'Order enquiries', recipient: 'orders@example.com' }) });
  if (res.status !== 201) throw new Error(`creating the form gave ${res.status}: ${res.text.slice(0, 200)}`);
  const fj = res.json();
  const formKey = fj.key || (fj.forms || []).at(-1)?.key;
  if (!formKey) throw new Error('the form response named no key: ' + res.text.slice(0, 200));
  ctx.formKey = formKey;
  // Confirm it, the way the recipient would: the token is in the mail.
  for (let i = 0; i < 30 && !sink.mails.length; i++) await sleep(300);
  const mail = qpDecode(sink.mails.join('\n'));
  const tok = (mail.match(/[?&]t=([A-Za-z0-9_.~-]+)/) || [])[1];
  if (tok) {
    res = await http('POST', '/forms/confirm', { headers: FORM, body: form({ t: tok }) });
    if (res.status >= 400) throw new Error(`confirming the form gave ${res.status}`);
  } else log('warning: no confirmation token in the mail; the form stays pending');
  // Replace the page with one that posts to the real key.
  const fd = new FormData();
  const orderPage = content.bakerySite(`/_sitebin/forms/${formKey}`).filter((f) => f.path === 'order.html');
  checkFiles(orderPage, 'order page');
  for (const f of orderPage) fd.append('files', new Blob([f.data], { type: f.type }), f.path);
  res = await http('POST', `/api/sites/${bakery.edit}/files`, { headers: pw, body: fd });
  if (res.status >= 300) throw new Error(`updating the order page gave ${res.status}: ${res.text.slice(0, 200)}`);

  // A custom domain that has not proven itself yet.
  log('seeding the pending domain');
  res = await http('POST', `/api/sites/${bakery.edit}/domains`, { headers: { ...JSONH, ...pw }, body: JSON.stringify({ domain: 'www.northwind-bakery.example' }) });
  if (res.status !== 202) throw new Error(`the domain claim gave ${res.status}: ${res.text.slice(0, 200)}`);

  // Analytics: a week and a half of history through the Umami importer (it
  // must come first: it never overwrites Sitebin's own records), then on.
  log('seeding analytics');
  const events = analyticsEvents(viewHost(bakery));
  const tmp = path.join(os.tmpdir(), 'sitebin-shots-events.jsonl');
  fs.writeFileSync(tmp, events);
  run('docker', ['cp', tmp, `${NAME}:/tmp/events.jsonl`]);
  fs.rmSync(tmp, { force: true });
  const imp = run('docker', ['exec', NAME, 'sitebin', 'analytics', 'import-umami', bakery.id, '/tmp/events.jsonl']);
  log('imported', (imp.stdout.match(/"records":\s*(\d+)/) || [])[1] || '?', 'records');
  res = await http('PUT', `/api/sites/${bakery.edit}/analytics`, { headers: { ...JSONH, ...pw }, body: JSON.stringify({ enabled: true }) });
  if (res.status !== 200) throw new Error(`enabling analytics gave ${res.status}: ${res.text.slice(0, 200)}`);
  const chrome = 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36';
  for (const p of ['/', '/', '/menu.html', '/order.html', '/']) {
    await http('GET', p, { host: viewHost(bakery), headers: { 'user-agent': chrome, accept: 'text/html', 'sec-fetch-dest': 'document', 'sec-fetch-mode': 'navigate', 'sec-fetch-site': 'none' } });
  }

  // Git: a small history pushed with a real git client.
  log('seeding the git repository');
  pushHistory(bakery);

  // A real submission through the form (it is mailed, nothing is stored).
  await http('POST', `/_sitebin/forms/${formKey}`, { host: viewHost(bakery), headers: { ...FORM, accept: 'application/json' }, body: form({ name: 'Jamie Rivers', email: 'jamie@example.com', message: 'Two country sourdough, please.' }) });
}

// Deterministic pseudo-random numbers, so a run gives the same picture shape.
function lcg(seed) { let s = seed; return () => (s = (s * 1664525 + 1013904223) % 4294967296) / 4294967296; }

function analyticsEvents(hostname) {
  const rnd = lcg(7);
  const pick = (a) => a[Math.floor(rnd() * a.length)];
  const lines = [];
  const pages = [['/', 'Northwind Bakery'], ['/menu.html', 'Menu - Northwind Bakery'], ['/order.html', 'Order - Northwind Bakery']];
  const refs = ['search.example', 'lookup.example', 'news.example.org', 'newsletter.example.net', '', '', ''];
  const browsers = [['chrome', 'Windows 10', 'desktop', '1920x1080'], ['safari', 'iOS', 'mobile', '390x844'], ['firefox', 'Linux', 'desktop', '1536x864'], ['edge', 'Windows 11', 'desktop', '1920x1080']];
  const countries = ['AT', 'DE', 'DE', 'US', 'GB', 'FR', 'NL'];
  const now = Date.now();
  const days = 12;
  for (let d = days; d >= 1; d--) {
    const weekday = new Date(now - d * 86400000).getUTCDay();
    const visitors = Math.round((weekday === 0 || weekday === 6 ? 26 : 18) + rnd() * 10 + (days - d) * 1.4);
    for (let v = 0; v < visitors; v++) {
      const sid = randomBytes(8).toString('hex'), vid = randomBytes(8).toString('hex');
      const [br, os_, dev, scr] = pick(browsers);
      const ref = pick(refs), country = pick(countries);
      let t = now - d * 86400000 + (8 + rnd() * 12) * 3600000;
      const n = 1 + Math.floor(rnd() * 3);
      for (let i = 0; i < n; i++) {
        const [p, title] = i === 0 ? pages[0] : pick(pages);
        lines.push(JSON.stringify({
          created_at: new Date(t).toISOString(), event_type: 1, event_name: null, hostname, url_path: p, url_query: null,
          referrer_domain: i === 0 ? ref : '', referrer_path: '', page_title: title, tag: null, visit_id: vid, session_id: sid,
          utm_source: null, utm_medium: null, utm_campaign: null, utm_content: null, utm_term: null,
          gclid: null, fbclid: null, msclkid: null, ttclid: null, li_fat_id: null, twclid: null,
          browser: br, os: os_, device: dev, screen: scr, language: 'en-US', country, region: null, city: null, event_data: null,
        }));
        t += 20000 + rnd() * 90000;
      }
      if (rnd() < 0.12) {
        lines.push(JSON.stringify({
          created_at: new Date(t).toISOString(), event_type: 2, event_name: 'order-sent', hostname, url_path: '/order.html', url_query: null,
          referrer_domain: '', referrer_path: '', page_title: 'Order - Northwind Bakery', tag: null, visit_id: vid, session_id: sid,
          utm_source: null, utm_medium: null, utm_campaign: null, utm_content: null, utm_term: null,
          gclid: null, fbclid: null, msclkid: null, ttclid: null, li_fat_id: null, twclid: null,
          browser: br, os: os_, device: dev, screen: scr, language: 'en-US', country, region: null, city: null, event_data: { items: 2 },
        }));
      }
    }
  }
  lines.sort();
  return lines.join('\n') + '\n';
}

function pushHistory(site) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'sitebin-shots-git-'));
  const emptyCfg = path.join(dir, 'empty.gitconfig');
  fs.writeFileSync(emptyCfg, '');
  const work = path.join(dir, 'work');
  fs.mkdirSync(work);
  const baseEnv = { GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: emptyCfg, GIT_TERMINAL_PROMPT: '0' };
  const git = (args, env = {}) => run('git', ['-c', 'credential.helper=', '-c', 'core.autocrlf=false', ...args], { cwd: work, env: { ...baseEnv, ...env } });
  try {
    git(['init', '-q', '-b', 'main']);
    const history = content.bakeryHistory();
    history.forEach(([msg, files], i) => {
      checkFiles(Object.entries(files).map(([p, d]) => ({ path: p, data: Buffer.from(d) })), 'git history');
      for (const [f, text] of Object.entries(files)) fs.writeFileSync(path.join(work, f), text);
      const when = new Date(Date.now() - (history.length - i) * 2 * 86400000 - 3600000).toISOString();
      const who = i % 3 === 2 ? ['Sam Ortega', 'sam@example.com'] : ['Alex Demo', 'demo@example.com'];
      git(['add', '-A']);
      git(['commit', '-q', '-m', msg], { GIT_AUTHOR_NAME: who[0], GIT_AUTHOR_EMAIL: who[1], GIT_COMMITTER_NAME: who[0], GIT_COMMITTER_EMAIL: who[1], GIT_AUTHOR_DATE: when, GIT_COMMITTER_DATE: when });
    });
    // The host name travels as a header; the instance answers on 127.0.0.1.
    const remote = `http://drop:${site.password}@127.0.0.1:${PORT}/git/${site.edit}.git`;
    git(['-c', `http.extraHeader=Host: ${BASE}`, 'push', '-q', remote, 'main']);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

// ---------- the pictures ----------

const VIEWPORTS = { desktop: { width: 1280, height: 900 }, phone: { width: 360, height: 780 } };

async function signIn(context, ctx) {
  const page = await context.newPage();
  await page.goto(`${ORIGIN}/account/login`);
  await page.fill('input[name=email]', ctx.email);
  await page.fill('input[name=password]', ctx.password);
  await Promise.all([page.waitForURL((u) => !u.pathname.startsWith('/account/login')), page.click('form[action="/account/login"] button[type=submit], form button[type=submit]')]);
  await page.close();
}

async function shoot(browser, ctx, blocklist) {
  // Pictures go to a temp folder first; commitStage moves them in only when
  // the whole run succeeded, so a failed run leaves no partial set.
  fs.mkdirSync(STAGE, { recursive: true });
  const written = [];
  const list = scenes.filter((s) => !opts.only || opts.only.includes(s.name));
  const contexts = {};
  for (const scene of list) {
    const vp = scene.phone ? 'phone' : 'desktop';
    if (!contexts[vp]) {
      contexts[vp] = await browser.newContext({ viewport: VIEWPORTS[vp], deviceScaleFactor: 1, reducedMotion: 'reduce', locale: 'en-GB', timezoneId: 'UTC', ...(scene.phone ? { isMobile: true, hasTouch: true } : {}) });
      await signIn(contexts[vp], ctx);
    }
    const page = await contexts[vp].newPage();
    log('scene', scene.name);
    try {
      await scene.run(page, { ...ctx, origin: ORIGIN, base: BASE, sleep });
      await page.waitForLoadState('networkidle').catch(() => {});
      await sleep(scene.settle ?? 500);
      await page.evaluate(() => window.scrollTo(0, 0));
      await assertSynthetic(page, scene.name, blocklist);
      const nn = String(scene.n).padStart(2, '0');
      const base = `${nn}-${scene.name}`;
      const shots = scene.phone
        ? [[`${base}-360.png`, { fullPage: true, animations: 'disabled' }]]
        : [[`${base}-1280-top.png`, { fullPage: false, animations: 'disabled' }], [`${base}-1280.png`, { fullPage: true, animations: 'disabled' }]];
      const bufs = [];
      for (const [name, o] of shots) {
        // The app's pages scroll inside the window, so a full-page capture is
        // one screen; a scene that says `tall` takes its full picture in a
        // window of that height instead.
        const tall = scene.tall && name.endsWith('-1280.png');
        if (tall) { await page.setViewportSize({ width: 1280, height: scene.tall }); await sleep(900); }
        bufs.push([name, await page.screenshot(o)]);
        if (tall) await page.setViewportSize(VIEWPORTS.desktop);
      }
      for (const [name, buf] of bufs) { fs.writeFileSync(path.join(STAGE, name), buf); written.push(name); }
    } finally {
      await page.close();
    }
  }
  return written;
}

// commitStage puts a successful run's pictures in place. A full run replaces
// the whole set; a SHOTS_ONLY run replaces only the files it took.
function commitStage(files) {
  fs.mkdirSync(OUT, { recursive: true });
  if (!opts.only) for (const f of fs.readdirSync(OUT)) if (/^\d\d-.*\.png$/.test(f)) fs.rmSync(path.join(OUT, f));
  for (const f of files) fs.copyFileSync(path.join(STAGE, f), path.join(OUT, f));
}

function copyToWebsite(files) {
  if (!opts.website) return;
  const dest = path.join(opts.website, 'public', 'assets', 'screenshots');
  fs.mkdirSync(dest, { recursive: true });
  for (const f of files) fs.copyFileSync(path.join(OUT, f), path.join(dest, f));
  log('copied', files.length, 'files to', dest);
}

// ---------- main ----------

async function main() {
  const blocklist = loadBlocklist(opts.blocklist);
  BLOCKLIST = blocklist;
  const { root, license } = prepareLicense();
  if (!opts.skipBuild) buildImage(root);
  else if (run('docker', ['image', 'inspect', IMAGE], { allowFail: true }).status !== 0) throw new Error(`${IMAGE} does not exist; run once without --skip-build`);

  const sink = await startSink();
  let browser;
  try {
    startInstance(license, sink.port);
    await waitUp();
    const ctx = {};
    await seed(ctx, sink);
    browser = await chromium.launch({ channel: 'chromium', args: [`--host-resolver-rules=MAP *.example 127.0.0.1:${PORT}`] });
    const written = await shoot(browser, ctx, blocklist);
    commitStage(written);
    copyToWebsite(written);
    log('wrote', written.length, 'pictures');
    if (opts.keep) log(`kept: ${ORIGIN} (127.0.0.1:${PORT}); sign in as ${ctx.email} with the throwaway password ${ctx.password}`);
  } finally {
    if (browser) await browser.close().catch(() => {});
    sink.server.close();
    fs.rmSync(STAGE, { recursive: true, force: true });
    if (!opts.keep) cleanup();
  }
}

// An interrupted run (Ctrl-C, a stopped CI job) removes the container too.
for (const sig of ['SIGINT', 'SIGTERM']) {
  process.on(sig, () => {
    console.error(`[shoot] ${sig}: cleaning up`);
    fs.rmSync(STAGE, { recursive: true, force: true });
    if (!opts.keep) cleanup();
    process.exit(130);
  });
}

main().then(() => process.exit(0), (e) => { console.error('[shoot] FAILED:', e.message); process.exit(1); });
