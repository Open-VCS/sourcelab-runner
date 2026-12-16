#!/usr/bin/env bash
# Shared by the Linux package builder and the release asset verifier.
set -euo pipefail
pattern='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z]+)(\.[0-9A-Za-z]+)*)?$'
if [[ $# != 1 || ! "$1" =~ $pattern || ${#1} -gt 126 ]]; then
  printf '%s\n' 'Expected a vMAJOR.MINOR.PATCH tag with an optional dot-separated prerelease suffix.' >&2
  exit 1
fi
version=${1#v}
if [[ "$version" == *-* ]]; then
  IFS=. read -ra identifiers <<< "${version#*-}"
  for identifier in "${identifiers[@]}"; do
    if [[ "$identifier" =~ ^0[0-9]+$ ]]; then
      printf '%s\n' 'Numeric prerelease identifiers cannot have leading zeros.' >&2
      exit 1
    fi
  done
fi
printf '%s\n' "${version/-/\~}"
