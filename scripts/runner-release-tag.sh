#!/usr/bin/env bash
# One version for all platforms. A stable PR rehearses the real package version
# without publishing it; ordinary PRs and main use uniquely numbered previews.
set -euo pipefail
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
case ${GITHUB_REF:?missing GitHub ref} in
  refs/tags/*) tag=${GITHUB_REF#refs/tags/} ;;
  *)
    if [[ $GITHUB_REF == refs/heads/stable ||
          ( ${GITHUB_EVENT_NAME:-} == pull_request && ${GITHUB_BASE_REF:-} == stable ) ]]; then
      mapfile -t lines < "$root/VERSION"
      (( ${#lines[@]} == 1 )) || { echo 'VERSION must contain exactly one release version.' >&2; exit 1; }
      tag="v${lines[0]%$'\r'}"
      [[ $tag != *-* ]] || { echo 'stable requires MAJOR.MINOR.PATCH, not a prerelease.' >&2; exit 1; }
    else
      tag="v0.0.0-dev.${GITHUB_RUN_NUMBER:?}.${GITHUB_RUN_ATTEMPT:?}"
    fi ;;
esac
bash "$root/scripts/runner-package-version.sh" "$tag" >/dev/null
printf '%s\n' "$tag"
