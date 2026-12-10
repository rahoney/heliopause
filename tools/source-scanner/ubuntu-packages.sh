#!/usr/bin/env bash
# Select packages from the authenticated snapshot. Only the transport can vary.
set -euo pipefail
export LC_ALL=C DEBIAN_FRONTEND=noninteractive

snapshot=$1
shift
[[ $snapshot =~ ^[0-9]{8}T[0-9]{6}Z$ ]]
source_dir=$(cd -- "$(dirname -- "$0")" && pwd -P)
repository="$source_dir/ubuntu-snapshot/$snapshot"
source_url="file:$repository/"
snapshot_url="https://snapshot.ubuntu.com/ubuntu/$snapshot/"
archive_url=https://archive.ubuntu.com/ubuntu/
security_url=https://security.ubuntu.com/ubuntu/
librarian_url=https://launchpadlibrarian.net/
keyring=/usr/share/keyrings/ubuntu-archive-keyring.gpg
suites=(noble noble-updates noble-security)
cache=$(mktemp -d)
trap 'rm -r -- "$cache"' EXIT
chmod 0755 "$cache"
install -d -m 0700 -o _apt "$cache/partial"

# Pin the Ubuntu-signed selection before installing anything. APT independently
# authenticates InRelease and the exact Packages.xz it describes.
(cd "$repository" && sha256sum --strict --check snapshot.sha256)
cat > "$cache/ubuntu.sources" <<APT
Types: deb
URIs: $source_url
Suites: ${suites[*]}
Components: main
Architectures: amd64
Targets: Packages
By-Hash: no
Signed-By: $keyring
APT

# Historical metadata retains signature and package-hash enforcement.
transport=(-o Acquire::https::CaInfo=/runner-ca.crt -o Acquire::https::AllowRedirect=false
    -o Acquire::https::Timeout=15 -o Acquire::Retries=0)
apt_snapshot=("${transport[@]}" -o Acquire::Check-Valid-Until=false -o Acquire::ForceHash=sha256
    -o Acquire::Languages=none
    -o "Dir::Etc::sourcelist=$cache/ubuntu.sources" -o Dir::Etc::sourceparts=-
    -o "Dir::Cache::archives=$cache/")
packages=(install --no-install-recommends -y "$@")

matches_bytes() {
    local file=$1 size=$2 hash=$3
    [[ -f $file && ! -L $file ]] && test "$(stat -c '%s' "$file")" = "$size" &&
        printf '%s  %s\n' "$hash" "$file" | sha256sum --check --status
}

mkdir -m 0755 -- "$cache/lists"
apt_snapshot+=(-o "Dir::State::lists=$cache/lists/")
timeout --kill-after=5s 120s apt-get "${apt_snapshot[@]}" -o APT::Update::Error-Mode=any update
apt-get "${apt_snapshot[@]}" -qq --print-uris --download-only "${packages[@]}" > "$cache/plan"

plan_entry="^'([^']+)' ([A-Za-z0-9_.+%~:-]+\.deb) ([0-9]+) SHA256:([a-f0-9]{64})$"
filenames=() sizes=() hashes=() paths=()
while IFS= read -r entry; do
    if ! [[ $entry =~ $plan_entry ]]; then
        echo 'Unexpected entry in the signed snapshot download plan.' >&2
        exit 1
    fi
    uri=${BASH_REMATCH[1]} name=${BASH_REMATCH[2]} size=${BASH_REMATCH[3]} hash=${BASH_REMATCH[4]}
    path=${uri#"$source_url"}
    # Only literal pool paths and the escapes APT uses for version punctuation.
    path_check=${path//%2b/+}
    path_check=${path_check//%2B/+}
    path_check=${path_check//%7e/\~}
    path_check=${path_check//%7E/\~}
    if [[ $uri == "$path" || ! $path_check =~ ^pool/main/[A-Za-z0-9_.+~/-]+\.deb$ ||
        /$path_check/ == */../* || /$path_check/ == */./* || $path_check == *//* ]]; then
        echo 'Package URI is outside the fixed Ubuntu snapshot pool.' >&2
        exit 1
    fi
    filenames+=("$name") sizes+=("$size") hashes+=("$hash") paths+=("$path")
done < "$cache/plan"

# Immutable Launchpad file IDs are transport hints for this snapshot. The
# Ubuntu-signed APT plan remains the authority for package choice and bytes.
declare -A librarian
if [[ -f $repository/librarian.tsv ]]; then
    while read -r hash id extra; do
        [[ $hash =~ ^[0-9a-f]{64}$ && $id =~ ^[1-9][0-9]*$ && -z $extra ]]
        librarian[$hash]=$id
    done < "$repository/librarian.tsv"
fi

download_missing() {
    local base=$1 limit=$2 i name url id
    local -a downloads=()
    for i in "${!filenames[@]}"; do
        name=${filenames[i]}
        if [[ ! -e $cache/$name && ! -L $cache/$name ]] &&
            ! matches_bytes "$cache/partial/$name" "${sizes[i]}" "${hashes[i]}"; then
            rm -f -- "$cache/partial/$name" || return
            url="$base${paths[i]}"
            id=${librarian[${hashes[i]}]-}
            if [[ $base == "$librarian_url" ]]; then
                [[ -n $id ]] || continue
                url="$base$id/${paths[i]##*/}"
            fi
            downloads+=("$url" "$cache/partial/$name" "SHA256:${hashes[i]}")
        fi
    done
    if ((${#downloads[@]})); then
        timeout --kill-after=5s "$limit" /usr/lib/apt/apt-helper "${transport[@]}" download-file "${downloads[@]}"
    fi
}

if ! download_missing "$archive_url" 180s; then
    # Some snapshots only have a partial set of Librarian locations. The
    # following mirror pass also picks up any package without a location.
    download_missing "$librarian_url" 90s || true
    if ! download_missing "$security_url" 90s; then
        echo 'Official archives incomplete; acquiring the remaining pinned packages from the snapshot.' >&2
        download_missing "$snapshot_url" 90s
    fi
fi
for i in "${!filenames[@]}"; do
    name=${filenames[i]}
    file="$cache/$name"
    if [[ ! -e $file && ! -L $file ]]; then
        file="$cache/partial/$name"
    fi
    matches_bytes "$file" "${sizes[i]}" "${hashes[i]}"
    if [[ $file != "$cache/$name" ]]; then
        install -m 0644 "$file" "$cache/$name"
    fi
done
apt-get "${apt_snapshot[@]}" --no-download "${packages[@]}"
