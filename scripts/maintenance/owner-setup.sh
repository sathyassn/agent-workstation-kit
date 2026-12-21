#!/usr/bin/env bash
# Run from the reviewed workflow checkout. Compatible with macOS Bash 3.2.
set +x
set -euo pipefail
export LC_ALL=C GH_HOST=github.com
unset GH_DEBUG GH_FORCE_TTY

usage() {
    printf '%s\n' 'Usage: owner-setup.sh {before-merge|after-workflows} [--apply]' \
        'Preview is the default. Run --apply as a GitHub repository administrator.'
}

die() { printf 'ERROR %s\n' "$*" >&2; exit 1; }

case "${1:-}" in
    -h|--help) usage; exit 0 ;;
    before-merge|after-workflows) step=$1; shift ;;
    *) usage >&2; exit 2 ;;
esac
apply=false
if [[ ${1:-} == --apply ]]; then apply=true; shift; fi
if (( $# )); then usage >&2; exit 2; fi

command -v git >/dev/null || die 'Install git and run from the repository checkout.'
command -v gh >/dev/null || die 'Install GitHub CLI (gh).'
origin=$(git remote get-url origin 2>/dev/null) || die 'An origin remote is required.'
ssh_user=git
gh_ssh="${ssh_user}@${GH_HOST}"
gh_ssh_alt="${ssh_user}@ssh.${GH_HOST}"
case "$origin" in
    https://github.com/*) repo=${origin#https://github.com/} ;;
    https://github.com:443/*) repo=${origin#https://github.com:443/} ;;
    "$gh_ssh":*) repo=${origin#"$gh_ssh":} ;;
    "ssh://$gh_ssh/"*) repo=${origin#"ssh://$gh_ssh/"} ;;
    "ssh://$gh_ssh:22/"*) repo=${origin#"ssh://$gh_ssh:22/"} ;;
    "ssh://$gh_ssh_alt:443/"*) repo=${origin#"ssh://$gh_ssh_alt:443/"} ;;
    *) die 'origin must use a GitHub.com HTTPS or SSH URL.' ;;
esac
repo=${repo%/}
repo=${repo%.git}
[[ $repo =~ ^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$ && ${repo#*/} != . && ${repo#*/} != .. ]] ||
    die 'origin must identify one GitHub.com owner and repository.'
root=$(git rev-parse --show-toplevel) || die 'Run from the repository checkout.'
cd "$root"

api() { gh api --hostname github.com "$@" 2>/dev/null; }
repo_flag=github.com/$repo
repo_path=repos/$repo
gh auth status --hostname github.com >/dev/null 2>&1 ||
    die 'Sign in to GitHub.com with gh auth login.'
access=$(api "$repo_path" --jq '[.permissions.admin, .default_branch] | @tsv') ||
    die 'Could not read repository access. Check the origin and GitHub CLI permissions.'
IFS=$'\t' read -r admin branch <<< "$access"
[[ $admin == true ]] || die 'The signed-in GitHub account needs repository admin access.'

changed=false
change() {
    local description=$1
    shift
    changed=true
    if "$apply"; then
        "$@" || die "Could not $description. Review GitHub permissions and rerun this step."
        printf 'Applied: %s\n' "$description"
    else
        printf 'Would %s\n' "$description"
    fi
}

append_name() {
    # Each name is one line. Keep the first occurrence.
    case $'\n'$1$'\n' in
        *$'\n'"$2"$'\n'*) printf '%s' "$1" ;;
        *) printf '%s\n%s' "$1" "$2" ;;
    esac
}

uppercase_name() {
    local value=$1 lower=abcdefghijklmnopqrstuvwxyz upper=ABCDEFGHIJKLMNOPQRSTUVWXYZ i
    for ((i = 0; i < 26; i++)); do
        value=${value//"${lower:i:1}"/"${upper:i:1}"}
    done
    printf '%s' "$value"
}

trim() {
    local value=$1
    value=${value#"${value%%[![:space:]]*}"}
    value=${value%"${value##*[![:space:]]}"}
    printf '%s' "$value"
}

unquote() {
    local value=$1
    case "$value" in
        \"*\") value=${value#\"}; value=${value%\"} ;;
        \'*\') value=${value#\'}; value=${value%\'} ;;
    esac
    printf '%s' "$value"
}

scan_expression() {
    local expression=$1 source=$2 context name prefix
    local context_pattern="(^|[^.[:alnum:]_])(secrets|vars)(\.([A-Za-z_][A-Za-z_0-9]*)|\[[[:space:]]*['\"]([A-Za-z_][A-Za-z_0-9]*)['\"][[:space:]]*\])"
    local context_start='(^|[^.[:alnum:]_])(secrets|vars)[[:space:]]*[.\[]'
    # Remove each supported reference and then check for dynamic lookups.
    while [[ $expression =~ $context_pattern ]]; do
        context=${BASH_REMATCH[2]}
        name=$(uppercase_name "${BASH_REMATCH[4]:-${BASH_REMATCH[5]}}")
        prefix=${BASH_REMATCH[0]}
        expression="${expression%%"$prefix"*} ${expression#*"$prefix"}"
        if [[ $context == vars ]]; then
            variables=$(append_name "$variables" "$name")
        elif [[ $name != GITHUB_TOKEN ]]; then
            secrets=$(append_name "$secrets" "$name")
        fi
    done
    [[ ! $expression =~ $context_start ]] ||
        die "Use literal secret and variable names in $source."
}

# This reads the kit's block-style workflows. Never expand workflow expressions.
read_workflows() {
    local file line content indent environment_indent=0 in_environment=false
    local uses value name body rest job_indent=0 child_indent=0 jobs=false job=false
    local block_indent=0 in_block=false in_expr=false expr_buf='' found=false
    # shellcheck disable=SC2016 # Literal GitHub Actions expression delimiter.
    local expr_open='${{' expr_close='}}'
    local sha_pin='^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-fA-F]{40}$'
    local image_pin='^docker://[^[:space:]@]+@sha256:[0-9a-fA-F]{64}$'
    local block_start=':[[:space:]]*[|>][0-9+-]*$'
    shopt -s nullglob
    for file in .github/workflows/*.yml .github/workflows/*.yaml; do
        [[ -f $file && ! -L $file ]] || die "Expected a regular workflow file at $file."
        found=true
        jobs=false job=false in_environment=false in_block=false in_expr=false expr_buf=''
        while IFS= read -r line || [[ -n $line ]]; do
            content=$(trim "$line")
            [[ -n $content ]] || continue
            indent=${line%%[! ]*}
            indent=${#indent}
            if "$in_block" && (( indent > block_indent )); then
                # GitHub also expands expressions inside run scripts.
                body=$content
            else
                in_block=false
                if [[ $content == '# owner-setup deploy-key: '* ]]; then
                    name=${content#'# owner-setup deploy-key: '}
                    [[ $name =~ ^[A-Za-z0-9][A-Za-z0-9_.-]*$ ]] ||
                        die "Use a literal deploy key title in $file."
                    keys=$(append_name "$keys" "$name")
                fi
                [[ $content != \#* ]] || continue
                body=${content%%[[:space:]]#*}
                body=$(trim "$body")
                if [[ $body =~ $block_start ]]; then
                    in_block=true
                    block_indent=$indent
                    [[ $body != '- '* ]] || block_indent=$((indent + 2))
                fi
                if (( indent == 0 )); then
                    jobs=false job=false job_indent=0 child_indent=0
                    if [[ $body == jobs: ]]; then jobs=true; fi
                elif "$jobs"; then
                    if (( job_indent == 0 )); then job_indent=$indent; fi
                    if (( indent == job_indent )); then
                        job=true child_indent=0
                    elif (( child_indent == 0 )); then
                        child_indent=$indent
                    fi
                fi
                if "$in_environment"; then
                    if (( indent <= environment_indent )); then
                        die "Add a literal environment name in $file."
                    elif [[ $body == name:* ]]; then
                        value=$(unquote "$(trim "${body#name:}")")
                        add_environment "$value" "workflow $file"
                        in_environment=false
                    fi
                fi
                if "$job" && (( indent == child_indent )) && [[ $body == environment:* ]]; then
                    value=$(unquote "$(trim "${body#environment:}")")
                    if [[ -z $value ]]; then
                        in_environment=true
                        environment_indent=$indent
                    else
                        add_environment "$value" "workflow $file"
                    fi
                fi
                case "$body" in
                    uses:*|'- uses:'*)
                        uses=$(unquote "$(trim "${body#*uses:}")")
                        case "$uses" in
                            ./*) ;;
                            *)
                                [[ $uses =~ $sha_pin || $uses =~ $image_pin ]] ||
                                    die "Pin each external action or reusable workflow in $file to a full commit SHA or container digest."
                                if [[ $uses != docker://* ]]; then
                                    pins=$(append_name "$pins" "$uses")
                                else
                                    images=$(append_name "$images" "$uses")
                                fi ;;
                        esac ;;
                esac
            fi
            rest=$body
            while [[ -n $rest ]]; do
                if "$in_expr"; then
                    if [[ $rest == *"$expr_close"* ]]; then
                        expr_buf+=" ${rest%%"$expr_close"*}"
                        rest=${rest#*"$expr_close"}
                        in_expr=false
                        scan_expression "$expr_buf" "workflow $file"
                        expr_buf=''
                    else
                        expr_buf+=" $rest"
                        rest=''
                    fi
                elif [[ $rest == *"$expr_open"* ]]; then
                    rest=${rest#*"$expr_open"}
                    in_expr=true
                    expr_buf=''
                else
                    rest=''
                fi
            done
        done < "$file"
        if "$in_environment"; then die "Add a literal environment name in $file."; fi
        if "$in_expr"; then die "Unclosed workflow expression in $file."; fi
    done
    "$found" || die 'No workflow files found in .github/workflows.'
}

add_environment() {
    local value=$1
    local literal='^[A-Za-z0-9_. -][A-Za-z0-9_./ -]*$'
    [[ $value =~ $literal && $value != . && $value != .. ]] ||
        die "Use a literal environment name in $2."
    environments=$(append_name "$environments" "$value")
}

url_segment() {
    local segment=$1 i character
    for ((i = 0; i < ${#segment}; i++)); do
        character=${segment:i:1}
        case "$character" in
            [A-Za-z0-9._~-]) printf '%s' "$character" ;;
            *) printf '%%%02X' "'$character" ;;
        esac
    done
}

set_secret() {
    # gh owns the hidden prompt. Never supply a body, capture stdout, or pipe input.
    gh secret set "$1" --repo "$repo_flag"
}

add_key() {
    local public_key
    printf 'Public key file for %s: ' "$1" >&2
    IFS= read -r public_key && [[ -f $public_key && $public_key == *.pub ]] || return 1
    gh repo deploy-key add --title "$1" --repo "$repo_flag" -- "$public_key" >/dev/null 2>&1
}

ensure_named() {
    local kind=$1 desired=$2 existing=$3 name
    shift 3
    while IFS= read -r name <&3; do
        [[ -n $name ]] || continue
        case $'\n'$existing$'\n' in *$'\n'"$name"$'\n'*) continue ;; esac
        if "$apply" && [[ $kind != environment && ! -t 0 ]]; then
            die "Run --apply in an interactive terminal to enter the $kind."
        fi
        change "create $kind $name" "$@" "$name"
    done 3<<< "$desired"
}

set_variable() { gh variable set "$1" --repo "$repo_flag"; }
create_environment() {
    api --method PUT "$repo_path/environments/$(url_segment "$1")" --input - >/dev/null <<< '{}'
}

ensure_prompted_prerequisites() {
    local keys=$1 secrets=$2 variables=$3 existing
    if [[ -n $keys ]]; then
        existing=$(api "$repo_path/keys" --paginate --jq '.[].title') || die 'Could not list deploy keys.'
        ensure_named 'read-only deploy key' "$keys" "$existing" add_key
    fi
    if [[ -n $secrets ]]; then
        existing=$(api "$repo_path/actions/secrets" --paginate --jq '.secrets[].name') || die 'Could not list secret names.'
        ensure_named secret "$secrets" "$existing" set_secret
    fi
    if [[ -n $variables ]]; then
        existing=$(api "$repo_path/actions/variables" --paginate --jq '.variables[].name') || die 'Could not list variable names.'
        ensure_named variable "$variables" "$existing" set_variable
    fi
}

before_merge() {
    local permissions enabled allowed sha_pinning=true existing pin
    local keys='' secrets='' variables='' environments='' pins='' images=''
    read_workflows
    while IFS= read -r pin; do
        [[ -z $pin ]] || printf 'Workflow pin: %s\n' "$pin"
    done <<< "$pins"$'\n'"$images"
    if [[ -n $pins ]]; then
        permissions=$(api "$repo_path/actions/permissions" --jq '[.enabled, .allowed_actions, .sha_pinning_required] | @tsv') ||
            die 'Could not read Actions permissions.'
        IFS=$'\t' read -r enabled allowed sha_pinning <<< "$permissions"
        case "$enabled:$allowed:$sha_pinning" in
            true:all:true|true:local_only:true|true:selected:true|true:all:false|true:local_only:false|true:selected:false) ;;
            false:*) die 'GitHub Actions is disabled. Review Actions permissions before rerunning.' ;;
            *) die 'GitHub did not report the Actions SHA pinning setting.' ;;
        esac
    fi
    # Prompted prerequisites come first in every mode, so a refusal or a
    # stop at a prompt leaves the other settings unwritten.
    ensure_prompted_prerequisites "$keys" "$secrets" "$variables"
    if [[ $sha_pinning == false ]]; then
        change 'require full commit SHAs for GitHub Actions' api --method PUT \
            "$repo_path/actions/permissions" -F enabled=true -f allowed_actions="$allowed" \
            -F sha_pinning_required=true --silent
    fi
    if [[ -n $environments ]]; then
        existing=$(api "$repo_path/environments" --paginate --jq '.environments[].name') ||
            die 'Could not list environments.'
        ensure_named environment "$environments" "$existing" create_environment
    fi
}

# True when every wanted check has a job in the observations so far.
# Reads wanted, observations and privacy_check from after_workflows.
observed_all() {
    local name job id source found
    for name in "${wanted[@]}"; do
        found=false
        while IFS=$'\t' read -r job id source; do
            [[ $job == "$name" && $id =~ ^[0-9]+$ ]] || continue
            [[ $name != "$privacy_check" || $source == .github/workflows/public-scan.yml ]] || continue
            found=true
            break
        done <<< "$observations"
        "$found" || return 1
    done
}

json_string() {
    local value=$1
    value=${value//\\/\\\\}
    printf '"%s"' "${value//\"/\\\"}"
}

after_workflows() {
    local runs run workflow jobs observations='' name job id app source checks='' separator='' required=''
    local ruleset existing rule desired_refs payload update_method=POST update_path
    local privacy_check='public-scan / result'
    # The release checklist names these contexts. CodeFlow's policy JSON
    # configures local Git gates and has no required GitHub context list.
    local wanted=(repository-validation secret-scan macos-host-lock "$privacy_check")
    # Push runs on the default branch, newest first, up to this many pages.
    local page=1 page_size=100 max_pages=3 seen=0 count
    git check-ref-format "refs/heads/$branch" >/dev/null 2>&1 ||
        die 'GitHub did not report a valid default branch.'
    while (( page <= max_pages )); do
        # The first line is the page's run count; any failure stops before a write.
        runs=$(api "$repo_path/actions/runs?branch=$(url_segment "$branch")&event=push&per_page=$page_size&page=$page" \
            --jq '(.workflow_runs | length), (.workflow_runs[] | select(.event == "push") |
                [.id, (.path | split("@") | first)] | @tsv)') ||
            die "Could not list workflow runs on $branch."
        count=${runs%%$'\n'*}
        [[ $count =~ ^[0-9]+$ ]] || die 'GitHub returned an invalid workflow run list.'
        if [[ $runs == *$'\n'* ]]; then runs=${runs#*$'\n'}; else runs=''; fi
        while IFS=$'\t' read -r run workflow; do
            [[ -n $run ]] || continue
            [[ $run =~ ^[0-9]+$ ]] || die 'GitHub returned an invalid run ID.'
            jobs=$(api "$repo_path/actions/runs/$run/jobs" --paginate \
                --jq '.jobs[] | [.name, (.check_run_url | split("/") | last)] | @tsv') ||
                die "Could not list jobs for workflow run $run."
            while IFS= read -r job; do
                [[ -z $job ]] || observations+=$'\n'$job$'\t'$workflow
            done <<< "$jobs"
            seen=$((seen + 1))
            if observed_all; then break 2; fi
        done <<< "$runs"
        (( count == page_size )) || break
        page=$((page + 1))
    done

    for name in "${wanted[@]}"; do
        while IFS=$'\t' read -r job id source; do
            [[ $job == "$name" && $id =~ ^[0-9]+$ ]] || continue
            if [[ $name == "$privacy_check" && $source != .github/workflows/public-scan.yml ]]; then continue; fi
            app=$(api "$repo_path/check-runs/$id" --jq '.app | select(.slug == "github-actions") | .id') ||
                die "Could not verify the GitHub Actions app for $name."
            [[ $app =~ ^[0-9]+$ ]] || continue
            printf 'Found on %s: %s\n' "$branch" "$name"
            checks+="$separator{\"context\":$(json_string "$name"),\"integration_id\":$app}"
            separator=,
            required=$(append_name "$required" "$name"$'\t'"$app")
            break
        done <<< "$observations"
        case $'\n'$required$'\n' in
            *$'\n'"$name"$'\t'*) ;;
            *) printf 'Not seen in the last %s push runs on %s: %s. Rerun after-workflows after this check appears.\n' \
                "$seen" "$branch" "$name" ;;
        esac
    done
    case $'\n'$required$'\n' in
        *$'\n'"$privacy_check"$'\t'*) ;;
        *)
            if "$apply"; then die "Protection requires $privacy_check before it can be applied."; fi
            printf 'Protection requires %s before it can be applied.\n' "$privacy_check"
            changed=true
            return ;;
    esac

    local ruleset_name='Owner setup for the default branch'
    desired_refs=$(json_string "~DEFAULT_BRANCH")
    update_path=$repo_path/rulesets
    ruleset=$(api "$update_path?includes_parents=false" --paginate \
        --jq '.[] | select(.name == "Owner setup for the default branch") | .id') ||
        die 'Could not list repository rulesets.'
    if [[ -n $ruleset ]]; then
        [[ $ruleset =~ ^[0-9]+$ ]] || die 'Expected one owner setup ruleset.'
        update_path=$update_path/$ruleset
        update_method=PUT
        # Only update the ruleset this command owns. Unexpected protection
        # settings and previously required checks are never removed.
        existing=$(api "$update_path" --jq '
            if .target == "branch" and .enforcement == "active"
                and (.bypass_actors // []) == []
                and .conditions == {ref_name: {include: ["~DEFAULT_BRANCH"], exclude: []}}
                and ([.rules[].type] | sort) == ["deletion", "non_fast_forward", "pull_request", "required_status_checks"]
                and ([.rules[] | select(.type == "pull_request") | .parameters |
                    .allowed_merge_methods |= sort] | first) == {
                    dismiss_stale_reviews_on_push: true, require_code_owner_review: true,
                    require_last_push_approval: false, required_approving_review_count: 1,
                    required_review_thread_resolution: false, allowed_merge_methods: ["merge", "rebase", "squash"]}
                and ([.rules[] | select(.type == "required_status_checks") | .parameters] | first |
                    .strict_required_status_checks_policy == true and (.do_not_enforce_on_create // false) == false)
            then "managed", (.rules[] | select(.type == "required_status_checks") |
                .parameters.required_status_checks[] | [.context, .integration_id] | @tsv)
            else "custom" end') || die 'Could not read the existing owner setup ruleset.'
        [[ ${existing%%$'\n'*} == managed ]] ||
            die 'The owner setup ruleset has custom settings. Review it before rerunning.'
        local count=0
        while IFS= read -r rule; do
            [[ $rule == managed ]] && continue
            case $'\n'$required$'\n' in
                *$'\n'"$rule"$'\n'*) count=$((count + 1)) ;;
                *) die 'A previously required check was not verified. The existing protections are still active.' ;;
            esac
        done <<< "$existing"
        local desired_count=0
        while IFS= read -r rule; do
            [[ -z $rule ]] || desired_count=$((desired_count + 1))
        done <<< "$required"
        if (( count == desired_count )); then return; fi
    fi

    payload=$(printf '%s' \
        "{\"name\":$(json_string "$ruleset_name"),\"target\":\"branch\",\"enforcement\":\"active\",\"bypass_actors\":[]," \
        "\"conditions\":{\"ref_name\":{\"include\":[$desired_refs],\"exclude\":[]}},\"rules\":[" \
        '{"type":"deletion"},{"type":"non_fast_forward"},{"type":"pull_request","parameters":{' \
        '"dismiss_stale_reviews_on_push":true,"require_code_owner_review":true,"require_last_push_approval":false,' \
        '"required_approving_review_count":1,"required_review_thread_resolution":false,' \
        '"allowed_merge_methods":["merge","squash","rebase"]}},' \
        "{\"type\":\"required_status_checks\",\"parameters\":{\"strict_required_status_checks_policy\":true,\"required_status_checks\":[$checks]}}]}")
    change "require the observed checks and code-owner review on $branch" \
        api --method "$update_method" "$update_path" --input - --silent <<< "$payload"
}

if "$apply"; then mode=Apply; else mode=Preview; fi
printf '%s %s for %s\n' "$mode" "$step" "$repo"
case "$step" in
    before-merge) before_merge ;;
    after-workflows) after_workflows ;;
esac
if ! "$changed"; then
    printf 'No changes needed.\n'
elif ! "$apply"; then
    printf 'Preview complete. Rerun %s with --apply to make these changes.\n' "$step"
fi
