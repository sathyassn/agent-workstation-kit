#!/usr/bin/env bash
set -Eeuo pipefail
exec 3>&2
trap 'printf "FAIL owner setup test at line %s\n" "$LINENO" >&3' ERR

root=$(cd "$(dirname "$0")/.." && pwd)
script="$root/scripts/maintenance/owner-setup.sh"
fixture="$root/tests/fixtures/owner-setup"
shell=${OWNER_TEST_BASH:-bash}
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
mkdir -p "$scratch/bin" "$scratch/repo/.github/workflows"
cp "$fixture/fake-gh.py" "$scratch/bin/gh"
cat > "$scratch/bin/git" <<'GIT'
#!/usr/bin/env bash
case "$*" in
    'remote get-url origin') printf '%s\n' "$OWNER_TEST_ORIGIN" ;;
    'rev-parse --show-toplevel') printf '%s\n' "$PWD" ;;
    'check-ref-format refs/heads/main') ;;
    *) exit 99 ;;
esac
GIT
chmod +x "$scratch/bin/gh" "$scratch/bin/git"
export PATH="$scratch/bin:$PATH"
export OWNER_TEST_STATE="$scratch/state.json" OWNER_TEST_CALLS="$scratch/calls"
export OWNER_TEST_ORIGIN=https://github.com/acme/example.git
cp "$fixture/state.json" "$OWNER_TEST_STATE"
cd "$scratch/repo"

fail() { printf 'FAIL %s\n' "$*" >&2; exit 1; }
expect() { grep -Fq -- "$1" "$2" || fail "missing expected text: $1"; }
same_state() { cmp -s "$OWNER_TEST_STATE" "$scratch/snapshot" || fail 'unexpected state change'; }
run_owner() { "$shell" "$script" "$@"; }
reject() {
    if run_owner "$@" > "$scratch/refusal" 2>&1; then
        fail 'expected refusal'
    fi
}
set_state() {
    jq "$@" "$OWNER_TEST_STATE" > "$scratch/next-state"
    mv "$scratch/next-state" "$OWNER_TEST_STATE"
}
no_mutations() {
    jq -es 'all(.[]; index("--method") == null and index("set") == null and index("add") == null)' \
        "$OWNER_TEST_CALLS" >/dev/null || fail 'unexpected GitHub mutation'
}

run_owner --help > "$scratch/help"
expect 'before-merge' "$scratch/help"
expect 'after-workflows' "$scratch/help"

# Check the real workflows as well as the synthetic ones, through a fake origin.
cp "$root"/.github/workflows/*.yml .github/workflows/
run_owner before-merge > "$scratch/current-workflows"
expect 'Workflow pin: actions/checkout@' "$scratch/current-workflows"
if grep -Eq 'Would create (secret|variable|environment|read-only deploy key)' "$scratch/current-workflows"; then
    fail 'unexpected prerequisite in the shipped workflows'
fi
rm .github/workflows/*.yml
cp "$fixture/incoming.yml" .github/workflows/incoming.yml

cp "$OWNER_TEST_STATE" "$scratch/snapshot"
run_owner before-merge > "$scratch/preview-before"
expect 'Would create secret FIXTURE_SIGNING_MATERIAL' "$scratch/preview-before"
expect 'Would create variable FIXTURE_CHANNEL' "$scratch/preview-before"
expect 'Would create environment Release / test' "$scratch/preview-before"
expect 'Would create read-only deploy key fixture-workflow' "$scratch/preview-before"
expect 'Would require full commit SHAs' "$scratch/preview-before"
run_owner after-workflows > "$scratch/preview-after"
expect 'Not seen in the last 0 push runs on main: public-scan / result.' "$scratch/preview-after"
reject after-workflows --apply
expect 'Protection requires public-scan / result' "$scratch/refusal"
same_state
no_mutations

set_state '.signed_in = false'
reject before-merge --apply
expect 'Sign in to GitHub.com' "$scratch/refusal"
set_state '.signed_in = true | .admin = false'
reject after-workflows --apply
expect 'needs repository admin access' "$scratch/refusal"
set_state '.admin = true'
for invalid_origin in 'http://github.com/acme/example' 'ssh://git@example.com/acme/example' \
    'https://github.com@example.com/acme/example' 'https://github.com/acme/example/issues' \
    'https://github.com:8443/acme/kit'; do
    OWNER_TEST_ORIGIN=$invalid_origin reject before-merge --apply
    expect 'origin must' "$scratch/refusal"
done
# The explicit default ports and the SSH-over-HTTPS host name the same repository.
gh_host=github.com
gh_ssh_user=git
gh_ssh="${gh_ssh_user}@${gh_host}"
gh_ssh_alt="${gh_ssh_user}@ssh.${gh_host}"
for valid_origin in "https://${gh_host}:443/acme/kit" "ssh://${gh_ssh}:22/acme/kit" \
    "ssh://${gh_ssh_alt}:443/acme/kit"; do
    OWNER_TEST_REPO=acme/kit OWNER_TEST_ORIGIN=$valid_origin run_owner after-workflows > "$scratch/accepted"
    expect 'Preview after-workflows for acme/kit' "$scratch/accepted"
done
cp .github/workflows/incoming.yml "$scratch/incoming"
cat >> .github/workflows/incoming.yml <<'YAML'
      - uses: actions/checkout@v7
YAML
reject before-merge --apply
expect 'Pin each external action' "$scratch/refusal"
cp "$scratch/incoming" .github/workflows/incoming.yml

# Folded multiline expressions are scanned; dynamic or unclosed ones are refused.
cat >> .github/workflows/incoming.yml <<'YAML'
      - if: >-
          ${{
            secrets.FIXTURE_MULTILINE != '' &&
            vars['FIXTURE_MULTILINE_VAR'] == '1'
          }}
        run: printf '%s\n' ok
YAML
run_owner before-merge > "$scratch/multiline"
expect 'Would create secret FIXTURE_MULTILINE' "$scratch/multiline"
expect 'Would create variable FIXTURE_MULTILINE_VAR' "$scratch/multiline"
cp "$scratch/incoming" .github/workflows/incoming.yml
cat >> .github/workflows/incoming.yml <<'YAML'
      - if: >-
          ${{
            secrets[
              inputs.name
            ] != ''
          }}
        run: printf '%s\n' ok
YAML
reject before-merge --apply
expect 'Use literal secret and variable names' "$scratch/refusal"
cp "$scratch/incoming" .github/workflows/incoming.yml
cat >> .github/workflows/incoming.yml <<'YAML'
      - if: >-
          ${{
            secrets.FIXTURE_UNCLOSED != ''
        run: printf '%s\n' ok
YAML
reject before-merge --apply
expect 'Unclosed workflow expression' "$scratch/refusal"
cp "$scratch/incoming" .github/workflows/incoming.yml
no_mutations

# Leave a secret missing while both unprompted settings still need writes.
set_state '.keys = [{"title": "fixture-workflow"}] | .variables = [{"name": "FIXTURE_CHANNEL"}]'
cp "$OWNER_TEST_STATE" "$scratch/snapshot"
: > "$OWNER_TEST_CALLS"
printf '%s' '' | reject before-merge --apply
expect 'Run --apply in an interactive terminal to enter the secret.' "$scratch/refusal"
same_state
no_mutations
cp "$fixture/state.json" "$OWNER_TEST_STATE"

# Stop at the first prompt of an interactive apply. No setting is written.
cp "$OWNER_TEST_STATE" "$scratch/snapshot"
: > "$OWNER_TEST_CALLS"
if python3 - "$shell" "$script" > "$scratch/refusal" 2>&1 <<'PY'
import os
import pty
import subprocess
import sys

master, slave = pty.openpty()
process = subprocess.Popen(
    [sys.argv[1], sys.argv[2], "before-merge", "--apply"],
    stdin=slave, stderr=subprocess.STDOUT,
)
os.close(slave)
os.write(master, b"\n")
try:
    sys.exit(process.wait(timeout=120))
finally:
    os.close(master)
PY
then
    fail 'expected the interactive apply to stop at the prompt'
fi
expect 'Could not create read-only deploy key fixture-workflow' "$scratch/refusal"
same_state
[[ $(jq -s '[.[] | select(index("--method") or index("set") or index("add"))] | length' \
    "$OWNER_TEST_CALLS") == 0 ]] || fail 'expected zero GitHub writes after a stop at the prompt'

journey="$scratch/journey"
{
    printf '%s\n' '=== Before the workflow PR merges ==='
    cat "$scratch/preview-before"
    printf '%s\n' '$ owner-setup.sh before-merge --apply'
    printf '%s\n' 'fixture public key file' > "$scratch/workflow.pub"
    # Supply input through a disposable terminal with echo off. Only fake gh
    # receives the synthetic prompt input and its argument log is checked below.
    if python3 - "$shell" "$script" "$scratch/workflow.pub" <<'PY'
import os
import pty
import subprocess
import sys
import termios

master, slave = pty.openpty()
settings = termios.tcgetattr(slave)
settings[3] &= ~termios.ECHO
termios.tcsetattr(slave, termios.TCSANOW, settings)
process = subprocess.Popen(
    [sys.argv[1], sys.argv[2], "before-merge", "--apply"],
    stdin=slave, stderr=subprocess.STDOUT,
)
os.close(slave)
marker = b"owner-setup-fixture-" + b"private-prompt-marker"
os.write(master, os.fsencode(sys.argv[3]) + b"\n" + marker + b"\n" + marker + b"\nfixture\n")
try:
    sys.exit(process.wait(timeout=120))
finally:
    os.close(master)
PY
    then
        :
    else
        fail 'interactive apply failed'
    fi
    printf '\n%s\n' '$ owner-setup.sh before-merge --apply (repeat)'
    cp "$OWNER_TEST_STATE" "$scratch/snapshot"
    cp "$OWNER_TEST_CALLS" "$scratch/first-apply-calls"
    : > "$OWNER_TEST_CALLS"
    OWNER_TEST_ORIGIN="${gh_ssh}:acme/example.git" run_owner before-merge --apply
    same_state
    no_mutations

    printf '\n%s\n' '=== Simulated merge and first completed default-branch runs ==='
    # shellcheck disable=SC2016 # jq expands its own variable.
    set_state --slurpfile runs "$fixture/runs.json" '.runs = $runs[0]'
    cp "$OWNER_TEST_STATE" "$scratch/snapshot"
    printf '%s\n' '$ owner-setup.sh after-workflows'
    run_owner after-workflows
    same_state
    no_mutations
    printf '\n%s\n' '$ owner-setup.sh after-workflows --apply'
    run_owner after-workflows --apply
    printf '\n%s\n' '$ owner-setup.sh after-workflows --apply (repeat)'
    cp "$OWNER_TEST_STATE" "$scratch/snapshot"
    : > "$OWNER_TEST_CALLS"
    OWNER_TEST_ORIGIN="ssh://${gh_ssh}/acme/example.git" run_owner after-workflows --apply
    same_state
    no_mutations
} > "$journey" 2>&1

jq -e '
    .actions.sha_pinning_required and (.keys == [{"title": "fixture-workflow"}])
    and ([.secrets[].name] == ["FIXTURE_SIGNING_MATERIAL", "FIXTURE_SECOND"])
    and (.variables == [{"name": "FIXTURE_CHANNEL"}])
    and (.environments == [{"name": "Release / test"}])
    and (.ruleset.enforcement == "active")
    and (.ruleset.rules | any(.type == "deletion"))
    and (.ruleset.rules | any(.type == "non_fast_forward"))
    and (.ruleset.rules | any(.type == "pull_request" and .parameters.require_code_owner_review))
    and (.ruleset.rules[] | select(.type == "required_status_checks") | .parameters.required_status_checks ==
        [{"context":"repository-validation","integration_id":15368},
         {"context":"secret-scan","integration_id":15368},
         {"context":"public-scan / result","integration_id":15368}])
' "$OWNER_TEST_STATE" >/dev/null || fail 'unexpected state after journey'
expect 'Not seen in the last 2 push runs on main: macos-host-lock. Rerun after-workflows after this check appears.' "$journey"
[[ $(grep -c '^No changes needed.$' "$journey") == 2 ]] || fail 'expected both repeats to say no change'
if grep -Fq 'owner-setup-fixture-private-prompt-marker' "$journey" "$scratch/first-apply-calls" "$OWNER_TEST_CALLS" "$OWNER_TEST_STATE"; then
    fail 'synthetic prompt input escaped the fake prompt'
fi
jq -es 'all(.[]; index("repos/acme/example/check-runs/106") == null)' \
    "$OWNER_TEST_CALLS" >/dev/null || fail 'accepted the privacy check from the wrong workflow'

# A now-observed check can be added without losing existing requirements.
set_state '.runs[1].event = "push"'
{
    printf '\n%s\n' '=== The remaining policy check runs on the default branch ==='
    printf '%s\n' '$ owner-setup.sh after-workflows --apply'
    run_owner after-workflows --apply
    printf '\n%s\n' '$ owner-setup.sh after-workflows --apply (repeat)'
    cp "$OWNER_TEST_STATE" "$scratch/snapshot"
    : > "$OWNER_TEST_CALLS"
    run_owner after-workflows --apply
    same_state
    no_mutations
} >> "$journey"
jq -e '.ruleset.rules[] | select(.type == "required_status_checks") |
    .parameters.required_status_checks | length == 4' "$OWNER_TEST_STATE" >/dev/null
diff -u "$fixture/journey-ac5.txt" "$journey"
set_state '.runs[1].event = "pull_request"'
cp "$OWNER_TEST_STATE" "$scratch/snapshot"
: > "$OWNER_TEST_CALLS"
reject after-workflows --apply
expect 'A previously required check was not verified.' "$scratch/refusal"
same_state
no_mutations

# A busy default branch: the last wanted check ran only on the second page
# of push runs, behind more than 30 newer runs and one pull request run.
url=https://api.github.com/repos/acme/example/check-runs
# shellcheck disable=SC2016 # jq expands its own variable.
set_state --arg url "$url" '.ruleset = null | .runs = [
    {id: 1, event: "push", path: ".github/workflows/ci.yml", jobs: [
        {name: "repository-validation", check_run_url: "\($url)/201"},
        {name: "secret-scan", check_run_url: "\($url)/202"}]},
    {id: 2, event: "push", path: ".github/workflows/public-scan.yml", jobs: [
        {name: "public-scan / result", check_run_url: "\($url)/203"}]},
    {id: 3, event: "pull_request", path: ".github/workflows/ci.yml", jobs: [
        {name: "macos-host-lock", check_run_url: "\($url)/205"}]}]
    + [range(4; 105) | {id: ., event: "push", path: ".github/workflows/ci.yml", jobs: [
        {name: "unrelated", check_run_url: "\($url)/204"}]}]
    + [{id: 105, event: "push", path: ".github/workflows/ci.yml", jobs: [
        {name: "macos-host-lock", check_run_url: "\($url)/206"}]}]'
: > "$OWNER_TEST_CALLS"
run_owner after-workflows --apply > "$scratch/paged"
expect 'Found on main: macos-host-lock' "$scratch/paged"
if grep -Eq 'Missing|Not seen' "$scratch/paged"; then
    fail 'reported a check on the second page as missing'
fi
jq -es 'any(.[]; .[3] | test("event=push&per_page=100&page=2$"))' "$OWNER_TEST_CALLS" >/dev/null ||
    fail 'expected a second page of push runs'
jq -es 'all(.[]; index("repos/acme/example/check-runs/205") == null)' "$OWNER_TEST_CALLS" >/dev/null ||
    fail 'used a check from a pull request run'
jq -e '.ruleset.rules[] | select(.type == "required_status_checks") |
    .parameters.required_status_checks | map(.context) ==
    ["repository-validation", "secret-scan", "macos-host-lock", "public-scan / result"]' \
    "$OWNER_TEST_STATE" >/dev/null || fail 'expected all four checks after paging'
# A failed page refuses before any write.
set_state '.fail_page = 2'
cp "$OWNER_TEST_STATE" "$scratch/snapshot"
: > "$OWNER_TEST_CALLS"
reject after-workflows --apply
expect 'Could not list workflow runs on main.' "$scratch/refusal"
same_state
no_mutations

printf '%s\n' 'PASS owner setup AC-1 through AC-5 against fake GitHub'
