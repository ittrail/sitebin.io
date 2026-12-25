# Development

How to build, test and release Sitebin. The contribution rules are in
[CONTRIBUTING.md](../CONTRIBUTING.md).

## Building both editions

Sitebin ships in two editions from one Dockerfile: the community edition (MIT)
and the enterprise edition (adds the `ee/` tree, Elastic License 2.0).

```bash
git clone https://github.com/ittrail/sitebin.io && cd sitebin.io
docker build -t sitebin:latest .                                    # community image
docker build --build-arg EDITION=enterprise -t sitebin:latest-ee .  # enterprise image
```

Each build runs `go vet` and `go test` inside the builder for its own edition:
the community build without build tags, the enterprise build with `-tags ee`.
A green build is a green suite for that edition only, so build both (or run
both suites, below) before calling a change done. Multi-arch builds work with
`docker buildx build --platform linux/amd64,linux/arm64`; for a platform other
than the machine's own, the enterprise build leaves out the tests of
`ee/cluster` and `ee/cluster/repl`, which are too slow under emulation. The
published images are each built on a machine of their own platform and pass the
whole suite.

BuildKit, the default builder, builds only the stages the edition needs. With
`DOCKER_BUILDKIT=0` the classic builder builds every stage of the Dockerfile,
so a community build then also builds the enterprise Caddy stage and runs its
tests (those of the Caddy modules in `caddy/sitebinstorage`).

The Dockerfile takes these build arguments:

| Argument | Default | Meaning |
|---|---|---|
| `EDITION` | `community` | `community`, or `enterprise` to compile the `ee/` tree in with `-tags ee`. |
| `VERSION` | `dev` | The version the binary reports. |
| `LICENSE_ROOTS` | empty | Comma-separated Ed25519 root public keys (base64) this build verifies enterprise licences against. It is baked in at build time on purpose: a key fetched at run time is one an attacker could substitute. Empty means the build trusts nothing and runs in the unlicensed trial state. |
| `APK_REFRESH` | empty | Change the value to force the final image's package layer to be rebuilt. |

To inspect the generated Caddyfile without a container:
`go run ./cmd/sitebin caddyfile`.

## Unit suites

```bash
go vet ./... && go test ./...                      # community
go vet -tags ee ./... && go test -tags ee ./...    # enterprise: run BOTH, they differ
go -C caddy/sitebinstorage test ./...              # the Caddy modules, a Go module of their own
gofmt -l .                                         # prints nothing when clean
```

The `ee` suite covers code the community build cannot even compile, so one
green suite says nothing about the other. One core test,
`TestCaptchaSpeaksThePagesLanguage`, runs the captcha script in Node.js and is
skipped where `node` is not installed, as in the Docker builds.

Layout: `cmd/sitebin` (entrypoint and supervisor), `internal/*` (config, ids,
auth, store, viewer, caddygen, httpapi, cleanup), `ee/` (the enterprise
extension), `web/` (embedded UI and vendored viewer libraries, no Node build
step).

## End-to-end suites

*(Windows host, Docker required.)* `e2e/` holds independent PowerShell
scripts, one per row of the table below: twenty-three feature suites (`snapshots.ps1`
among them) and `cluster.ps1`, the cluster run, plus `e2e/stack/verify.ps1` for
the compose container that runs against a live SaaS Stack. There is no "run
everything" entry point: `e2e.ps1` is the core suite and calls none of the
others, so a full pass means running them all, each as
`powershell -File e2e\<script>.ps1`.

Every script takes `-Port`, except `cluster.ps1`, which takes `-HttpPort`,
`-HttpsPort` and `-MailPort` for its load balancer and mail server, and every
one except `stack/verify.ps1` takes `-Image`. Scripts marked "builds it
itself" run `docker build` unless you pass `-SkipBuild`, which reuses the tag
from an earlier run. For the others, build the shared tags first:

```bash
docker build -t sitebin:dev .                                        # community
docker build --build-arg EDITION=enterprise -t sitebin:dev-ee .      # enterprise
```

An enterprise script run against the community image fails in ways that look
like product bugs, because a community binary has no accounts at all.

| Script | Covers | Edition | Default `-Image` | Builds it itself? |
|---|---|---|---|---|
| `e2e.ps1` | core HTTP: create, view, edit, quotas, rate limits, no password in the log | community | `sitebin:dev` | no |
| `spa.ps1` | per-site `index.html` fallback | community | `sitebin:dev` | no |
| `paths.ps1` | `SITEBIN_VIEW_ACCESS=path` | community | `sitebin:dev` | no |
| `ftp.ps1` | FTP/FTPS access | community | `sitebin:dev` | no |
| `mcp.ps1` | the `/mcp` endpoint | community | `sitebin:latest`: pass `-Image sitebin:dev` to use the tag built above | no |
| `git.ps1` | a Git repository per site | community | `sitebin:dev` | no |
| `analytics.ps1` | site analytics through Caddy: server-mode counts, the script, send, opt-out, funnels | community | `sitebin:dev` | no |
| `abtest.ps1` | A/B tests between two sites through Caddy: which version each of a few hundred client addresses gets, headers, forged headers, exact counts, a pause, both ends, a take-over that breaks off and one of a site behind a view password. It names its visitors in PROXY headers, so it needs curl 8.2 or later. With `-EnterpriseImage sitebin:dev-ee` also a signed-in owner's test on a custom domain and on a domain with a path | community, and enterprise with `-EnterpriseImage` | `sitebin:dev` | no |
| `forms.ps1` | site forms by mail and webhook; pulls `axllent/mailpit` as its SMTP server and builds `e2e/hookreceiver` with the host's Go as the webhook's endpoint | community | `sitebin:dev` | no |
| `notfound.ps1` | not-found pages, each header once on every kind of page | community | `sitebin:dev` | yes |
| `warning.ps1` | the warning page before an untrusted page with a password field, the login-page hold, `X-Robots-Tag` | community | `sitebin:dev` | yes |
| `caching.ps1` | the `Cache-Control` a visitor receives, per policy, through Caddy | community | `sitebin:e2e-caching` | yes |
| `accounts.ps1` | accounts mode | enterprise | `sitebin:dev-ee` | no |
| `frontdoor.ps1` | the front door: drop form, session origins, app root | enterprise | `sitebin:dev-ee` | no |
| `ownership.ps1` | adopt, transfer and share; runs `axllent/mailpit` as the account mailer's SMTP server | enterprise | `sitebin:dev-ee` | no |
| `tiers.ps1` | tiers and quotas | enterprise | `sitebin:dev-ee` | no |
| `mounts.ps1` | custom domains with a path; without `-NoContainers` it also drives the host's Docker Engine and pulls images | enterprise | `sitebin:dev-ee` | no |
| `containers.ps1` | container sites against the host's Docker Engine: node + MySQL behind Caddy, an address per HTTP port, domains pointed at ports, redirects and off, egress, the plan cap, restarts, symlink confinement, a volume inside another and folders of root's (pulls images, needs internet) | enterprise | `sitebin:dev-ee` | no |
| `quota.ps1` | a storage limit the file system keeps: the data on an ext4 of its own with project quotas (a loop device, a privileged helper), an agent beside the instance, and an app that tries to get past its limit. `quota-fs.sh` runs the Go tests of the same on such a file system; the CI skips them, so run both before a release | enterprise | `sitebin:dev-ee` | no |
| `snapshots.ps1` | snapshots and restore: an agent beside the instance (dir source), a site's versions, ZIP download, site restore with a snapshot first, the instance restore and switching back (uses the Docker socket) | enterprise | `sitebin:dev-ee` | no |
| `databases.ps1` | consistent copies of a project's databases: MySQL and PostgreSQL write while a backup runs, then the site restore, its undo and the instance restore rebuild them, checked by content and by the new servers' identities; the same for a copy another tool makes of the data folder, with broken, cut and left-over dumps, and one that is killed while it waits for a lock; prints what a request takes before and during a dump (uses the Docker socket, pulls images, about twenty minutes; `-Bind` keeps the data in a folder instead of a volume, `-Fill 1000` adds a million rows to each database; refuses to run beside another Sitebin's containers) | enterprise | `sitebin:dev-ee` | no |
| `redirects.ps1` | custom-domain redirects and the generated address through Caddy | enterprise | `sitebin:e2e-redirects` | yes |
| `license.ps1` | licensing; self-contained: mints a throwaway root and bakes it into its own image | enterprise | `sitebin:e2e-license` | yes |
| `cluster.ps1` | cluster mode: three nodes behind HAProxy (`-HttpPort 48080`, `-HttpsPort 48443`) with Pebble as the ACME CA, through joining, replication, certificates, the rotation, forwarding, a container site, a switchover and kill -9 during each of its steps, the staleness limit, a promotion and the old writer's return, the version rule, an instance restore and planned restarts under load. It runs in an engine of its own (one privileged Docker-in-Docker container, `sbc-dind`, the only thing it creates on the host's engine) and takes about 30 minutes, about 40 with `-Build`; `-Until N -Keep` stops after step N and leaves the cluster up, `-From N` goes on. See [`e2e/cluster/README.md`](../e2e/cluster/README.md) | enterprise | `sitebin:cluster-ee`, with `sitebin:cluster-ee-old` (version 1.1.0) for the version rule | with `-Build` (versions 1.2.0 and 1.1.0) |
| `consent.ps1` | the stack's consent gate: three documents asked once. Needs a running SaaS Stack and `-AdminKey <PLATFORM_ADMIN_KEY>` (see `e2e/stack/README.md`) | enterprise | `sitebin:consent-e2e` | yes |
| `stack/verify.ps1` | the compose container against a live stack: registration, sign-in, GDPR endpoints, self-service links. It has no `-Image`; it reads `e2e/stack/.env` | enterprise | `sitebin:stack-e2e`, from `docker compose up -d --build` in `e2e/stack/` | not the script; compose does |

```powershell
powershell -File e2e\e2e.ps1
powershell -File e2e\spa.ps1
powershell -File e2e\paths.ps1
powershell -File e2e\ftp.ps1
powershell -File e2e\mcp.ps1 -Image sitebin:dev
powershell -File e2e\git.ps1
powershell -File e2e\analytics.ps1
powershell -File e2e\abtest.ps1 -EnterpriseImage sitebin:dev-ee
powershell -File e2e\forms.ps1
powershell -File e2e\notfound.ps1
powershell -File e2e\warning.ps1
powershell -File e2e\caching.ps1
powershell -File e2e\accounts.ps1
powershell -File e2e\frontdoor.ps1
powershell -File e2e\ownership.ps1
powershell -File e2e\tiers.ps1
powershell -File e2e\mounts.ps1
powershell -File e2e\containers.ps1
powershell -File e2e\snapshots.ps1
powershell -File e2e\databases.ps1
powershell -File e2e\redirects.ps1
powershell -File e2e\license.ps1
powershell -File e2e\cluster.ps1 -Build
# these two need a running SaaS Stack:
powershell -File e2e\consent.ps1 -AdminKey <PLATFORM_ADMIN_KEY>
powershell -File e2e\stack\verify.ps1
```

`e2e/stack/` is the compose file for the part that needs a running SaaS Stack;
see its own [README](../e2e/stack/README.md).

**Keep these scripts pure ASCII.** They are UTF-8 with no BOM, so PowerShell
5.1 decodes them in the system codepage and an em dash silently breaks string
parsing for the rest of the file. Write `--`, not an em dash.

## Screenshots

The pictures in the README and the docs come from a script that starts a
throwaway enterprise instance in Docker, fills it with invented data through
its HTTP API and photographs it. Nothing in it talks to a live service.

```bash
cd scripts/screenshots && npm ci && npm run shoot -- [--website <path>] [--blocklist <path>] [--skip-build] [--keep]
```

It writes the pictures to `docs/assets/screenshots/` (with `--website`, also a
copy into a website checkout), and it refuses any seed file or page that shows
a real-looking address, a drive path, or text matching a blocklist you supply.
`npm test` in the same folder pins the rules of that guard. Prerequisites,
flags and the list of scenes are in
[scripts/screenshots/README.md](../scripts/screenshots/README.md). Look at every
picture before you commit it: the checks cannot read pixels.

## The internal/ext seam

Sitebin is open-core. The MIT core under `internal/` builds and works without
`ee/`. The enterprise extension under `ee/` (Elastic License 2.0) plugs in
through one seam, the package `internal/ext`: the core calls a registered
provider when one is present, and with none (the community build) Sitebin runs
fully open, with no accounts. `ee/` registers its provider in an `init()`
guarded by the `ee` build tag, so the community binary never contains that code
at all: it is excluded at compile time, not merely disabled by a flag.

In practice:

- `internal/` never imports `ee/`, and logic does not move across the line.
- If a change needs the core to know about an enterprise feature, add a hook
  to `internal/ext` and let `ee/` implement it. Do not reach into `ee/` from
  the core.
- The seam has its own sentinel errors, so the core's store error types do not
  cross into the extension.
- Run both suites after any change there; the community suite alone cannot see
  the `ee` side.

## Secrets and the logs

Caddy logs a whole request, headers and all, when something goes wrong with
it, for example a warning for every answer a visitor gives up on. By itself it
hides `Cookie`, `Set-Cookie`, `Authorization` and `Proxy-Authorization` only.
The generated Caddyfile therefore gives Caddy's one log a filter (`writeLog`
in `internal/caddygen`): no header is ever written, neither the visitor's nor
an upstream's, and a query is replaced by `?REDACTED`. Method, host, path,
address, upstream, status and error stay. Sitebin's own request log holds the
method, host, path, status, duration and address.

For a change this means:

- A new header may carry a secret; nothing has to be added to a list.
- **A secret never goes into a path**, because both logs keep paths. Use a
  header or the query. A test in `internal/httpapi` and one in `ee` ask about
  every new wildcard in a route.
- That rule can only bind Sitebin's own routes. The path of a request to a
  container site stays in Caddy's log as the visitor sent it, and an app may
  put a token there, a password reset link for example.
- A new Caddy version may log a request in a new field. The tests in
  `caddy/sitebinstorage` send real requests through Caddy running a generated
  Caddyfile and read its log, and fail when Caddy's source logs a request in a
  place they do not know.

## Headers a client may not send

authz tells Caddy where a request goes in headers of its own
(`X-Sitebin-Upstream` and others). A client's copies are removed on every
route, before the gate and before the backend, from one list:
`strippedBeforeGate` in `internal/caddygen`. A new header that authz answers
with goes on that list too.

One of them, `X-Sitebin-Site`, names the folder a request is served from, on a
generated address as on a custom domain. The address never picks the folder,
so a route that asks authz takes its root from that answer. The tests in
`caddy/sitebinstorage` run the generated Caddyfile in Caddy's own code and send
forged copies along every content route.

## A different billing processor

`billing.Backend` in `ee/billing` is a three-method interface (`Name`,
`CheckoutURL`, `PortalURL`) plus two optional ones for the parts that are not
universal: `TierSource` for a backend that holds the subscription somewhere
else, and `WebhookReceiver` for one that pushes events at Sitebin. Implementing
it is how you sell through something Sitebin does not ship, without patching any
of the existing billing code.

## Releasing

Releases are cut by `.github/workflows/release.yml` and its helper
`.github/scripts/release.sh`. A push to `main` publishes `latest` and
`latest-ee` plus `sha-<7>` and `sha-<7>-ee` (the first seven characters of the
commit). A version tag `vX.Y.Z` publishes `X.Y.Z`, `X.Y` and their `-ee` twins,
and creates a GitHub release whose notes carry both image digests. Each edition
is built, tested and smoke-tested on an amd64 and on an arm64 machine; the tags
are set only once all four builds passed. It does not move `latest`. A tag `vX.Y.Z-rc.N` is accepted too and
creates a prerelease. A weekly scheduled rebuild of `main` moves only `latest`
and `latest-ee`; the `sha-<7>` tags stay as first published.

1. Bump every pin to the new version, in one change:
   - [CHANGELOG.md](../CHANGELOG.md): date the version's section, as
     `## [X.Y.Z] - YYYY-MM-DD` with the real date and the release notes below
     it. `release.sh check <tag>` refuses a tag without such a section, and
     the literal placeholder `YYYY-MM-DD` counts as undated.
   - [README.md](../README.md): the image tag in the quick start's
     `docker run`, and the "Version X.Y.Z" line under Status.
   - [deploy/docker-compose.example.yml](../deploy/docker-compose.example.yml):
     the `image:` line, and the `-ee` image its comments name (the header,
     the commented `image:` line and the Enterprise block).

   `git grep -n -F '<old version>'` then finds any mention left over.
2. Merge to `main`.
3. Try the image the merge produced, `sha-<commit>`, in both editions.
4. Tag `vX.Y.Z` on that commit and push the tag.
5. If the tag's run fails: when the cause was transient (a registry or network
   error), re-run the failed jobs from the run's page in Actions; a build that
   passed is not repeated. If code has to
   change, fix it on `main` and release the next patch, `vX.Y.(Z+1)`, with a
   CHANGELOG section of its own. Never move a published tag, and never delete
   it and push it again: the new run would rebuild and overwrite the `X.Y.Z`
   images that people may already have pulled.
6. A tag is never rebuilt once it has a release: if a tag already has a GitHub
   release, the workflow refuses it. A mistake gets a new tag.

## What CI refuses

`.github/workflows/leak-check.yml` runs on every push and pull request. It
refuses secrets (gitleaks, over the whole history, configured in
`.gitleaks.toml`), agent guides or design-document paths in the tracked tree,
and names from a private blocklist (the `LEAK_BLOCKLIST` secret). Forks get
no secrets, so a pull request from a fork and every run in a fork's own
repository only leave a notice for the blocklist step; in `ittrail/sitebin.io`
a missing list fails any run but a pull request. To run the checks'
tests yourself: `bash .github/scripts/leak-check.test.sh`.
