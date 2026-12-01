#!/usr/bin/env bash
# Release helpers for .github/workflows/release.yml.
#
#   release.sh check <tag>
#   release.sh notes <tag> <community-ref> <enterprise-ref>
#   release.sh verify-version <output> <tag> <edition>
#   release.sh smoke <ref> <tag> <edition>
#
# CHANGELOG (env) names the changelog file, default CHANGELOG.md.
set -u

changelog="${CHANGELOG:-CHANGELOG.md}"
tag_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.[1-9][0-9]*)?$'

err() { echo "::error::$*"; }

# section <version> prints the text between the version's heading and the next
# "## " heading, if the heading carries a YYYY-MM-DD date.
section() {
  awk -v v="$1" '
    BEGIN { want = "## [" v "] - " }
    index($0, want) == 1 {
      d = substr($0, length(want) + 1)
      if (d ~ /^[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9][[:space:]]*$/) { on = 1; next }
    }
    on && /^## / { exit }
    on { print }
  ' "$changelog"
}

cmd_check() {
  local tag="${1:-}"
  if ! [[ "$tag" =~ $tag_re ]]; then
    err "tag '$tag' is not a version tag (vMAJOR.MINOR.PATCH or vMAJOR.MINOR.PATCH-rc.N)"
    return 1
  fi
  if [ ! -f "$changelog" ]; then
    err "$changelog does not exist"
    return 1
  fi
  local v="${tag#v}" text
  text="$(section "$v")"
  if [ -z "$(printf '%s' "$text" | tr -d '[:space:]')" ]; then
    err "$changelog needs a section '## [$v] - YYYY-MM-DD' with the release notes below it (with a real date, and text before the next '## ')"
    return 1
  fi
}

cmd_notes() {
  local tag="${1:-}" cref="${2:-}" eref="${3:-}"
  cmd_check "$tag" || return 1
  section "${tag#v}" | sed -e :a -e '/^[[:space:]]*$/{$d;N;ba' -e '}' | sed '/./,$!d'
  printf '\n### Images\n\n'
  printf -- '- Community edition (MIT): `%s`\n' "$cref"
  printf -- '- Enterprise edition (Elastic License 2.0, needs a licence key): `%s`\n' "$eref"
}

cmd_verify_version() {
  local out="${1:-}" tag="${2:-}" edition="${3:-}"
  case "$edition" in
    community)
      [ "$out" = "sitebin $tag (community edition)" ] && return 0 ;;
    enterprise)
      # The tag and the words are compared literally; only the root count is
      # a pattern.
      local prefix="sitebin $tag (enterprise edition, trusted license roots: "
      if [[ "$out" == "$prefix"* ]] && [[ "${out#"$prefix"}" =~ ^[1-9][0-9]*\)$ ]]; then
        return 0
      fi ;;
    *)
      err "unknown edition '$edition'"; return 1 ;;
  esac
  err "'sitebin version' printed '$out'; expected tag $tag, $edition edition$([ "$edition" = enterprise ] && echo ', with trusted license roots')"
  return 1
}

cmd_smoke() {
  local ref="${1:-}" tag="${2:-}" edition="${3:-}" out
  out="$(docker run --rm --entrypoint sitebin "$ref" version)" || { err "docker run failed for $ref"; return 1; }
  echo "$ref: $out"
  cmd_verify_version "$out" "$tag" "$edition"
}

sub="${1:-}"; [ $# -gt 0 ] && shift
case "$sub" in
  check)           cmd_check "$@" ;;
  notes)           cmd_notes "$@" ;;
  verify-version)  cmd_verify_version "$@" ;;
  smoke)           cmd_smoke "$@" ;;
  *) echo "usage: release.sh check|notes|verify-version|smoke ..." >&2; exit 2 ;;
esac
