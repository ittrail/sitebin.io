# Screenshots

`npm run shoot` starts a throwaway Sitebin Enterprise instance in Docker, fills it with invented data through its HTTP API, and takes the pictures the README and the docs show. Nothing in it talks to a live service. The container and its volume are removed at the end, also after an error or Ctrl-C.

## Prerequisites

Go, Docker, Git and Node 22 or newer. From this folder:

```sh
npm ci
npx playwright install chromium
npm run shoot -- [--website <path>] [--blocklist <path>] [--skip-build] [--keep]
```

| Flag | What it does |
|---|---|
| `--website <path>` | Also copy the pictures to `<path>/public/assets/screenshots/` (the root of a website checkout). |
| `--blocklist <path>` | A file of regular expressions, one per line (blank lines and `#` lines are skipped). Anything that matches is refused. |
| `--skip-build` | Reuse the image `sitebin:screenshots-ee` from an earlier run. |
| `--keep` | Leave the container and volume running and print the throwaway sign-in. |

Environment variables for development:

| Variable | What it does |
|---|---|
| `SHOTS_ONLY=analytics,git` | Take only these scenes (names from `scenes.mjs`). Only their files are replaced. |
| `SHOTS_PORT=8100` | Host port of the instance (default 8095, bound to 127.0.0.1). |
| `SHOTS_DEBUG=1` | Print the context of a match of the two built-in rules (never of a blocklist rule). |

`npm test` pins the built-in address and path rules (`rules.test.mjs`).

## How it runs

1. It mints a licence with `go run -tags ee ./e2e/mintlicense` under a throwaway root and builds the image with that root baked in (the build runs both test suites, so it takes a few minutes).
2. `--skip-build` needs a licence under the same root. The root's keys are cached in your temp folder (`sitebin-shots-root.json`) by the run that built the image; without it, `--skip-build` stops and asks for a full run.
3. The instance answers on `sitebin.example`, which Chromium maps to the local port, so no `localhost:8095` shows in a picture. The pending custom domain is `www.northwind-bakery.example`; `.example` is reserved and has no name servers, so the domain check shows the product's own neutral text and names no real server.
4. It signs up `demo@example.com` with a random password and seeds sites, tags, a form, a pending domain, analytics and a Git history.
5. It takes each scene at 1280 pixels (`NN-<scene>-1280-top.png` is the first screen, `NN-<scene>-1280.png` the whole page) or 360 pixels (`NN-<scene>-360.png`). Pictures are written to a temp folder and moved to `docs/assets/screenshots/` only when the whole run succeeded.

The scenes, their order, their file names and what they show live in `scenes.mjs`.

## Nothing real in a picture

Seed files are checked before they are uploaded, and every page before it is photographed. The checks read file bytes, the page text of every frame and every input value. They refuse a drive path, an address outside `example.com`, `example.net`, `example.org` and `sitebin.io`, this machine's host name and home folder, and any blocklist rule. A refusal names the scene or file and the rule, never the matched text:

```
[shoot] FAILED: scene "viewer": the page shows an address outside the example domains; no picture was written
[shoot] FAILED: seed file "invoice-2026-014.pdf" (Invoice) contains text that matches blocklist rule 12; nothing was uploaded
```

The checks cannot read pixels: look at every picture before you commit it.

## Not covered

Containers and Backups need the Docker socket and a backup agent on the host. They are left out rather than faked.
