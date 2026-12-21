#!/bin/sh
set -eu

tag=v1.0.0-alpha.1
release_url="https://github.com/sathyassn/agent-workstation-kit/releases/download/$tag"

die() {
    printf 'bootstrap: %s\n' "$1" >&2
    exit 1
}

if [ "${1:-}" = --help ]; then
    printf '%s\n' 'Usage: bootstrap.sh' \
        '       bootstrap.sh --apply RELEASE_KEY.pub [wskit arguments...]'
    exit 0
fi

os=$(uname -s)
cpu=$(uname -m)
case "$os:$cpu" in
    Linux:x86_64|Linux:amd64) asset=wskit-linux-amd64 ;;
    Linux:aarch64|Linux:arm64) asset=wskit-linux-arm64 ;;
    Darwin:arm64) asset=wskit-darwin-arm64 ;;
    Linux:*|Darwin:*) die "unsupported CPU $cpu on $os" ;;
    *) die "unsupported OS $os" ;;
esac

case "${HOME:-}" in
    /*) bin_dir=$HOME/.local/bin ;;
    *) die 'HOME must be an absolute path' ;;
esac

if [ "$#" -eq 0 ]; then
    printf 'Would verify and install %s from %s at %s/wskit and run it.\n' \
        "$asset" "$tag" "$bin_dir"
    printf '%s\n' 'The destination must be unused or contain a regular executable that matches the verified download.'
    printf '%s\n' 'To apply, run bootstrap.sh --apply RELEASE_KEY.pub [wskit arguments...] as the setup user.'
    exit 0
fi

if [ "$1" != --apply ] || [ "$#" -lt 2 ]; then
    die 'use --help for usage'
fi
uid=$(id -u)
[ "$uid" -ne 0 ] || die 'run this as the setup user without root privileges'
release_key=$2
shift 2
if [ ! -f "$release_key" ] || [ ! -r "$release_key" ]; then
    die 'provide a trusted public release key file'
fi

case "$os" in
    Linux) checksum_tool=sha256sum ;;
    Darwin) checksum_tool=shasum ;;
esac
for tool in curl ssh-keygen "$checksum_tool"; do
    command -v "$tool" >/dev/null || die "required tool missing: $tool"
done

umask 077
mkdir -p "$bin_dir"
work=$(mktemp -d "$bin_dir/.wskit.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM

download() {
    curl -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
        --output "$work/${2:-$1}" "$release_url/$1" || die "download failed for $1 from $tag"
}

checksum() {
    case "$os" in
        Linux) sha256sum wskit ;;
        Darwin) shasum -a 256 wskit ;;
    esac
}

awk 'NR == 1 && NF >= 2 { print "wskit-release", $1, $2; found = 1 }
     END { if (!found) exit 1 }' < "$release_key" > "$work/allowed_signers" \
    || die 'expected an OpenSSH public release key'
download SHA256SUMS
download SHA256SUMS.sig
ssh-keygen -Y verify -f "$work/allowed_signers" -I wskit-release -n "wskit-release-$tag" \
    -s "$work/SHA256SUMS.sig" < "$work/SHA256SUMS" || die 'release signature verification failed'

expected=$(LC_ALL=C awk -v asset="$asset" '
    $2 == asset { count++; digest = $1 }
    END {
        if (count != 1 || length(digest) != 64 || digest ~ /[^0-9a-f]/) exit 1
        print digest
    }
' "$work/SHA256SUMS") || die "expected one SHA-256 entry for $asset"

download "$asset" wskit
actual=$(cd "$work" && checksum) || die "could not compute SHA-256 for $asset"
[ "${actual%% *}" = "$expected" ] || die "SHA-256 mismatch for $asset"

chmod 0755 "$work/wskit"
installed=$bin_dir/wskit
# Link without replacement and launch the file verified in this run.
if ! ln "$work/wskit" "$bin_dir/" 2>/dev/null; then
    if [ -L "$installed" ] || [ ! -f "$installed" ] || [ ! -x "$installed" ] \
        || ! cmp -s "$work/wskit" "$installed"; then
        die "could not install at $installed (an existing path must be a matching regular executable)"
    fi
fi
if [ "$#" -eq 0 ]; then
    set -- --help
fi
printf 'Verified %s from %s at %s.\n' "$asset" "$tag" "$installed"
"$work/wskit" "$@"
