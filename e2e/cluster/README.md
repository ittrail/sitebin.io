# Cluster mode end-to-end run

`e2e/cluster.ps1` runs three Sitebin Enterprise nodes in Docker behind HAProxy
and walks them through every scenario of cluster mode: joining, replication,
serving and the rotation, forwarding, certificates, a planned switchover,
crashes during each of its steps and during an apply, the staleness limit, an
emergency promotion and the old writer's return, the version rule, an
instance restore, planned restarts under load and the database replicas of a
container site. This folder holds its configuration.

```powershell
powershell -File e2e\cluster.ps1 -Build      # builds both images first
powershell -File e2e\cluster.ps1             # reuses the images of an earlier -Build
```

A run takes about 3 hours (an estimate), about 15 minutes more with `-Build`,
which adds two image builds (each runs `go vet` and the full `go test -tags ee` suite, 5 to 7
minutes). It needs Docker Desktop on this host, `git` on the PATH, and
internet access for the image pulls and the container site's `npm install`.

The cluster runs on a Docker engine of its own: `sbc-dind`, one
Docker-in-Docker container (privileged, as Docker-in-Docker needs), is the
only thing the script creates on this host's engine. The Sitebin images are
copied into it with `docker save` and `docker load`; the pinned ones are
pulled there. Its own engine gives the nodes' container projects networks
from address pools no other project on the host uses up, and nothing a
node does to containers, networks or volumes reaches another project.

## Parameters

| Parameter | Default | What it does |
|---|---|---|
| `-Build` | off | builds `-Image` as version 1.3.0 and `-OldImage` as 1.1.0 from the working tree (`--build-arg EDITION=enterprise --build-arg VERSION=...`) |
| `-Image` | `sitebin:cluster-ee` | the image of every node |
| `-OldImage` | `sitebin:cluster-ee-old` | the older version for the version rule (step 15) |
| `-ReleasedImage` | `ghcr.io/ittrail/sitebin.io:1.3.0-ee`, pinned by digest | a published release without database replicas (steps 15, 23 to 25, 30 and 31); the cluster's engine pulls it |
| `-BaseDomain` | `sitebin.test` | the nodes' `SITEBIN_BASE_DOMAIN`; every name the script builds from it follows |
| `-HttpPort`, `-HttpsPort` | `48080`, `48443` | HAProxy's published ports, on 127.0.0.1 |
| `-MailPort` | `48025` | Mailpit's web API, on 127.0.0.1 |
| `-DindPort` | `23750` | the API of the cluster's own engine, on 127.0.0.1 (plain TCP, local only) |
| `-PublicNet`, `-ClusterNet` | `10.231.0`, `10.231.1` | the first three octets of the two /24 networks inside the cluster's engine |
| `-Until N` | `33` | stops after step N |
| `-Keep` | off | leaves everything running (prints how to reach it) |
| `-From N` | `1` | continues a kept run at step N; `-From 33` only cleans up |
| `-Long` | off | keeps the partition of step 13 for 5 min 30 s, so the follower's "cannot reach the writer for 5 minutes" mail is checked too |

## What runs

Inside the cluster's engine, two networks:

- `sbc-public` (`10.231.0.0/24`): HAProxy `.10`, challtestsrv `.11`, Pebble
  `.12` (alias `pebble`), Mailpit `.13` (alias `mailpit`), the nodes
  `.21`/`.22`/`.23`, and a curl helper `.50` that makes the requests whose
  client address matters.
- `sbc-cluster` (`10.231.1.0/24`): the nodes only. Each node's
  `SITEBIN_CLUSTER_ADDRESS` is `cluster-<n>:7443`, an alias that exists on
  this network alone, so disconnecting a node from it cuts the cluster's
  traffic and nothing else. (Docker's DNS answers a container's own name with
  its address on another network.)

`sbc-dind` publishes each port below on 127.0.0.1 of this host, and the
engine's API on `-DindPort`.

| Container | Role | Published on 127.0.0.1 |
|---|---|---|
| `sbc-w` | starts as a single instance, becomes the writer | 18080, 18443, health 17444 |
| `sbc-f` | a serving follower, without IPv6 | 28080, 28443, health 27444 |
| `sbc-t` | a follower switched off, the switchover's target | 38080, 38443, health 37444 |
| `sbc-x` | a fourth node, briefly, with a different mail password | none |
| `sbc-haproxy` | `haproxy.cfg`: TCP mode, PROXY v2, `/serve` checks every second, a draining node's 404 a soft stop that keeps its open connections, connections to a node marked down closed, a refused connection retried on another node, only abnormal connections logged | 48080, 48443 |
| `sbc-pebble`, `sbc-challtestsrv` | the ACME CA (`pebble-config.json`) and its DNS, which answers every name with HAProxy's address | none |
| `sbc-mailpit` | the forms SMTP server, where the cluster's operator mail lands | 48025 |
| `sbc-helper` | curl inside the public network | none |
| `sbc-agent-w`, `sbc-agent-f` | `sitebin agent` beside w and f (step 16) | none |

Every node's data is a `volume-subpath` of one volume, `sbc-host` (`w`, `f`,
`t`, `x`), with a socket volume for the snapshots agent, so an agent can be
started beside any node later. Each node runs with `--restart unless-stopped`,
`--stop-timeout 150` (a node that was asked to stop finishes what is open),
the Docker socket and one environment file (`.work/cluster/node.env`), which
sets HTTPS through Pebble (`SITEBIN_ACME_CA`, `SITEBIN_ACME_CA_ROOT`), the
view wildcard from the local CA (`SITEBIN_TLS_SNIPPET=issuer internal`),
`SITEBIN_PROXY_FROM` to HAProxy's address, a staleness limit of one minute and
`SITEBIN_CLUSTER_TEST_HOLD=1`, which is for testing only.

Requests from the host go to the published ports with `curl.exe
--connect-to`, so Host and SNI are the real names; the trust bundle is
Pebble's issuing root plus the cluster's local CA root.

## The steps

1. **Init and join.** `cluster init` on a running single instance, a restart,
   two join tokens, f and t join; `serve on f`; `status` lists three nodes at
   epoch 1 with f in rotation and t off; `status --json` names no
   configuration difference and prints no fingerprint value; a fourth node
   with another `SITEBIN_SMTP_PASS` shows `config_differs: [mail]` and
   leaves; the instance secret and the CA stay as they are.
2. **Syncing.** Sign-ups, a create, a replace of the site's files, a rename,
   a site deletion, a domain with a path, a redirect, a git push and an
   account deleted through its dashboard form each reach every node within
   30 s; the deleted account's folder is gone on the followers. A deleted
   site's statistics and log are a unit of their own, which the writer
   journals at most a minute late, so its whole folder is gone within 90 s.
3. **A held file is never served.** A page the abuse rules block is uploaded
   to an untrusted site while the helper fetches it from f 200 times: no
   answer carries it, and f ends at 410. A page of an untrusted site that
   asks for a password gets the warning page on w and f, and the cookie f
   sets when the visitor goes on lets them through on both.
4. **Statistics.** 20 page views through f and 5 through w count 25 views on
   the writer and 25 page views in the analytics day.
5. **Certificates.** A handshake at f gets a custom domain's certificate
   issued (HTTP-01 through HAProxy); w and f serve the same serial; t holds
   the same certificate. Out of rotation a follower's TLS check allows no
   certificate, so t, switched off, completes no handshake for the custom
   domain, and answers 503 over TLS for the base domain.
6. **Rotation and refusals.** `serve off f` takes f out within one poll
   round (every node polls the others every 10 s and learns the change
   then) and HAProxy serves through w; a switched-off node's own port
   answers 503. A kept-alive connection opened while w alone served, with
   w then switched off: w refuses at once, so the requests of the two
   seconds before HAProxy's check notices get 503; then HAProxy closes the
   connection (`on-marked-down shutdown-sessions`) and the next request
   opens one to f. Without that option every later request on it got 503.
7. **Forwarding.** The client address survives in provenance; a forged
   PROXY header from a client never sets it; security headers through f are
   never doubled, HSTS and Alt-Svc appear once; compressed bodies equal w's;
   a 4 MB upload with `Expect: 100-continue`; f forwards without IPv6; 2000
   forwards and the TIME_WAIT count; a writer that vanishes makes a
   forwarded request answer 503 within 40 s of its sending (the
   connection's 30 s user timeout, which the kernel acts on at its next
   retransmission timer, then at most a 5 s dial, which the lookup of the
   vanished node's name can use up).
8. **A container site** (the fixture of `e2e/fixtures/containers`) runs on
   the writer only, labelled with its node id; no node warns about an
   image; its domain answers through f while w is switched off.
9. **The planned switchover**, measured: writes every 200 ms and reads every
   100 ms through HAProxy while w hands over to t, with an issuance in
   flight. No acknowledged write is lost, no held write is refused or cut,
   the longest gap is within its bound, no read fails, f stays in rotation,
   HAProxy soft-stops w (NOLB) before it marks it down, the container moves
   to t. And back to w, again with no held write refused or cut, and both t
   and w soft-stopped. Measured besides: what three slow downloads open on
   w (one to its own port, two through HAProxy) get when w ends.
10. **Kill -9 during each switchover step**, with the test hold: w at
    paused, frozen, prepared and confirmed; t at catching-up and committed;
    and w killed while t holds at committed. Each row starts with w the
    writer (switched back once w is promotable again), every node at w's
    epoch, f in rotation and t promotable again. Each
    time one writer, one epoch, no acknowledged write lost, no project on
    two nodes.
11. **Kill -9 during an apply**: f is killed while it stages a 300 MB file
    and catches up after its restart.
12. **The staleness limit**: with w stopped, f serves for the limit less
    25 s, then leaves the rotation, and comes back within 90 s of w's start
    (a follower asks a vanished writer again after a wait that doubles up
    to a minute).
13. **Emergency promotion and the returning writer**: w cut off takes two
    writes; t is promoted, and a write through HAProxy lands on it once f is
    back in HAProxy's rotation; w comes back as a follower and sets its
    writes aside; the console lists the set-aside and the hot copy; one mail
    says so. Back to w.
14. **The returning writer that reaches nobody** is pending, refuses
    `sitebin backup`, and writes again after `cluster resume --yes`.
15. **The version rule**: t on the older image is not promotable, and both
    `switch` and `promote` refuse it for its version.
    When the versions also differ in what a node must know to serve a site,
    it applies nothing and the writer's status says to update it. On the
    current image it catches up.
16. **An instance restore** through the agent bumps the epoch with a restore
    entry, and f and t reset to the restored tree; an agent on a follower's
    folder answers 409. The agent's `backup-now` hook runs `sitebin backup`
    as root, and w's server, which runs as the container's user, still
    drains the change note the backup leaves.
17. **Planned restarts**, with t switched off so that only w and f serve. f
    is restarted while HAProxy holds two downloads of 42 s on it, one over
    HTTP/2 and one over HTTP/1.1: both end whole, HAProxy soft-stops f
    (NOLB) meanwhile and gives every new connection to w, and no read
    fails. Restarted again with one HTTP/1.1 download of 24 MiB open, which
    its server is done with while the client still reads megabytes of it
    from buffers on the way, f stays until the client has them: the byte
    count and the SHA-256 are right. With nothing open, f ends within 15 s.
    As soon as it serves again, w is restarted, the writer, which waits
    less (nobody can write until it is back): a download of 13 s open on it
    through HAProxy ends whole, HAProxy soft-stops w and gives new
    connections to f, w ends within 25 s, and no acknowledged write is
    lost. A node that closes its health listener at the signal fails the
    checks of the HTTP/2 download, of the 24 MiB one and of the writer's:
    HAProxy marks it down and cuts its connections within 2 s. (All of the
    8 MiB over HTTP/1.1 are on their way to the client by then.)
18. **A paused replica**: t is not promotable and `switch` is refused with the
    site's name; unpaused it is promotable again.
19. **A restarted follower and a killed database** replicate again without a
    new copy.
20. **A compose file that does not parse**: the switchover works, the other
    site's project runs on the new writer.
21. **The database out of the compose file** at an emergency promotion: the
    project does not start on an empty database.
22. **One node with files, two with replicas**: the writer is killed and the
    promoted follower killed in the middle of the take-over; the files on the
    third node stay complete.
23. **A released node on a follower** for a while copies the database as files
    (one on 1.2 takes nothing over); after the upgrade and a promotion before
    the new copy is done, the project does not start on an older or empty
    database.
24. **A released node in the middle of a take-over** says that `db` is not a
    folder; back on the new version the take-over goes on.
25. **A released node cannot take over** (refused for its version); the
    replica it did not know is kept for 30 days on the upgraded node, and
    `replica use` starts the database from it.
26. **A follower with containers off** copies the database as files and is no
    target while the writer runs containers; with containers on again it is.
27. **Deleting the site** removes replica containers, networks and folders.
28. **Changes received and not applied** at a promotion are applied; what the
    old writer took alone is in the database it sets aside, read on a copy.
29. **A writer whose sites are missing** (an empty `sites/`): it answers with an
    error, then does not start, and refuses a backup; the followers keep every
    site, replica and copy; with the folder back all goes on.
30. **Back to the released version and up again**, in the documented order,
    with every confirmed row on both. This is before step 31, because no node
    can go back once the cluster has a new CA.
31. **Removing a node** changes the instance secret and the CA. While a node
    runs the released version, the CA stays; once it is updated, the CA changes
    by itself, and neither a token from before nor a released node can join.
    With a node away, the command names it and keeps the secret; back, that node
    takes the new list and the new CA. Otherwise every node has confirmed the
    removal when the command ends: one start of the project, no new copy; and
    the same with the writer killed right after it.
32. **Leave, remove, restore and init**: replicas go, a folder on its own does
    not start the project on an empty database, its instance restore and a new
    cluster still hold it until `replica forget`, and no replica container is
    left.
33. **Cleanup** of everything the run made (unless `-Keep`).

From step 8 on, a client inserts numbered rows into the container site's
database, and the steps that move the writer check that every row the site
confirmed is there (after an emergency: every row confirmed before the cut).

No step proves: a PostgreSQL database; a replica given up at its memory limit,
a full disk or a diverged one; the operator's mails about replicas; a
`replica forget`; a machine other than the one engine all nodes share.

At the end the script prints the measured numbers: each switchover's pause
with the writes refused and cut during it, HAProxy's states of w and t
during each switch, what the downloads open on w got as it ended, the
longest gap between acknowledged writes and its bound, TIME_WAIT after
2000 forwards, how soon a vanished writer turns a forward into 503, when f
left the rotation without a writer, the kept connection's answers, and how
long f and w took to end when they were asked to stop, with what the
downloads open on them got.

## What it touches

On this host's engine only `sbc-dind`: the script removes a leftover one at
the start and removes it again at the end (unless `-Keep`), and with it
everything the cluster made. It never prunes. On the host it needs its
ports free, and it refuses to start when one is in use.

Why an engine of its own:

- A node's container project needs a network from the engine's address
  pools. A busy engine runs out of them ("all predefined address pools have
  been fully subnetted"), and the project cannot start.
- A node that stops being the writer removes its own container projects and
  those no node labelled, a single instance's from before it joined a
  cluster. On a shared engine that would include another instance's
  projects.

`docker kill` counts as a stop the operator made, so `--restart
unless-stopped` does not bring a killed node back: the script starts it, as
a host's supervisor would.

## A kept cluster

```powershell
powershell -File e2e\cluster.ps1 -Until 13 -Keep -BaseDomain sitebin.localhost
```

A browser resolves `*.localhost` to 127.0.0.1 by itself. The console is
`https://sitebin.localhost:48443/account`, signed in as `admin@example.test`
with the password `cluster-e2e-password` (test-only); the Cluster tab is
under the admin view. Its certificates come from Pebble and the cluster's
local CA (`.work/cluster/bundle.pem`), so the browser warns until you trust
that bundle. Step 13 leaves a set-aside on w, a hot copy of the container
site, and the warnings of the nodes. `-From 14` goes on, `-From 33` cleans
up.

To repeat a failed step, keep the cluster (`-Keep`) and run
`-From N -Until N -Keep`. Steps 18 to 32 first bring the cluster to their own
starting point (w writes, f and t replicate).

## Pinned images

| Variable | Image |
|---|---|
| `$Pebble` | `ghcr.io/letsencrypt/pebble:2.10.3@sha256:0c81f05db371f436c97fb894bd6d2ab8fc9c8e2ce40f8bef8a8e15941bcd75ef` |
| `$Challtestsrv` | `ghcr.io/letsencrypt/pebble-challtestsrv:2.10.3@sha256:0152c8cb506e2ecba2900ed47d23932e27e3e6575a7d2c8ef93c7719ee3dea4c` |
| `$HAProxy` | `haproxy:3.2-alpine@sha256:6e68cf7542cc9e23f052ce6bf95af9d3373685fe1f766caa58a6620188f34099` (3.2.28) |
| `$Curl` | `curlimages/curl:8.23.0@sha256:3fb7e13e5d179a845c97d78204f3f1064d1907037f26a3ebf91710571151fd93` |
| `$Mailpit` | `axllent/mailpit:v1.34.1@sha256:1c0beb8db617aa61841cfcbb166529a6c246f606059038e3b0bf08d609fbfb3d` |
| `$Dind` | `docker:29.1.3-dind@sha256:173f284a4299164772a90f52b373e73e087583c0963f1334c9995f190ef6f3f5` (the engine of its own, on this host's engine) |

Pebble and challtestsrv come from the same release. `pebble-config.json` is
Pebble's default configuration with `httpPort` 80 and `tlsPort` 443, so its
validation reaches HAProxy's ports.
