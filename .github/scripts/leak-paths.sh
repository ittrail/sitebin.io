#!/usr/bin/env bash
# Refuses agent guides and design documents in the tracked tree:
#   - a tracked path CLAUDE.md or AGENTS.md (at any depth), or under the
#     internal design-docs folder;
#   - a tracked text file that names that folder.
# The folder name is built from pieces so this file does not hit itself.
# Exit 0 = clean, 1 = a hit.
set -u
d="docs/super""powers"
self=".github/scripts/leak-paths.sh"
bad=0

while IFS= read -r -d '' p; do
  if [[ "$p" =~ (^|/)(CLAUDE|AGENTS)\.md$ ]] || [[ "$p" == "$d/"* ]]; then
    echo "$p"
    bad=1
  fi
done < <(git ls-files -z)

# git grep -I skips binary files; keep path:line, never the line itself.
hits="$(git grep -nIF -e "$d" -- . ":(exclude)$self" | awk -F: '{print $1":"$2}')"
if [ -n "$hits" ]; then
  echo "$hits"
  bad=1
fi

exit "$bad"
