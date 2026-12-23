#!/bin/sh
# Checks scripts/bootstrap.sh against signed test releases and a fake download.
# Every check runs in its own empty home folder; nothing leaves the test folder.
# Without arguments it runs every check; with check names it runs only those.
# BOOTSTRAP_SH selects the shell that runs the installer (default /bin/sh).
set -eu

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
fixture=$(mktemp -d "${TMPDIR:-/tmp}/wskit-bootstrap.XXXXXX")
trap 'rm -rf "$fixture"' EXIT
trap 'exit 1' HUP INT TERM

pinned=$(sed -n 's/^tag=//p' "$root/scripts/bootstrap.sh")
older=v0.9.0
newer=v99.0.0-alpha.1
key=$fixture/release-key.pub

mkdir "$fixture/bin" "$fixture/homes" "$fixture/releases"
export BOOTSTRAP_ASSETS="$fixture/releases" BOOTSTRAP_REQUESTS="$fixture/requests"
export BOOTSTRAP_CALL="$fixture/call" BOOTSTRAP_UID=1000
export BOOTSTRAP_OS=Linux BOOTSTRAP_CPU=x86_64 BOOTSTRAP_CUT='' BOOTSTRAP_STOP=''
export PATH="$fixture/bin:$PATH"

cat > "$fixture/bin/uname" <<'EOF'
#!/bin/sh
case "$1" in
    -s) printf '%s\n' "$BOOTSTRAP_OS" ;;
    -m) printf '%s\n' "$BOOTSTRAP_CPU" ;;
    *) exit 1 ;;
esac
EOF
cat > "$fixture/bin/id" <<'EOF'
#!/bin/sh
[ "$1" = -u ] && printf '%s\n' "$BOOTSTRAP_UID"
EOF
# BOOTSTRAP_CUT=ASSET:STATUS delivers half of ASSET and ends with STATUS.
# BOOTSTRAP_STOP=ASSET sends the installer a TERM signal during ASSET.
cat > "$fixture/bin/curl" <<'EOF'
#!/bin/sh
set -eu
[ "$1" = -q ] && [ "$2" = --fail ] && [ "$3" = --silent ] && [ "$4" = --show-error ]
[ "$5" = --location ] && [ "$6" = --proto ] && [ "$7" = '=https' ]
[ "$8" = --proto-redir ] && [ "$9" = '=https' ]
shift 9
[ "$1" = --output ]
base=https://github.com/sathyassn/agent-workstation-kit/releases/download/
case "$3" in
    "$base"*/*) path=${3#"$base"} ;;
    *) exit 1 ;;
esac
asset=${path##*/}
printf '%s\n' "$asset" >> "$BOOTSTRAP_REQUESTS"
if [ "${BOOTSTRAP_CUT%%:*}" = "$asset" ]; then
    size=$(wc -c < "$BOOTSTRAP_ASSETS/$path")
    head -c "$((size / 2))" "$BOOTSTRAP_ASSETS/$path" > "$2"
    exit "${BOOTSTRAP_CUT##*:}"
fi
cp "$BOOTSTRAP_ASSETS/$path" "$2"
if [ "$BOOTSTRAP_STOP" = "$asset" ]; then kill -TERM "$PPID"; fi
EOF
chmod +x "$fixture/bin/"*

# The host's own checksum tool verifies its platform case in every CI run.
if ! command -v sha256sum >/dev/null; then
    printf '#!/bin/sh\nexec shasum -a 256 "$@"\n' > "$fixture/bin/sha256sum"
    chmod +x "$fixture/bin/sha256sum"
fi
if ! command -v shasum >/dev/null; then
    printf '#!/bin/sh\nshift 2\nexec sha256sum "$@"\n' > "$fixture/bin/shasum"
    chmod +x "$fixture/bin/shasum"
fi

ssh-keygen -q -t ed25519 -N '' -f "$fixture/release-key"
ssh-keygen -q -t ed25519 -N '' -f "$fixture/other-key"

# sign KEY NAMESPACE-TAG RELEASE-TAG
sign() {
    rm -f "$BOOTSTRAP_ASSETS/$3/SHA256SUMS.sig"
    ssh-keygen -Y sign -f "$1" -n "wskit-release-$2" "$BOOTSTRAP_ASSETS/$3/SHA256SUMS" \
        > "$fixture/sign-output" 2>&1
}

sums() {
    (cd "$BOOTSTRAP_ASSETS/$1" && sha256sum wskit-* > SHA256SUMS)
}

# Each test program writes its target, tag and arguments to BOOTSTRAP_CALL.
release() {
    mkdir "$BOOTSTRAP_ASSETS/$1"
    for target in linux-amd64 linux-arm64 darwin-arm64; do
        {
            printf '#!/bin/sh\nprogram="%s %s"\n' "$target" "$1"
            cat <<'EOF'
printf '%s\n' "$program" "$@" > "$BOOTSTRAP_CALL"
EOF
        } > "$BOOTSTRAP_ASSETS/$1/wskit-$target"
    done
    sums "$1"
    sign "$fixture/release-key" "$1" "$1"
}

# A copy of the installer that pins another tag stands in for another release.
installer() {
    if [ "$1" = "$pinned" ]; then
        printf '%s\n' "$root/scripts/bootstrap.sh"
        return
    fi
    sed "s/^tag=.*/tag=$1/" "$root/scripts/bootstrap.sh" > "$fixture/bootstrap-$1.sh"
    printf '%s\n' "$fixture/bootstrap-$1.sh"
}

# bootstrap TAG [arguments...]
bootstrap() {
    script=$(installer "$1")
    shift
    "${BOOTSTRAP_SH:-/bin/sh}" "$script" "$@" > "$fixture/output" 2>&1
}

fail() {
    printf '%s\n' "$1" >&2
    if [ -f "$fixture/output" ]; then sed 's/^/    installer: /' "$fixture/output" >&2; fi
    exit 1
}

installs() {
    bootstrap "$@" || fail "expected bootstrap $* to succeed"
}

# Every path below the home folder, with the content of every file.
tree() {
    (cd "$HOME" && find . | LC_ALL=C sort && find . -type f -exec cksum {} + | LC_ALL=C sort)
}

# refuses REASON TAG [arguments...]: exits with an error that names REASON,
# leaves the home folder exactly as it was and does not start the program.
refuses() {
    reason=$1
    shift
    before=$(tree)
    rm -f "$BOOTSTRAP_CALL"
    if bootstrap "$@"; then fail "expected bootstrap $* to refuse: $reason"; fi
    grep -F -- "$reason" "$fixture/output" >/dev/null || fail "expected the reason: $reason"
    test ! -e "$BOOTSTRAP_CALL" || fail 'a refused program was started'
    test "$(tree)" = "$before" || fail 'a refused install changed the home folder'
}

same() {
    cmp "$1" "$2" || fail "$2 differs from $1"
}

called() {
    test "$(cat "$BOOTSTRAP_CALL")" = "$(printf '%s\n' "$@")" || fail "expected the call: $*"
}

wskit=.local/bin/wskit
asset() { printf '%s\n' "$BOOTSTRAP_ASSETS/$1/wskit-linux-amd64"; }

release "$pinned"
release "$older"
release "$newer"

preview_changes_nothing() {
    before=$(tree)
    installs "$pinned"
    grep -F 'Would verify and install wskit-linux-amd64' "$fixture/output" >/dev/null || fail 'no preview'
    test "$(tree)" = "$before" || fail 'the preview changed the home folder'
    test ! -e "$BOOTSTRAP_REQUESTS" || fail 'the preview downloaded a file'
}

wrong_system_is_refused() {
    (BOOTSTRAP_OS=FreeBSD refuses 'unsupported OS FreeBSD' "$pinned" --apply "$key")
    (BOOTSTRAP_CPU=riscv64 refuses 'unsupported CPU riscv64 on Linux' "$pinned" --apply "$key")
    (BOOTSTRAP_OS=Darwin BOOTSTRAP_CPU=x86_64 \
        refuses 'unsupported CPU x86_64 on Darwin' "$pinned" --apply "$key")
    test ! -e "$BOOTSTRAP_REQUESTS" || fail 'a refused system downloaded a file'
}

wrong_use_is_refused() {
    (BOOTSTRAP_UID=0 refuses 'without root privileges' "$pinned" --apply "$key")
    refuses 'use --help for usage' "$pinned" --apply
    refuses 'use --help for usage' "$pinned" --unknown "$key"
    refuses 'provide a trusted public release key file' "$pinned" --apply "$fixture/missing-key.pub"
    test ! -e "$BOOTSTRAP_REQUESTS" || fail 'a refused call downloaded a file'
}

good_files_install() {
    installs "$pinned" --apply "$key"
    called "linux-amd64 $pinned" --help
    same "$(asset "$pinned")" "$HOME/$wskit"
    test -x "$HOME/$wskit"
    test -z "$(find "$HOME" -name '.wskit.*')" || fail 'a work folder was left behind'
    installs "$pinned" --apply "$key" version
    called "linux-amd64 $pinned" version
}

each_system_gets_its_program() {
    (BOOTSTRAP_CPU=aarch64 installs "$pinned" --apply "$key" plan --plain)
    called "linux-arm64 $pinned" plan --plain
    rm -rf "$HOME/.local"
    (BOOTSTRAP_OS=Darwin BOOTSTRAP_CPU=arm64 installs "$pinned" --apply "$key" 'one argument')
    called "darwin-arm64 $pinned" 'one argument'
    same "$BOOTSTRAP_ASSETS/$pinned/wskit-darwin-arm64" "$HOME/$wskit"
}

changed_file_is_refused() {
    printf '\n' >> "$(asset "$pinned")"
    refuses 'SHA-256 mismatch for wskit-linux-amd64' "$pinned" --apply "$key"
}

changed_checksum_list_is_refused() {
    printf '\n' >> "$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS"
    refuses 'signature verification failed' "$pinned" --apply "$key"
    test "$(cat "$BOOTSTRAP_REQUESTS")" = "$(printf '%s\n' SHA256SUMS SHA256SUMS.sig)" \
        || fail 'the program was downloaded before the signature was checked'
}

wrong_signature_is_refused() {
    sign "$fixture/other-key" "$pinned" "$pinned"
    refuses 'signature verification failed' "$pinned" --apply "$key"
    # A signature of the right key for another release does not count.
    sign "$fixture/release-key" "$older" "$pinned"
    refuses 'signature verification failed' "$pinned" --apply "$key"
}

missing_signature_is_refused() {
    : > "$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS.sig"
    refuses 'signature verification failed' "$pinned" --apply "$key"
    rm "$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS.sig"
    refuses 'download failed for SHA256SUMS.sig' "$pinned" --apply "$key"
}

missing_checksum_is_refused() {
    manifest=$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS
    cp "$manifest" "$fixture/manifest"
    grep -v 'wskit-linux-amd64$' "$fixture/manifest" > "$manifest"
    sign "$fixture/release-key" "$pinned" "$pinned"
    refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply "$key"
    cat "$fixture/manifest" "$fixture/manifest" > "$manifest"
    sign "$fixture/release-key" "$pinned" "$pinned"
    refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply "$key"
    rm "$manifest"
    refuses 'download failed for SHA256SUMS' "$pinned" --apply "$key"
}

cut_download_is_refused() {
    (BOOTSTRAP_CUT=wskit-linux-amd64:18 \
        refuses 'download failed for wskit-linux-amd64' "$pinned" --apply "$key")
    (BOOTSTRAP_CUT=wskit-linux-amd64:0 \
        refuses 'SHA-256 mismatch for wskit-linux-amd64' "$pinned" --apply "$key")
    (BOOTSTRAP_CUT=SHA256SUMS:0 refuses 'signature verification failed' "$pinned" --apply "$key")
}

stopped_download_leaves_nothing() {
    (BOOTSTRAP_STOP=wskit-linux-amd64 refuses '' "$pinned" --apply "$key")
}

older_version_is_replaced() {
    installs "$older" --apply "$key"
    same "$(asset "$older")" "$HOME/$wskit"
    installs "$pinned" --apply "$key" version
    same "$(asset "$pinned")" "$HOME/$wskit"
    called "linux-amd64 $pinned" version
    grep -F "Replaced wskit $older with $pinned." "$fixture/output" >/dev/null || fail 'no report'
    installs "$newer" --apply "$key"
    same "$(asset "$newer")" "$HOME/$wskit"
    test -z "$(find "$HOME" -name '.wskit.*')" || fail 'a work folder was left behind'
}

newer_version_is_kept() {
    installs "$newer" --apply "$key"
    refuses "$newer is not older than $pinned" "$pinned" --apply "$key"
}

versions_replace_in_order() {
    # Ascending; each replaces the one before it and none is replaced by it.
    last=''
    for next in v1.0.0-alpha.2 v1.0.0-alpha.10 v1.0.0-beta.1 v1.0.0-rc.1 v1.0.0 v1.0.1-alpha.1 v1.2.0 v1.10.0; do
        release "$next"
        installs "$next" --apply "$key"
        same "$(asset "$next")" "$HOME/$wskit"
        if [ -n "$last" ]; then refuses "$next is not older than $last" "$last" --apply "$key"; fi
        last=$next
    done
}

file_of_somebody_else_is_kept() {
    mkdir -p "$HOME/.local/bin"
    printf '#!/bin/sh\necho mine\n' > "$HOME/$wskit"
    chmod 0755 "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply "$key"
    # A real release that somebody copied there by hand is theirs as well.
    cp "$(asset "$older")" "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply "$key"
}

changed_program_is_kept() {
    installs "$older" --apply "$key"
    printf '# my change\n' >> "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply "$key"
}

link_and_folder_are_kept() {
    installs "$older" --apply "$key"
    mv "$HOME/$wskit" "$HOME/elsewhere"
    ln -s "$HOME/elsewhere" "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply "$key"
    test -L "$HOME/$wskit" || fail 'the link was replaced'
    rm "$HOME/$wskit"
    mkdir "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply "$key"
}

old_version_stays_when_the_new_one_is_bad() {
    installs "$older" --apply "$key"
    (BOOTSTRAP_CUT=wskit-linux-amd64:18 \
        refuses 'download failed for wskit-linux-amd64' "$pinned" --apply "$key")
    printf '\n' >> "$(asset "$pinned")"
    refuses 'SHA-256 mismatch for wskit-linux-amd64' "$pinned" --apply "$key"
    printf '#!/bin/sh\nexit 1\n' > "$(asset "$pinned")"
    sums "$pinned"
    sign "$fixture/release-key" "$pinned" "$pinned"
    refuses "wskit $pinned does not run here" "$pinned" --apply "$key"
    same "$(asset "$older")" "$HOME/$wskit"
}

program_that_does_not_run_is_not_installed() {
    printf '#!/bin/sh\nexit 1\n' > "$(asset "$pinned")"
    sums "$pinned"
    sign "$fixture/release-key" "$pinned" "$pinned"
    refuses "wskit $pinned does not run here" "$pinned" --apply "$key"
}

interrupted_replacement_can_be_repeated() {
    installs "$older" --apply "$key"
    # Kill the installer at the moment it would replace the program.
    cat > "$fixture/bin/mv" <<'EOF'
#!/bin/sh
for last do :; done
case "$last" in */wskit) kill -KILL "$PPID"; exit 1 ;; esac
exec /bin/mv "$@"
EOF
    chmod +x "$fixture/bin/mv"
    # The shell reports the kill on its error output, which is expected here.
    if { bootstrap "$pinned" --apply "$key"; } 2>/dev/null; then
        fail 'the kill did not stop the installer'
    fi
    rm "$fixture/bin/mv"
    same "$(asset "$older")" "$HOME/$wskit"
    installs "$pinned" --apply "$key"
    same "$(asset "$pinned")" "$HOME/$wskit"
}

if [ "$#" -eq 0 ]; then
    set -- preview_changes_nothing wrong_system_is_refused wrong_use_is_refused \
        good_files_install each_system_gets_its_program \
        changed_file_is_refused changed_checksum_list_is_refused wrong_signature_is_refused \
        missing_signature_is_refused missing_checksum_is_refused cut_download_is_refused \
        stopped_download_leaves_nothing \
        older_version_is_replaced newer_version_is_kept versions_replace_in_order \
        file_of_somebody_else_is_kept changed_program_is_kept link_and_folder_are_kept \
        old_version_stays_when_the_new_one_is_bad program_that_does_not_run_is_not_installed \
        interrupted_replacement_can_be_repeated
fi
checks=0
failures=0
for check do
    checks=$((checks + 1))
    HOME=$fixture/homes/$check
    export HOME
    mkdir "$HOME"
    rm -rf "$fixture/pristine" "$BOOTSTRAP_CALL" "$BOOTSTRAP_REQUESTS" "$fixture/output"
    cp -R "$BOOTSTRAP_ASSETS/$pinned" "$fixture/pristine"
    # The subshell keeps `set -e`, which a condition would turn off.
    set +e
    (set -e; "$check")
    status=$?
    set -e
    rm -rf "${BOOTSTRAP_ASSETS:?}/$pinned" "$fixture/bin/mv"
    mv "$fixture/pristine" "$BOOTSTRAP_ASSETS/$pinned"
    if [ "$status" -eq 0 ]; then
        printf 'ok   %s\n' "$check"
    else
        printf 'FAIL %s\n' "$check"
        failures=$((failures + 1))
    fi
done

if [ "$failures" -ne 0 ]; then
    printf 'Bootstrap shell tests: %s of %s failed.\n' "$failures" "$checks" >&2
    exit 1
fi
printf 'Bootstrap shell tests passed (%s checks).\n' "$checks"
