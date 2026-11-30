#!/usr/bin/env bash
# Provision the pinned release builder without changing tools on the runner.
set -euo pipefail

if [[ $# -ne 1 || $1 != /* ]]; then
    echo "usage: $0 ABSOLUTE_NEW_WORK_DIRECTORY" >&2
    exit 2
fi

source_dir=$(cd -- "$(dirname -- "$0")" && pwd -P)
inputs="$source_dir/release-inputs.json"
builder=$(jq -er '.ubuntu_builder' "$inputs")
snapshot=$(jq -er '.ubuntu_snapshot' "$inputs")
[[ $builder =~ ^docker\.io/library/ubuntu@sha256:[0-9a-f]{64}$ ]]
[[ $snapshot =~ ^[0-9]{8}T[0-9]{6}Z$ ]]
package_set=$(jq -er '.ubuntu_build_packages | to_entries[] | "\(.key)=\(.value)"' "$inputs")
mapfile -t packages <<<"$package_set"

work=$1
mkdir -m 0700 -- "$work"
docker run --rm -i --platform linux/amd64 --security-opt no-new-privileges \
    --cidfile "$work/container.cid" \
    --mount "type=bind,source=$source_dir,target=/source,readonly" \
    --mount "type=bind,source=$work,target=/work" \
    --mount type=bind,source=/etc/ssl/certs/ca-certificates.crt,target=/runner-ca.crt,readonly \
    "$builder" /bin/bash -s -- "$(id -u)" "$(id -g)" "$snapshot" "${packages[@]}" <<'BUILD'
set -euo pipefail
build_uid=$1
build_gid=$2
snapshot=$3
shift 3

cat > /etc/apt/sources.list.d/ubuntu.sources <<APT
Types: deb
URIs: https://snapshot.ubuntu.com/ubuntu/$snapshot/
Suites: noble noble-updates noble-security
Components: main universe
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
APT
# Snapshot metadata is intentionally historical. APT still verifies its signature.
apt_snapshot=(-o Acquire::https::CaInfo=/runner-ca.crt -o Acquire::Check-Valid-Until=false)
apt-get "${apt_snapshot[@]}" update
DEBIAN_FRONTEND=noninteractive apt-get "${apt_snapshot[@]}" install --no-install-recommends -y \
    ca-certificates curl jq python3 xz-utils "$@"

setpriv --reuid "$build_uid" --regid "$build_gid" --clear-groups \
    env HOME=/work /bin/bash /source/build-release.sh /work/build \
    /work/source-scanner-v3-linux-amd64.tar /work/source-scanner-NOTICE.txt \
    /work/source-scanner-relink-linux-amd64.tar.gz
BUILD
