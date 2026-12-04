#!/bin/bash
# Hosted-CI-only acquisition of the exact Bun/PNPM archive selected by the
# checked runtime lock. The caller enforces the original 120s total budget.
set -euo pipefail
if (( $# != 2 )); then echo 'usage: ci-runtime-supply.sh bun|pnpm ABSOLUTE_OUTPUT' >&2; exit 2; fi
kind=$1
output=$2
case "$kind" in bun|pnpm) ;; *) echo 'unsupported CI runtime supply' >&2; exit 2 ;; esac
test -n "${RUNNER_TEMP:-}"
test "${RUNNER_TEMP:0:1}" = /
test "${output:0:1}" = /
case "$output" in "$RUNNER_TEMP"/*) ;; *) echo 'CI runtime output must be under runner temp' >&2; exit 2 ;; esac
if [[ -e $output || -L $output ]]; then echo 'CI runtime output already exists' >&2; exit 2; fi
url=$(jq -er ".${kind}_tool.archive.url" scripts/runtimes.lock.json)
size=$(jq -er ".${kind}_tool.archive.size" scripts/runtimes.lock.json)
sha=$(jq -er ".${kind}_tool.archive.sha256" scripts/runtimes.lock.json)
[[ $size =~ ^[1-9][0-9]*$ && $sha =~ ^[a-f0-9]{64}$ ]] || { echo 'CI runtime lock archive identity is invalid' >&2; exit 2; }
case "$kind:$url" in
  bun:https://github.com/oven-sh/bun/releases/download/bun-v*/bun-linux-x64.zip) ;;
  pnpm:https://github.com/pnpm/pnpm/releases/download/v*/pnpm-linux-x64.tar.gz) ;;
  *) echo 'CI runtime lock archive URL is unsupported' >&2; exit 2 ;;
esac
cache="$RUNNER_TEMP/haa-ci-$kind-$sha.archive"
work=$(mktemp -d "$RUNNER_TEMP/haa-ci-$kind-fetch.XXXXXXXX")
cleanup() {
  local original=$?
  trap - EXIT TERM
  rm -rf -- "$work" || original=1
  if ((original)); then rm -f -- "$output" || :; fi
  exit "$original"
}
trap cleanup EXIT
trap 'exit 124' TERM
verify_archive() {
  local file=$1 actual_size actual_sha
  [[ -f $file && ! -L $file ]] || return 1
  actual_size=$(stat -c %s -- "$file") || return 1
  [[ $actual_size = "$size" ]] || return 1
  actual_sha=$(sha256sum -- "$file") || return 1
  [[ ${actual_sha%% *} = "$sha" ]]
}
if [[ -e $cache || -L $cache ]]; then
  if verify_archive "$cache"; then
    cp -- "$cache" "$output"
    verify_archive "$output" || { echo 'CI runtime cached copy changed' >&2; exit 1; }
    printf '%s supply: verified job cache hit\n' "$kind"
    exit 0
  fi
  echo "$kind supply: invalid job cache discarded" >&2
  rm -f -- "$cache"
fi
started=$SECONDS
for attempt in 1 2; do
  remaining=$((120 - (SECONDS - started)))
  if ((remaining <= 0)); then echo "$kind supply: total 120s budget exhausted" >&2; exit 28; fi
  status=0
  curl -q --fail --show-error --silent --verbose --location --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time "$remaining" --max-filesize "$size" --write-out "$kind supply connection: remote_ip=%{remote_ip} name_lookup=%{time_namelookup} connect=%{time_connect} tls=%{time_appconnect} redirects=%{num_redirects} http=%{http_code}\n" --output "$work/archive" "$url" 2>"$work/curl.stderr" || status=$?
  if ((status == 0)); then
    verify_archive "$work/archive" || { echo "$kind supply: archive size/SHA256 differs from lock" >&2; exit 1; }
    mv -- "$work/archive" "$cache"
    cp -- "$cache" "$output"
    verify_archive "$output" || { echo "$kind supply: copied archive changed" >&2; exit 1; }
    printf '%s supply: verified archive attempt=%d\n' "$kind" "$attempt"
    exit 0
  fi
  # Signed redirect URLs and headers remain private. Preserve the first error
  # even after a long address list, plus only bounded connection diagnostics.
  awk '/^curl: \([0-9]+\)/ { if (!error_printed++) print; next } /^\* +(Host [^ ]+ was resolved\.|IPv4:|IPv6:|Trying |Connected to |connect to |Failed to connect|Connection timed out|ipv[46] connect timeout after)/ { if (++count <= 24) print }' "$work/curl.stderr" >&2 || :
  printf '%s supply: attempt=%d curl_exit=%d proxy_present=%s\n' "$kind" "$attempt" "$status" "$(if [[ -n ${HTTPS_PROXY-}${https_proxy-}${ALL_PROXY-}${all_proxy-} ]]; then printf yes; else printf no; fi)" >&2
  if ((attempt == 1 && status == 28)) && grep -Eq '^curl: \(28\) Failed to connect to [A-Za-z0-9.-]+ port 443 after [0-9]+ ms: Timeout was reached$' "$work/curl.stderr"; then
    rm -f -- "$work/archive"
    sleep 1
    continue
  fi
  curl -V >&2 || :
  exit "$status"
done
