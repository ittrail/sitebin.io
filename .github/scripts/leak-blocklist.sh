#!/usr/bin/env bash
# Refuses internal names in the tracked tree. The rules come from the env
# variable LEAK_BLOCKLIST (one Python regex per line, case-insensitive; blank
# lines and lines starting with # are skipped; rule n = line n). Output is
# "path:line: rule n" only, never the matched text: the list itself is secret.
# A clean run ends with "blocklist: <n> files checked against <m> rules, 0 hits".
#
# Without a list (no rule in LEAK_BLOCKLIST) the check passes with a notice only
# on a pull request (GITHUB_EVENT_NAME=pull_request: a fork's pull request gets
# no secrets), in a local run (GITHUB_EVENT_NAME unset) and in any repository
# other than the upstream one (GITHUB_REPOSITORY set and not LEAK_UPSTREAM,
# default ittrail/sitebin.io: a fork's own pushes have no secret either); in
# the upstream repository it fails on every other event.
# Exit 0 = no hit, 1 = hit or no list where one is required, 2 = cannot run.
set -u

bl="${LEAK_BLOCKLIST:-}"
if [ -z "$(printf '%s\n' "$bl" | sed -e 's/^[[:space:]]*//' -e '/^#/d' | tr -d '[:space:]')" ]; then
  repo="${GITHUB_REPOSITORY:-}"
  if [ -n "$repo" ] && [ "$repo" != "${LEAK_UPSTREAM:-ittrail/sitebin.io}" ]; then
    echo "::notice::LEAK_BLOCKLIST is not available in $repo (a fork); the blocklist step is skipped"
    exit 0
  fi
  case "${GITHUB_EVENT_NAME:-}" in
    "" | pull_request)
      echo "::notice::LEAK_BLOCKLIST is not available here (a pull request from a fork, or a local run); the blocklist step is skipped"
      exit 0 ;;
    *)
      echo "::error::LEAK_BLOCKLIST secret is not set"
      exit 1 ;;
  esac
fi

py=python3
command -v python3 >/dev/null 2>&1 || py=python
command -v "$py" >/dev/null 2>&1 || { echo "leak-blocklist: python is required" >&2; exit 2; }

"$py" -c '
import os, re, subprocess, sys

rules = []
for n, line in enumerate(os.environ["LEAK_BLOCKLIST"].splitlines(), 1):
    line = line.strip()
    if not line or line.startswith("#"):
        continue
    try:
        rules.append((n, re.compile(line, re.IGNORECASE)))
    except re.error:
        # Never print the exception: its message can quote the pattern.
        print("::error::blocklist rule %d is not a valid regular expression" % n)
        sys.exit(2)

ls = subprocess.run(["git", "ls-files", "-z"], stdout=subprocess.PIPE)
if ls.returncode != 0:
    print("::error::git ls-files failed (exit %d); the blocklist could not run" % ls.returncode)
    sys.exit(2)

hit = False
checked = 0
for raw in ls.stdout.split(b"\0"):
    if not raw:
        continue
    path = raw.decode("utf-8", "replace")
    try:
        with open(path, "rb") as f:
            data = f.read()
    except OSError:
        continue
    if b"\0" in data[:8000]:
        continue
    checked += 1
    for i, bline in enumerate(data.split(b"\n"), 1):
        text = bline.decode("utf-8", "replace")
        for n, rx in rules:
            if rx.search(text):
                print("%s:%d: rule %d" % (path, i, n))
                hit = True
if hit:
    sys.exit(1)
print("blocklist: %d files checked against %d rules, 0 hits" % (checked, len(rules)))
'
