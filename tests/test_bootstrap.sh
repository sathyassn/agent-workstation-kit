#!/bin/sh
# Checks scripts/bootstrap.sh against test releases and a fake download.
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

mkdir "$fixture/bin" "$fixture/homes" "$fixture/releases"
export BOOTSTRAP_ASSETS="$fixture/releases" BOOTSTRAP_REQUESTS="$fixture/requests"
export BOOTSTRAP_CALL="$fixture/call" BOOTSTRAP_BAD_CURL="$fixture/bad-curl" BOOTSTRAP_UID=1000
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
# A call of any other form is noted in BOOTSTRAP_BAD_CURL, which fails the check.
cat > "$fixture/bin/curl" <<'EOF'
#!/bin/sh
set -eu
bad() {
    printf 'the installer called curl in another form: %s\n' "$1" > "$BOOTSTRAP_BAD_CURL"
    exit 1
}
[ "$#" -eq 12 ] || bad "$# arguments"
for want in -q --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --output; do
    [ "$1" = "$want" ] || bad "$1 instead of $want"
    shift
done
base=https://github.com/sathyassn/agent-workstation-kit/releases/download/
case "$2" in
    "$base"*/*) path=${2#"$base"} ;;
    *) bad "$2" ;;
esac
asset=${path##*/}
printf '%s\n' "$asset" >> "$BOOTSTRAP_REQUESTS"
if [ "${BOOTSTRAP_CUT%%:*}" = "$asset" ]; then
    size=$(wc -c < "$BOOTSTRAP_ASSETS/$path")
    head -c "$((size / 2))" "$BOOTSTRAP_ASSETS/$path" > "$1"
    exit "${BOOTSTRAP_CUT##*:}"
fi
cp "$BOOTSTRAP_ASSETS/$path" "$1"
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

sums() {
    (cd "$BOOTSTRAP_ASSETS/$1" && sha256sum wskit-* > SHA256SUMS)
}

# Each test program prints its tag for the argument `version`. For other
# arguments it writes its target, tag and arguments to BOOTSTRAP_CALL.
release() {
    mkdir "$BOOTSTRAP_ASSETS/$1"
    for target in linux-amd64 linux-arm64 darwin-arm64; do
        {
            printf '#!/bin/sh\nprogram="%s %s"\n' "$target" "$1"
            cat <<'EOF'
if [ "$*" = version ]; then printf '%s\n' "${program#* }"; exit; fi
printf '%s\n' "$program" "$@" > "$BOOTSTRAP_CALL"
EOF
        } > "$BOOTSTRAP_ASSETS/$1/wskit-$target"
    done
    sums "$1"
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

fail() {
    printf '%s\n' "$1" >&2
    if [ -f "$fixture/output" ]; then sed 's/^/    installer: /' "$fixture/output" >&2; fi
    exit 1
}

# bootstrap TAG [arguments...]
bootstrap() {
    script=$(installer "$1")
    shift
    result=0
    "${BOOTSTRAP_SH:-/bin/sh}" "$script" "$@" > "$fixture/output" 2>&1 || result=$?
    # A wrong download call ends the check, also where a refusal is expected.
    test ! -e "$BOOTSTRAP_BAD_CURL" || fail "$(cat "$BOOTSTRAP_BAD_CURL")"
    return "$result"
}

# at_move NAME: the next time the installer moves a file to NAME, the commands
# on standard input run in place of that move, with the arguments of mv.
at_move() {
    {
        printf '#!/bin/sh\nfor last do :; done\n'
        # shellcheck disable=SC2016 # the stand-in expands these itself
        printf 'if [ "${last##*/}" != %s ]; then exec /bin/mv "$@"; fi\nrm "$0"\n' "$1"
        cat
    } > "$fixture/bin/mv"
    chmod +x "$fixture/bin/mv"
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

nothing_left() {
    test -z "$(find "$HOME" -name '.wskit.*' -o -name '*.lock')" || fail 'a work folder or the lock was left behind'
}

wskit=.local/bin/wskit
record=.local/bin/.wskit-bootstrap
lock=.local/bin/.wskit-bootstrap.lock
asset() { printf '%s\n' "$BOOTSTRAP_ASSETS/$1/wskit-linux-amd64"; }

release "$pinned"
release "$older"
release "$newer"

preview_changes_nothing() {
    before=$(tree)
    installs "$pinned"
    grep -F "Would download wskit-linux-amd64 from $pinned, check its SHA-256" "$fixture/output" >/dev/null || fail 'no preview'
    test "$(tree)" = "$before" || fail 'the preview changed the home folder'
    test ! -e "$BOOTSTRAP_REQUESTS" || fail 'the preview downloaded a file'
}

wrong_system_is_refused() {
    (BOOTSTRAP_OS=FreeBSD refuses 'unsupported OS FreeBSD' "$pinned" --apply)
    (BOOTSTRAP_CPU=riscv64 refuses 'unsupported CPU riscv64 on Linux' "$pinned" --apply)
    (BOOTSTRAP_OS=Darwin BOOTSTRAP_CPU=x86_64 \
        refuses 'unsupported CPU x86_64 on Darwin' "$pinned" --apply)
    test ! -e "$BOOTSTRAP_REQUESTS" || fail 'a refused system downloaded a file'
}

wrong_use_is_refused() {
    (BOOTSTRAP_UID=0 refuses 'without root privileges' "$pinned" --apply)
    refuses 'use --help for usage' "$pinned" --unknown
    refuses 'use --help for usage' "$pinned" version --apply
    test ! -e "$BOOTSTRAP_REQUESTS" || fail 'a refused call downloaded a file'
}

help_names_the_check() {
    installs "$pinned" --help
    grep -F 'bootstrap.sh --apply [wskit arguments...]' "$fixture/output" >/dev/null || fail 'no usage'
    grep -F "wskit $pinned" "$fixture/output" >/dev/null || fail 'the help does not name the release'
    grep -F 'SHA256SUMS' "$fixture/output" >/dev/null || fail 'the help does not name the check'
}

right_checksum_installs() {
    installs "$pinned" --apply
    test "$(cat "$BOOTSTRAP_REQUESTS")" = "$(printf '%s\n' SHA256SUMS wskit-linux-amd64)" \
        || fail 'the installer asked for other files'
    called "linux-amd64 $pinned" --help
    same "$(asset "$pinned")" "$HOME/$wskit"
    test -x "$HOME/$wskit"
    nothing_left
    installs "$pinned" --apply plan
    called "linux-amd64 $pinned" plan
    nothing_left
}

says() { grep -F -- "$1" "$fixture/output" >/dev/null || fail "the installer does not say: $1"; }

# A fresh account does not have the folder in the PATH of the open terminal.
installer_says_how_to_find_the_program() {
    # shellcheck disable=SC2016 # the line that a person copies
    line='export PATH="'$HOME'/.local/bin:$PATH"'
    installs "$pinned" --apply
    says 'This terminal does not find wskit yet.'
    says "$line"
    (eval "$line" && test "$(command -v wskit)" = "$HOME/$wskit") || fail 'the shown line does not find the program'
    # Another program with this name comes first.
    printf '#!/bin/sh\n' > "$fixture/bin/wskit"
    chmod +x "$fixture/bin/wskit"
    installs "$pinned" --apply plan
    rm "$fixture/bin/wskit"
    says "wskit is another program: $fixture/bin/wskit."
    says "$line"
    # Nothing to say when the terminal finds it.
    (PATH="$HOME/.local/bin:$PATH" installs "$pinned" --apply plan)
    if grep -F 'export PATH' "$fixture/output" >/dev/null; then fail 'the installer names a step that is not needed'; fi
}

exit_status_of_the_program_is_kept() {
    asset_file=$(asset "$pinned")
    printf 'exit 3\n' >> "$asset_file"
    sums "$pinned"
    result=0
    bootstrap "$pinned" --apply plan || result=$?
    test "$result" -eq 3 || fail "the exit status is $result, not the 3 of the program"
    nothing_left
}

# The checks below rely on the fake download to reject every other curl call.
other_download_options_fail_the_check() {
    good=$root/scripts/bootstrap.sh
    # shellcheck disable=SC2329 # bootstrap calls it; the change ends with this check
    installer() { printf '%s\n' "$fixture/changed.sh"; }
    for change in "s/--proto '=https'/--proto '=http,https'/" "s/--proto '=https'/--proto-default '=https'/" \
        "s/--proto-redir '=https'/--proto-redir '=http,https'/" 's/ --fail / --fail-early /' \
        's/ --location / /' 's/curl -q /curl /' 's,https://github,http://github,'; do
        sed "$change" "$good" > "$fixture/changed.sh"
        if cmp -s "$good" "$fixture/changed.sh"; then fail "this change does not fit the installer: $change"; fi
        # Both an expected success and an expected refusal must fail.
        if (installs "$pinned" --apply) 2>/dev/null; then fail "an install passed with $change"; fi
        rm "$BOOTSTRAP_BAD_CURL"
        if (refuses 'download failed for SHA256SUMS' "$pinned" --apply) 2>/dev/null; then
            fail "a refusal passed with $change"
        fi
        rm "$BOOTSTRAP_BAD_CURL"
    done
}

each_system_gets_its_program() {
    (BOOTSTRAP_CPU=aarch64 installs "$pinned" --apply plan --plain)
    called "linux-arm64 $pinned" plan --plain
    rm -rf "$HOME/.local"
    (BOOTSTRAP_OS=Darwin BOOTSTRAP_CPU=arm64 installs "$pinned" --apply 'one argument')
    called "darwin-arm64 $pinned" 'one argument'
    same "$BOOTSTRAP_ASSETS/$pinned/wskit-darwin-arm64" "$HOME/$wskit"
}

changed_file_is_refused() {
    printf '\n' >> "$(asset "$pinned")"
    refuses 'SHA-256 mismatch for wskit-linux-amd64' "$pinned" --apply
}

wrong_checksum_is_refused() {
    # The list of another release names the same files with other checksums.
    cp "$BOOTSTRAP_ASSETS/$older/SHA256SUMS" "$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS"
    refuses 'SHA-256 mismatch for wskit-linux-amd64' "$pinned" --apply
}

missing_checksum_list_is_refused() {
    rm "$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS"
    refuses 'download failed for SHA256SUMS' "$pinned" --apply
    : > "$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS"
    refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply
    test "$(sort -u "$BOOTSTRAP_REQUESTS")" = SHA256SUMS \
        || fail 'the program was downloaded without a checksum to compare'
}

missing_or_bad_entry_is_refused() {
    manifest=$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS
    cp "$manifest" "$fixture/manifest"
    grep -v 'wskit-linux-amd64$' "$fixture/manifest" > "$manifest"
    refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply
    printf 'abc  wskit-linux-amd64\n' > "$manifest"
    refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply
}

entry_of_another_form_is_refused() {
    manifest=$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS
    cp "$manifest" "$fixture/manifest"
    for change in 's/wskit-linux-amd64$/& extra/' 's/wskit-linux-amd64$/& /' 's/wskit-linux-amd64$/&.old/' \
        's/  \(wskit-linux-amd64\)$/ \1/' 's/  \(wskit-linux-amd64\)$/   \1/' \
        's/  \(wskit-linux-amd64\)$/ *\1/' 's/^\(.*wskit-linux-amd64\)$/ \1/' \
        's/^.\(.*wskit-linux-amd64\)$/A\1/'; do
        sed "$change" "$fixture/manifest" > "$manifest"
        refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply
        # Except for the entry of another file, a good entry does not help.
        case "$change" in *.old/|*' *'*) continue ;; esac
        grep 'wskit-linux-amd64$' "$fixture/manifest" >> "$manifest"
        refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply
    done
}

two_entries_are_refused() {
    manifest=$BOOTSTRAP_ASSETS/$pinned/SHA256SUMS
    # The same entry twice, then a second entry with another checksum.
    cp "$manifest" "$fixture/manifest"
    cat "$fixture/manifest" "$fixture/manifest" > "$manifest"
    refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply
    cat "$fixture/manifest" "$BOOTSTRAP_ASSETS/$older/SHA256SUMS" > "$manifest"
    refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply
}

cut_download_is_refused() {
    (BOOTSTRAP_CUT=wskit-linux-amd64:18 \
        refuses 'download failed for wskit-linux-amd64' "$pinned" --apply)
    (BOOTSTRAP_CUT=wskit-linux-amd64:0 \
        refuses 'SHA-256 mismatch for wskit-linux-amd64' "$pinned" --apply)
    (BOOTSTRAP_CUT=SHA256SUMS:18 refuses 'download failed for SHA256SUMS' "$pinned" --apply)
    (BOOTSTRAP_CUT=SHA256SUMS:0 \
        refuses 'expected one SHA-256 entry for wskit-linux-amd64' "$pinned" --apply)
}

stopped_download_leaves_nothing() {
    (BOOTSTRAP_STOP=wskit-linux-amd64 refuses 'stopped before it was finished' "$pinned" --apply)
}

older_version_is_replaced() {
    installs "$older" --apply
    same "$(asset "$older")" "$HOME/$wskit"
    installs "$pinned" --apply plan
    same "$(asset "$pinned")" "$HOME/$wskit"
    called "linux-amd64 $pinned" plan
    grep -F "Replaced wskit $older with $pinned." "$fixture/output" >/dev/null || fail 'no report'
    installs "$newer" --apply
    same "$(asset "$newer")" "$HOME/$wskit"
    nothing_left
}

newer_version_is_kept() {
    installs "$newer" --apply
    refuses "$newer is not older than $pinned" "$pinned" --apply
}

versions_replace_in_order() {
    # Ascending; each replaces the one before it and none is replaced by it.
    # No release reaches these versions, so none of them is ever the pinned one.
    last=''
    for next in v98.0.0-alpha.2 v98.0.0-alpha.10 v98.0.0-beta.1 v98.0.0-rc.1 v98.0.0 v98.0.1-alpha.1 v98.2.0 v98.10.0; do
        release "$next"
        installs "$next" --apply
        same "$(asset "$next")" "$HOME/$wskit"
        if [ -n "$last" ]; then refuses "$next is not older than $last" "$last" --apply; fi
        last=$next
    done
}

file_of_somebody_else_is_kept() {
    mkdir -p "$HOME/.local/bin"
    printf '#!/bin/sh\necho mine\n' > "$HOME/$wskit"
    chmod 0755 "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply
    # A real release that somebody copied there by hand is theirs as well.
    cp "$(asset "$older")" "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply
}

changed_program_is_kept() {
    installs "$older" --apply
    printf '# my change\n' >> "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply
}

link_and_folder_are_kept() {
    installs "$older" --apply
    mv "$HOME/$wskit" "$HOME/elsewhere"
    ln -s "$HOME/elsewhere" "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply
    test -L "$HOME/$wskit" || fail 'the link was replaced'
    rm "$HOME/$wskit"
    mkdir "$HOME/$wskit"
    refuses 'this script did not install it' "$pinned" --apply
}

old_version_stays_when_the_new_one_is_bad() {
    installs "$older" --apply
    (BOOTSTRAP_CUT=wskit-linux-amd64:18 \
        refuses 'download failed for wskit-linux-amd64' "$pinned" --apply)
    printf '\n' >> "$(asset "$pinned")"
    refuses 'SHA-256 mismatch for wskit-linux-amd64' "$pinned" --apply
    printf '#!/bin/sh\nexit 1\n' > "$(asset "$pinned")"
    sums "$pinned"
    refuses "wskit $pinned does not run here" "$pinned" --apply
    same "$(asset "$older")" "$HOME/$wskit"
}

program_that_does_not_run_is_not_installed() {
    printf '#!/bin/sh\nexit 1\n' > "$(asset "$pinned")"
    sums "$pinned"
    refuses "wskit $pinned does not run here" "$pinned" --apply
}

program_of_another_version_is_refused() {
    # The files of another release with a checksum list that fits them.
    installs "$older" --apply
    cp "$(asset "$newer")" "$(asset "$pinned")"
    sums "$pinned"
    refuses "the program reports version $newer instead of $pinned" "$pinned" --apply
    same "$(asset "$older")" "$HOME/$wskit"
    # A version that only starts with the tag is another version.
    printf '#!/bin/sh\necho %s+dirty\n' "$pinned" > "$(asset "$pinned")"
    sums "$pinned"
    refuses "the program reports version $pinned+dirty instead of $pinned" "$pinned" --apply
    rm -rf "$HOME/.local"
    refuses "the program reports version $pinned+dirty instead of $pinned" "$pinned" --apply
}

lock_of_another_run_is_kept() {
    mkdir -p "$HOME/$lock"
    refuses "could not make $HOME/$lock: another install is running" "$pinned" --apply
    rmdir "$HOME/$lock"
    installs "$older" --apply
    mkdir "$HOME/$lock"
    refuses "could not make $HOME/$lock: another install is running" "$pinned" --apply
    rmdir "$HOME/$lock"
    installs "$pinned" --apply
    nothing_left
}

second_install_at_the_same_time_is_refused() {
    installs "$older" --apply
    # While one install writes its record, a second one of a newer version starts.
    SECOND=$(installer "$newer")
    export SECOND
    for name in .wskit-bootstrap wskit; do
        at_move "$name" <<'EOF'
if "${BOOTSTRAP_SH:-/bin/sh}" "$SECOND" --apply > "$BOOTSTRAP_CALL.second" 2>&1; then
    echo 'the second install went on' >> "$BOOTSTRAP_CALL.second"
fi
exec /bin/mv "$@"
EOF
        installs "$pinned" --apply
        grep -F "could not make $HOME/$lock: another install is running" "$BOOTSTRAP_CALL.second" >/dev/null \
            || fail "the second install was not refused: $(cat "$BOOTSTRAP_CALL.second")"
        same "$(asset "$pinned")" "$HOME/$wskit"
        nothing_left
        rm -rf "$HOME/.local"
        installs "$older" --apply
    done
    installs "$newer" --apply
    same "$(asset "$newer")" "$HOME/$wskit"
}

# Ends the installer with a TERM signal when its record is in place and its
# program is not.
stops_after_the_record() {
    at_move .wskit-bootstrap <<'EOF'
/bin/mv "$@"
kill -TERM "$PPID"
EOF
    if bootstrap "$pinned" --apply; then fail 'the signal did not stop the installer'; fi
    grep -F 'stopped before it was finished' "$fixture/output" >/dev/null || fail 'no message'
    test "$(tail -n 1 "$HOME/$record")" = "$(sha256sum < "$(asset "$pinned")" | cut -d ' ' -f 1) $pinned" \
        || fail 'the record does not name the new program'
    nothing_left
}

stopped_replacement_can_be_repeated() {
    installs "$older" --apply
    stops_after_the_record
    same "$(asset "$older")" "$HOME/$wskit"
    # The record still names the old program, so the next run may replace it.
    installs "$pinned" --apply
    same "$(asset "$pinned")" "$HOME/$wskit"
    installs "$newer" --apply
    same "$(asset "$newer")" "$HOME/$wskit"
}

stopped_first_install_can_be_repeated() {
    stops_after_the_record
    test ! -e "$HOME/$wskit" || fail 'a stopped first install left a program'
    installs "$pinned" --apply
    same "$(asset "$pinned")" "$HOME/$wskit"
}

killed_replacement_can_be_repeated() {
    installs "$older" --apply
    # Kill the installer at the moment it would replace the program.
    at_move wskit <<'EOF'
kill -KILL "$PPID"
exit 1
EOF
    # The shell reports the kill on its error output, which is expected here.
    if { bootstrap "$pinned" --apply; } 2>/dev/null; then
        fail 'the kill did not stop the installer'
    fi
    same "$(asset "$older")" "$HOME/$wskit"
    # Nothing can clean up after a kill, so the lock stays and is named.
    refuses "could not make $HOME/$lock: another install is running, or one was killed" "$pinned" --apply
    rmdir "$HOME/$lock"
    installs "$pinned" --apply
    same "$(asset "$pinned")" "$HOME/$wskit"
}

# not_installed WHAT: the install ends with an error that says what is at the
# final path and that the record may name the new version. It never reports
# success and does not start the program.
not_installed() {
    rm -f "$BOOTSTRAP_CALL"
    if bootstrap "$pinned" --apply; then fail "expected an error, because $1 is at the final path"; fi
    grep -F "wskit $pinned is not installed: $1" "$fixture/output" >/dev/null || fail "the error does not name $1"
    grep -F "$HOME/$record may already name $pinned" "$fixture/output" >/dev/null || fail 'the error does not name the record'
    if grep -E '^(Verified|Replaced)' "$fixture/output" >/dev/null; then fail 'the installer reported success'; fi
    test ! -e "$BOOTSTRAP_CALL" || fail 'the program was started'
    nothing_left
}

folder_at_the_final_path_is_no_success() {
    # A folder with files in it appears after the comparison. Both ln and mv
    # then put the program into it. Its own files stay, and nothing is added.
    mkdir "$HOME/theirs"
    for file in new wskit .wskit; do printf 'their %s\n' "$file" > "$HOME/theirs/$file"; done
    cp -R "$HOME/theirs" "$HOME/expected"
    # Replacement.
    installs "$older" --apply
    at_move wskit <<'EOF'
/bin/rm "$HOME/.local/bin/wskit"
cp -R "$HOME/theirs" "$HOME/.local/bin/wskit"
exec /bin/mv "$@"
EOF
    not_installed 'a folder'
    diff -r "$HOME/expected" "$HOME/$wskit" || fail 'the replacement changed the folder'
    rm -rf "$HOME/.local"
    # First install, with a folder and then with a link to a folder.
    at_move .wskit-bootstrap <<'EOF'
/bin/mv "$@"
cp -R "$HOME/theirs" "$HOME/.local/bin/wskit"
EOF
    not_installed 'a folder'
    diff -r "$HOME/expected" "$HOME/$wskit" || fail 'the first install changed the folder'
    rm -rf "$HOME/.local"
    at_move .wskit-bootstrap <<'EOF'
/bin/mv "$@"
ln -s "$HOME/theirs" "$HOME/.local/bin/wskit"
EOF
    not_installed 'a link'
    diff -r "$HOME/expected" "$HOME/theirs" || fail 'the first install changed the folder behind the link'
}

program_that_stays_in_a_folder_is_named() {
    installs "$older" --apply
    at_move wskit <<'EOF'
/bin/rm "$HOME/.local/bin/wskit"
mkdir "$HOME/.local/bin/wskit"
printf 'theirs\n' > "$HOME/.local/bin/wskit/new"
exec /bin/mv "$@"
EOF
    # The program is moved into the folder, and rm cannot take it out again.
    cat > "$fixture/bin/rm" <<'EOF'
#!/bin/sh
for last do :; done
case "$last" in "$HOME/.local/bin/wskit/"*) echo 'rm: refused' >&2; exit 1 ;; esac
exec /bin/rm "$@"
EOF
    chmod +x "$fixture/bin/rm"
    not_installed 'a folder'
    moved=$(find "$HOME/$wskit" -name 'wskit.*')
    test -f "$moved" || fail 'the program is not in the folder'
    same "$(asset "$pinned")" "$moved"
    grep -F "the program is in it as $moved;" "$fixture/output" >/dev/null || fail 'the error does not name the path'
    test "$(cat "$HOME/$wskit/new")" = theirs || fail 'a file of the folder was changed'
}

other_result_at_the_final_path_is_no_success() {
    installs "$older" --apply
    at_move wskit <<'EOF'
/bin/mv "$@"
printf 'other\n' > "$HOME/.local/bin/wskit"
EOF
    not_installed 'another file'
    rm -rf "$HOME/.local"
    installs "$older" --apply
    at_move wskit <<'EOF'
/bin/mv "$@"
/bin/mv "$HOME/.local/bin/wskit" "$HOME/elsewhere"
ln -s "$HOME/elsewhere" "$HOME/.local/bin/wskit"
EOF
    not_installed 'a link'
}

failed_last_step_names_the_record() {
    installs "$older" --apply
    at_move wskit <<'EOF'
exit 1
EOF
    rm -f "$BOOTSTRAP_CALL"
    if bootstrap "$pinned" --apply; then fail 'a failed replacement counted as success'; fi
    grep -F "could not replace $HOME/$wskit; $HOME/$record may already name $pinned" "$fixture/output" >/dev/null \
        || fail 'the error does not name the record'
    test ! -e "$BOOTSTRAP_CALL" || fail 'the program was started'
    same "$(asset "$older")" "$HOME/$wskit"
    nothing_left
    installs "$pinned" --apply
    same "$(asset "$pinned")" "$HOME/$wskit"
}

if [ "$#" -eq 0 ]; then
    set -- preview_changes_nothing help_names_the_check \
        wrong_system_is_refused wrong_use_is_refused \
        right_checksum_installs installer_says_how_to_find_the_program exit_status_of_the_program_is_kept \
        each_system_gets_its_program other_download_options_fail_the_check \
        changed_file_is_refused wrong_checksum_is_refused missing_checksum_list_is_refused \
        missing_or_bad_entry_is_refused entry_of_another_form_is_refused two_entries_are_refused \
        cut_download_is_refused stopped_download_leaves_nothing \
        older_version_is_replaced newer_version_is_kept versions_replace_in_order \
        file_of_somebody_else_is_kept changed_program_is_kept link_and_folder_are_kept \
        old_version_stays_when_the_new_one_is_bad program_that_does_not_run_is_not_installed \
        program_of_another_version_is_refused \
        lock_of_another_run_is_kept second_install_at_the_same_time_is_refused \
        stopped_replacement_can_be_repeated stopped_first_install_can_be_repeated \
        killed_replacement_can_be_repeated \
        folder_at_the_final_path_is_no_success program_that_stays_in_a_folder_is_named \
        other_result_at_the_final_path_is_no_success failed_last_step_names_the_record
fi
checks=0
failures=0
for check do
    checks=$((checks + 1))
    HOME=$fixture/homes/$check
    export HOME
    mkdir "$HOME"
    rm -rf "$fixture/pristine" "$BOOTSTRAP_CALL" "$BOOTSTRAP_REQUESTS" "$BOOTSTRAP_BAD_CURL" "$fixture/output"
    cp -R "$BOOTSTRAP_ASSETS/$pinned" "$fixture/pristine"
    # The subshell keeps `set -e`, which a condition would turn off.
    set +e
    (set -e; "$check")
    status=$?
    set -e
    /bin/rm -rf "${BOOTSTRAP_ASSETS:?}/$pinned" "$fixture/bin/mv" "$fixture/bin/rm"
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
