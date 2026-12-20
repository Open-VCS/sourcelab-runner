#!/usr/bin/env bash
set -euo pipefail
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp/scripts"
cp "$root/scripts/"{runner-release-tag,runner-package-version}.sh "$tmp/scripts/"
resolve() {
  GITHUB_REF="$1" GITHUB_EVENT_NAME="${2:-push}" GITHUB_BASE_REF="${3:-}" \
    GITHUB_RUN_NUMBER=42 GITHUB_RUN_ATTEMPT=3 bash "$tmp/scripts/runner-release-tag.sh"
}
printf '1.2.3\n' > "$tmp/VERSION"
[[ $(resolve refs/heads/stable) == v1.2.3 ]]
[[ $(resolve refs/pull/42/merge pull_request stable) == v1.2.3 ]]
[[ $(resolve refs/pull/42/merge pull_request main) == v0.0.0-dev.42.3 ]]
[[ $(resolve refs/heads/main) == v0.0.0-dev.42.3 ]]
[[ $(resolve refs/tags/v3.2.1) == v3.2.1 ]]
[[ $(resolve refs/tags/v3.2.1-rc.1) == v3.2.1-rc.1 ]]
printf '1.2.3\r\n' > "$tmp/VERSION"
[[ $(resolve refs/heads/stable) == v1.2.3 ]]
for contents in '' 'v1.2.3' '1.02.3' '1.2.3-alpha' $'1.2.3\n2.0.0'; do
  printf '%s\n' "$contents" > "$tmp/VERSION"
  if resolve refs/heads/stable; then echo 'accepted invalid stable version' >&2; exit 1; fi
done
if resolve refs/tags/vno; then echo 'accepted invalid tag' >&2; exit 1; fi
echo 'Runner version selection: 13 cases passed.'
