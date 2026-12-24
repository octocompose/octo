# Lint, tidy, boundary, and pre-commit gates.

# Run golangci-lint on the given package path.
lint path="./...":
    golangci-lint run {{ path }}

# Run golangci-lint with auto-fixes on the given package path.
fix path="./...":
    golangci-lint run --fix {{ path }}

# Tidy go.mod and go.sum.
tidy:
    go mod tidy

# Check package boundaries: only the git package may import go-git, git stays
# Git-only, progress stays standalone, and forge never touches git.
boundary:
    #!/usr/bin/env bash
    set -euo pipefail
    failed=0

    # Only ./git/ (and tests) may import go-git directly.
    hits=$(grep -rn '"github.com/go-git/' --include='*.go' . | grep -v '_test\.go:' | grep -v '^\./git/' || true)
    if [ -n "$hits" ]; then
        echo "==> only the git package may import go-git:"
        echo "$hits" | sed 's/^/    /'
        failed=1
    fi

    # git is Git-only: never import age, octoage, progress, or forge.
    age_hits=$(go list -deps ./git/... 2>/dev/null | grep -E 'filippo\.io/age|github\.com/octocompose/octo/(age|progress|forge)' || true)
    if [ -n "$age_hits" ]; then
        echo "==> git must not import age, octo/age, progress, or forge:"
        echo "$age_hits" | sed 's/^/    /'
        failed=1
    fi

    # progress is standalone: never import git or go-git.
    prog_hits=$(go list -deps ./progress/... 2>/dev/null | grep -E 'github\.com/go-git/go-git|github\.com/octocompose/octo/git' || true)
    if [ -n "$prog_hits" ]; then
        echo "==> progress must not import git or go-git:"
        echo "$prog_hits" | sed 's/^/    /'
        failed=1
    fi

    # forge is API-only: never import git or go-git.
    forge_hits=$(go list -deps ./forge/... 2>/dev/null | grep -E 'github\.com/go-git/go-git|github\.com/octocompose/octo/git' || true)
    if [ -n "$forge_hits" ]; then
        echo "==> forge must not import git or go-git:"
        echo "$forge_hits" | sed 's/^/    /'
        failed=1
    fi

    if [ "$failed" -ne 0 ]; then
        exit 1
    fi
    echo "boundaries hold"

# Run all pre-commit checks: tidy, boundary, lint, and tests.
pre-commit:
    just tidy
    just boundary
    just lint
    just test
