#!/usr/bin/env bash
# Rebuild the pinned scanner in a private Linux amd64 work directory.
set -euo pipefail

if [[ $# -ne 4 || $1 != /* || $2 != /* || $3 != /* || $4 != /* ]]; then
    echo "usage: $0 ABSOLUTE_WORK_DIRECTORY ABSOLUTE_ARCHIVE_PATH ABSOLUTE_NOTICE_PATH ABSOLUTE_RELINK_PATH" >&2
    exit 2
fi

work=$1
archive_path=$2
notice_path=$3
relink_path=$4
source_dir=$(cd -- "$(dirname -- "$0")" && pwd -P)
inputs="$source_dir/release-inputs.json"
test ! -e "$archive_path"
test ! -e "$notice_path"
test ! -e "$relink_path"
test "$archive_path" != "$notice_path"
test "$archive_path" != "$relink_path"
test "$notice_path" != "$relink_path"
test "$(dpkg --print-architecture)" = amd64

while IFS=$'\t' read -r package version; do
    actual=$(dpkg-query -W -f='${Version}' "$package")
    if [[ $actual != "$version" ]]; then
        printf 'source scanner requires %s=%s, found %s\n' "$package" "$version" "$actual" >&2
        exit 1
    fi
done < <(jq -er '.ubuntu_build_packages | to_entries[] | [.key, .value] | @tsv' "$inputs")

umask 077
mkdir -p "$work/download"
mkdir "$work/sdk" "$work/cargo" "$work/fetch" "$work/tmp"
target=$(jq -er '.target' "$inputs")
rust_version=$(jq -er '.rust_release' "$inputs")
rust_date=$(jq -er '.rust_date' "$inputs")

fetch() {
    local name=$1 url=$2 maximum=$3 expected=$4
    shift 4
    local destination="$work/download/$name"
    if [[ ! -e $destination ]]; then
        local curl_options=(--fail --show-error --silent --location --proto '=https' --proto-redir '=https'
            --connect-timeout 15 --max-time 120 --max-filesize "$maximum" --output "$destination")
        local source fetched=false
        for source in "$url" "$@"; do
            if curl "${curl_options[@]}" "$source"; then
                fetched=true
                break
            fi
        done
        "$fetched" || return 1
    fi
    test -f "$destination" && test ! -L "$destination"
    test "$(stat -c '%s' "$destination")" -le "$maximum"
    printf '%s  %s\n' "$expected" "$destination" | sha256sum --check --status
}

for component in rustc cargo rust-std; do
    SDK_archive="$component-$rust_version-$target.tar.xz"
    expected=$(jq -er --arg component "$component" '.rust_components[$component]' "$inputs")
    fetch "$SDK_archive" "https://static.rust-lang.org/dist/$rust_date/$SDK_archive" 150000000 "$expected"
    unpacked="$work/${SDK_archive%.tar.xz}"
    mkdir "$unpacked"
    tar -xJf "$work/download/$SDK_archive" --strip-components=1 -C "$unpacked"
    sh "$unpacked/install.sh" --prefix="$work/sdk" --disable-ldconfig >/dev/null
done

read -r ts_version ts_hash python_version python_hash < <(python3 -I -B - "$source_dir/Cargo.lock" <<'PY'
import sys
import tomllib

with open(sys.argv[1], "rb") as source:
    packages = tomllib.load(source)["package"]
pins = []
for name in ("tree-sitter-typescript", "tree-sitter-python"):
    [grammar] = [entry for entry in packages if entry["name"] == name]
    pins.extend((grammar["version"], grammar["checksum"]))
print(*pins)
PY
)
ts_crate="tree-sitter-typescript-$ts_version.crate"
python_crate="tree-sitter-python-$python_version.crate"
fetch "$ts_crate" "https://static.crates.io/crates/tree-sitter-typescript/$ts_crate" 8388608 "$ts_hash"
fetch "$python_crate" "https://static.crates.io/crates/tree-sitter-python/$python_crate" 8388608 "$python_hash"
generator=$(jq -er '.typescript_generator.release' "$inputs")
generator_hash=$(jq -er '.typescript_generator.sha256' "$inputs")
fetch tree-sitter-linux-x64.gz "https://github.com/tree-sitter/tree-sitter/releases/download/v$generator/tree-sitter-linux-x64.gz" \
    33554432 "$generator_hash"

while IFS=$'\t' read -r leaf url expected; do
    fetch "$leaf" "$url" 262144 "$expected"
done < <(jq -er '.supplemental_notices | to_entries[] | [.key, .value.url, .value.sha256] | @tsv' "$inputs")
snapshot=$(jq -er '.ubuntu_snapshot' "$inputs")
glibc_directory=$(jq -er '.glibc_source.directory' "$inputs")
glibc_url="https://snapshot.ubuntu.com/ubuntu/$snapshot/$glibc_directory"
while IFS=$'\t' read -r leaf expected; do
    fetch "$leaf" "$glibc_url/$leaf" 33554432 "$expected" \
        "https://archive.ubuntu.com/ubuntu/$glibc_directory/$leaf" \
        "https://launchpad.net/ubuntu/+archive/primary/+files/$leaf"
done < <(jq -er '.glibc_source.files | to_entries[] | [.key, .value] | @tsv' "$inputs")

build="$work/scanner"
python3 -I -B "$source_dir/prepare-build.py" --crate "$work/download/$ts_crate" \
    --python-crate "$work/download/$python_crate" \
    --generator "$work/download/tree-sitter-linux-x64.gz" --output "$build"

# Fetch the registry inputs from the original lock before applying its local grammar patch.
cp "$source_dir/Cargo.toml" "$source_dir/Cargo.lock" "$work/fetch/"
cp -R "$source_dir/src" "$work/fetch/src"
env -i PATH="$work/sdk/bin:/usr/bin:/bin" LC_ALL=C TMPDIR="$work/tmp" \
    CARGO_HOME="$work/cargo" RUSTC="$work/sdk/bin/rustc" CARGO_HTTP_TIMEOUT=30 CARGO_NET_RETRY=0 \
    "$work/sdk/bin/cargo" fetch --locked --manifest-path "$work/fetch/Cargo.toml"

printf '#!/usr/bin/env bash\nexec python3 -I -B %q capture %q "$@"\n' "$source_dir/release-relink.py" "$work" > "$work/capture-link"
chmod 0700 "$work/capture-link"

(
    cd -- "$build"
    env -i PATH="$work/sdk/bin:/usr/bin:/bin" LC_ALL=C TMPDIR="$work/tmp" \
        CARGO_HOME="$work/cargo" CARGO_TARGET_DIR="$build/target" CARGO_INCREMENTAL=0 \
        RUSTC="$work/sdk/bin/rustc" SOURCE_DATE_EPOCH=0 CC=/usr/bin/gcc \
        CFLAGS="-ffile-prefix-map=$work/cargo=/cargo -ffile-prefix-map=$build=/src" \
        RUSTFLAGS="-C target-feature=+crt-static --remap-path-prefix=$build=/src --remap-path-prefix=$work/cargo=/cargo --remap-path-prefix=$work/sdk=/rust" \
        "$work/sdk/bin/cargo" rustc --locked --offline --release --target "$target" --jobs 2 \
        -- -C linker="$work/capture-link"
)
worker="$build/target/$target/release/haa-source-scanner"
python3 -I -B "$source_dir/release-notice.py" --work "$work" --output "$notice_path"
python3 -I -B "$source_dir/release-relink.py" bundle --work "$work" --notice "$notice_path" --worker "$worker" --output "$relink_path"
python3 -I -B "$source_dir/build-image.py" --worker "$worker" --output "$archive_path"
