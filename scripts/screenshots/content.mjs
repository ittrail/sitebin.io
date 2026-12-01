// The invented content the screenshots show. Every brand, person and address
// here is made up; addresses end in example.com / .net / .org (RFC 2606).

const enc = (s) => Buffer.from(s, 'utf8');
const f = (path, text, type) => ({ path, data: typeof text === 'string' ? enc(text) : text, type });

// ---------- Northwind Bakery: a small static site ----------

const bakeryCss = `:root{--ink:#3b2a20;--cream:#fff7ec;--crust:#c8793a;--wheat:#f1d9b5}
*{box-sizing:border-box}body{margin:0;font:17px/1.6 Georgia,serif;color:var(--ink);background:var(--cream)}
header{display:flex;align-items:center;justify-content:space-between;padding:18px 48px;background:var(--wheat)}
header b{font-size:22px;letter-spacing:.04em}nav a{margin-left:26px;color:var(--ink);text-decoration:none;border-bottom:2px solid transparent}
nav a:hover,nav a.on{border-color:var(--crust)}
.hero{display:grid;grid-template-columns:1.1fr 1fr;gap:40px;align-items:center;padding:56px 48px}
.hero h1{font-size:50px;line-height:1.1;margin:0 0 16px}.hero p{max-width:34em}
.btn{display:inline-block;margin-top:14px;padding:12px 24px;background:var(--crust);color:#fff;text-decoration:none;border-radius:999px}
.hero img{width:100%;border-radius:18px}
.cards{display:grid;grid-template-columns:repeat(3,1fr);gap:24px;padding:0 48px 56px}
.card{background:#fff;border-radius:14px;padding:22px;box-shadow:0 2px 10px rgba(59,42,32,.08)}
.card h3{margin:0 0 6px}.card span{color:var(--crust);font-weight:bold}
footer{padding:22px 48px;background:var(--ink);color:var(--wheat);font-size:14px}
form{max-width:520px;padding:0 48px 56px}label{display:block;margin:14px 0 4px}
input,textarea,select{width:100%;padding:10px;border:1px solid #d9c3a4;border-radius:8px;font:inherit;background:#fff}
`;

const heroSvg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 440"><defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#f6c98f"/><stop offset="1" stop-color="#e59a52"/></linearGradient></defs><rect width="640" height="440" fill="#f1d9b5"/><ellipse cx="320" cy="360" rx="250" ry="38" fill="#d9b88a"/><path d="M110 300c0-110 90-190 210-190s210 80 210 190c0 30-30 50-70 50H180c-40 0-70-20-70-50z" fill="url(#g)"/><g stroke="#b9692c" stroke-width="10" stroke-linecap="round" fill="none"><path d="M215 170l40 70"/><path d="M290 140l30 100"/><path d="M370 150l-10 90"/><path d="M440 185l-40 55"/></g><circle cx="150" cy="90" r="6" fill="#fff7ec"/><circle cx="520" cy="70" r="9" fill="#fff7ec"/><circle cx="560" cy="130" r="5" fill="#fff7ec"/></svg>`;

const page = (title, on, body) => `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>${title}</title><link rel="stylesheet" href="style.css"></head><body>
<header><b>Northwind Bakery</b><nav><a href="index.html"${on === 'home' ? ' class="on"' : ''}>Home</a><a href="menu.html"${on === 'menu' ? ' class="on"' : ''}>Menu</a><a href="order.html"${on === 'order' ? ' class="on"' : ''}>Order</a></nav></header>
${body}
<footer>Northwind Bakery · 12 Example Lane · hello@example.com</footer></body></html>`;

export function bakerySite(formAction) {
  return [
    f('index.html', page('Northwind Bakery', 'home', `<section class="hero"><div><h1>Bread baked before sunrise.</h1><p>Sourdough, rye and seeded loaves from a family oven. Order by 6 pm, collect fresh the next morning.</p><a class="btn" href="order.html">Order for tomorrow</a></div><img src="hero.svg" alt="A round loaf of sourdough"></section>
<section class="cards"><div class="card"><h3>Country sourdough</h3><p>Slow-risen for 24 hours.</p><span>EUR 5.20</span></div><div class="card"><h3>Seeded rye</h3><p>Sunflower, flax and pumpkin seeds.</p><span>EUR 5.80</span></div><div class="card"><h3>Cardamom buns</h3><p>Six to a box, still warm.</p><span>EUR 7.50</span></div></section>`), 'text/html'),
    f('menu.html', page('Menu - Northwind Bakery', 'menu', `<section class="hero"><div><h1>This week's menu</h1><p>Loaves, buns and a few sweet things. Everything is baked in small batches, so some days sell out early.</p></div><img src="hero.svg" alt=""></section>`), 'text/html'),
    f('order.html', page('Order - Northwind Bakery', 'order', `<section class="hero"><div><h1>Order for tomorrow</h1><p>Tell us what you would like and when you will come by.</p></div></section>
<form method="post" action="${formAction}"><label>Your name</label><input name="name" value="" placeholder="Jamie Rivers"><label>Email</label><input name="email" type="email" placeholder="jamie@example.com"><label>Your order</label><textarea name="message" rows="4" placeholder="Two country sourdough, one box of buns"></textarea><p><button class="btn" type="submit" style="border:0">Send order</button></p><input type="text" name="_gotcha" style="display:none" tabindex="-1" autocomplete="off"></form>`), 'text/html'),
    f('style.css', bakeryCss, 'text/css'),
    f('hero.svg', heroSvg, 'image/svg+xml'),
  ];
}

// The commits pushed to the bakery's repository: [message, files]
export function bakeryHistory() {
  return [
    ['feat: first page with the weekly loaves', { 'index.html': '<h1>Northwind Bakery</h1>\n<p>Bread baked before sunrise.</p>\n', 'style.css': 'body{font-family:Georgia,serif}\n' }],
    ['feat: add the menu page', { 'menu.html': '<h1>Menu</h1>\n<ul><li>Country sourdough</li><li>Seeded rye</li></ul>\n' }],
    ['style: warm colours and a round hero picture', { 'style.css': 'body{font-family:Georgia,serif;background:#fff7ec;color:#3b2a20}\n.hero{border-radius:18px}\n', 'hero.svg': heroSvg }],
    ['feat: cardamom buns on the menu', { 'menu.html': '<h1>Menu</h1>\n<ul><li>Country sourdough</li><li>Seeded rye</li><li>Cardamom buns</li></ul>\n' }],
    ['feat: order form posts to the bakery inbox', { 'order.html': '<h1>Order for tomorrow</h1>\n<form method="post"><input name="name"><textarea name="message"></textarea></form>\n' }],
    ['fix: menu prices use a decimal point', { 'menu.html': '<h1>Menu</h1>\n<ul><li>Country sourdough EUR 5.20</li><li>Seeded rye EUR 5.80</li><li>Cardamom buns EUR 7.50</li></ul>\n' }],
  ];
}

// ---------- Team handbook: Markdown in the viewer ----------

export function handbookSite() {
  const md = `# Team handbook

Welcome to **Example Company**. This page is the short version of how we work together.

## Working hours

We are a distributed team. Core hours are **10:00 to 15:00** in your own time zone; outside them, work whenever suits you.

| Meeting | When | Where |
|---|---|---|
| Stand-up | Mon-Thu, 10:15 | Video call |
| Planning | Every other Monday | Video call |
| Show and tell | Friday, 14:00 | The big room |

## Shipping a change

1. Open a branch and describe the change in one sentence.
2. Ask one teammate for a review.
3. Merge when the checks are green.
4. Say what you shipped in the team channel.

> A small change that ships today beats a perfect one that ships next month.

## Where things live

- Designs: the shared design folder
- Runbooks: \`ops/runbooks/\`
- Questions: **#ask-anything** in the team chat, or write to team@example.com

\`\`\`sh
# set up your machine
make setup && make test
\`\`\`
`;
  return [
    f('handbook.md', md, 'text/markdown'),
    f('onboarding.md', '# Your first week\n\nDay one: accounts and laptop. Day two: pair with a teammate. By Friday you will have shipped something small.\n', 'text/markdown'),
  ];
}

// ---------- Invoice: a PDF in the viewer ----------

// A one-page PDF written by hand: no library, so the repository stays small.
export function invoicePdf() {
  const lines = [
    ['F2', 26, 72, 740, 'Invoice 2026-014'],
    ['F1', 12, 72, 714, 'Example Company GmbH'],
    ['F1', 12, 72, 698, '12 Example Lane, 1000 Exampleton'],
    ['F1', 12, 360, 740, 'Date: 1 December 2026'],
    ['F1', 12, 360, 724, 'Due: 15 December 2026'],
    ['F1', 12, 72, 640, 'Billed to'],
    ['F2', 12, 72, 624, 'Northwind Bakery'],
    ['F1', 12, 72, 608, '12 Example Lane, 2000 Sampletown'],
    ['F2', 12, 72, 560, 'Description'],
    ['F2', 12, 380, 560, 'Qty'],
    ['F2', 12, 440, 560, 'Amount'],
    ['F1', 12, 72, 536, 'Website design and set-up'],
    ['F1', 12, 380, 536, '1'],
    ['F1', 12, 440, 536, 'EUR 1,200.00'],
    ['F1', 12, 72, 516, 'Monthly hosting, December'],
    ['F1', 12, 380, 516, '1'],
    ['F1', 12, 440, 516, 'EUR 29.00'],
    ['F2', 14, 380, 470, 'Total'],
    ['F2', 14, 440, 470, 'EUR 1,229.00'],
    ['F1', 11, 72, 120, 'Please pay by bank transfer to the account named on your order. Thank you!'],
  ];
  const esc = (s) => s.replace(/([\\()])/g, '\\$1');
  const stream = lines.map(([fn, sz, x, y, t]) => `BT /${fn} ${sz} Tf ${x} ${y} Td (${esc(t)}) Tj ET`).join('\n') + '\n72 680 m 540 680 l S\n72 548 m 540 548 l S\n';
  const objs = [
    '<< /Type /Catalog /Pages 2 0 R >>',
    '<< /Type /Pages /Kids [3 0 R] /Count 1 >>',
    '<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R /F2 6 0 R >> >> >>',
    `<< /Length ${stream.length} >>\nstream\n${stream}endstream`,
    '<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>',
    '<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold >>',
  ];
  let out = '%PDF-1.4\n';
  const offs = [];
  objs.forEach((o, i) => { offs.push(out.length); out += `${i + 1} 0 obj\n${o}\nendobj\n`; });
  const xref = out.length;
  out += `xref\n0 ${objs.length + 1}\n0000000000 65535 f \n` + offs.map((o) => String(o).padStart(10, '0') + ' 00000 n \n').join('');
  out += `trailer\n<< /Size ${objs.length + 1} /Root 1 0 R >>\nstartxref\n${xref}\n%%EOF\n`;
  return [f('invoice-2026-014.pdf', Buffer.from(out, 'latin1'), 'application/pdf')];
}

// ---------- Product docs: a folder tree for the file list ----------

export function docsSite() {
  const md = (t, body) => `# ${t}\n\n${body}\n`;
  return [
    f('README.md', md('Example Docs', 'Guides, the API reference and release notes for the Example product.'), 'text/markdown'),
    f('changelog.md', md('Changelog', '## 2.4.0\n\n- Faster search\n- Dark mode\n\n## 2.3.1\n\n- Fixes a crash on empty projects\n'), 'text/markdown'),
    f('guides/getting-started.md', md('Getting started', 'Install the app, create a project, invite your team.'), 'text/markdown'),
    f('guides/projects.md', md('Projects', 'A project holds your files and your team.'), 'text/markdown'),
    f('guides/sharing.md', md('Sharing', 'Share a project with a link or by email.'), 'text/markdown'),
    f('guides/advanced/automation.md', md('Automation', 'Run a task whenever a file changes.'), 'text/markdown'),
    f('guides/advanced/webhooks.md', md('Webhooks', 'Send an event to your own server.'), 'text/markdown'),
    f('api/overview.md', md('API overview', 'The API speaks JSON over HTTPS.'), 'text/markdown'),
    f('api/authentication.md', md('Authentication', 'Send your token in the Authorization header.'), 'text/markdown'),
    f('api/projects.json', JSON.stringify({ projects: [{ id: 'p_101', name: 'Launch plan' }, { id: 'p_102', name: 'Help centre' }] }, null, 2) + '\n', 'application/json'),
    f('assets/logo.svg', `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 96 96"><rect width="96" height="96" rx="20" fill="#2f6f6a"/><path d="M26 64V32l22 20 22-20v32" fill="none" stroke="#fff" stroke-width="8" stroke-linecap="round" stroke-linejoin="round"/></svg>`, 'image/svg+xml'),
    f('assets/images/architecture.svg', `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 480 200"><rect width="480" height="200" fill="#f4f7f6"/><g fill="#2f6f6a"><rect x="30" y="70" width="110" height="60" rx="8"/><rect x="185" y="70" width="110" height="60" rx="8"/><rect x="340" y="70" width="110" height="60" rx="8"/></g><g stroke="#2f6f6a" stroke-width="3"><path d="M140 100h45"/><path d="M295 100h45"/></g><g fill="#fff" font-family="sans-serif" font-size="16" text-anchor="middle"><text x="85" y="106">App</text><text x="240" y="106">API</text><text x="395" y="106">Storage</text></g></svg>`, 'image/svg+xml'),
    f('assets/images/team.svg', `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 320 180"><rect width="320" height="180" fill="#fdf2e0"/><g fill="#c8793a"><circle cx="90" cy="80" r="30"/><circle cx="160" cy="80" r="30"/><circle cx="230" cy="80" r="30"/></g></svg>`, 'image/svg+xml'),
    f('LICENSE.txt', 'These example docs are invented for a demonstration. Copy them freely.\n', 'text/plain'),
  ];
}

// ---------- Lakeside Conf: a conference landing page ----------

export function confSite() {
  return [
    f('index.html', `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Lakeside Conf 2027</title><style>
body{margin:0;font:18px/1.6 system-ui,sans-serif;color:#10243a;background:#eaf3fb}
.hero{padding:80px 48px;background:linear-gradient(135deg,#0f3d63,#2a7fb8);color:#fff}
.hero h1{font-size:56px;margin:0}.hero p{font-size:22px;max-width:30em}
.grid{display:grid;grid-template-columns:repeat(3,1fr);gap:20px;padding:40px 48px}
.t{background:#fff;border-radius:12px;padding:20px;box-shadow:0 2px 8px rgba(16,36,58,.1)}
.t small{color:#2a7fb8;font-weight:bold}</style></head><body>
<section class="hero"><h1>Lakeside Conf 2027</h1><p>Two days of talks about building small, useful software. 14-15 May, by the lake.</p></section>
<section class="grid"><div class="t"><small>Thu 10:00</small><h3>Keynote: small is beautiful</h3><p>Robin Hale</p></div><div class="t"><small>Thu 14:00</small><h3>Shipping on Fridays</h3><p>Sam Ortega</p></div><div class="t"><small>Fri 11:00</small><h3>Docs people actually read</h3><p>Priya Nair</p></div></section>
</body></html>`, 'text/html'),
  ];
}

// ---------- Quarterly report: a viewer site with a table and a chart ----------

export function reportSite() {
  return [
    f('report.md', `# Quarterly report, Q3\n\nRevenue grew **12 %** over the second quarter. The two main drivers were new customers and fewer cancellations.\n\n| Region | Revenue (EUR) | Change |\n|---|---:|---:|\n| North | 412,000 | +9 % |\n| South | 268,000 | +15 % |\n| West | 190,000 | +11 % |\n\n## Next quarter\n\n- Launch the annual plan\n- Hire two support engineers\n`, 'text/markdown'),
    f('figures.csv', 'region,q2,q3\nNorth,378000,412000\nSouth,233000,268000\nWest,171000,190000\n', 'text/csv'),
  ];
}

// ---------- The embed page ----------

export function embedSite(instanceOrigin) {
  return [
    f('index.html', `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Send us your files - Harbor Studio</title><style>
body{margin:0;font:17px/1.6 system-ui,sans-serif;color:#e8ecf2;background:#0d1424}
header{padding:20px 48px;background:#080d18;color:#f6f4ef;font-weight:bold;letter-spacing:.05em}
main{max-width:760px;margin:0 auto;padding:40px 24px}h1{font-size:38px;margin:0 0 10px}
.note{color:#97a3b6}</style></head><body><header>HARBOR STUDIO</header><main>
<h1>Send us your files</h1><p class="note">Drop your brief, logo and photos here. We will put them online as a draft site and write back the same day.</p>
<script src="${instanceOrigin}/_sitebin/embed.js" defer></script>
<sitebin-drop instance="${instanceOrigin}" demo no-domains></sitebin-drop>
</main></body></html>`, 'text/html'),
  ];
}

export const flyer = () => [f('index.html', `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Pop-up market</title><style>body{margin:0;font:20px/1.5 system-ui,sans-serif;background:#fff3c4;color:#4a3b00;text-align:center;padding:60px 20px}h1{font-size:54px;margin:0}</style></head><body><h1>Pop-up market</h1><p>Saturday, 10:00 to 16:00 · Harbor Square<br>Fresh bread, flowers and music.</p></body></html>`, 'text/html')];
