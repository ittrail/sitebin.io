#!/usr/bin/env bash
# Tests for the deploy action and scripts/deploy.sh: what they print, pack and
# send. curl is a stand-in that records its arguments; zip is the real one.
set -u
repo="$(cd "$(dirname "$0")/../.." && pwd)"
fails=0
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

ok()   { echo "ok   $1"; }
fail() { echo "FAIL $1"; fails=$((fails + 1)); }
# has/lacks <name> <file> <text>: a line of the file holds the text, or none.
has()   { if grep -qF -- "$3" "$2"; then ok "$1"; else fail "$1"; fi; }
lacks() { if grep -qF -- "$3" "$2"; then fail "$1"; else ok "$1"; fi; }

mkdir -p "$tmp/bin" "$tmp/site/.git" "$tmp/site/sub/.git" "$tmp/site/.well-known"
echo hi > "$tmp/site/index.html"
echo token > "$tmp/site/.git/config"
echo token > "$tmp/site/sub/.git/config"
echo keep > "$tmp/site/sub/.gitignore"
echo keep > "$tmp/site/.well-known/security.txt"
cat > "$tmp/bin/curl" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$OUT/args"
for a in "$@"; do case "$a" in zip=@*) cp "${a#zip=@}" "$OUT/site.zip" ;; esac; done
cat "$OUT/answer"
STUB
chmod +x "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH" OUT="$tmp"

created='{"edit_password":"s3cret-pw","edit_url":"https://sitebin.example.com/e/abc","view_url":"https://x.sitebin.example.com"}'
updated='{"edit_url":"https://sitebin.example.com/e/abc","view_url":"https://x.sitebin.example.com"}'

# The action's script, as the runner gets it.
sed -n '/^      run: |$/,$p' "$repo/.github/actions/deploy/action.yml" | sed '1d;s/^        //' > "$tmp/action.sh"

action() { # action <answer> <VAR=value...>
  printf '%s\n' "$1" > "$tmp/answer"; shift
  : > "$tmp/output"
  env GITHUB_OUTPUT="$tmp/output" FOLDER="$tmp/site" "$@" bash "$tmp/action.sh" > "$tmp/log" 2>&1
}
script() { # script <answer> <VAR=value...>
  printf '%s\n' "$1" > "$tmp/answer"; shift
  env "$@" sh "$repo/scripts/deploy.sh" "$tmp/site" > "$tmp/log" 2>&1
}
packed() { # packed <name>: what the last run sent
  unzip -Z1 "$tmp/site.zip" > "$tmp/names"
  lacks "$1: no repository in the site" "$tmp/names" ".git/"
  has "$1: other dot files stay" "$tmp/names" "sub/.gitignore"
  has "$1: .well-known stays" "$tmp/names" ".well-known/security.txt"
}
secret='a;type=text/html b'

if action "$created" BASE_URL=https://sitebin.example.com VIEW_PASSWORD="$secret"; then ok "action: create"; else fail "action: create"; fi
has "action: the password is an output" "$tmp/output" "edit_password=s3cret-pw"
has "action: the edit URL is an output" "$tmp/output" "edit_url=https://sitebin.example.com/e/abc"
has "action: the view URL is in the log" "$tmp/log" "https://x.sitebin.example.com"
has "action: the password is masked" "$tmp/log" "::add-mask::s3cret-pw"
if grep -v '^::add-mask::' "$tmp/log" | grep -q "s3cret-pw"; then fail "action: the password is in the log"; else ok "action: the password is not in the log"; fi
if [ "$(grep -xF -B1 -- "view_password=$secret" "$tmp/args" | head -1)" = "--form-string" ]; then ok "action: the view password is sent as it is"; else fail "action: the view password is sent as it is"; fi
packed action

if action "$updated" EDIT_URL=https://sitebin.example.com/e/abc EDIT_PASSWORD=mine; then ok "action: update"; else fail "action: update"; fi
has "action: update has a view URL" "$tmp/output" "view_url=https://x.sitebin.example.com"

if script "$created" SITEBIN_BASE=https://sitebin.example.com SITEBIN_MODE=viewer SITEBIN_VIEW_PASSWORD="$secret"; then ok "script: create"; else fail "script: create"; fi
if [ "$(grep -xF -B1 -- "view_password=$secret" "$tmp/args" | head -1)" = "--form-string" ]; then ok "script: the view password is sent as it is"; else fail "script: the view password is sent as it is"; fi
has "script: the mode is sent" "$tmp/args" "mode=viewer"
packed script
if script "$updated" SITEBIN_EDIT_URL=https://sitebin.example.com/e/abc SITEBIN_EDIT_PASSWORD=mine; then ok "script: update"; else fail "script: update"; fi

[ "$fails" -eq 0 ] || { echo "$fails failed"; exit 1; }
echo "all passed"
