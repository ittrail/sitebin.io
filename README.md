# Sitebin

Drop files, get a website. Sitebin publishes what you upload, from the browser, a script or
an AI agent, on a public address of its own, and hands back a claim ticket to manage it. A
site is either a real static web server (HTML apps, static sites, single-page apps) or a
file viewer that shows PDF, Markdown, DOCX, CSV, notebooks, images, video and code in the
browser. It runs as one container, Caddy and a Go backend, with the file system as its
database: a folder and a `meta.json` per site, all in one volume.

**Documentation:** <https://sitebin.io/docs/> ·
[Quickstart](https://sitebin.io/docs/quickstart/) ·
[Configuration](https://sitebin.io/docs/configuration/) · [API](https://sitebin.io/docs/api/) ·
[MCP](https://sitebin.io/docs/mcp/) · [Custom domains](https://sitebin.io/docs/custom-domains/) ·
[Enterprise](https://sitebin.io/docs/enterprise/)

## What it looks like

<p>
  <a href="docs/assets/screenshots/01-drop-1280.png"><img src="docs/assets/screenshots/01-drop-1280-top.png" alt="The start page right after a drop: the claim ticket with the new site's view URL, edit URL and edit password, and the warning that the password is shown only once" width="49%"></a>
  <a href="docs/assets/screenshots/02-viewer-1280.png"><img src="docs/assets/screenshots/02-viewer-1280-top.png" alt="A Markdown team handbook of an invented company in the file viewer, with headings, a table of meetings and a numbered list, and buttons for the file list and the download in the top bar" width="49%"></a>
</p>
<p>
  <a href="docs/assets/screenshots/05-edit-1280.png"><img src="docs/assets/screenshots/05-edit-1280-top.png" alt="The page of the site Northwind Bakery, Files tab: its five files with Edit and Delete buttons, a drop zone to add or replace files, and the site's type, size, visitors and expiry at the top" width="49%"></a>
  <a href="docs/assets/screenshots/06-workspace-1280.png"><img src="docs/assets/screenshots/06-workspace-1280-top.png" alt="The workspace's list of sites of a demo account: eight sites with status, address, type, tags and visitors, tag groups in the sidebar, and a notice that one custom domain waits for its DNS record" width="49%"></a>
</p>

Each picture shows the top of a page and opens the whole page. The lower two are the
Enterprise edition's workspace; a community instance manages a site on its edit page. The
handbook again, at phone width:

<p>
  <a href="docs/assets/screenshots/14-phone-360.png"><img src="docs/assets/screenshots/14-phone-360.png" alt="The same Markdown handbook in the file viewer at phone width, its table and lists wrapped to the narrow screen" width="240"></a>
</p>

Every picture shows synthetic data from a throwaway instance: invented sites, names and
addresses.

## What it can do

**Publishing** ([Using Sitebin](https://sitebin.io/docs/using/))

- Drop files, a folder or a ZIP and get a site on a random address. The claim ticket (view
  URL, edit URL, edit password) is shown once; Sitebin keeps only an Argon2id hash of the
  password.
- No account needed: an unguessable address and the site's password are the whole access
  model of the community edition.
- A view password, an expiry date and a view counter per site, and a QR code to open the
  site on a phone.
- Sites live on random subdomains, or under `/v/<id>/` on an instance without a wildcard
  certificate.
- [Embed](https://sitebin.io/docs/embed/) the drop area on your own pages with the
  `<sitebin-drop>` component.

**Viewing** ([Using Sitebin](https://sitebin.io/docs/using/#viewer))

- Web server mode serves the files as uploaded, with `index.html` as the start page and an
  optional fallback for single-page apps.
- File viewer mode renders PDF, Markdown, DOCX, CSV/TSV, Jupyter notebooks, images, video,
  audio and source code. It opens on a file list with folders, a details and a grid view;
  a file it cannot show gets a download view. Switching between the modes loses nothing.

**Editing** ([Using Sitebin](https://sitebin.io/docs/using/))

- An edit page per site: upload, replace and delete files, edit text files in the browser,
  download the site as a ZIP.
- A replace is staged: an upload that fails or is cut off leaves the site as it was.

**Automation** ([API](https://sitebin.io/docs/api/))

- A JSON API, documented with curl examples. The credential is the site's edit id plus
  its edit password.
- [Deploy from CI](https://sitebin.io/docs/deploy/) with `scripts/deploy.sh` or the bundled
  GitHub Action.
- An [MCP server](https://sitebin.io/docs/mcp/) at `/mcp`: Claude, ChatGPT and other agents
  publish and manage sites, never with more rights than a script with the same credential.
- [WebDAV and FTP](https://sitebin.io/docs/webdav-ftp/): mount a site as a network drive.
  FTP is off until the operator switches it on.
- [Git](https://sitebin.io/docs/git/): one repository per site for its source. A push
  stores; it never builds or deploys anything.
- Account API tokens, and OAuth sign-in for MCP clients and Git *(Enterprise)*.

**Sites** ([Using Sitebin](https://sitebin.io/docs/using/#names))

- A private name and up to 10 tags per site, set on the edit page, through the API or MCP.
  With accounts, the site list filters by tag, with tag groups and colours *(Enterprise)*.
- [Custom domains](https://sitebin.io/docs/custom-domains/) *(Enterprise)*: attached once DNS
  proves them, with certificates from Caddy's on-demand TLS; redirects between a site's
  domains, domains with a path, and account zones.
- [Browser caching](https://sitebin.io/docs/using/#caching) per site: fingerprinted build
  files are cached for a year and pages revalidate, with rules per path.
- [Not-found pages](https://sitebin.io/docs/using/#not-found): the site's own `404.html` or a
  page it names, never a folder listing.
- [Forms](https://sitebin.io/docs/forms/): a site's plain HTML forms are mailed to a
  recipient who confirmed first, with attachments and a captcha that speaks the page's
  language. A verified [webhook](https://sitebin.io/docs/forms/#webhooks) can get each
  submission too, as a signed JSON POST. Nothing is stored.
- [Analytics](https://sitebin.io/docs/analytics/): cookie-free visit statistics per site,
  recorded by the server or by one same-origin script, and an import of Umami history.
  An A/B test gives part of a site's visitors another site of the same owner, at the same
  address, and counts which of the two brings more of them to a goal, such as a sent form.
  The version is worked out from the visitor's network address on each request, so a test
  sets no cookie and stores no address; everybody behind one address, as in an office, gets
  the same version. It takes two plain websites without a view password, the statistics of
  the site turned on and, with accounts, a plan that includes tests.

**Accounts and operations** ([Operations and security](https://sitebin.io/docs/operations/))

- [Accounts and tiers](https://sitebin.io/docs/enterprise/#tiers) *(Enterprise)*: sign-in
  with a password, Google, Microsoft or any OpenID Connect provider; quotas, lifetimes and
  features per plan, set per instance; billing through Stripe, Paddle or the
  [SaaS Stack](https://sitebin.io/docs/saas-stack/).
- [Site ownership](https://sitebin.io/docs/using/#ownership) *(Enterprise)*: take an
  anonymous drop into an account, hand sites to another account, share a site with admins.
- [Backups and restore](https://sitebin.io/docs/backups/): `sitebin backup` writes the whole
  data volume to one archive; owners download or restore an earlier version of a site's
  files, and the operator restores the whole instance *(Enterprise)*. Exit code 3 means that
  the archive is written but lacks files of a site, named in the output and in the
  operator's console: keep the last one that has them. That is also the answer to what an app
  can make without end: beside what a site has on the disk, a backup writes at most 4 GB for
  it (and 3 bytes for each on the disk) of holes in files and further names of a file, and it
  goes through 4 million files and folders. `sitebin restore` ends with 3 too when something of
  a site could not be written: it names that and restores everything else. A container site's
  MySQL or PostgreSQL database is in a backup as a consistent dump too, and a restore
  rebuilds the database from it *(Enterprise)*. Around a backup that another tool makes of
  the data volume, `sitebin databases dump` and `sitebin databases clear` do the same. A
  database that takes longer than 10 minutes to dump has no such copy; it is tried again
  once a day, and the Backups tab says so. In a cluster the dump a restore brings back stays
  on the writer that took the restore: let the project start before you change the writer, or
  restore the version again afterwards. `sitebin cluster switch` and the site say so.
- [Abuse handling](https://sitebin.io/docs/operations/#abuse-detection): every upload is
  scanned before it is visible, and findings can be mailed to the operator; a public report
  page; locks that keep a site as evidence. With accounts, an untrusted site with a blocking
  finding is locked before the file goes live, and one that asks for a password shows its
  visitors a warning page first *(Enterprise)*.
- [Container sites](https://sitebin.io/docs/containers/) *(Enterprise)*: a site runs the
  project its compose file declares, a Node.js or .NET app with a MySQL or PostgreSQL
  database, behind addresses of its own.
- [Cluster mode](https://sitebin.io/docs/cluster/) *(Enterprise)*: several nodes behind a load
  balancer serve the same sites while one of them takes the writes; hand the writer's role
  to another node, or promote a follower when the writer is gone. Followers run a
  [replica of each MySQL database](docs/cluster-databases.md), so a planned switchover loses no
  committed transaction; an emergency promotion can lose the last ones. PostgreSQL has none.
- The [workspace](https://sitebin.io/docs/enterprise/#workspace) and the operator's
  [instance register](https://sitebin.io/docs/enterprise/#register) *(Enterprise)*.

Not in it: a build pipeline (Sitebin serves what you upload and never builds it), and
server-side code or a database outside container sites.

## How it is built

```text
 browsers, scripts, CI, AI agents, Git                 FTP clients
              |                                              |
              | HTTPS, HTTP/3                                | FTP, FTPS (optional)
              v                                              |
+------------------------------ one container ---------------|----------+
|  Caddy                                                     |          |
|    TLS: a wildcard certificate by DNS-01, and on-demand    |          |
|    certificates for custom domains (Enterprise)            |          |
|    asks the backend before serving a site, then serves     |          |
|    its files from /data itself                             |          |
|        | loopback only                                     |          |
|        v                                                   v          |
|  Go backend                                                           |
|    drop and edit pages, API, MCP, WebDAV, FTP, Git, file viewer,      |
|    forms, analytics, the expiry sweep                                 |
|    Enterprise: accounts, tiers, billing through Stripe, Paddle or     |
|    the SaaS Stack; container sites through the Docker socket          |
+---------------------------------+-------------------------------------+
                                  |
                                  v
        /data, one volume: a folder and a meta.json per site,
        symlink indexes for lookups, Caddy's certificates
```

- **Caddy** terminates TLS and serves the files. Before it serves a site it asks the
  backend whether and how: lock, expiry, view password, redirects, cache policy.
- **The Go backend** has its HTTP listener on loopback, where nothing but Caddy reaches it;
  only its optional FTP server takes connections from outside. It holds every rule, for the
  pages and for each way in.
- **The file system is the database.** No schema and no migrations. Back up `/data` and you
  have backed up the instance; the container is disposable.
- **A deleted site is gone, or says what is not.** Its files go before its settings. When
  something in it cannot be removed, the site stays in the lists as deleted, with the folder
  that is in the way; it is served to nobody, and the cleanup sweep tries again.
- **The Enterprise code** in `ee/` is compiled in only with the `ee` build tag, so the
  community binary does not contain it.

**Container sites need the Docker socket** *(Enterprise)*. With `SITEBIN_CONTAINERS=docker`,
Sitebin starts each container site's project through the Docker Engine, and whoever controls
the Docker socket controls the host. The mode is off by default. Customer containers run as
Sitebin's own uid with no capabilities, a read-only root file system, fixed memory, CPU and
process limits, and no published port. A link, a named pipe or a socket a container makes in
its folders is never followed out of the site, waited for or served. Folders the Engine made
as root in a project's files are given back to Sitebin by a short-lived container of Sitebin's
own image: it runs as root, sees the files of that one site and nothing else, has no network,
and of root's rights only `CHOWN` and `DAC_READ_SEARCH`. A project's storage cap is
checked at each start and every five minutes. The disk itself keeps it too with
`SITEBIN_CONTAINER_QUOTA=on`, which needs `/data` on an ext4 with project quotas and `sitebin agent` on the host
([how to](docs/container-quota.md)); without it, give `/data` a file system
of its own all the same and watch its free space. Run container sites on a server that does nothing
else, prefer a socket proxy (`SITEBIN_CONTAINERS_DOCKER_HOST`), and consider gVisor
(`SITEBIN_CONTAINERS_RUNTIME=runsc`).
The [security notes](https://sitebin.io/docs/operations/#security) cover this in full, with the
firewall rules for containers that may reach the internet.

## Quick start

You need:

- a domain with two DNS records pointing at your server, `sitebin.example.com` and
  `*.sitebin.example.com`;
- an API token for your DNS provider, because the wildcard certificate can only be issued
  through a DNS-01 challenge (built in: `cloudflare`, `hetzner`, `duckdns`);
- ports 80 and 443 open, 443 over TCP and UDP (UDP is HTTP/3; give it
  [bigger buffers](https://sitebin.io/docs/operations/#http3)).

```bash
docker run -d --name sitebin \
  -p 80:80 -p 443:443 -p 443:443/udp \
  -v sitebin-data:/data \
  -e SITEBIN_BASE_DOMAIN=sitebin.example.com \
  -e SITEBIN_DNS_PROVIDER=cloudflare \
  -e SITEBIN_DNS_TOKEN=<your-dns-api-token> \
  -e SITEBIN_ACME_EMAIL=you@example.com \
  --restart unless-stopped \
  ghcr.io/ittrail/sitebin.io:1.4.0
```

Open `https://sitebin.example.com` and drop files. Everything durable (sites, indexes,
certificates) lives in the `/data` volume.

To try it on a laptop first, the compose file
[`deploy/docker-compose.example.yml`](deploy/docker-compose.example.yml) runs the same
image over plain HTTP at `http://sitebin.localtest.me:8080/` and explains every setting in
comments, including how to run the `-ee` image or one you built yourself.

```bash
docker compose -f deploy/docker-compose.example.yml up -d
```

`SITEBIN_HTTP_ONLY=true` switches TLS off, for a local test or behind a proxy of your own.
The [quickstart](https://sitebin.io/docs/quickstart/) covers path mode, the variants and the
first steps; [Configuration](https://sitebin.io/docs/configuration/) lists every setting.

**Which tag.** `latest` (and `latest-ee`) is the head of `main`, rebuilt every week so that
it picks up the base image's security fixes. A version tag pins a release: `1.4.0` never
changes; `1.0` moves to the newest 1.0.x. Each has an `-ee` twin. Pin one in production and
read the [changelog](CHANGELOG.md) before you move on. The images are built for `linux/amd64` and
`linux/arm64`; [Development](docs/development.md) shows how to build them yourself.

## Editions and licences

- **Community**: everything outside `ee/`, under the [MIT licence](LICENSE). Its images
  (`1.4.0`, `latest`) contain no `ee/` code at all. No accounts, no feature gates, no
  licence key.
- **Enterprise**: the `ee/` directory, under the [Elastic License 2.0](ee/LICENSE). It is
  source-available: you may read, self-host, modify and use it, commercially too, but not
  offer it to others as a hosted or managed service or work around its licence key. It is
  built with the `ee` build tag and published as the `-ee` images. It adds:
  - accounts with sign-in by password, Google, Microsoft or any OpenID Connect provider,
    and mail through your SMTP server;
  - tiers with quotas, lifetimes and features per plan, set per instance, and billing
    through Stripe, Paddle or the SaaS Stack;
  - custom domains with automatic TLS, redirects, paths, account zones and operator zones;
  - container sites;
  - the workspace interface with tag groups and colours, signed-in owners who need no edit
    password, site ownership (adopt, transfer, share) and account API tokens;
  - OAuth sign-in for MCP clients and Git;
  - stricter security headers for untrusted sites, the operator's instance register, and
    restoring the whole instance from the workspace;
  - a front door that sends visitors of the instance's root to your own site, and drops
    from an embed on that site into the visitor's account;
  - the [SaaS Stack](https://sitebin.io/docs/saas-stack/) integration: self-registration,
    consent documents, GDPR orders and suspension;
  - licence keys, verified offline and renewed by the instance itself.

  Without a licence key it runs as licensed for 90 days from its first start, then keeps
  serving and updating every site but creates no new ones.
  [Enterprise setup](https://sitebin.io/docs/enterprise/) explains modes, tiers, sign-in,
  billing and [getting a licence](https://sitebin.io/docs/enterprise/#getting-a-license).
- **Hosted**: [app.sitebin.io](https://app.sitebin.io) runs the Enterprise edition, with
  anonymous drops for free. The plans are on the [pricing page](https://sitebin.io/pricing/).

## Status

Version 1.4.0; the first versioned release was 1.0.0. In production at app.sitebin.io since
September 2026. Versions follow Semantic Versioning, and [`CHANGELOG.md`](CHANGELOG.md) says
what each one changed.

Built and run by IT-Trail GmbH.

[Contributing](CONTRIBUTING.md) · [Reporting a vulnerability](SECURITY.md) ·
[Development](docs/development.md) · [Code of conduct](CODE_OF_CONDUCT.md)

## Licence

[MIT](LICENSE) for everything outside `ee/`; [Elastic License 2.0](ee/LICENSE) for `ee/`.
