#!/usr/bin/env bash
# Operate within the actual agent-owned graphical session, never sudo -u.
set -Eeuo pipefail
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"
agent_account=''
project=''
image=''
start_colima=false
check_only=false
engine_timeout=60
while (($#)); do
  case "$1" in
    --agent) agent_account=${2:?Missing agent}; shift 2 ;;
    --project) project=${2:?Missing project}; shift 2 ;;
    --container-image) image=${2:?Missing pinned image}; shift 2 ;;
    --start-colima) start_colima=true; shift ;;
    --apply) APPLY_CHANGES=true; shift ;;
    --check) check_only=true; shift ;;
    --engine-timeout) engine_timeout=${2:?Missing timeout}; shift 2 ;;
    --help|-h)
      printf '%s\n' 'Usage: check-project-workloads.sh --agent USER [--project DIR] [--container-image NAME@sha256:DIGEST] [--start-colima] [--engine-timeout SECONDS] [--check|--apply]'
      exit 0 ;;
    *) die "Unknown option: $1" ;;
  esac
done
host_os=$(uname -s)
[[ "$host_os" == Darwin || "$host_os" == Linux ]] || die 'Ubuntu/macOS project workloads only.'
validate_unix_name "$agent_account"
[[ ${EUID:-$(id -u)} -ne 0 && $(id -un) == "$agent_account" ]] || die 'Run directly as the declared agent account; never root or sudo -u into another GUI session.'
[[ "$check_only" != true || "$APPLY_CHANGES" != true ]] || die '--check and --apply are exclusive.'
[[ "$engine_timeout" =~ ^[0-9]{1,3}$ ]] || die 'Engine timeout must be from 0 to 300 seconds.'
engine_timeout=$((10#$engine_timeout))
((engine_timeout <= 300)) || die 'Engine timeout must be from 0 to 300 seconds.'
if [[ -n "$image" ]]; then
  [[ "$image" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$ ]] || die 'Select a reviewed container image pinned by sha256 digest.'
fi
if [[ -n "$project" ]]; then
  [[ -d "$project" && -x "$project/node_modules/.bin/playwright" ]] || die 'Project must already contain its locked Playwright dependency.'
  [[ -f "$project/package-lock.json" || -f "$project/pnpm-lock.yaml" || -f "$project/yarn.lock" || -f "$project/bun.lock" || -f "$project/bun.lockb" ]] || die 'A project dependency lock is required.'
  project=$(cd "$project" && pwd)
fi
if [[ "$host_os" == Darwin ]]; then
  # A new Mac agent shell may not yet have loaded Homebrew's environment.
  if ! command_exists colima || ! command_exists docker; then PATH="/opt/homebrew/bin:$PATH"; export PATH; fi
  command_exists colima || die 'Colima is missing; install the selected Homebrew packages through the packages scope first.'
  command_exists docker || die 'The docker command is missing; install the selected Homebrew packages through the packages scope first.'
  engine=(docker --context colima)
  if [[ "$start_colima" == true ]]; then
    [[ $(stat -f %Su /dev/console) == "$agent_account" ]] || die 'Start Colima only while this account is signed in at the screen.'
    # Without this option Colima makes its own Docker context the active one.
    started_at=$SECONDS
    run colima start --activate=false
    if [[ "$APPLY_CHANGES" == true ]]; then log "Colima started after $((SECONDS - started_at)) seconds."; fi
  fi
else
  [[ "$start_colima" != true ]] || die '--start-colima applies only to macOS.'
  command_exists podman || die 'Rootless Podman is missing; complete the approved machine scope first.'
  engine=(podman --remote=false)
fi
if [[ "$check_only" == true || "$APPLY_CHANGES" == true ]]; then
  if [[ "$host_os" == Linux ]]; then
    rootless=$("${engine[@]}" info --format '{{.Host.Security.Rootless}}') || die 'Cannot inspect Podman; verify the agent account and subordinate ID ranges.'
    [[ "$rootless" == true ]] || die 'Container smoke requires rootless Podman; never use sudo or the Docker group.'
  else
    # A question to docker can hang. Each one ends after 10 seconds, or earlier when less
    # of the wait is left. macOS has no timeout command.
    engine_answers() {
      local limit=$1 question
      "${engine[@]}" info >/dev/null 2>&1 &
      question=$!
      limit=$((SECONDS + limit))
      while kill -0 "$question" 2>/dev/null; do
        if ((SECONDS >= limit)); then
          kill -KILL "$question" 2>/dev/null || true
          wait "$question" 2>/dev/null || true
          return 1
        fi
        sleep 0.1
      done
      wait "$question"
    }
    asked_at=$SECONDS
    answer_limit=10
    deadline=$SECONDS
    if [[ "$start_colima" == true ]]; then
      deadline=$((SECONDS + engine_timeout))
      if ((engine_timeout < answer_limit)); then answer_limit=$((engine_timeout > 0 ? engine_timeout : 1)); fi
    fi
    waiting=false
    until engine_answers "$answer_limit"; do
      ((SECONDS < deadline)) || die 'Colima does not answer. Look at "colima status" in this account, or run this script again with --start-colima.'
      if [[ "$waiting" != true ]]; then log 'Waiting until docker answers.'; waiting=true; fi
      sleep 1
      remaining=$((deadline - SECONDS))
      if ((remaining < answer_limit)); then answer_limit=$((remaining > 0 ? remaining : 1)); fi
    done
    if [[ "$start_colima" == true ]]; then log "docker answered $((SECONDS - asked_at)) seconds after that."; fi
  fi
else
  log 'PREVIEW verify the account-owned container engine after apply; global Docker context is preserved.'
fi
if [[ -n "$project" ]]; then
  if [[ "$check_only" != true ]]; then
    run "$project/node_modules/.bin/playwright" install chromium
  fi
  browser_probe='let p; for (const name of ["@playwright/test","playwright","playwright-core"]) { try { p=require(name); break; } catch(e) { if(e.code!=="MODULE_NOT_FOUND") throw e; } } if(!p) throw Error("project Playwright missing"); (async()=>{const b=await p.chromium.launch({headless:true}); try {const page=await b.newPage(); await page.setContent("<title>workstation-browser-ok</title>"); if(await page.title()!=="workstation-browser-ok") throw Error("browser smoke failed"); console.log("workstation-browser-ok");} finally {await b.close();}})().catch(e=>{console.error(e.message);process.exitCode=1;});'
  if [[ "$check_only" == true ]]; then
    (cd "$project" && node -e "$browser_probe")
  else
    (cd "$project" && run node -e "$browser_probe")
  fi
fi
if [[ -n "$image" && "$check_only" != true ]]; then
  run "${engine[@]}" run --pull=missing --rm --network none --read-only --cap-drop ALL \
    --security-opt no-new-privileges --entrypoint /bin/sh "$image" -c 'printf "workstation-container-ok\n"'
fi
log 'Project browser preview, headed tests, signing and privacy decisions remain separate acceptance checks.'
