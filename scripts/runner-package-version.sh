#!/usr/bin/env bash
# Keep package naming identical when building and verifying a tag.
set -euo pipefail

if [[ $# != 1 || ! "$1" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?$ ]]; then
  printf '%s\n' 'Expected a vMAJOR.MINOR.PATCH tag with an optional prerelease suffix.' >&2
  exit 1
fi
version=${1#v}
# A literal tilde sorts a prerelease before the corresponding final version.
printf '%s\n' "${version/-/\~}"
