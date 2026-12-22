# Changelog

All notable changes to Sitebin are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). A version tag `vX.Y.Z` publishes
the images `X.Y.Z` and `X.Y` (and `X.Y.Z-ee` / `X.Y-ee` for the Enterprise
edition) and a GitHub release carrying this section as its notes.

## [Unreleased]

## [1.2.1] - 2026-12-23

A security and hardening release. The problems under Security are in every
version from 1.0.0 to 1.2.0. If several accounts run container projects on
your instance, update soon. There is no new setting, the data needs no
migration, and the update itself restarts no running container project. In a
cluster, upgrade the followers first and the writer last; the container
projects run on the writer.

### Security

- *(Enterprise)* **A container project can no longer change its site's
  settings.** Whoever ran a project and could upload to its site was able to
  replace the settings Sitebin keeps for that site, among them its owner, its
  storage limits, the memory and CPU limits an operator gave it and where its
  requests are sent. An upload now writes to the site's files and nowhere
  else. After the update, check that the owner and the limits of your
  container sites are what you expect.
- *(Enterprise)* **A request to a container site reaches only that site's own
  containers**, or gets an error page. Until now another project on the same
  instance could, under certain conditions, answer in its place and see what
  the visitor sent. Running projects are covered from the first request after
  the update.
- *(Enterprise)* **A container project can no longer hold up the instance or
  get around its storage limit.** A named pipe in a project's folders kept
  every request that read it waiting for ever, and a folder that cannot be
  read counted as empty. The file list, downloads, WebDAV, FTP, backups and
  the web server now treat a pipe, a socket or a device as if it were not
  there. A project whose storage cannot be counted at two checks in a row,
  five minutes apart, is stopped, and the edit page names the folder. Nothing
  is deleted.
- *(Enterprise)* **`sitebin restore` over an existing data folder keeps every
  file in its own site.** A link that a container project had made could lead
  restored files into another site or into the site's settings, or end the
  restore. The restored files now take the link's place.
- **Caddy's log no longer holds passwords.** When a client broke off before an
  answer was complete, Caddy logged the whole request. An edit password sent
  as `X-Edit-Password` then stood in the container's log in clear, and so did
  the query, with a download link's ticket for example. Caddy now logs no
  headers and no queries, in both editions; method, host, path, address,
  upstream, status and error stay. Search the log for `X-Edit-Password`
  **before** you update, since re-creating the container deletes the log
  Docker keeps for it, and search the copies you keep elsewhere. Then delete
  those logs. The owner of a site you find gives it a new edit password in
  the account (**Reset edit password**). A site without an account cannot get
  one: publish it again as a new site and delete the old one.
- *(Enterprise)* **An MCP connection that was granted only the write
  permission is not shown what a site holds.** With `sitebin:sites:write`
  alone, the answers of the write tools, some refusals and an upload token
  still showed the site's files and settings. Such a connection now gets the
  outcome of its own call and what it sent, and an upload token it opens can
  upload, create folders and delete, but not list, read, copy or move files.
  The permission still changes the site, so a write can make something public,
  for example by switching to the File viewer, whose page lists the files.
  Connections with both permissions, account API tokens and edit passwords
  work as before.

### Fixed

- After one upload that replaced a site's files, every later upload through
  the API or the edit page was recorded as `replace` in the activity log, on
  every site, until Sitebin restarted. Lines written before the update stay as
  they are.
- A folder that cannot be read no longer counts as empty, and no longer breaks
  a download off in the middle. A container project can make such a folder,
  and so can an FTP client. An upload or a ZIP download is refused with the
  folder's name instead. Replacing all files or restoring an earlier version
  now removes the folder, and it no longer keeps a site from switching to the
  File viewer.
- `sitebin scan` and the check after a visitor's browser reported a blocked
  destination no longer stop at a folder that cannot be read. They read the
  rest and say what they left out.
- A site's storage no longer reads as 0 bytes when a file disappears while it
  is being counted.
- *(Enterprise)* Leaving container mode removes the links, named pipes and
  sockets the project made. The cleanup sweep does the same for sites that
  left it earlier, except locked ones.
- *(Enterprise)* When a site cannot leave container mode, its project runs
  again instead of staying stopped.
- *(Enterprise)* A project that is stopped while Sitebin checks all projects is
  no longer started again.
- *(Enterprise)* After `sitebin restore`, a site that is not in container mode
  holds no links, pipes or sockets, and the command says which sites it
  removed or replaced some in. It also names each site that was in container
  mode before the restore and is not any more: the files its app made
  (databases, keys, `.env` files) are still in it, can be reached by everybody
  and were not scanned. Remove what is not for everybody before you start
  Sitebin.
- A `sitebin restore` that stops names the entry of the archive it stopped at.
- Sitebin's own not-found page sent `Referrer-Policy` twice, with two
  different values, and `X-Content-Type-Options` twice. It now sends each
  once, with `Referrer-Policy: no-referrer`.
- Every route now removes the same internal headers from a visitor's request.
  Paths below `/v/` removed only some of them. No request gained anything by
  the difference.

### Changed

- *(Enterprise)* In a new or changed compose file, a service name can no longer
  start with `sb-` or be a name the instance itself uses, such as its mail
  server's. The message names the service to rename. The file a project last
  ran with is never refused for this, also not after a restart of Sitebin or a
  switch of the cluster's writer. The log names such a project once each time
  Sitebin starts (`keeps a service name`).
- Caddy's log lines hold no request or response headers any more, and
  `?REDACTED` in place of a query. A tool that reads those fields needs a
  change.
- A site's folders can be nested at most 500 deep. An upload, a new folder, a
  move, a copy or the restore of an earlier version that would go deeper is
  refused, whichever way it comes in, and `sitebin restore` leaves such files
  out and names one of them for each site. Deeper folders that a site already
  has, or that a container project makes, stay where they are, but they can be
  missing from backups, and one that lies more than 511 folders deep stops the
  site's uploads and ZIP downloads until it is removed.

## [1.2.0] - 2026-12-22

### Added

- [Cluster mode](https://sitebin.io/docs/cluster/) *(Enterprise)*: several
  instances serve the same sites behind a load balancer. One node, the writer,
  takes every write and the others copy it and answer visitors from their own
  copy. Each node says on a health port of its own whether it should get
  visitors and whether it is the writer. `sitebin cluster switch` hands the
  writer's role to another node while reads go on, `sitebin cluster promote
  --accept-loss` makes a follower the writer when the writer is gone, and a
  former writer that comes back follows the new one and sets aside what the
  cluster did not keep, never merging it. The workspace gains a Cluster view,
  and the operator is mailed when a node falls behind, loses the writer or
  has changes set aside. The `sitebin cluster` commands, the settings and the
  load balancer's configuration are on the docs page.
- In both editions, `SITEBIN_PROXY_FROM` names the load balancers or proxies
  in front of the public ports. Caddy takes a PROXY protocol header from those
  addresses and from nobody else, so visitors keep their own address. A range
  that would trust every address, and an IPv4 address written as IPv6, are
  refused at start.
- In both editions, `SITEBIN_HTTP3=off` serves only HTTP/1.1 and HTTP/2 on the
  TLS port (the default stays `on`). Caddy takes no PROXY header for HTTP/3, so
  an instance with `SITEBIN_PROXY_FROM` and HTTP/3 on warns at start that
  HTTP/3 visitors arrive with the load balancer's address unless UDP reaches
  the instance with the visitor's own.
- In both editions, `SITEBIN_ACME_CA` gets certificates from a private ACME CA
  instead of the public ones, and `SITEBIN_ACME_CA_ROOT` names the root that
  CA's own endpoint is trusted by when the system's roots do not cover it. The
  CA must be an `https://` URL with a host and without a user name or
  password, the root an absolute path to a readable file, and an HTTP-only
  instance refuses both.

### Changed

- In both editions, an FTP client's `SITE CHMOD`, `SITE CHOWN` and `MFMT`
  appear in a site's provenance log as property changes, as WebDAV's do.
- The enterprise image's Caddy carries Sitebin's storage module, which a
  cluster node's Caddy keeps its certificates with. The community image's
  Caddy is unchanged.
- A build with an `EDITION` other than `community` or `enterprise` fails at
  once, instead of building the community edition.

## [1.1.0] - 2026-12-20

Phishing pages that copy a login had two ways past the abuse scanner: a brand
or a language it did not know, and a page with nothing in it but the login.
This release closes both on untrusted sites. Trusted tiers, container sites
and the operator's own sites are not affected, and neither is an instance
without accounts, where every site is trusted.

### Added

- **A warning page.** When a page of an untrusted site asks for a password,
  its visitors first read that anyone can publish such a page and that no bank
  or online service signs them in there, and go on only if they choose to. The
  choice is kept for 12 hours, per site, in a cookie no other site can set.
  Images, scripts and tools are served as before. The warning goes when the
  page does (the cleanup sweep looks every `SITEBIN_CLEANUP_INTERVAL`), when
  the site moves to a trusted tier, or when the operator dismisses the
  finding. The operator hears of warned sites in the hourly digest.
- **Pages that are only a login are held.** A page with a user name, a
  password and next to nothing else to read, which belongs to no larger site,
  is locked on arrival and held for the operator's review like any kit.
- New built-in abuse rules: online banking in several languages, and brands
  spelled with digits for letters ("0ffice"), next to a password field; a
  password form that posts to another host; payment brands in the page title.
- Rules files gain the severity `warn`, the patterns `page:login` and
  `page:password-posts-away`, which judge an HTML page as a whole, and
  `untrusted_only`.
- `sitebin scan` reports which sites' visitors would be warned; with `--lock`
  it sets the warning on sites uploaded before this version.

### Changed

- Untrusted sites carry `X-Robots-Tag: noindex, nofollow` on the addresses
  Sitebin generates (view subdomains and `/v/` paths). Custom domains and
  trusted sites stay open to search engines.

### Fixed

- Without accounts every site is trusted, but the cleanup sweep took that
  away again minutes after creation, and the site was then served with the
  strict content policy meant for untrusted sites (no forms, no requests to
  other hosts). The sweep now leaves the trust in place, and restores it.

## [1.0.2] - 2026-12-03

### Security

- A trusted file site may no longer be framed by another origin. Its policy
  gains `frame-ancestors 'self'`, so no other page can lay it invisibly over
  its own buttons (clickjacking); the site's own pages may still frame each
  other. Untrusted sites keep `frame-ancestors 'none'`, and container sites
  keep the baseline, since an app sends its own policy and may be meant to be
  embedded. A file site that is embedded on another domain on purpose now
  needs a container, or a reverse proxy of your own in front of it.
- Direct Stripe billing (`SITEBIN_BILLING=stripe`) grants a plan only once its
  checkout is paid. A checkout with a delayed payment method (a SEPA debit, a
  bank transfer) completes before the money arrives and could fail afterwards,
  yet it granted the plan at once and kept it. The plan now waits for
  `checkout.session.async_payment_succeeded`; enable that event and
  `checkout.session.async_payment_failed` on the webhook. A subscription whose
  first payment never arrived (`incomplete_expired`) or that is paused loses
  its plan, and so does a paused Paddle subscription.

## [1.0.1] - 2026-12-01

### Changed

- The redirect examples in the edit page's and the workspace's help, and in the
  MCP tool `set_domain_redirect`'s description, use reserved example domains
  (`example.net` → `example.com`) instead of real ones.

### Fixed

- A site's sixth download link, or its upload token past the per-site cap,
  always evicts its oldest one. Links or tokens opened within one clock tick
  (Windows' clock moves in steps of up to 15.6 ms) could evict a newer one and
  keep the oldest open.
- On Windows, an account or ownership record read while it is being replaced
  waits for the replace instead of failing with a sharing violation, and the
  replace waits longer for readers to let go. Under load, a concurrent update
  could fail and its change was lost. Linux was never affected.

## [1.0.0] - 2026-12-01

The first public release of Sitebin: drop files, get a website, on a server of
your own. Everything outside `ee/` is the Community edition under the MIT
licence; `ee/` is the Enterprise edition under the Elastic License 2.0.

### Added

**Publishing and viewing**

- Drop files, a folder or a ZIP from the browser, a script or an AI agent and
  get a site on a random address. No account is needed: an unguessable address
  and a per-site edit password, shown once, are the whole access model.
- Each site is either a web server (static sites and HTML apps, with an optional
  single-page-app fallback) or a file viewer for PDF, Markdown, DOCX, CSV/TSV,
  Jupyter notebooks, images, audio, video and source code.
- An edit page per site with an in-browser editor, ZIP download and staged
  replace, plus an optional view password, expiry date and view counter, and a
  QR code to open the site on a phone.
- Names and tags per site, per-site browser caching rules, not-found pages,
  mailed HTML forms and cookie-free visit statistics.

**Automation**

- A JSON API, deploys from CI with `scripts/deploy.sh` or the bundled GitHub
  Action, and an MCP server at `/mcp` for AI agents.
- WebDAV and FTP access to mount a site as a network drive (FTP is off by
  default), and one Git repository per site for its source.

**Operation**

- One container image: Caddy for TLS, routing and static serving, and a single
  Go backend. One volume holds all state; there is no database, each site is a
  folder with its `meta.json`.
- `sitebin backup` writes the whole data volume to one archive, and every
  upload is scanned for abuse before it is visible.
- Images for `linux/amd64` and `linux/arm64` on `ghcr.io/ittrail/sitebin.io`.

**Enterprise edition** (the `-ee` images; needs a licence key, and runs as
licensed for 90 days from its first start without one)

- Accounts with sign-in by password, Google, Microsoft or any OpenID Connect
  provider, and tiers with quotas, lifetimes and features per plan, billed
  through Stripe, Paddle or the SaaS Stack.
- Custom domains with automatic TLS through Caddy's on-demand issuance.
- Container sites: a Node.js or .NET app with a MySQL or PostgreSQL database.
- The workspace interface, signed-in owners who need no edit password, site
  ownership (adopt, transfer, share) and account API tokens.

The README's "Editions and licences" section lists every Enterprise feature.

Builds before 1.0.0 were published from `main` as `latest` and `sha-<commit>`
and stay available.
