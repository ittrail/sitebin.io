// The scene list is the single source of the picture names: a 1280 scene
// writes NN-<name>-1280.png (the whole page) and NN-<name>-1280-top.png (the
// first screen); a phone scene writes NN-<name>-360.png. Pages that quote
// these names (the docs, the README) must follow this list.
//
// Each scene's run(page, c) navigates to its state with real clicks and URLs;
// nothing is faked in the page. c holds the origin, the seeded sites
// (c.sites.<key> with id, edit and password) and the form key.

const viewUrl = (c, site, p = '/') => `http://${site.id}.${c.base}${p}`;
const editUrl = (c, site, hash = '') => `${c.origin}/e/${site.edit}${hash}`;
const tab = async (page, name) => {
  await page.waitForSelector(`#ws-tabs button[data-go="${name}"]`);
  await page.click(`#ws-tabs button[data-go="${name}"]`);
};

export const scenes = [
  {
    n: 1, name: 'drop', page: 'the start page', shows: 'the claim ticket after dropping a file',
    run: async (page, c) => {
      await page.goto(`${c.origin}/`);
      const input = page.locator('sitebin-drop input[type=file]').first();
      await input.setInputFiles({ name: 'index.html', mimeType: 'text/html', buffer: Buffer.from('<h1>Pop-up market</h1><p>Saturday, 10:00 to 16:00, Harbor Square.</p>') });
      await page.getByRole('button', { name: /publish site/i }).click();
      await page.waitForSelector('#done:not(.hidden)');
    },
  },
  {
    n: 2, name: 'viewer', page: 'a viewer site', shows: 'a Markdown document in the file viewer',
    run: async (page, c) => { await page.goto(viewUrl(c, c.sites.handbook)); await page.waitForSelector('h1'); },
  },
  {
    n: 3, name: 'viewer-pdf', page: 'a viewer site', shows: 'a PDF in the file viewer',
    run: async (page, c) => { await page.goto(viewUrl(c, c.sites.invoice)); await c.sleep(1500); },
  },
  {
    n: 4, name: 'file-list', page: 'a viewer site', shows: 'the explorer-style file list with folders',
    run: async (page, c) => { await page.goto(viewUrl(c, c.sites.docs, '/#/guides/')); await page.waitForSelector('text=getting-started.md'); },
  },
  {
    n: 5, name: 'edit', tall: 1000, page: 'the site page, Files tab', shows: 'a site\'s files, managed in the browser',
    run: async (page, c) => { await page.goto(editUrl(c, c.sites.bakery, '#files')); await tab(page, 'files'); await c.sleep(800); },
  },
  {
    n: 6, name: 'workspace', tall: 1000, page: 'the workspace', shows: 'all sites in one table, with tags and status',
    run: async (page, c) => { await page.goto(`${c.origin}/account#/sites`); await page.waitForSelector('table tbody tr'); },
  },
  {
    n: 7, name: 'domain-pending', tall: 1000, page: 'the site page, Addresses tab', shows: 'a custom domain waiting for its DNS record',
    run: async (page, c) => { await page.goto(editUrl(c, c.sites.bakery)); await tab(page, 'addresses'); await c.sleep(800); },
  },
  {
    n: 8, name: 'forms', tall: 1000, page: 'the site page, Forms tab', shows: 'an email form with a confirmed recipient',
    run: async (page, c) => { await page.goto(editUrl(c, c.sites.bakery)); await tab(page, 'forms'); await c.sleep(800); },
  },
  {
    n: 9, name: 'analytics', tall: 1880, page: 'the site page, Analytics tab', shows: 'visitors, pages and sources over two weeks',
    run: async (page, c) => { await page.goto(editUrl(c, c.sites.bakery)); await tab(page, 'analytics'); await c.sleep(1500); },
  },
  {
    n: 10, name: 'git', tall: 1500, page: 'the site page, Git tab', shows: 'a site\'s repository, its history and clone address',
    run: async (page, c) => { await page.goto(editUrl(c, c.sites.bakery)); await tab(page, 'git'); await c.sleep(1500); },
  },
  {
    n: 11, name: 'admin-console', tall: 1000, page: 'the workspace, operator section', shows: 'the instance register for the operator',
    run: async (page, c) => { await page.goto(`${c.origin}/account#/register`); await c.sleep(1000); },
  },
  {
    n: 12, name: 'not-found', page: 'a site address', shows: 'the page for an address that does not exist',
    run: async (page, c) => { await page.goto(viewUrl(c, c.sites.bakery, '/no-such-page')); },
  },
  {
    n: 13, name: 'embed', page: 'a page that embeds the drop area', shows: 'the drop component on a foreign page, in demo mode',
    run: async (page, c) => {
      await page.goto(viewUrl(c, c.sites.embed));
      await page.locator('sitebin-drop input[type=file]').first().setInputFiles({ name: 'brief.html', mimeType: 'text/html', buffer: Buffer.from('<h1>Brief</h1>') });
      await c.sleep(500);
    },
  },
  {
    n: 14, name: 'phone', phone: true, page: 'a viewer site on a phone', shows: 'the same Markdown document at 360 pixels',
    run: async (page, c) => { await page.goto(viewUrl(c, c.sites.handbook)); await page.waitForSelector('h1'); },
  },
];
