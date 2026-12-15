# IronFlock device management agent (device-agent). Run `just` to list recipes.

ROOT_DIR := justfile_directory()
FRP_VERSION := "0.72.1"
MOCKERY_VERSION := "v3.9.0"
GOVULNCHECK_VERSION := "v1.9.0"
CYCLONEDX_GOMOD_VERSION := "v1.12.0"
GOLANGCI_LINT_VERSION := "v2.15.0"

# Host OS/arch for the local frpc build (src/embedded/frpc_binary).
FRP_OS := if os() == "linux" { "linux" } else if os() == "macos" { "darwin" } else { "windows" }
FRP_ARCH := if arch() == "x86_64" { "amd64" } else if arch() == "aarch64" { "arm64" } else if arch() == "arm64" { "arm64" } else { "amd64" }

AGENT_IMAGE_NAME := "europe-docker.pkg.dev/record-1283/eu.gcr.io/device-agent"
AGENT_IMAGE_VERSION := "v" + `cat src/release/version.txt`

# Release names (see the release section below); the tag is `v<version>`,
# set by CI once the version is published and promoted.
VERSION := `tr -d '[:space:]' < src/release/version.txt`
RELEASE_NAME := "device-agent"
VERSION_FILE := "src/release/version.txt"
# Every file _write-version changes; the release commit holds exactly these.
VERSION_FILES := "src/release/version.txt availableVersions.json"

default:
    @just --list

# Unit tests as CI runs them: race detector, random order, no test cache
# (integration-tagged tests excluded; needs frpc — see src/TESTING.md).
test: build-frpc
    cd src && go test -race -shuffle=on -count=1 ./...

# Unit tests, fast (-short, no race detector) for quick iteration.
test-short: build-frpc
    cd src && go test -short ./...

# Run integration tests (need external resources: frps server, docker daemon, dbus).
test-integration: build-frpc
    cd src && go test -tags integration ./...

# Run unit tests with an HTML coverage report at src/coverage.html.
test-coverage: build-frpc
    #!/usr/bin/env bash
    set -euo pipefail
    cd src
    go test -short -coverprofile=coverage.out -covermode=atomic ./...
    go tool cover -html=coverage.out -o coverage.html
    echo "Coverage report generated at src/coverage.html"

# Integration tests self-skip when their resource (docker/dbus/frps) is absent,
# so this is safe to run anywhere; it just covers more where they exist.
# Coverage INCLUDING integration-tagged tests.
test-coverage-integration: build-frpc
    #!/usr/bin/env bash
    set -euo pipefail
    cd src
    go test -tags integration -coverprofile=coverage.out -covermode=atomic ./...
    go tool cover -html=coverage.out -o coverage.html
    echo "Coverage (incl. integration) report generated at src/coverage.html"

# Excludes generated D-Bus bindings (networkmanager), generated test doubles
# (testutil), and tooling (embedded, benchmark) from the denominator, and
# includes integration tests — you do not unit-test generated code or your mocks.
# Production-scoped coverage (the meaningful number).
test-coverage-prod: build-frpc
    #!/usr/bin/env bash
    set -euo pipefail
    cd src
    PKGS=$(go list ./... | grep -vE '/(testutil|networkmanager|embedded|benchmark)(/|$)')
    COVERPKG=$(echo "$PKGS" | paste -sd, -)
    go test -tags integration -covermode=atomic -coverpkg="$COVERPKG" -coverprofile=coverage.out $PKGS
    echo "----- production-scoped coverage (generated + test-infra excluded) -----"
    go tool cover -func=coverage.out | grep total

# Generate coverage badge
coverage-badge: test-coverage
    #!/usr/bin/env bash
    set -euo pipefail
    cd src
    COVERAGE=$(go tool cover -func=coverage.out | grep total | awk '{print $3}' | sed 's/%//')
    if [ $(echo "$COVERAGE >= 80" | bc) -eq 1 ]; then COLOR="brightgreen"
    elif [ $(echo "$COVERAGE >= 60" | bc) -eq 1 ]; then COLOR="green"
    elif [ $(echo "$COVERAGE >= 40" | bc) -eq 1 ]; then COLOR="yellow"
    else COLOR="red"; fi
    echo "Coverage: ${COVERAGE}%"
    curl -s "https://img.shields.io/badge/coverage-${COVERAGE}%25-${COLOR}" > ../assets/coverage-badge.svg
    echo "Badge saved to assets/coverage-badge.svg"

# go vet excludes the generated networkmanager bindings (benign codegen vet note).
# Static checks (read-only): gofmt, go mod tidy, go vet, a full compile,
# golangci-lint (standard linters + gosec, src/.golangci.yml) for Linux AND
# Windows (the service, self-update and Authenticode code is Windows-only),
# and the frp version pins / frp/ module.
lint: build-frpc
    #!/usr/bin/env bash
    set -euo pipefail
    cd src
    echo "==> gofmt"
    unformatted=$(gofmt -l .)
    if [ -n "$unformatted" ]; then echo "unformatted (run: gofmt -w src):"; echo "$unformatted"; exit 1; fi
    echo "==> go mod tidy (diff)"
    go mod tidy -diff
    echo "==> go vet"
    go vet -tags integration $(go list ./... | grep -v '/networkmanager')
    echo "==> go build"
    go build ./...
    echo "==> golangci-lint (linux, windows)"
    GOBIN="{{ROOT_DIR}}/.cache/bin" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@{{GOLANGCI_LINT_VERSION}}
    GOOS=linux "{{ROOT_DIR}}/.cache/bin/golangci-lint" run ./...
    GOOS=windows "{{ROOT_DIR}}/.cache/bin/golangci-lint" run ./...
    echo "==> frp versions and frp/ module"
    cd .. && scripts/check-frp-version.sh
    (cd frp && go mod tidy -diff)
    echo "==> lint OK"

# Runs EVERYTHING: lint, then unit tests under the race detector + randomized
# order, then the full integration suite with coverage. (Integration runs WITHOUT
# -race — docker/PTY + race is timing-flaky; tests self-skip absent resources.)
# The slowest, most thorough local check — what CI must pass to release.
test-all: lint
    #!/usr/bin/env bash
    set -euo pipefail
    cd src
    echo "==> unit tests (race + shuffle, no cache)"
    go test -race -shuffle=on -count=1 ./...
    echo "==> integration suite + coverage (no race; self-skips absent resources)"
    go test -tags integration -covermode=atomic -coverprofile=coverage.out -count=1 ./...
    echo "==> coverage:"
    go tool cover -func=coverage.out | tail -1
    echo "==> ALL checks passed"

# Regenerate testify mocks into src/testutil/mocks from .mockery.yaml.
test-generate-mocks:
    cd src && go run github.com/vektra/mockery/v3@{{MOCKERY_VERSION}}

# -----------------------------------------------------------------------------
# Security / CVE screening (report-only). Scans the production artifact: our Go
# code + all module dependencies, plus the embedded third-party frpc binary.
# The Docker images and the edge host OS are out of scope (the agent ships as a
# bare binary that runs on the device host). See docs/SECURITY-SCANNING.md.
# -----------------------------------------------------------------------------

# Reachability-aware. Exit 3 = reachable vulns found.
# Scan our Go code + all module dependencies for CVEs.
vuln-go:
    cd src && go run golang.org/x/vuln/cmd/govulncheck@{{GOVULNCHECK_VERSION}} ./...

# Flags CVEs in frp itself + its bundled deps; remediate by bumping FRP_VERSION.
# Scan the embedded third-party frpc binary (not tracked in go.mod) for CVEs.
vuln-frpc: build-frpc
    go run golang.org/x/vuln/cmd/govulncheck@{{GOVULNCHECK_VERSION}} -mode=binary src/embedded/frpc_binary

# Generate CycloneDX SBOMs (Go module graph + the frpc binary) into build/sbom/.
sbom: build-frpc
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p build/sbom
    VERSION=$(cat src/release/version.txt)
    (cd src && go run github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@{{CYCLONEDX_GOMOD_VERSION}} mod -licenses -json -output "../build/sbom/device-agent-${VERSION}.cdx.json" .)
    go run github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@{{CYCLONEDX_GOMOD_VERSION}} bin -json -output "build/sbom/frpc-{{FRP_VERSION}}.cdx.json" src/embedded/frpc_binary
    echo "SBOMs written to build/sbom/"

# Used by release.yml, which attests and publishes it; bin mode reads the actual
# build info, and an agent's SBOM includes the frpc it embeds (see the script).
# Generate a CycloneDX SBOM for ONE compiled binary (writes <binary>.cdx.json).
sbom-bin BINARY:
    scripts/sbom-bin.sh "{{BINARY}}"

# The check an agent makes before it runs a Windows binary (sign-update
# authenticode): the certificate that made the signature chains to the
# embedded root and stays valid for 30 more days; on Windows, WinVerifyTrust
# too. CODESIGN_ROOT: a dry run's throwaway root instead of the embedded one.
# Check the Authenticode signature of Windows binaries as an agent does.
codesign-check +FILES:
    #!/usr/bin/env bash
    set -euo pipefail
    files=()
    for f in {{FILES}}; do
        f="$(cd "$(dirname "$f")" && pwd)/$(basename "$f")"
        if command -v cygpath >/dev/null 2>&1; then f=$(cygpath -m "$f"); fi
        files+=("$f")
    done
    cd src && go run ./cmd/sign-update authenticode ${CODESIGN_ROOT:+-root "$CODESIGN_ROOT"} "${files[@]}"

# CI, on every pull request: a change to the check must never refuse what
# devices download.
# Check the published Windows agent and frpc as an agent does.
codesign-check-published:
    #!/usr/bin/env bash
    set -euo pipefail
    base=https://storage.googleapis.com/ironflock-downloads/device-agent
    version=$(curl -fsS --retry 3 "$base/version.txt" | tr -d '[:space:]')
    frp=$(grep -oE 'FRP_VERSION = "[^"]+"' src/embedded/frpc.go | cut -d'"' -f2)
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
    curl -fsS --retry 3 -o "$work/device-agent.exe" "$base/windows/amd64/$version/device-agent.exe"
    files=("$work/device-agent.exe")
    # A change of FRP_VERSION publishes its frpc only with the release, which
    # checks the newly signed frpc before it publishes it (release.yml).
    # Until then nothing is published under the new version: 404, nothing to check.
    status=$(curl -sS --retry 3 -o "$work/frpc.exe" -w '%{http_code}' "$base/frpc/windows/amd64/$frp/frpc.exe")
    case "$status" in
        200) files+=("$work/frpc.exe") ;;
        404) echo "frpc $frp is not published yet; its release checks it after signing" ;;
        *) echo "error: frpc $frp: HTTP $status" >&2; exit 1 ;;
    esac
    # Quoted, and as a POSIX path under Git Bash: on Windows the path has backslashes.
    just_bin={{quote(just_executable())}}
    if command -v cygpath >/dev/null 2>&1; then just_bin=$(cygpath -u "$just_bin"); fi
    "$just_bin" codesign-check "${files[@]}"

# What `publish` requires when it runs by hand (release.yml makes them per build).
# Generate the SBOM of every agent binary in build/.
sbom-bins:
    #!/usr/bin/env bash
    set -euo pipefail
    for path in build/device-agent-*; do
        [[ "$(basename "$path")" =~ ^device-agent-[a-z]+-[a-z0-9]+$ ]] || continue
        scripts/sbom-bin.sh "$path"
    done

# Uploaded to the GitHub Security tab by CI; SARIF exits 0 even with findings.
# Generate govulncheck SARIF reports into build/sarif/ for GitHub code scanning.
sarif: build-frpc
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p build/sarif
    (cd src && go run golang.org/x/vuln/cmd/govulncheck@{{GOVULNCHECK_VERSION}} -format sarif ./... > ../build/sarif/govulncheck-code.sarif)
    go run golang.org/x/vuln/cmd/govulncheck@{{GOVULNCHECK_VERSION}} -format sarif -mode=binary src/embedded/frpc_binary > build/sarif/govulncheck-frpc.sarif
    # Post-process so GitHub Code Scanning accepts the code SARIF:
    #  - dedup result.stacks (rejected as "contains duplicate item");
    #  - prefix file URIs with src/ — govulncheck runs inside src/, so its paths
    #    (e.g. go.mod) are src-relative and must resolve at the repo root.
    # The frpc binary SARIF has NO source locations (it scans a compiled binary),
    # so it cannot go to Code Scanning: the harness uploads only results with a
    # source location; frpc findings remain in the report and the SARIF artifact.
    for f in build/sarif/govulncheck-code.sarif build/sarif/govulncheck-frpc.sarif; do
        jq '.runs |= map(.results |= map(if .stacks then .stacks |= unique else . end))' "$f" > "$f.tmp" && mv "$f.tmp" "$f"
    done
    jq 'walk(if (type=="object" and (.uri? | type=="string") and (.uri|test("^(src/|/|[a-z]+://)")|not)) then .uri |= "src/" + . else . end)' build/sarif/govulncheck-code.sarif > build/sarif/govulncheck-code.sarif.tmp
    mv build/sarif/govulncheck-code.sarif.tmp build/sarif/govulncheck-code.sarif
    echo "SARIF written to build/sarif/"

# Scans are inlined (not `just vuln-go`) so a "vulns found" non-zero exit doesn't
# print a confusing "Recipe failed" line; the pinned version stays single-sourced.
# Full CVE screening (report-only — never fails). Runs all scans + SBOMs.
security: build-frpc
    #!/usr/bin/env bash
    set +e
    echo "==> govulncheck: Go code + dependencies"
    (cd src && go run golang.org/x/vuln/cmd/govulncheck@{{GOVULNCHECK_VERSION}} ./...)
    echo "==> govulncheck: embedded frpc binary"
    go run golang.org/x/vuln/cmd/govulncheck@{{GOVULNCHECK_VERSION}} -mode=binary src/embedded/frpc_binary
    echo "==> SBOM generation"
    just sbom
    echo "==> security screening complete (report-only)"
    exit 0

# Needs a prior `just build-all-docker`; validates the exact shipped artifacts.
# Optional: CVE-scan every cross-compiled binary in build/ (heavier).
vuln-binaries:
    #!/usr/bin/env bash
    set +e
    for bin in build/device-agent-*; do
        echo "==> $bin"
        go run golang.org/x/vuln/cmd/govulncheck@{{GOVULNCHECK_VERSION}} -mode=binary "$bin"
    done

# Build frpc for this host from the frp/ module into src/embedded/frpc_binary
# (the //go:embed source), as scripts/build.sh does per release target. Go's
# build cache keeps repeated runs quick.
build-frpc:
    scripts/build-frpc.sh {{FRP_OS}} {{FRP_ARCH}} src/embedded/frpc_binary

# Refresh all Go module dependencies. Re-pins the nexus fork
# (github.com/ironflock/nexus/v3, branch main) to its current tip and bumps
# everything else to the latest compatible versions. Go modules pin to a
# pseudo-version, so the nexus fork only moves when this recipe runs.
update-dependencies:
    cd src && go get github.com/ironflock/nexus/v3@main && go get -u ./... && go mod tidy

run:
    cd src && sudo go run -ldflags="-linkmode=external" . -config test-config.flock -prettyLogging -env=local

run_mac: build-frpc
    cd src && sudo DOCKER_HOST=unix://${HOME}/Library/Containers/com.docker.docker/Data/docker.raw.sock go run -ldflags="-linkmode=external" . -config test-config.flock -prettyLogging -env=local -nmw=false

# Builds all docker images for all targets in targets files
build-all-docker: clean
    docker build --platform linux/amd64 . -t agent-builder
    docker run --name agent_builder -v {{ROOT_DIR}}/build:/app/reagent/build agent-builder

# ------------------------------------------------------------------ release --
# Pull requests into main, from IronFlock/workflows (scripts/pr.sh at v1):
#   just merge [TITLE]      a no-release pull request from this feature branch
#   just release-patch      a release pull request (-minor, -major): the bump
#                           from main's version on top of this branch (or on a
#                           new branch release/v<x> from an up-to-date main)
# Both merge automatically once ci and security are green. The merge of a
# release pull request runs .github/workflows/release.yml: it stages the
# version (binaries, SBOM attestations, images), signs and promotes it
# (`promote-ci`; agents update), then sets the tag. The bridge release is the
# exception: staged and tagged, promoted by hand (`promote-bridge`).

# Writes the version (all channels of availableVersions.json follow it);
# called by pr.sh with the next version.
_write-version version:
    #!/usr/bin/env bash
    set -euo pipefail
    cd {{ROOT_DIR}}
    printf '%s' "{{version}}" > src/release/version.txt
    jq --arg v "{{version}}" 'map_values($v)' availableVersions.json > availableVersions.json.tmp
    mv availableVersions.json.tmp availableVersions.json

[positional-arguments]
_pr *args:
    #!/usr/bin/env bash
    set -euo pipefail
    script=$(mktemp)
    trap 'rm -f "$script"' EXIT
    gh api -H 'Accept: application/vnd.github.raw' \
        'repos/IronFlock/workflows/contents/scripts/pr.sh?ref=v1' > "$script"
    bash "$script" "$@"

[positional-arguments]
merge TITLE="":
    just _pr merge {{VERSION_FILE}} "$1"

release-patch:
    just _pr release patch {{RELEASE_NAME}} {{VERSION_FILE}} release.yml {{VERSION_FILES}}

release-minor:
    just _pr release minor {{RELEASE_NAME}} {{VERSION_FILE}} release.yml {{VERSION_FILES}}

release-major:
    just _pr release major {{RELEASE_NAME}} {{VERSION_FILE}} release.yml {{VERSION_FILES}}

# Do everything in one step
rollout: build-all-docker sbom-bins publish promote

clean:
    docker rm -f agent_builder
    rm -f build/*
    rm -f src/embedded/frpc_binary

# Promote a staged version to live: sign it (sign-release, which also seals
# build/manifest-v2.json), republish the `latest` alias and release-notes.json,
# then publish version.txt, availableVersions.json and the signed
# manifest-v2.json.
# Releases are promoted by CI (`promote-ci`, release.yml). This is the
# emergency promotion by hand (a rollback, a broken KMS), signed through
# OpenBao (needs the production cluster).
promote: sign-release publish-latest-alias publish-release-notes publish-version publish-latestVersions

# What release.yml's promote job runs after the tag's binaries are staged: sign
# through Cloud KMS (identity agent-signer, KMS_CREDENTIALS) and publish
# manifest-v2.json. manifest.json stays where the last `promote-bridge` put it.
promote-ci:
    SIGNER=kms MANIFESTS=manifest-v2.json {{just_executable()}} sign-release publish-latest-alias publish-release-notes publish-version publish-latestVersions

# By hand, through OpenBao: re-sign the version availableVersions.json names
# and move manifest.json (read by agents that trust only the OpenBao key, by
# ironflock-init up to 1.4.0 and by appliance mirrors without manifest-v2.json)
# and manifest-v2.json to it. First for the bridge release 1.3.5; again
# whenever those readers should catch up (1.3.8).
promote-bridge:
    SIGNER=openbao MANIFESTS="manifest.json manifest-v2.json" {{just_executable()}} sign-release publish-latest-alias publish-release-notes publish-version publish-latestVersions

# Docs and manual (Windows) installs need a link that never goes stale — there is no installer
# on Windows to resolve the channel versions for the user. Server-side copy, so the
# Authenticode signature, the .sha256 sidecar and the .sig update signature carry over
# byte-for-byte (the glob copies every object of the version, sidecars included). The .sig
# names the concrete version, not "latest": agents never download latest/ (they resolve a
# version), and a human checks a latest/ copy with `sign-update verify -version <version>`.
#
# Runs FIRST in `promote` after signing: it fails when nothing is staged for the production
# version, or when a staged binary has no .sig next to it, so a version the release CI never
# published (or published unsigned) is caught before the live manifest flips and agents
# start chasing it. Agents refuse an update without a valid signature, so an unsigned
# version would only strand the fleet where it is.
#
# Alias the production version's binaries to gs://ironflock-downloads/device-agent/<os>/<arch>/latest/
publish-latest-alias:
    scripts/publish-latest-alias.sh gs://ironflock-downloads/device-agent "$(jq -r '.production' availableVersions.json)"

# SIGNER=kms (Cloud KMS, CI) or openbao (default; kubectl access to the production
# OpenBao, OPENBAO_KUBE_CONTEXT), plus gsutil. No private key leaves either; see
# scripts/sign-release.sh and README "Update signatures". Every promote recipe runs
# this first, so a version cannot go live unsigned.
# Sign every agent binary availableVersions.json names, the pinned frpc and the channel maps in MANIFESTS.
sign-release:
    scripts/sign-release.sh

# Paste the output into AGENT_UPDATE_PUBLIC_KEYS (src/updatesig/updatesig.go).
# Print the public key of every version of the OpenBao transit key agent-update.
agent-update-pubkeys:
    scripts/openbao-admin.sh 'bao read -format=json transit/keys/agent-update' | (cd src && go run ./cmd/sign-update pubkey-from-openbao)

# Stages them unsigned; promotion signs them (sign-release) before they go live.
# Publish the binaries from the build folder
publish:
    scripts/publish.sh

# Release notes: release-notes/<version>.md, English Markdown for the people
# who run devices, with the sections `## Security`, `## New`, `## Fixed` and
# `## Changed`, in that order, each once, the empty ones left out (no heading
# of its own: the emails name the version). Optional: the cloud emails a new
# production version, with its notes, to the members of every project with a
# device (the System emails of the profile), and only a version that has
# notes; a version without them sends nothing, and the next email carries the
# notes since the last one. Commit the file before `just release-patch`.
# Checks every file, or the ones given.
[positional-arguments]
check-release-notes *FILES:
    #!/usr/bin/env bash
    set -euo pipefail
    shopt -s nullglob
    files=("$@")
    [ ${#files[@]} -gt 0 ] || files=(release-notes/*.md)
    # None yet (bash 3.2 calls an empty array unbound).
    [ ${#files[@]} -gt 0 ] || exit 0
    rc=0
    for f in "${files[@]}"; do
        if ! [[ "$(basename "$f")" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.md$ ]]; then
            echo "$f: the name must be <x.y.z>.md" >&2
            rc=1
            continue
        fi
        awk -v f="$f" '
            BEGIN { order["Security"] = 1; order["New"] = 2; order["Fixed"] = 3; order["Changed"] = 4 }
            function close_section() {
                if (section != "" && !content) { print f ": section \"" section "\" is empty: leave it out"; bad = 1 }
            }
            /^#( |$)/ { print f ":" NR ": no level-1 heading (the emails name the version)"; bad = 1; next }
            /^## / {
                close_section()
                h = $0; sub(/^##[ \t]+/, "", h); sub(/[ \t]+$/, "", h)
                if (!(h in order)) { print f ":" NR ": unknown section \"" h "\" (Security, New, Fixed, Changed)"; bad = 1 }
                else if (order[h] <= last) { print f ":" NR ": \"" h "\" twice or out of order (Security, New, Fixed, Changed)"; bad = 1 }
                else last = order[h]
                section = h; content = 0; next
            }
            /^[ \t]*$/ { next }
            { if (section == "") { print f ":" NR ": text before the first section"; bad = 1 } else content = 1 }
            END {
                close_section()
                if (last == 0 && !bad) { print f ": no section (Security, New, Fixed, Changed)"; bad = 1 }
                exit bad
            }' "$f" >&2 || rc=1
    done
    exit $rc

# release-notes.json as promotion publishes it: { version: markdown } of every
# version with release notes, {} without any.
release-notes-json OUT="build/release-notes.json": check-release-notes
    #!/usr/bin/env bash
    set -euo pipefail
    shopt -s nullglob
    mkdir -p "$(dirname "{{OUT}}")"
    for f in release-notes/*.md; do
        jq -n --arg v "$(basename "$f" .md)" --rawfile n "$f" '{($v): $n}'
    done | jq -s 'add // {}' > "{{OUT}}"
    echo "==> {{OUT}}: $(jq length "{{OUT}}") version(s) with release notes"

# Before the version files flip, so a version never goes live without its
# notes (the cloud reads them next to availableVersions.json). Always
# published, {} included: the bucket answers a missing object with 403.
publish-release-notes: release-notes-json
    gsutil -q -h "Cache-Control:public, max-age=0" cp build/release-notes.json gs://ironflock-downloads/device-agent/release-notes.json

publish-version: sign-release
    gsutil -q -h "Cache-Control:public, max-age=0" cp "src/release/version.txt" gs://ironflock-downloads/device-agent/version.txt

# Every channel map in MANIFESTS (signed; manifest-v2.json read first by agents from the
# bridge release on, manifest.json moved only by promote-bridge) must match
# availableVersions.json (unsigned, kept for the flasher and older tooling) before either
# goes live.
publish-latestVersions: sign-release
    #!/usr/bin/env bash
    set -euo pipefail
    cd {{ROOT_DIR}}
    manifests="${MANIFESTS:-manifest-v2.json}"
    for name in $manifests; do
        channels=$(cd src && go run ./cmd/sign-update open -context device-agent-manifest:v1 -subject "device-agent/$name" "../build/$name" | jq -cS .channels)
        if [[ "$channels" != "$(jq -cS . availableVersions.json)" ]]; then
            echo "build/$name names $channels, availableVersions.json something else; run just sign-release" >&2
            exit 1
        fi
    done
    gsutil -q -h "Cache-Control:public, max-age=0" cp availableVersions.json gs://ironflock-downloads/device-agent/availableVersions.json
    for name in $manifests; do
        gsutil -q -h "Cache-Control:public, max-age=0" cp "build/$name" "gs://ironflock-downloads/device-agent/$name"
    done
    # The bucket is public by object name only, so a missing object answers 403, not 404:
    # agents would read an absent switch as "unknown" and never migrate. Always publish one.
    if ! gsutil -q stat gs://ironflock-downloads/device-agent/migration.json; then
        echo '{"enabled": true}' > build/migration.json
        gsutil -q -h "Cache-Control:public, max-age=0" cp build/migration.json gs://ironflock-downloads/device-agent/migration.json
        echo "==> published device-agent/migration.json (enabled)"
    fi
    echo "==> live: $(jq -cS . availableVersions.json) ($manifests)"

# The Windows fleet's move to the ironflock-device-agent service (agent 1.4.0) is a
# separate switch from the Linux one: {"windows": true} in the same migration.json
# starts it (at each device's next agent start or Studio update click); absent or
# false holds every Windows device where it is, which is also the emergency stop.
# The other keys of the live object are kept. `migrate-layout start` on a device
# ignores the switch (canaries).
# Switch the Windows layout migration on or off fleet-wide: just windows-migration on|off
windows-migration STATE:
    #!/usr/bin/env bash
    set -euo pipefail
    cd {{ROOT_DIR}}
    case "{{STATE}}" in
        on) value=true ;;
        off) value=false ;;
        *) echo "usage: just windows-migration on|off" >&2; exit 2 ;;
    esac
    mkdir -p build
    if gsutil -q stat gs://ironflock-downloads/device-agent/migration.json; then
        gsutil -q cp gs://ironflock-downloads/device-agent/migration.json build/migration.json
    else
        echo '{"enabled": true}' > build/migration.json
    fi
    jq --argjson windows "$value" '. + {windows: $windows}' build/migration.json > build/migration.json.new
    mv build/migration.json.new build/migration.json
    gsutil -q -h "Cache-Control:public, max-age=0" cp build/migration.json gs://ironflock-downloads/device-agent/migration.json
    echo "==> live device-agent/migration.json: $(jq -c . build/migration.json)"

# One-off, with the release that moves devices to the new layout (1.3.0): copy that
# staged version into the frozen legacy tree gs://re-agent under the legacy names
# (reagent[.exe]), sign it there, point every legacy channel and latest/ at it, and
# never touch that tree again. Every agent before 1.3.0, however late it comes
# online, updates to it and then reads the new tree.
freeze-legacy VERSION:
    scripts/freeze-legacy.sh {{VERSION}}

# -----------------------------------------------------------------------------
# Official agent docker image (runtime image with prebuilt binary and default
# device config). See docker/Dockerfile.
#
# The image does NOT build the agent itself - it consumes the prebuilt
# binaries produced by `just build-all-docker` from the build/ directory.
# -----------------------------------------------------------------------------

# Build agent runtime image for linux/amd64 (reuses build/device-agent-linux-amd64)
build-docker-image-amd64:
    @test -f build/device-agent-linux-amd64 || { echo "ERROR: build/device-agent-linux-amd64 missing. Run 'just build-all-docker' first."; exit 1; }
    docker build --platform linux/amd64 \
        --build-arg TARGETARCH=amd64 \
        -f docker/Dockerfile \
        -t {{AGENT_IMAGE_NAME}}:{{AGENT_IMAGE_VERSION}}-amd64 \
        -t {{AGENT_IMAGE_NAME}}:latest-amd64 .

# Build agent runtime image for linux/arm64 (reuses build/device-agent-linux-arm64)
build-docker-image-arm64:
    @test -f build/device-agent-linux-arm64 || { echo "ERROR: build/device-agent-linux-arm64 missing. Run 'just build-all-docker' first."; exit 1; }
    docker build --platform linux/arm64 \
        --build-arg TARGETARCH=arm64 \
        -f docker/Dockerfile \
        -t {{AGENT_IMAGE_NAME}}:{{AGENT_IMAGE_VERSION}}-arm64 \
        -t {{AGENT_IMAGE_NAME}}:latest-arm64 .

# Build the official agent runtime image (linux/amd64)
build-docker-image: build-docker-image-amd64

# Iterate locally against the REDeployments stack: cross-compile the
# host-arch linux reagent binary with the host's Go toolchain (much faster
# than `build-all-docker`, which cleans then rebuilds all 8 targets inside
# Docker), package it into the agent runtime image, and tag as the bare
# `:latest` so REDeployments/docker-compose.yml's `agent` service (which
# normally pulls the multi-arch :latest from the registry) picks up the
# local build instead. Recreate the running container with:
#   (cd ../deployments && docker compose up -d --force-recreate agent)
# We invoke `docker build` directly (rather than `docker compose build`)
# because the Dockerfile pins the docker-ce apt repo via TARGETARCH and
# compose's hardcoded TARGETARCH=amd64 in the build args mismatches the
# host platform on M1.
build-local:
    scripts/build.sh src build linux/{{FRP_ARCH}}
    @just build-docker-image-{{FRP_ARCH}}
    docker tag {{AGENT_IMAGE_NAME}}:latest-{{FRP_ARCH}} {{AGENT_IMAGE_NAME}}:latest
    @echo "==> Tagged {{AGENT_IMAGE_NAME}}:latest from local linux/{{FRP_ARCH}} build."
    @echo "    Restart with: (cd ../deployments && docker compose up -d --force-recreate agent)"

# Push multi-arch agent runtime image manifest
push-docker-image: build-docker-image-amd64 build-docker-image-arm64
    docker push {{AGENT_IMAGE_NAME}}:{{AGENT_IMAGE_VERSION}}-amd64
    docker push {{AGENT_IMAGE_NAME}}:{{AGENT_IMAGE_VERSION}}-arm64
    docker push {{AGENT_IMAGE_NAME}}:latest-amd64
    docker push {{AGENT_IMAGE_NAME}}:latest-arm64
    docker buildx imagetools create -t {{AGENT_IMAGE_NAME}}:{{AGENT_IMAGE_VERSION}} \
        {{AGENT_IMAGE_NAME}}:{{AGENT_IMAGE_VERSION}}-amd64 \
        {{AGENT_IMAGE_NAME}}:{{AGENT_IMAGE_VERSION}}-arm64
    docker buildx imagetools create -t {{AGENT_IMAGE_NAME}}:latest \
        {{AGENT_IMAGE_NAME}}:latest-amd64 \
        {{AGENT_IMAGE_NAME}}:latest-arm64
