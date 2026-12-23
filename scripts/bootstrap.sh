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
    printf '%s\n' 'An older wskit is replaced only if this script installed it. Any other file there is kept, and the script stops.'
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

installed=$bin_dir/wskit
# One line for each program this script installed: its SHA-256 and its tag.
record=$bin_dir/.wskit-bootstrap
work=''
had_local=no
had_bin=no
[ ! -d "$HOME/.local" ] || had_local=yes
[ ! -d "$bin_dir" ] || had_bin=yes

cleanup() {
    [ -z "$work" ] || rm -rf "$work"
    # Remove the folders this run made; rmdir keeps one that holds a file.
    [ "$had_bin" = yes ] || rmdir "$bin_dir" 2>/dev/null || :
    [ "$had_local" = yes ] || rmdir "$HOME/.local" 2>/dev/null || :
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

umask 077
mkdir -p "$bin_dir"
work=$(mktemp -d "$bin_dir/.wskit.XXXXXXXX")

download() {
    curl -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
        --output "$work/${2:-$1}" "$release_url/$1" || die "download failed for $1 from $tag"
}

# Print the SHA-256 of file $1.
checksum() {
    case "$os" in
        Linux) sum=$(sha256sum < "$1") || return 1 ;;
        Darwin) sum=$(shasum -a 256 < "$1") || return 1 ;;
    esac
    printf '%s\n' "${sum%% *}"
}

# Succeed when tag $1 comes before tag $2: alpha, beta, rc, then the release.
# A tag of another form is never older.
older() {
    printf '%s\n' "$1" "$2" | LC_ALL=C awk '
        $0 !~ /^v[0-9]+\.[0-9]+\.[0-9]+(-(alpha|beta|rc)\.[0-9]+)?$/ { bad = 1 }
        {
            split(substr($0, 2), part, /[.-]/)
            for (i = 1; i <= 3; i++) key[NR, i] = part[i] + 0
            key[NR, 4] = part[4] == "" ? 4 : index("abr", substr(part[4], 1, 1))
            key[NR, 5] = part[5] + 0
        }
        END {
            if (bad) exit 1
            for (i = 1; i <= 5; i++)
                if (key[1, i] != key[2, i]) exit !(key[1, i] < key[2, i])
            exit 1
        }'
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
actual=$(checksum "$work/wskit") || die "could not compute SHA-256 for $asset"
[ "$actual" = "$expected" ] || die "SHA-256 mismatch for $asset"
chmod 0755 "$work/wskit"

if [ -L "$record" ] || { [ -e "$record" ] && [ ! -f "$record" ]; }; then
    die "$record must be a regular file"
fi
action=install
if [ -e "$installed" ] || [ -L "$installed" ]; then
    not_ours="kept $installed: this script did not install it; move it away, then run this again"
    if [ -L "$installed" ] || [ ! -f "$installed" ]; then
        die "$not_ours"
    fi
    current=$(checksum "$installed") || die "could not read $installed"
    if [ "$current" = "$expected" ] && [ -x "$installed" ]; then
        action=none
    else
        [ -f "$record" ] || die "$not_ours"
        old_tag=$(awk -v digest="$current" '$1 == digest { tag = $2 }
            END { if (tag == "") exit 1; print tag }' < "$record") || die "$not_ours"
        older "$old_tag" "$tag" || die "kept $installed: $old_tag is not older than $tag"
        action=replace
    fi
fi

if [ "$action" != none ]; then
    "$work/wskit" version </dev/null >/dev/null || die "wskit $tag does not run here; nothing was installed"
    # Write the record first, so an interrupted run leaves no unknown program.
    {
        if [ -f "$record" ]; then cat "$record"; fi
        printf '%s %s\n' "$expected" "$tag"
    } > "$work/record"
    mv -f "$work/record" "$record"
fi
case "$action" in
    install)
        # ln never replaces a file that appeared in the meantime.
        ln "$work/wskit" "$installed" 2>/dev/null || die "could not install at $installed"
        ;;
    replace)
        # The rename leaves either the old program or the new one, never a part.
        ln "$work/wskit" "$work/new"
        mv -f "$work/new" "$installed" || die "could not replace $installed"
        printf 'Replaced wskit %s with %s.\n' "$old_tag" "$tag"
        ;;
esac
if [ "$#" -eq 0 ]; then
    set -- --help
fi
printf 'Verified %s from %s at %s.\n' "$asset" "$tag" "$installed"
# Launch the file verified in this run.
"$work/wskit" "$@"
