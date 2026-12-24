set shell := ["bash", "-eu", "-o", "pipefail", "-c"]

fmt:
    test -z "$(gofmt -l .)"

# The analysis tools run under one pinned toolchain, declared once, so the
# export data a build writes is exactly the version their readers accept
# (x/tools v0.54 and staticcheck v0.8.2 read version 5; older readers do
# not). Same pin CI uses — the two move together, and both move when the
# analyzers ship readers for the new format.
export GOTOOLCHAIN := "go1.27.5"

vet:
    go vet ./...
    go -C failsafeown vet ./...
    go -C teleos vet ./...
    go -C examples vet ./...
    staticcheck ./...

# Whitespace style, through golangci-lint's bundled wsl_v5. See .golangci.yml:
# it runs that one linter and nothing else, because the rest of velocity's
# analysis is run directly, each pinned, and adopting a second copy of it is
# duplication with two places to configure the same rule.
#
# golangci-lint must be on PATH; it is not a go tool, so `go -C` cannot reach
# it and each module is run from a subshell. `go -C ./...` in the root would
# not work either — it is a separate module.
#
#   go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
wsl:
    golangci-lint run ./...
    (cd failsafeown && golangci-lint run ./...)
    (cd analysis && golangci-lint run ./...)
    (cd benchmarks && golangci-lint run ./...)
    (cd teleos && golangci-lint run ./...)

# Apply the rules rather than report them. Mechanical, and reviewed as its own
# commit.
wsl-fix:
    golangci-lint run --fix ./...
    (cd failsafeown && golangci-lint run --fix ./...)
    (cd analysis && golangci-lint run --fix ./...)
    (cd benchmarks && golangci-lint run --fix ./...)
    (cd teleos && golangci-lint run --fix ./...)

# Run velocity's own analyzers (lostrelease) as a vet tool over every module.
lint:
    go -C analysis build -o "${TMPDIR:-/tmp}/velocityvet" ./cmd/velocityvet
    go vet -vettool="${TMPDIR:-/tmp}/velocityvet" ./...
    go -C benchmarks vet -vettool="${TMPDIR:-/tmp}/velocityvet" ./...
    go -C analysis test -count=1 ./...
    go -C failsafeown vet -vettool="${TMPDIR:-/tmp}/velocityvet" ./...
    go -C examples vet -vettool="${TMPDIR:-/tmp}/velocityvet" ./...

analysis:
    go -C analysis vet ./...
    go -C analysis test -count=1 ./...

test:
    go test ./...
    go -C failsafeown test ./...
    go -C teleos test ./...
    go -C examples test ./...
    go -C benchmarks test ./...

race:
    go test -race ./...
    go -C failsafeown test -race ./...
    go -C teleos test -race ./...
    go -C benchmarks test -race ./...

# Same combination CI runs — -race AND the tag together. They were separate
# recipes here and combined only in CI, which is how a race that needs the
# debug build passed every local check and went red on a release tag.
debug:
    go test -tags=velocitydebug -race ./...

# The same sequence CI runs; see .github/workflows/ci.yml.
check: fmt vet wsl lint test analysis race debug examples

examples:
    go test ./... -run Example

fuzz duration="30s":
    go test ./ownership -run '^$' -fuzz '^FuzzOwnershipModel$' -fuzztime {{duration}}
    go test ./ownership -run '^$' -fuzz '^FuzzSpanModel$' -fuzztime {{duration}}
    go test ./pool -run '^$' -fuzz '^FuzzPoolModel$' -fuzztime {{duration}}
    go test ./async -run '^$' -fuzz '^FuzzErrGroupModel$' -fuzztime {{duration}}
    go test ./async -run '^$' -fuzz '^FuzzSyncModel$' -fuzztime {{duration}}

bench:
    go test ./... -run '^$' -bench . -benchmem

bench-compare count="5":
    go -C benchmarks test ./... -run '^$' -bench . -benchmem -count={{count}}

# Step the whole module set to VERSION (vX.Y.Z) and push everything. The
# order is for_llm.md §6: the root tag goes out first, because GOPROXY=direct
# resolves the nested go.mod bumps against origin — then one bump commit
# carries the nested go.mods, and the three nested module tags land on it.
# SUMMARY, when given, becomes the tail of the annotated tag messages, the
# way v0.20.0's tag names what it shipped.
step VERSION SUMMARY="":
    #!/usr/bin/env bash
    set -euo pipefail
    ver="{{VERSION}}"
    msg="$ver${SUMMARY:+: $SUMMARY}"
    [[ "$ver" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "VERSION must be vX.Y.Z, got: $ver" >&2; exit 1; }
    [[ -z "$(git status --porcelain)" ]] || { echo "working tree not clean — commit first" >&2; exit 1; }
    git fetch -q origin
    [[ "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" ]] || { echo "HEAD is not origin/main — push commits first" >&2; exit 1; }
    for tag in "$ver" "analysis/$ver" "teleos/$ver" "failsafeown/$ver"; do
        [[ -z "$(git tag -l "$tag")" ]] || { echo "tag $tag already exists" >&2; exit 1; }
    done

    # 1. Root tag first, pushed immediately: the bumps below resolve against
    #    it through GOPROXY=direct.
    git tag -a "$ver" -m "$msg"
    git push origin "$ver"

    # 2. Bump every nested module that requires velocity onto the fresh tag.
    #    analysis does not require velocity (it only ships the analyzer), so
    #    it is tagged without being bumped.
    for mod in teleos failsafeown benchmarks examples; do
        (cd "$mod" && GOPROXY=direct go get github.com/apsis-io/velocity@"$ver" && go mod tidy)
    done

    # 3. Verify before anything else is published.
    go build ./...
    go test ./... -count=1
    go -C teleos test ./... -count=1
    go -C failsafeown test ./... -count=1
    go -C benchmarks vet ./...

    # 4. One bump commit, three nested tags, everything pushed.
    git add teleos/go.mod teleos/go.sum failsafeown/go.mod failsafeown/go.sum benchmarks/go.mod benchmarks/go.sum examples/go.mod examples/go.sum
    git commit -m "chore(teleos,failsafeown,benchmarks): bump velocity to $ver"
    for mod in analysis teleos failsafeown; do
        git tag -a "$mod/$ver" -m "$msg"
    done
    git push origin main "analysis/$ver" "teleos/$ver" "failsafeown/$ver"

# The drift guard is a local instrument: benchmark medians on shared CI
# runners swing past any meaningful band between consecutive runs, so the
# guard only runs where the published tables were measured.
bench-drift:
    go -C benchmarks test ./... -run TestPublishedNumbersHaveNotDrifted -v
