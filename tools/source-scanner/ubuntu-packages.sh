#!/usr/bin/env bash
# Select packages from the authenticated snapshot. Only the transport can vary.
set -euo pipefail
export LC_ALL=C DEBIAN_FRONTEND=noninteractive

snapshot=$1
shift
[[ $snapshot =~ ^[0-9]{8}T[0-9]{6}Z$ ]]
snapshot_url="https://snapshot.ubuntu.com/ubuntu/$snapshot/"
archive_url=https://archive.ubuntu.com/ubuntu/
cache=$(mktemp -d)
trap 'rm -r -- "$cache"' EXIT
chmod 0755 "$cache"
install -d -m 0700 -o _apt "$cache/partial"
cat > "$cache/ubuntu.sources" <<APT
Types: deb
URIs: $snapshot_url
Suites: noble noble-updates noble-security
Components: main universe
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
APT

# Historical metadata retains signature and package-hash enforcement.
transport=(-o Acquire::https::CaInfo=/runner-ca.crt -o Acquire::https::AllowRedirect=false
    -o Acquire::https::Timeout=15 -o Acquire::Retries=0)
apt_snapshot=("${transport[@]}" -o Acquire::Check-Valid-Until=false -o Acquire::ForceHash=sha256
    -o "Dir::Etc::sourcelist=$cache/ubuntu.sources" -o Dir::Etc::sourceparts=-
    -o "Dir::Cache::archives=$cache/")
packages=(install --no-install-recommends -y "$@")
timeout --kill-after=5s 120s apt-get "${apt_snapshot[@]}" -o APT::Update::Error-Mode=any update
apt-get "${apt_snapshot[@]}" -qq --print-uris --download-only "${packages[@]}" > "$cache/plan"
if ! timeout --kill-after=5s 90s apt-get "${apt_snapshot[@]}" --download-only "${packages[@]}"; then
    echo 'Snapshot download incomplete; acquiring missing packages from the official archive.' >&2
fi

plan_entry="^'([^']+)' ([A-Za-z0-9_.+%~:-]+\.deb) ([0-9]+) SHA256:([a-f0-9]{64})$"
filenames=() sizes=() hashes=() downloads=()
while IFS= read -r entry; do
    if ! [[ $entry =~ $plan_entry ]]; then
        echo 'Unexpected entry in the signed snapshot download plan.' >&2
        exit 1
    fi
    uri=${BASH_REMATCH[1]} name=${BASH_REMATCH[2]} size=${BASH_REMATCH[3]} hash=${BASH_REMATCH[4]}
    path=${uri#"$snapshot_url"}
    # Only literal pool paths and the escapes APT uses for version punctuation.
    path_check=${path//%2b/+}
    path_check=${path_check//%2B/+}
    path_check=${path_check//%7e/\~}
    path_check=${path_check//%7E/\~}
    if [[ $uri == "$path" || ! $path_check =~ ^pool/[A-Za-z0-9_.+~/-]+\.deb$ ||
        /$path_check/ == */../* || /$path_check/ == */./* || $path_check == *//* ]]; then
        echo 'Package URI is outside the fixed Ubuntu snapshot pool.' >&2
        exit 1
    fi
    filenames+=("$name") sizes+=("$size") hashes+=("$hash")
    if [[ ! -e $cache/$name && ! -L $cache/$name ]]; then
        downloads+=("$archive_url$path" "$cache/partial/$name" "SHA256:$hash")
    fi
done < "$cache/plan"

if ((${#downloads[@]})); then
    timeout --kill-after=5s 180s /usr/lib/apt/apt-helper "${transport[@]}" download-file "${downloads[@]}"
fi
for i in "${!filenames[@]}"; do
    name=${filenames[i]}
    file="$cache/$name"
    if [[ ! -e $file && ! -L $file ]]; then
        file="$cache/partial/$name"
    fi
    test -f "$file" && test ! -L "$file"
    test "$(stat -c '%s' "$file")" = "${sizes[i]}"
    printf '%s  %s\n' "${hashes[i]}" "$file" | sha256sum --check --status
    if [[ $file != "$cache/$name" ]]; then
        install -m 0644 "$file" "$cache/$name"
    fi
done
apt-get "${apt_snapshot[@]}" --no-download "${packages[@]}"
