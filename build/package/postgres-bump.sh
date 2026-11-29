#!/usr/bin/env bash
# Refresh the pins in the onebox-postgres Dockerfile in place:
#   - POSTGRES_IMAGE and DEBIAN_IMAGE move to the digest their tag points at now.
#   - Each pgdg extension package moves to the newest build apt.postgresql.org
#     offers for the new base image.
# WAL-G, pgvector, and pgvectorscale are pinned by checksum or commit and stay
# as they are; bump those by hand. Prints one line per changed pin.
# Usage: build/package/postgres-bump.sh [DOCKERFILE]
set -euo pipefail

dockerfile=${1:-build/package/postgres.Dockerfile}

arg_value() {
  sed -n "s/^ARG $1=//p" "$dockerfile"
}

set_arg() {
  local name=$1 new=$2 old
  old=$(arg_value "$name")
  if [ -z "$old" ]; then
    echo "ARG $name not found in $dockerfile" >&2
    exit 1
  fi
  if [ "$old" != "$new" ]; then
    # '|' delimits: image references and Debian versions never contain it.
    sed -i.bak "s|^ARG $name=.*|ARG $name=$new|" "$dockerfile"
    rm -f "$dockerfile.bak"
    echo "$name: $old -> $new"
  fi
}

bump_image() {
  local name=$1 ref tag digest
  ref=$(arg_value "$name")
  tag=${ref%@*}
  digest=$(docker buildx imagetools inspect "$tag" --format '{{json .Manifest}}' | jq -r .digest)
  case "$digest" in
    sha256:*) ;;
    *) echo "could not resolve a digest for $tag" >&2; exit 1 ;;
  esac
  set_arg "$name" "$tag@$digest"
}

bump_image POSTGRES_IMAGE
bump_image DEBIAN_IMAGE

pg_major=$(arg_value PG_MAJOR)
postgres_image=$(arg_value POSTGRES_IMAGE)
case "$postgres_image" in
  "postgres:$pg_major-"*) ;;
  *) echo "PG_MAJOR=$pg_major does not match POSTGRES_IMAGE=$postgres_image" >&2; exit 1 ;;
esac
packages=(
  "POSTGIS_PACKAGE_VERSION=postgresql-$pg_major-postgis-3"
  "PG_CRON_PACKAGE_VERSION=postgresql-$pg_major-cron"
  "PGAUDIT_PACKAGE_VERSION=postgresql-$pg_major-pgaudit"
  "PG_REPACK_PACKAGE_VERSION=postgresql-$pg_major-repack"
  "PG_PARTMAN_PACKAGE_VERSION=postgresql-$pg_major-partman"
  "HYPOPG_PACKAGE_VERSION=postgresql-$pg_major-hypopg"
)
names=()
for entry in "${packages[@]}"; do
  names+=("${entry#*=}")
done

# Ask the new base image, once per published platform, which builds its pgdg
# source offers now. pgdg can publish a build for one architecture before the
# other, so a pin moves only to a version both offer.
# Each run uses the platform's own manifest digest: Docker's containerd image
# store refuses to pull one index digest for a second platform ("cannot
# overwrite digest"). The index is read once.
if ! index=$(docker buildx imagetools inspect "$postgres_image" --raw); then
  echo "could not read the image index for $postgres_image" >&2
  exit 1
fi
platform_digest() {
  jq -er --arg arch "$1" \
    'first(.manifests[]? | select(.platform.os == "linux" and .platform.architecture == $arch) | .digest)' \
    <<<"$index"
}
candidates() {
  docker run --rm --platform "linux/$1" "${postgres_image%@*}@$2" sh -c '
    apt-get update -qq >/dev/null || { echo "apt-get update failed" >&2; exit 1; }
    for package in "$@"; do
      printf "%s %s\n" "$package" "$(apt-cache policy "$package" | sed -n "s/^ *Candidate: //p")"
    done' sh "${names[@]}"
}
amd64=""
arm64=""
for arch in amd64 arm64; do
  if ! digest=$(platform_digest "$arch"); then
    echo "$postgres_image has no linux/$arch image" >&2
    exit 1
  fi
  if ! result=$(candidates "$arch" "$digest"); then
    echo "could not list pgdg candidates for linux/$arch" >&2
    exit 1
  fi
  case "$arch" in
    amd64) amd64=$result ;;
    arm64) arm64=$result ;;
  esac
done

for entry in "${packages[@]}"; do
  name=${entry%%=*}
  package=${entry#*=}
  version=$(printf '%s\n' "$amd64" | awk -v p="$package" '$1 == p { print $2 }')
  other=$(printf '%s\n' "$arm64" | awk -v p="$package" '$1 == p { print $2 }')
  if [ -z "$version" ] || [ "$version" = "(none)" ]; then
    echo "no candidate for $package" >&2
    exit 1
  fi
  if [ "$version" != "$other" ]; then
    echo "$package: amd64 offers $version, arm64 offers ${other:-nothing}; keeping the current pin" >&2
    continue
  fi
  set_arg "$name" "$version"
done
