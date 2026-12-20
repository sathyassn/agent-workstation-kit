#!/bin/sh
set -eu

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
trap 'exit 1' HUP INT TERM

mkdir "$fixture/bin" "$fixture/release"
export BOOTSTRAP_ASSETS="$fixture/release" BOOTSTRAP_REQUESTS="$fixture/requests"
export BOOTSTRAP_CALL="$fixture/call" BOOTSTRAP_UID=1000
export PATH="$fixture/bin:$PATH" HOME="$fixture/home"
export BOOTSTRAP_OS=Linux BOOTSTRAP_CPU=x86_64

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
cat > "$fixture/bin/curl" <<'EOF'
#!/bin/sh
set -eu
[ "$1" = -q ] && [ "$2" = --fail ] && [ "$3" = --silent ] && [ "$4" = --show-error ]
[ "$5" = --location ] && [ "$6" = --proto ] && [ "$7" = '=https' ]
[ "$8" = --proto-redir ] && [ "$9" = '=https' ]
shift 9
[ "$1" = --output ]
case "$3" in
    https://github.com/sathyassn/agent-workstation-kit/releases/download/v1.0.0-alpha.1/*)
        asset=${3##*/}
        printf '%s\n' "$asset" >> "$BOOTSTRAP_REQUESTS"
        cp "$BOOTSTRAP_ASSETS/$asset" "$2"
        ;;
    *) exit 1 ;;
esac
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

for target in linux-amd64 linux-arm64 darwin-arm64; do
    {
        printf '#!/bin/sh\ntarget=%s\n' "$target"
        cat <<'EOF'
printf '%s\n' "$target" "$@" > "$BOOTSTRAP_CALL"
EOF
    } > "$BOOTSTRAP_ASSETS/wskit-$target"
done
(cd "$BOOTSTRAP_ASSETS" && sha256sum wskit-* > SHA256SUMS)
ssh-keygen -q -t ed25519 -N '' -f "$fixture/release-key"
ssh-keygen -Y sign -f "$fixture/release-key" -n wskit-release-v1.0.0-alpha.1 \
    "$BOOTSTRAP_ASSETS/SHA256SUMS" > "$fixture/sign-output" 2>&1

bootstrap() {
    /bin/sh "$root/scripts/bootstrap.sh" "$@" > "$fixture/output" 2>&1
}

refuses() {
    reason=$1
    shift
    if bootstrap "$@"; then
        printf 'Bootstrap unexpectedly succeeded for %s\n' "$reason" >&2
        cat "$fixture/output" >&2
        exit 1
    fi
    if ! grep -F "$reason" "$fixture/output" >/dev/null; then
        cat "$fixture/output" >&2
        exit 1
    fi
    test ! -e "$BOOTSTRAP_CALL"
    test ! -e "$HOME/.local/bin/wskit"
}

bootstrap
grep -F 'Would verify and install wskit-linux-amd64' "$fixture/output" >/dev/null
test ! -e "$HOME"
test ! -e "$BOOTSTRAP_REQUESTS"
(BOOTSTRAP_OS=FreeBSD refuses 'unsupported OS FreeBSD')
(BOOTSTRAP_CPU=riscv64 refuses 'unsupported CPU riscv64 on Linux')
(BOOTSTRAP_OS=Darwin BOOTSTRAP_CPU=x86_64 refuses 'unsupported CPU x86_64 on Darwin')
(BOOTSTRAP_UID=0 refuses 'without root privileges' --apply "$fixture/release-key.pub")
refuses 'use --help for usage' --apply
refuses 'use --help for usage' --unknown "$fixture/release-key.pub"
refuses 'provide a trusted public release key file' --apply "$fixture/missing-key.pub"
test ! -e "$BOOTSTRAP_REQUESTS"

cp "$BOOTSTRAP_ASSETS/SHA256SUMS" "$fixture/manifest"
printf '\n' >> "$BOOTSTRAP_ASSETS/SHA256SUMS"
refuses 'signature verification failed' --apply "$fixture/release-key.pub"
test "$(cat "$BOOTSTRAP_REQUESTS")" = "$(printf '%s\n' SHA256SUMS SHA256SUMS.sig)"
cp "$fixture/manifest" "$BOOTSTRAP_ASSETS/SHA256SUMS"

cp "$BOOTSTRAP_ASSETS/wskit-linux-amd64" "$fixture/binary"
printf '\n' >> "$BOOTSTRAP_ASSETS/wskit-linux-amd64"
refuses 'SHA-256 mismatch for wskit-linux-amd64' --apply "$fixture/release-key.pub"
cp "$fixture/binary" "$BOOTSTRAP_ASSETS/wskit-linux-amd64"

bootstrap --apply "$fixture/release-key.pub"
test "$(cat "$BOOTSTRAP_CALL")" = "$(printf '%s\n' linux-amd64 --help)"
test -x "$HOME/.local/bin/wskit"
bootstrap --apply "$fixture/release-key.pub" version
test "$(cat "$BOOTSTRAP_CALL")" = "$(printf '%s\n' linux-amd64 version)"
if (BOOTSTRAP_CPU=aarch64 bootstrap --apply "$fixture/release-key.pub"); then
    printf '%s\n' 'Bootstrap unexpectedly accepted a different existing binary' >&2
    exit 1
fi
grep -F 'an existing path must be a matching regular executable' "$fixture/output" >/dev/null
cmp "$BOOTSTRAP_ASSETS/wskit-linux-amd64" "$HOME/.local/bin/wskit"
test "$(cat "$BOOTSTRAP_CALL")" = "$(printf '%s\n' linux-amd64 version)"
test -z "$(find "$HOME/.local/bin" -type d -name '.wskit.*')"

mkdir -p "$fixture/link-home/.local/bin"
ln -s "$HOME/.local/bin/wskit" "$fixture/link-home/.local/bin/wskit"
if (HOME="$fixture/link-home" bootstrap --apply "$fixture/release-key.pub"); then
    printf '%s\n' 'Bootstrap unexpectedly accepted a symlink at the destination' >&2
    exit 1
fi
grep -F 'an existing path must be a matching regular executable' "$fixture/output" >/dev/null
test -L "$fixture/link-home/.local/bin/wskit"
test "$(cat "$BOOTSTRAP_CALL")" = "$(printf '%s\n' linux-amd64 version)"

(HOME="$fixture/arm-home" BOOTSTRAP_CPU=aarch64 \
    bootstrap --apply "$fixture/release-key.pub" plan --plain)
test "$(cat "$BOOTSTRAP_CALL")" = "$(printf '%s\n' linux-arm64 plan --plain)"
(HOME="$fixture/mac-home" BOOTSTRAP_OS=Darwin BOOTSTRAP_CPU=arm64 \
    bootstrap --apply "$fixture/release-key.pub" 'one argument')
test "$(cat "$BOOTSTRAP_CALL")" = "$(printf '%s\n' darwin-arm64 'one argument')"
cmp "$BOOTSTRAP_ASSETS/wskit-darwin-arm64" "$fixture/mac-home/.local/bin/wskit"
test -z "$(find "$fixture/mac-home/.local/bin" -type d -name '.wskit.*')"

printf '%s\n' 'Bootstrap shell tests passed.'
