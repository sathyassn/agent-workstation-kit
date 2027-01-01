SHELL := /bin/sh
PYTHON ?= python3
BASH_BIN ?= bash
IDENTITY_SOURCE ?= $(if $(filter true,$(GITHUB_ACTIONS)),ci,local)

.PHONY: bash-check changelog-assemble changelog-check check ci-check generate git-discipline-check go-check go-recovery-check go-release-check go-test-core go-test-faultinject go-test-faultinject-core go-test-faultinject-crash go-test-faultinject-recovery go-test-units go-vet public-check public-draft-check release-rehearsal repo-check repo-ci-check repo-non-privacy-check skill-check shell-check stage-wskit-release unit-check unit-non-privacy-check unit-public-scan-check python-check

check: bash-check shell-check python-check unit-check skill-check repo-check git-discipline-check public-draft-check

ci-check: REQUIRE_SHELLCHECK=1
ci-check: check

# Non-privacy repository gate for required PR-head CI (`repository-validation`).
# The authoritative privacy verdict comes solely from `.github/workflows/public-scan.yml`.
repo-ci-check: REQUIRE_SHELLCHECK=1
repo-ci-check: bash-check shell-check python-check unit-non-privacy-check skill-check repo-non-privacy-check git-discipline-check

# Every generated file. After a merge conflict in one of them, take either side
# and run this again.
generate:
	go generate ./internal/cli
	@$(PYTHON) tests/catalog_tables.py --write

public-check:
	@$(PYTHON) tests/check_public_release.py --identity-source $(IDENTITY_SOURCE)

public-draft-check:
	@$(PYTHON) tests/check_public_release.py --allow-missing-license --identity-source $(IDENTITY_SOURCE)

# Compiles and vets every package and its tests without a tag and with each test
# tag, for macOS and Linux. A plain build leaves tagged files out, so without this
# a tagged test that no longer compiles shows only in the full gate. The first step
# fails for a tag that is not listed here. wskit_testhome may stand here, but never in a
# target that builds a release (tests/release checks those).
GO_TEST_TAGS := faultinject wskit_testhome
go-vet:
	@unknown="$$(git grep -hE '^//go:build ' -- '*.go' | tr -cs 'a-z0-9_' '\n' | sort -u | \
		grep -vxF $(foreach tag,go build darwin linux unix $(GO_TEST_TAGS),-e $(tag)) | grep .)"; \
	[ -z "$$unknown" ] || { echo "go-vet: add these build tags to GO_TEST_TAGS:" $$unknown >&2; exit 1; }
	@set -e; for system in darwin linux; do for tag in '' $(GO_TEST_TAGS); do \
		echo "GOOS=$$system go vet -tags '$$tag' ./..."; \
		GOOS=$$system go vet -tags "$$tag" ./...; \
	done; done

go-check: go-vet
	go test -timeout $(GO_RACE_TIMEOUT) ./...
	@$(MAKE) --no-print-directory go-test-faultinject go-release-check go-recovery-check

# The race tests run as two parts that together cover `go list ./...`
# exactly: go-test-units runs $(GO_UNITS_PACKAGES), and go-test-core runs
# every other package, taken as the set difference of the two lists, so a
# new package always lands in one part.
GO_UNITS_PACKAGES := ./internal/units/...
# Caps each package's test run. internal/cli took 40 minutes on a Mac without
# the race detector, and Go's own limit of 10 minutes is too short for it.
GO_RACE_TIMEOUT := 120m
go-test-core:
	@all="$$(go list ./...)" || exit 1; \
	units="$$(go list $(GO_UNITS_PACKAGES))" || exit 1; \
	core="$$(printf '%s\n' "$$all" | grep -vxF -e "$$units")" || \
		{ echo "go-test-core: no packages outside $(GO_UNITS_PACKAGES)" >&2; exit 1; }; \
	echo "go test -race: $$(printf '%s\n' "$$core" | wc -l | tr -d ' ') packages outside $(GO_UNITS_PACKAGES)"; \
	go test -race -timeout $(GO_RACE_TIMEOUT) $$core

go-test-units:
	go test -race -timeout $(GO_RACE_TIMEOUT) $(GO_UNITS_PACKAGES)

# The tagged engine tests run as two parts. go-test-faultinject-crash runs the
# three crash sweeps with -run, and go-test-faultinject-core runs everything
# else with -skip and the same pattern, so every top-level test runs in exactly
# one part.
GO_FAULTINJECT_CRASH_TESTS := ^(TestKillDuringRecoveryRecovers|TestClientFaultSweep|TestKillAtEveryApplyBoundaryRecovers)$$
go-test-faultinject: go-test-faultinject-core go-test-faultinject-crash go-test-faultinject-recovery

# The recovery checks as killed child processes with a stand-in identity, so
# they also run where a sandbox hides the boot session. It fails when the
# named test is missing.
RECOVERY_STANDIN_TEST := TestRecoveryCommandsAsAProgram
go-test-faultinject-recovery:
	@go test -tags faultinject -list '^$(RECOVERY_STANDIN_TEST)$$' ./internal/cli/ | grep -qx '$(RECOVERY_STANDIN_TEST)' || \
		{ echo "internal/cli has no $(RECOVERY_STANDIN_TEST)" >&2; exit 1; }
	go test -race -timeout $(GO_RACE_TIMEOUT) -tags faultinject -run '^$(RECOVERY_STANDIN_TEST)$$' -skip='^$$' ./internal/cli/

go-test-faultinject-core:
	go test -race -timeout $(GO_RACE_TIMEOUT) -tags faultinject -skip '$(GO_FAULTINJECT_CRASH_TESTS)' ./internal/engine/... ./internal/safetytimer/

go-test-faultinject-crash:
	go test -race -timeout $(GO_RACE_TIMEOUT) -tags faultinject -run '$(GO_FAULTINJECT_CRASH_TESTS)' ./internal/engine/...

# The release binary check. It fails when the test is missing, so deleting it
# cannot leave the gate passing on the helper tests alone. The explicit -run
# and -skip override any test filter in GOFLAGS; build flags such as -tags
# still reach the builds the test inspects.
RELEASE_TEST := TestReleaseBinariesHaveNoFaultInjection
go-release-check:
	@go test -list '^$(RELEASE_TEST)$$' ./tests/release/ | grep -qx '$(RELEASE_TEST)' || \
		{ echo "tests/release has no $(RELEASE_TEST)" >&2; exit 1; }
	WSKIT_TEST_RELEASE_BINARIES=1 go test -count=1 -run=. -skip='^$$' -timeout 15m -v ./tests/release/

# The recovery commands of the finished program, checked from outside in
# temporary homes. It fails when the test is missing or when this process may
# not read the boot session number: "not run" is never a pass. To check another
# commit with the same tests, set WSKIT_TEST_RECOVERY_REF to it.
RECOVERY_TEST := TestRecoveryCommandsOfTheFinishedProgram
go-recovery-check:
	@go test -list '^$(RECOVERY_TEST)$$' ./tests/recovery/ | grep -qx '$(RECOVERY_TEST)' || \
		{ echo "tests/recovery has no $(RECOVERY_TEST)" >&2; exit 1; }
	WSKIT_TEST_RECOVERY=1 go test -count=1 -run=. -skip='^$$' -timeout 30m ./tests/recovery/

# Run the release workflow's commands locally and install the result, all in a
# new folder: make release-rehearsal OUT=/absolute/path/to/a/new/folder
# Add OFFLINE=1 to use only the Go module cache.
release-rehearsal:
	@test -n "$(OUT)" || { echo "Set OUT to a new folder for the test release." >&2; exit 1; }
	@$(PYTHON) -B tests/rehearse_release.py --out "$(OUT)" $(if $(filter 1,$(OFFLINE)),--offline)

override WSKIT_STAGE_DIR := $(value WSKIT_STAGE_DIR)
export WSKIT_STAGE_DIR
stage-wskit-release:
	@test -n "$$WSKIT_STAGE_DIR" || { echo "Set WSKIT_STAGE_DIR to a release staging directory." >&2; exit 1; }
	mkdir -p -- "$$WSKIT_STAGE_DIR/bin" "$$WSKIT_STAGE_DIR/share/man/man1"
	CGO_ENABLED=0 go build -o "$$WSKIT_STAGE_DIR/bin/wskit" ./cmd/wskit
	GOOS="$$(go env GOHOSTOS)" GOARCH="$$(go env GOHOSTARCH)" CGO_ENABLED=0 go run ./internal/cli/manpage/cmd "$$WSKIT_STAGE_DIR/share/man/man1/wskit.1" "$$WSKIT_STAGE_DIR/bin/wskit"

python-check:
	@$(PYTHON) -m py_compile scripts/*.py tests/*.py

bash-check:
	@if ! command -v "$(BASH_BIN)" >/dev/null 2>&1; then \
		echo "Bash 4 or newer is required; command not found: $(BASH_BIN)" >&2; \
		exit 1; \
	fi
	@major=$$("$(BASH_BIN)" -c 'printf "%s\n" "$${BASH_VERSINFO[0]}"' 2>/dev/null); \
	case "$$major" in ''|*[!0-9]*) major=0 ;; esac; \
	if [ "$$major" -lt 4 ]; then \
		"$(BASH_BIN)" --version | sed -n '1p' >&2; \
		echo 'Bash 4 or newer is required for Linux shell validation.' >&2; \
		echo 'On macOS: brew install bash; make BASH_BIN="$$(brew --prefix bash)/bin/bash" ci-check' >&2; \
		exit 1; \
	fi

shell-check: bash-check
	@for file in scripts/*.sh scripts/agent-work-shell scripts/run-bounded scripts/lib/*.sh agentctl/* .codeflow/git-hooks/*; do \
		[ -f "$$file" ] || continue; \
		case "$$file" in *.md|*.yaml) continue ;; esac; \
		"$(BASH_BIN)" -n "$$file"; \
	done
	@if command -v shellcheck >/dev/null 2>&1; then \
		set --; \
		for file in scripts/*.sh scripts/agent-work-shell scripts/run-bounded scripts/lib/*.sh agentctl/* .codeflow/git-hooks/*; do \
			[ -f "$$file" ] || continue; \
			set -- "$$@" "$$file"; \
		done; \
		if [ "$$#" -gt 0 ]; then shellcheck "$$@"; fi; \
	elif [ "$(REQUIRE_SHELLCHECK)" = "1" ]; then \
		echo "shellcheck is required for ci-check" >&2; \
		exit 1; \
	else \
		echo "shellcheck unavailable; syntax validation only (use make ci-check for the strict gate)"; \
	fi

skill-check:
	@$(PYTHON) tests/check_skill.py

unit-non-privacy-check: bash-check
	@$(PYTHON) -B tests/run_unit_tests.py < /dev/null
	@"$(BASH_BIN)" tests/test_shell_behaviour.sh
	@"$(BASH_BIN)" tests/test_resource_policy.sh
	@"$(BASH_BIN)" tests/test_guardrails_phase1.sh
	@"$(BASH_BIN)" tests/test_kit_file_rule.sh
	@$(SHELL) tests/test_bootstrap.sh

unit-public-scan-check:
	@$(PYTHON) -B -m unittest discover -s tests -t tests -p 'test_public_*.py'

unit-check: unit-non-privacy-check unit-public-scan-check

repo-non-privacy-check: changelog-check
	@$(PYTHON) tests/check_repository.py --skip-privacy-checks
	@$(PYTHON) tests/catalog_tables.py

repo-check: changelog-check
	@$(PYTHON) tests/check_repository.py
	@$(PYTHON) tests/catalog_tables.py

changelog-check:
	@$(PYTHON) scripts/assemble_changelog.py --check

# Release step: make changelog-assemble VERSION=X.Y.Z DATE=YYYY-MM-DD
# previews; add APPLY=1 to write CHANGELOG.md and delete the fragments.
changelog-assemble:
	@$(PYTHON) scripts/assemble_changelog.py --version "$(VERSION)" --date "$(DATE)" $(if $(filter 1,$(APPLY)),--apply)

git-discipline-check:
	@$(PYTHON) scripts/check_git_discipline.py policy
