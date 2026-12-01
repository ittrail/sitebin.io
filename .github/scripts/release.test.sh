#!/usr/bin/env bash
# Tests for release.sh. Fixture changelogs live in a temp dir.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
rel="$here/release.sh"
fails=0
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

ok()   { echo "ok   $1"; }
fail() { echo "FAIL $1"; fails=$((fails + 1)); }

# expect <name> <want-exit> <cmd...>
expect() {
  local name="$1" want="$2"; shift 2
  "$@" >/dev/null 2>&1
  local got=$?
  if [ "$got" -eq "$want" ]; then ok "$name"; else fail "$name (exit $got, want $want)"; fi
}

cl() { # cl name <content> -> path
  printf '%s\n' "$2" > "$tmp/$1.md"
  echo "$tmp/$1.md"
}

good="$(cl good $'# Changelog\n\n## [Unreleased]\n\n## [1.0.0] - 2026-12-02\n\nFirst release.\n\n## [0.9.0] - 2026-01-01\n\nOld.')"
expect "check v1.0.0 with a dated section" 0 env CHANGELOG="$good" bash "$rel" check v1.0.0
expect "check v1.0 is not a version tag" 1 env CHANGELOG="$good" bash "$rel" check v1.0
expect "check 1.0.0 without v" 1 env CHANGELOG="$good" bash "$rel" check 1.0.0
unrel="$(cl unrel $'# Changelog\n\n## [Unreleased]\n\nSomething.')"
expect "check v1.0.0 with only Unreleased" 1 env CHANGELOG="$unrel" bash "$rel" check v1.0.0
empty="$(cl empty $'# Changelog\n\n## [1.0.0] - 2026-12-02\n\n## [0.9.0] - 2026-01-01\n\nOld.')"
expect "check v1.0.0 with an empty section" 1 env CHANGELOG="$empty" bash "$rel" check v1.0.0
placeholder="$(cl ph $'# Changelog\n\n## [1.0.0] - YYYY-MM-DD\n\nText.')"
expect "check v1.0.0 with the date placeholder" 1 env CHANGELOG="$placeholder" bash "$rel" check v1.0.0
rc="$(cl rc $'# Changelog\n\n## [1.1.0-rc.1] - 2026-12-09\n\nCandidate.')"
expect "check v1.1.0-rc.1 with its own section" 0 env CHANGELOG="$rc" bash "$rel" check v1.1.0-rc.1
rcno="$(cl rcno $'# Changelog\n\n## [1.1.0] - 2026-12-09\n\nFinal.')"
expect "check v1.1.0-rc.1 with only the final section" 1 env CHANGELOG="$rcno" bash "$rel" check v1.1.0-rc.1

expect "verify enterprise" 0 bash "$rel" verify-version "sitebin v1.0.0 (enterprise edition, trusted license roots: 10)" v1.0.0 enterprise
expect "verify enterprise NONE" 1 bash "$rel" verify-version "sitebin v1.0.0 (enterprise edition, trusted license roots: NONE (unlicensable build))" v1.0.0 enterprise
expect "verify enterprise UNUSABLE" 1 bash "$rel" verify-version "sitebin v1.0.0 (enterprise edition, trusted license roots: UNUSABLE (bad key))" v1.0.0 enterprise
expect "verify enterprise zero roots" 1 bash "$rel" verify-version "sitebin v1.0.0 (enterprise edition, trusted license roots: 0)" v1.0.0 enterprise
expect "verify community" 0 bash "$rel" verify-version "sitebin v1.0.0 (community edition)" v1.0.0 community
expect "verify community with another tag" 1 bash "$rel" verify-version "sitebin dev (community edition)" v1.0.0 community
expect "verify community output for enterprise" 1 bash "$rel" verify-version "sitebin v1.0.0 (community edition)" v1.0.0 enterprise
expect "verify enterprise output for community" 1 bash "$rel" verify-version "sitebin v1.0.0 (enterprise edition, trusted license roots: 10)" v1.0.0 community
expect "verify community: a tag's dots are literal" 1 bash "$rel" verify-version "sitebin v1X0X0 (community edition)" v1.0.0 community
expect "verify enterprise: a tag's dots are literal" 1 bash "$rel" verify-version "sitebin v1X0X0 (enterprise edition, trusted license roots: 10)" v1.0.0 enterprise
expect "verify enterprise: nothing after the count" 1 bash "$rel" verify-version "sitebin v1.0.0 (enterprise edition, trusted license roots: 10) x" v1.0.0 enterprise
expect "verify enterprise: a candidate tag" 0 bash "$rel" verify-version "sitebin v1.1.0-rc.1 (enterprise edition, trusted license roots: 2)" v1.1.0-rc.1 enterprise

c="ghcr.io/ittrail/sitebin.io:1.0.0@sha256:$(printf 'a%.0s' $(seq 64))"
e="ghcr.io/ittrail/sitebin.io:1.0.0-ee@sha256:$(printf 'b%.0s' $(seq 64))"
out="$(CHANGELOG="$good" bash "$rel" notes v1.0.0 "$c" "$e")"
first="$(printf '%s\n' "$out" | head -n1)"
if [ "$first" = "First release." ]; then ok "notes start with the section text"; else fail "notes first line: '$first'"; fi
case "$out" in *"$c"*) ok "notes carry the community ref";; *) fail "notes lack the community ref";; esac
case "$out" in *"$e"*) ok "notes carry the enterprise ref";; *) fail "notes lack the enterprise ref";; esac
case "$out" in *"Old."*) fail "notes leak the next section";; *) ok "notes stop at the next section";; esac

if [ "$fails" -ne 0 ]; then echo "$fails failure(s)"; exit 1; fi
echo "all passed"
