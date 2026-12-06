#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "$0")/.." && pwd)
target="$root/.cache/magpie"
sources_file="$root/sources.json"

mkdir -p "$root/.cache"

if [[ -n ${MAGPIE_PATCHED_SRC:-} && -d $MAGPIE_PATCHED_SRC ]]; then
  rm -rf "$target"
  ln -s "$MAGPIE_PATCHED_SRC" "$target"
  exit 0
fi

read_source_field() {
  local field=$1
  if command -v jq >/dev/null 2>&1; then
    jq -er --arg f "$field" '.magpie[$f]' "$sources_file"
  else
    sed -n '/"magpie": {/,/}/ { /"'"$field"'":/ { s/.*"'"$field"'": "\([^"]*\)".*/\1/p; q; } }' "$sources_file"
  fi
}

magpie_owner=$(read_source_field owner)
magpie_repo=$(read_source_field repo)
magpie_rev=$(read_source_field rev)

if [[ -z $magpie_owner || -z $magpie_repo || -z $magpie_rev ]]; then
  echo "failed to read magpie source metadata from $sources_file" >&2
  exit 1
fi

if [[ -d $target && -f "$target/.prepared-$magpie_rev" ]]; then
  exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

if [[ -n ${MAGPIE_SOURCE_CACHE:-} && -d $MAGPIE_SOURCE_CACHE ]]; then
  cp -R "$MAGPIE_SOURCE_CACHE" "$work/magpie"
else
  mkdir -p "$work/magpie"
  curl -fsSL --retry 2 "https://codeload.github.com/$magpie_owner/$magpie_repo/tar.gz/$magpie_rev" |
    tar -xz --strip-components=1 -C "$work/magpie"
fi

for patch in "$root"/patches/magpie/*.patch; do
  [[ -e $patch ]] || continue
  git -C "$work/magpie" apply "$patch"
done

chmod -R u+w "$work/magpie"
touch "$work/magpie/.prepared-$magpie_rev"
rm -rf "$target"
mv "$work/magpie" "$target"
