#!/usr/bin/env bash
# Prints the Markdown changelog of a release: the commit titles since the
# previous release tag, grouped by their prefix (feat, fix, docs, Renovate's
# "Update ..."), with the bullet points of each commit message as sub-items.
# Used by the release workflow, which needs the full history and tags
# (actions/checkout with fetch-depth: 0).
#
#   scripts/changelog.sh v1.5.1
set -euo pipefail

tag=${1:?usage: changelog.sh <tag>}
repo=${GITHUB_REPOSITORY:-}

previous=$(git describe --tags --abbrev=0 --match 'v[0-9]*' "${tag}^" 2>/dev/null || true)

echo '## Changes'

# One record per commit: title, a unit separator, then the message body.
git log --no-merges --format='%x1e%s%x1f%b' "${previous:+${previous}..}${tag}" | awk '
  BEGIN { RS = "\036"; FS = "\037"; n = split("Features Fixes Documentation Dependencies Other", order, " ") }
  NF == 0 { next }
  {
    title = $1
    group = "Other"
    if (title ~ /^feat(\([^)]*\))?!?: /) group = "Features"
    else if (title ~ /^fix(\([^)]*\))?!?: /) group = "Fixes"
    else if (title ~ /^docs(\([^)]*\))?!?: /) group = "Documentation"
    else if (title ~ /^Update /) group = "Dependencies"
    sub(/^(feat|fix|docs)(\([^)]*\))?!?: /, "", title)
    entry = "- " title
    # Bullet points of the body become sub-items; indented lines continue them.
    m = split($2, lines, "\n")
    bullet = ""
    for (i = 1; i <= m; i++) {
      line = lines[i]
      if (line ~ /^- /) {
        if (bullet != "") entry = entry "\n  " bullet
        bullet = line
      } else if (bullet != "" && line ~ /^  +[^ ]/) {
        sub(/^ +/, "", line)
        bullet = bullet " " line
      } else {
        if (bullet != "") entry = entry "\n  " bullet
        bullet = ""
      }
    }
    if (bullet != "") entry = entry "\n  " bullet
    text[group] = text[group] entry "\n"
  }
  END {
    for (i = 1; i <= n; i++)
      if (order[i] in text) printf "\n### %s\n\n%s", order[i], text[order[i]]
  }
'

if [[ -n $previous && -n $repo ]]; then
  printf '\n**Full Changelog**: https://github.com/%s/compare/%s...%s\n' "$repo" "$previous" "$tag"
fi
