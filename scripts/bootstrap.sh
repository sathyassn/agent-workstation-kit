#!/bin/sh
set -eu

tag=v1.0.0-rc.1
release_url="https://github.com/sathyassn/agent-workstation-kit/releases/download/$tag"

die() {
    printf 'bootstrap: %s\n' "$1" >&2
    exit 1
}

if [ "${1:-}" = --help ]; then
    printf '%s\n' 'Usage: bootstrap.sh' \
        '       bootstrap.sh --apply [wskit arguments...]' \
        "Without --apply it only shows what it would do. With --apply it downloads wskit $tag" \
        'and its SHA256SUMS file from GitHub over https. It installs nothing if the SHA-256' \
        'does not match or the program reports another version.'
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
    printf 'Would download %s from %s, check its SHA-256, install it at %s/wskit and run it.\n' \
        "$asset" "$tag" "$bin_dir"
    printf '%s\n' 'An older wskit is replaced only if this script installed it. Any other file there is kept, and the script stops.'
    printf '%s\n' 'To apply, run bootstrap.sh --apply [wskit arguments...] as the setup user.'
    exit 0
fi

[ "$1" = --apply ] || die 'use --help for usage'
shift
uid=$(id -u)
[ "$uid" -ne 0 ] || die 'run this as the setup user without root privileges'

case "$os" in
    Linux) checksum_tool=sha256sum ;;
    Darwin) checksum_tool=shasum ;;
esac
for tool in curl "$checksum_tool"; do
    command -v "$tool" >/dev/null || die "required tool missing: $tool"
done

installed=$bin_dir/wskit
# One line for each program this script installed: its SHA-256 and its tag.
record=$bin_dir/.wskit-bootstrap
# This folder exists while one run compares, records and replaces the program.
lock=$bin_dir/.wskit-bootstrap.lock
locked=no
work=''
had_local=no
had_bin=no
[ ! -d "$HOME/.local" ] || had_local=yes
[ ! -d "$bin_dir" ] || had_bin=yes

# shellcheck disable=SC2317,SC2329 # the trap below calls it
cleanup() {
    [ "$locked" = no ] || rmdir "$lock" 2>/dev/null || :
    [ -z "$work" ] || rm -rf "$work"
    # Remove the folders this run made; rmdir keeps one that holds a file.
    [ "$had_bin" = yes ] || rmdir "$bin_dir" 2>/dev/null || :
    [ "$had_local" = yes ] || rmdir "$HOME/.local" 2>/dev/null || :
}
stop_on_signal() {
    trap 'die "stopped before it was finished"' HUP INT TERM
}
trap cleanup EXIT
stop_on_signal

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

download SHA256SUMS
# The whole row must be the SHA-256, two spaces and the file name.
expected=$(LC_ALL=C awk -v asset="$asset" '
    $2 == asset { count++; row = $0 }
    END {
        digest = substr(row, 1, 64)
        if (count != 1 || row != digest "  " asset || digest ~ /[^0-9a-f]/) exit 1
        print digest
    }
' "$work/SHA256SUMS") || die "expected one SHA-256 entry for $asset"

download "$asset" wskit
actual=$(checksum "$work/wskit") || die "could not compute SHA-256 for $asset"
[ "$actual" = "$expected" ] || die "SHA-256 mismatch for $asset"
chmod 0755 "$work/wskit"
version=$("$work/wskit" version </dev/null) || die "wskit $tag does not run here; nothing was installed"
[ "$version" = "$tag" ] || die "the program reports version $version instead of $tag; nothing was installed"

# A signal between making the folder and noting it would leave the folder behind.
trap '' HUP INT TERM
if mkdir "$lock" 2>/dev/null; then locked=yes; fi
stop_on_signal
if [ "$locked" = no ]; then
    die "could not make $lock: another install is running, or one was killed; if none is running, delete that folder, then run this again"
fi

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
    # Write the record first: a run stopped before the replacement then leaves
    # the old program and a record that names both, and the next run can go on.
    {
        if [ -f "$record" ]; then cat "$record"; fi
        printf '%s %s\n' "$expected" "$tag"
    } > "$work/record"
    mv -f "$work/record" "$record"
fi
# The shell cannot compare and move in one step. A file that somebody puts at
# the final path between the comparison above and the move below is replaced. If
# a folder appears there, ln and mv put the program into it, under the random
# name that mktemp chose for this run. So no other file in it is replaced unless
# one has exactly that name. The program is then taken out again, and the check
# after the move finds the folder or a link.
name=wskit.${work##*.}
may_name="$record may already name $tag"
case "$action" in
    install)
        # ln never replaces a file that appeared in the meantime.
        ln "$work/wskit" "$work/$name"
        ln "$work/$name" "$installed" 2>/dev/null || die "could not install at $installed; $may_name"
        ;;
    replace)
        # The rename leaves either the old program or the new one, never a part.
        ln "$work/wskit" "$work/$name"
        mv -f "$work/$name" "$installed" || die "could not replace $installed; $may_name"
        ;;
esac
if [ -d "$installed" ]; then
    rm -f "$installed/$name" || die "wskit $tag is not installed: a folder is at $installed, and the program is in it as $installed/$name; $may_name"
fi
found=''
if [ -L "$installed" ]; then
    found='a link'
elif [ -d "$installed" ]; then
    found='a folder'
elif [ ! -e "$installed" ]; then
    found='nothing'
elif [ ! -f "$installed" ]; then
    found='something other than a file'
elif ! now=$(checksum "$installed"); then
    found='a file that cannot be read'
elif [ "$now" != "$expected" ]; then
    found='another file'
fi
[ -z "$found" ] || die "wskit $tag is not installed: $found is at $installed; $may_name"
if [ "$action" = replace ]; then
    printf 'Replaced wskit %s with %s.\n' "$old_tag" "$tag"
fi
trap '' HUP INT TERM
rmdir "$lock" || die "could not delete $lock"
locked=no
stop_on_signal
if [ "$#" -eq 0 ]; then
    set -- --help
fi
printf 'Verified %s from %s at %s.\n' "$asset" "$tag" "$installed"
# Launch the file verified in this run.
status=0
"$work/wskit" "$@" || status=$?
# Last, because the program can print a lot. On standard error, so that what the
# program prints can still be read by another program.
in_path=$(command -v wskit 2>/dev/null) || in_path=''
if [ "$in_path" != "$installed" ]; then
    {
        if [ -z "$in_path" ]; then
            printf '\nThis terminal does not find wskit yet. '
        else
            printf '\nIn this terminal, wskit is another program: %s. ' "$in_path"
        fi
        # shellcheck disable=SC2016 # the person's shell expands $PATH
        printf 'To use the installed one here, run:\n  export PATH="%s:$PATH"\n' "$bin_dir"
        printf 'If a new terminal does not find it either, add this line to ~/.profile (bash) or ~/.zprofile (zsh).\n'
    } >&2
fi
exit "$status"
