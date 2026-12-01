#!/usr/bin/env bash
# Select packages from the authenticated snapshot. Only the transport can vary.
set -euo pipefail
export LC_ALL=C DEBIAN_FRONTEND=noninteractive

snapshot=$1
shift
[[ $snapshot =~ ^[0-9]{8}T[0-9]{6}Z$ ]]
snapshot_url="https://snapshot.ubuntu.com/ubuntu/$snapshot/"
archive_url=https://archive.ubuntu.com/ubuntu/
security_url=https://security.ubuntu.com/ubuntu/
keyring=/usr/share/keyrings/ubuntu-archive-keyring.gpg
suites=(noble noble-updates noble-security)
cache=$(mktemp -d)
trap 'rm -r -- "$cache"' EXIT
chmod 0755 "$cache"
install -d -m 0700 -o _apt "$cache/partial"

write_sources() {
    cat > "$cache/ubuntu.sources" <<APT
Types: deb
URIs: $1
Suites: ${suites[*]}
Components: main
Architectures: amd64
Targets: Packages
Signed-By: $keyring
APT
}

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

recover_indices() {
    local repository=$1 suite release index index_path by_hash base hash size
    local -a releases=()
    index_path=main/binary-amd64/Packages.xz
    for suite in "${suites[@]}"; do
        releases+=("${snapshot_url}dists/$suite/InRelease" "$cache/partial/$suite.InRelease" '')
    done
    timeout --kill-after=5s 45s /usr/lib/apt/apt-helper "${transport[@]}" download-file "${releases[@]}"

    for suite in "${suites[@]}"; do
        release="$cache/partial/$suite.InRelease"
        test -f "$release" && test ! -L "$release"
        test "$(stat -c '%s' "$release")" -le 1048576
        # Only InRelease from the dated snapshot can select the index hash.
        gpgv --keyring "$keyring" --output "$cache/$suite.Release" "$release"
        if ! read -r hash size < <(awk -v path="$index_path" -v suite="$suite" '
            /^Suite: / { found_suite = ($2 == suite) }
            /^SHA256:$/ { in_section = 1; next }
            /^[^[:space:]]/ { in_section = 0 }
            in_section && NF == 3 && $3 == path { hash = $1; size = $2; count++ }
            END { if (found_suite && count == 1) print hash, size }
        ' "$cache/$suite.Release") || ! [[ $hash =~ ^[a-f0-9]{64}$ && $size =~ ^[1-9][0-9]{0,7}$ ]] || ((size > 32 * 1024 * 1024)); then
            printf 'Invalid signed snapshot index record for %s.\n' "$suite" >&2
            return 1
        fi
        index="$cache/partial/$suite.Packages.xz"
        by_hash="dists/$suite/${index_path%/*}/by-hash/SHA256/$hash"
        for base in "$snapshot_url" "$archive_url" "$security_url"; do
            rm -f -- "$index"
            if timeout --kill-after=3s 20s /usr/lib/apt/apt-helper "${transport[@]}" download-file \
                "$base$by_hash" "$index" "SHA256:$hash" && matches_bytes "$index" "$size" "$hash"; then
                printf 'Recovered signed %s index from %s\n' "$suite" "$base"
                break
            fi
        done
        if ! matches_bytes "$index" "$size" "$hash"; then
            printf 'Could not obtain the signed snapshot index for %s.\n' "$suite" >&2
            return 1
        fi
        install -D -m 0644 "$release" "$repository/dists/$suite/InRelease"
        install -D -m 0644 "$index" "$repository/dists/$suite/$index_path"
        mkdir -p -- "$repository/${by_hash%/*}"
        ln "$repository/dists/$suite/$index_path" "$repository/$by_hash"
    done
}

source_url=$snapshot_url
write_sources "$source_url"
apt_lists=(-o "Dir::State::lists=$cache/lists/")
mkdir -m 0755 -- "$cache/lists"
if ! timeout --kill-after=5s 120s apt-get "${apt_snapshot[@]}" "${apt_lists[@]}" -o APT::Update::Error-Mode=any update; then
    echo 'Snapshot index update failed; recovering the dated signed indexes.' >&2
    recover_indices "$cache/repository"
    source_url="file:$cache/repository/"
    write_sources "$source_url"
    apt_lists=(-o "Dir::State::lists=$cache/recovered-lists/")
    mkdir -m 0755 -- "$cache/recovered-lists"
    timeout --kill-after=5s 120s apt-get "${apt_snapshot[@]}" "${apt_lists[@]}" -o APT::Update::Error-Mode=any update
fi
apt_snapshot+=("${apt_lists[@]}")
apt-get "${apt_snapshot[@]}" -qq --print-uris --download-only "${packages[@]}" > "$cache/plan"
if [[ $source_url == "$snapshot_url" ]] && ! timeout --kill-after=5s 90s apt-get "${apt_snapshot[@]}" --download-only "${packages[@]}"; then
    echo 'Snapshot download incomplete; acquiring missing packages from the official archive.' >&2
fi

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

download_missing() {
    local base=$1 limit=$2 i name
    local -a downloads=()
    for i in "${!filenames[@]}"; do
        name=${filenames[i]}
        if [[ ! -e $cache/$name && ! -L $cache/$name ]] &&
            ! matches_bytes "$cache/partial/$name" "${sizes[i]}" "${hashes[i]}"; then
            rm -f -- "$cache/partial/$name" || return
            downloads+=("$base${paths[i]}" "$cache/partial/$name" "SHA256:${hashes[i]}")
        fi
    done
    if ((${#downloads[@]})); then
        timeout --kill-after=5s "$limit" /usr/lib/apt/apt-helper "${transport[@]}" download-file "${downloads[@]}"
    fi
}

if [[ $source_url != "$snapshot_url" ]] && ! download_missing "$snapshot_url" 90s; then
    echo 'Snapshot download incomplete; acquiring missing packages from the official archive.' >&2
fi
download_missing "$archive_url" 180s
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
