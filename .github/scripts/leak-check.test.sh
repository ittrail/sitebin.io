#!/usr/bin/env bash
# Tests for leak-blocklist.sh and leak-paths.sh. Synthetic values only; the
# internal path string is built at run time so the path rule does not hit
# this file itself.
set -u
here="$(cd "$(dirname "$0")" && pwd)"
d="docs/super""powers"
fails=0
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

ok()   { echo "ok   $1"; }
fail() { echo "FAIL $1"; fails=$((fails + 1)); }

newrepo() { # newrepo name -> prints dir
  local r="$tmp/$1"
  mkdir -p "$r"
  git -C "$r" init -q
  git -C "$r" config core.autocrlf false
  git -C "$r" config user.email t@example.com
  git -C "$r" config user.name t
  echo "$r"
}
track() { git -C "$1" add -A >/dev/null; }

run_bl() { # run_bl repo [list] -> sets out, code; no list = LEAK_BLOCKLIST unset.
  # GITHUB_EVENT_NAME is unset (a local run) unless EV names an event, and
  # GITHUB_REPOSITORY unless REPO names one (CI sets both for the real run).
  local repo="$1"; shift
  local vars=(-u GITHUB_EVENT_NAME -u GITHUB_REPOSITORY -u LEAK_UPSTREAM -u LEAK_BLOCKLIST)
  [ -n "${EV:-}" ] && vars+=("GITHUB_EVENT_NAME=$EV")
  [ -n "${REPO:-}" ] && vars+=("GITHUB_REPOSITORY=$REPO")
  [ $# -ge 1 ] && vars+=("LEAK_BLOCKLIST=$1")
  out="$(cd "$repo" && env "${vars[@]}" bash "$here/leak-blocklist.sh" 2>&1)"; code=$?
}
run_paths() {
  out="$(cd "$1" && bash "$here/leak-paths.sh" 2>&1)"; code=$?
}

# 1. a hit prints path:line: rule n, never the text
r="$(newrepo hit)"
printf 'first\nsee forbidden-word-xyz here\n' > "$r/a.txt"; track "$r"
run_bl "$r" "$(printf '%s\n' qqq-none '# c' forbidden-word-xyz)"
if [ "$out" = "a.txt:2: rule 3" ] && [ "$code" = 1 ] && ! grep -q forbidden-word-xyz <<<"$out"; then
  ok "blocklist hit"; else fail "blocklist hit (code=$code out=$out)"; fi

# 2. unset list in a local run: notice, exit 0
run_bl "$r"
if [ "$code" = 0 ] && grep -q '::notice::' <<<"$out"; then ok "unset list skips locally"; else fail "unset list (code=$code)"; fi

# 2b. no list on a pull request (a fork's): notice, exit 0
EV=pull_request run_bl "$r" ''
if [ "$code" = 0 ] && grep -q '::notice::' <<<"$out"; then ok "empty list skips on a pull request"; else fail "empty list on pull_request (code=$code out=$out)"; fi

# 2c. no list on any other event: error, exit 1. A list of comments only is no list.
for ev in push schedule workflow_dispatch; do
  EV=$ev run_bl "$r" ''
  if [ "$code" = 1 ] && [ "$out" = "::error::LEAK_BLOCKLIST secret is not set" ]; then ok "empty list fails on $ev"; else fail "empty list on $ev (code=$code out=$out)"; fi
done
EV=push run_bl "$r"
if [ "$code" = 1 ]; then ok "unset list fails on push"; else fail "unset list on push (code=$code)"; fi

# 2d. no list in a fork's own repository: notice, exit 0, on any event; in the
# upstream repository a push without the list still fails.
for ev in push schedule; do
  EV=$ev REPO=someone/sitebin.io run_bl "$r" ''
  if [ "$code" = 0 ] && grep -q '::notice::.*someone/sitebin.io' <<<"$out"; then ok "empty list skips in a fork on $ev"; else fail "empty list in a fork on $ev (code=$code out=$out)"; fi
done
EV=push REPO=ittrail/sitebin.io run_bl "$r" ''
if [ "$code" = 1 ] && [ "$out" = "::error::LEAK_BLOCKLIST secret is not set" ]; then ok "empty list fails upstream on push"; else fail "empty list upstream on push (code=$code out=$out)"; fi
EV=push REPO=someone/sitebin.io run_bl "$r" forbidden-word-xyz
if [ "$code" = 1 ] && [ "$out" = "a.txt:2: rule 1" ]; then ok "a fork with a list still checks it"; else fail "fork with a list (code=$code out=$out)"; fi
EV=push run_bl "$r" "$(printf '%s\n' '# only a comment' '   ')"
if [ "$code" = 1 ]; then ok "comment-only list fails on push"; else fail "comment-only list on push (code=$code)"; fi

# 3. invalid regex: exit 2, and the message names the rule, never its text
run_bl "$r" "$(printf '%s\n' qqq-none 'secret-pattern-xyz\q(')"
if [ "$code" = 2 ] && [ "$out" = "::error::blocklist rule 2 is not a valid regular expression" ] \
   && ! grep -q 'secret-pattern-xyz' <<<"$out"; then
  ok "invalid regex"; else fail "invalid regex (code=$code out=$out)"; fi

# 3b. git ls-files fails (no repository): exit 2
nogit="$tmp/nogit"; mkdir -p "$nogit"
out="$(cd "$nogit" && env -u GITHUB_EVENT_NAME GIT_CEILING_DIRECTORIES="$tmp" LEAK_BLOCKLIST=forbidden-word-xyz bash "$here/leak-blocklist.sh" 2>&1)"; code=$?
if [ "$code" = 2 ]; then ok "git ls-files failure"; else fail "git ls-files failure (code=$code out=$out)"; fi

# 4. binary file is skipped
r="$(newrepo bin)"
printf 'abc\0 forbidden-word-xyz\n' > "$r/b.bin"; track "$r"
run_bl "$r" 'forbidden-word-xyz'
if [ "$code" = 0 ] && [ "$out" = "blocklist: 0 files checked against 1 rules, 0 hits" ]; then ok "binary skipped"; else fail "binary skipped (code=$code out=$out)"; fi

# 5. agent guides and design docs by path
for p in CLAUDE.md sub/AGENTS.md "$d/specs/x.md"; do
  r="$(newrepo "p$RANDOM")"
  mkdir -p "$r/$(dirname "$p")"; echo hello > "$r/$p"; track "$r"
  run_paths "$r"
  if [ "$code" = 1 ] && grep -qF "$p" <<<"$out"; then ok "path $p"; else fail "path $p (code=$code out=$out)"; fi
done

# 6. a text file naming the internal path
r="$(newrepo ref)"
printf '%s\n' "$d/specs/x.md" > "$r/notes.md"; track "$r"
run_paths "$r"
if [ "$code" = 1 ] && grep -q '^notes.md:1' <<<"$out"; then ok "path text"; else fail "path text (code=$code out=$out)"; fi

# 7. clean repo: a green run says what it checked
r="$(newrepo clean)"
echo hello > "$r/readme.txt"; echo world > "$r/second.txt"; track "$r"
run_bl "$r" "$(printf '%s\n' '# c' forbidden-word-xyz other-word-xyz)"; c1=$code; o1=$out
run_paths "$r"; c2=$code
if [ "$c1" = 0 ] && [ "$c2" = 0 ]; then ok "clean repo"; else fail "clean repo ($c1,$c2)"; fi
if [ "$o1" = "blocklist: 2 files checked against 2 rules, 0 hits" ]; then ok "clean run prints its summary"; else fail "clean run summary (out=$o1)"; fi

[ "$fails" = 0 ]
