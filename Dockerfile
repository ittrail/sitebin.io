# EDITION=community (default, MIT) or enterprise (adds the ee/ premium tree,
# and Caddy's sitebin storage module, which cluster mode's Caddyfile names).
# Declared before the first FROM so it can pick the caddy stage below; the
# build stage declares it again for its own use.
ARG EDITION=community

# ---- backend: test + build (static binary) ----
# Base images are pinned by digest (multi-arch manifest list) so a build is
# reproducible and a moved tag cannot change what ships. Bump the tag AND the
# digest together: `docker buildx imagetools inspect <image:tag>`.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN apk add --no-cache git
RUN go mod download
COPY . .
# EDITION=community (default, MIT) or enterprise (adds the ee/ premium tree).
ARG EDITION=community
ARG VERSION=dev
# LICENSE_ROOTS is the comma-separated list of trusted Ed25519 ROOT public keys
# (base64) this build verifies enterprise licences against. It is baked in at
# BUILD time on purpose -- a public key fetched at runtime is one an attacker
# can substitute -- and it is a LIST so a root can be rotated without
# redistributing every binary. Empty (the default) means this build trusts
# nothing, which resolves to the unlicensed trial state and never to a refusal
# to start. The release pipeline passes the stack's root; e2e/license.ps1 passes
# a throwaway one it minted itself.
ARG LICENSE_ROOTS=""
# -timeout 30m, not go test's default 10m: the release builds arm64 under
# QEMU, where internal/httpapi alone takes 5-6 minutes, and a build whose
# Caddy stage is not cached compiles Caddy beside it. That pushed the package
# past 10 minutes on 2026-11-28 (enterprise, arm64) with no test hanging. The
# enterprise edition's cluster replication tests take minutes even natively,
# hence 30 rather than 20.
# Built for another platform than the builder's (arm64 under QEMU on an amd64
# runner), the build leaves out the tests of ee/cluster and ee/cluster/repl.
# Each drives several nodes against wall-clock deadlines, and on GitHub's
# runner they run about ten times slower under QEMU than natively: each ran
# past 30 minutes there on 2026-12-22, where the other packages took about
# 4 times their native time. CI's test job runs them natively before any image
# is built, and every other package still runs here.
# Any EDITION but the two fails the whole build: "FROM caddy-${EDITION}" below
# would otherwise read another value as an image to pull and ship its caddy.
ARG BUILDPLATFORM
ARG TARGETPLATFORM
RUN set -eux; \
    case "$EDITION" in community|enterprise) ;; *) echo "EDITION must be community or enterprise" >&2; exit 1;; esac; \
    if [ "$EDITION" = "enterprise" ]; then TAGS="-tags ee"; else TAGS=""; fi; \
    LDFLAGS="-s -w -X main.version=${VERSION}"; \
    if [ -n "$LICENSE_ROOTS" ]; then LDFLAGS="$LDFLAGS -X github.com/ittrail/sitebin.io/ee/licensing.trustedRootsB64=${LICENSE_ROOTS}"; fi; \
    PKGS=./...; \
    if [ "$TARGETPLATFORM" != "$BUILDPLATFORM" ]; then \
      PKGS=$(go list $TAGS ./... | grep -v -x -e github.com/ittrail/sitebin.io/ee/cluster -e github.com/ittrail/sitebin.io/ee/cluster/repl); \
    fi; \
    go vet $TAGS ./... && go test $TAGS -timeout 30m $PKGS; \
    CGO_ENABLED=0 go build $TAGS -trimpath -ldflags "$LDFLAGS" -o /out/sitebin ./cmd/sitebin

# ---- caddy with DNS modules for the wildcard certificate ----
# quic-go is replaced: Caddy 2.11.4 brought v0.59.1, whose congestion control
# leaves slow start at ~400 KB on RTT jitter alone and then grows the window
# ~8 KB/s (application_limited ↔ congestion_avoidance flapping), so HTTP/3
# stalls near 100 Mbit/s where TCP reaches 390 (qlog on the hosted instance,
# 2026-11-07). v0.64 fixes slow-start pacing and reordering/spurious-loss
# handling (#5882, #5905, #5923, #5925); no Caddy release carries it yet
# (2.11.9 brings v0.63.0). v0.64.1, not v0.65: v0.65 removed
# http3/qlog.DefaultConnectionTracer, which every Caddy release up to 2.11.9
# still calls.
# The builder image decides the Caddy version (CADDY_VERSION, v2.11.9 in this
# digest) and the Go that compiles it (go1.27.5).
# The --with lines below the replace are not plugins: each raises a module
# Caddy 2.11.9 brings at a version with a known vulnerability (govulncheck
# -mode=binary, 2026-11-28; issue #1) to its fixed release. --with only sets a
# minimum (Go's minimum version selection), so a newer Caddy that requires more
# is never pulled back the way a --replace would pull it. Each names a package
# Caddy already imports, because xcaddy blank-imports what --with names. Raise
# x/crypto together with x/net: xcaddy gets the lines one after the other, and
# a version of x/crypto below what x/net requires takes x/net back down. Drop a
# line once the Caddy in the builder requires that version itself.
# The DNS plugins are pinned too: without a version a build takes whatever was
# released last, and they hold the operator's DNS token.
FROM caddy:2-builder@sha256:409a9e515de42fb07fda78ac23b0c37f75d6a039858c399cad3de5c1c97eeeeb AS caddy-community
RUN xcaddy build \
    --replace github.com/quic-go/quic-go=github.com/quic-go/quic-go@v0.64.1 \
    --with golang.org/x/net/html@v0.64.0 \
    --with golang.org/x/crypto/ocsp@v0.60.0 \
    --with github.com/klauspost/compress/zstd@v1.20.5 \
    --with go.opentelemetry.io/otel@v1.47.0 \
    --with go.opentelemetry.io/otel/trace@v1.47.0 \
    --with go.opentelemetry.io/otel/sdk/trace@v1.47.0 \
    --with go.opentelemetry.io/otel/sdk/log@v1.47.0 \
    --with github.com/caddy-dns/cloudflare@v0.2.4 \
    --with github.com/caddy-dns/hetzner/v2@v2.0.1 \
    --with github.com/caddy-dns/duckdns@v0.5.0 \
    --with github.com/caddy-dns/netcup@v1.0.0 \
    --with github.com/caddy-dns/porkbun@v0.3.1

# ---- caddy for the enterprise image: the same build, plus the sitebin storage
# module (caddy/sitebinstorage, its own MIT Go module), which cluster mode's
# Caddyfile names. Its vet and tests run here, against the Caddy it builds into,
# and adapt the cluster goldens (SITEBIN_GOLDENS). -short skips the tests that
# hold leases of a few hundred ms against the clock: this stage runs beside the
# whole build stage, and under QEMU for arm64; local verification runs them.
# The builder digest, the replace and the raised modules are the community
# stage's, for the same reasons: keep the two stages' lines equal.
FROM caddy:2-builder@sha256:409a9e515de42fb07fda78ac23b0c37f75d6a039858c399cad3de5c1c97eeeeb AS caddy-enterprise
COPY caddy/sitebinstorage /src/sitebinstorage
COPY internal/caddygen/testdata/cluster-*.caddyfile /src/goldens/
RUN go -C /src/sitebinstorage vet ./... && SITEBIN_GOLDENS=/src/goldens go -C /src/sitebinstorage test -short ./...
RUN xcaddy build \
    --replace github.com/quic-go/quic-go=github.com/quic-go/quic-go@v0.64.1 \
    --with golang.org/x/net/html@v0.64.0 \
    --with golang.org/x/crypto/ocsp@v0.60.0 \
    --with github.com/klauspost/compress/zstd@v1.20.5 \
    --with go.opentelemetry.io/otel@v1.47.0 \
    --with go.opentelemetry.io/otel/trace@v1.47.0 \
    --with go.opentelemetry.io/otel/sdk/trace@v1.47.0 \
    --with go.opentelemetry.io/otel/sdk/log@v1.47.0 \
    --with github.com/caddy-dns/cloudflare@v0.2.4 \
    --with github.com/caddy-dns/hetzner/v2@v2.0.1 \
    --with github.com/caddy-dns/duckdns@v0.5.0 \
    --with github.com/caddy-dns/netcup@v1.0.0 \
    --with github.com/caddy-dns/porkbun@v0.3.1 \
    --with github.com/ittrail/sitebin.io/caddy/sitebinstorage=/src/sitebinstorage

# ---- the caddy the image ships: the edition's ----
FROM caddy-${EDITION} AS caddybuild

# ---- final: all-in-one, non-root ----
# The digest pins the base, but Alpine ships security fixes as package updates
# on the stable branch long before a new base image carries them (3.22.8 still
# has libcrypto3 3.5.9-r0 and zlib 1.3.2 while the branch has 3.5.9-r2 and
# 1.4), so every build upgrades what the base holds. The packages added below
# already came from the live branch; this extends that to the base's own.
# APK_REFRESH changes on every CI run (the workflow passes its run id): without
# it the build cache would hand back the layer of the first build with this
# line, and its packages, until the digest moved.
FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
ARG APK_REFRESH=""
RUN echo "packages as of run ${APK_REFRESH:-local}" \
    && apk upgrade --no-cache \
    && apk add --no-cache ca-certificates tini libcap mailcap git \
    && addgroup -S -g 1000 sitebin \
    && adduser -S -u 1000 -G sitebin -h /data sitebin \
    && mkdir -p /data && chown sitebin:sitebin /data
COPY --from=caddybuild /usr/bin/caddy /usr/bin/caddy
COPY --from=build /out/sitebin /usr/bin/sitebin
# let the non-root user bind :80/:443
RUN setcap cap_net_bind_service=+ep /usr/bin/caddy

USER sitebin
ENV SITEBIN_DATA_DIR=/data \
    XDG_DATA_HOME=/data/caddy-home \
    XDG_CONFIG_HOME=/data/caddy-home
VOLUME /data
# 80/443 = HTTP(S); 21 + 21000-21010 = optional FTP control + passive data
# (only used when SITEBIN_FTP_ENABLED=true; map them at `docker run` as needed).
EXPOSE 80 443 443/udp 21 21000-21010
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["sitebin", "healthcheck"]
ENTRYPOINT ["/sbin/tini", "--", "sitebin"]
CMD ["run"]
