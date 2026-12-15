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

# Check package boundaries: only octogit/git.go may import go-git, and octogit may not import age.
boundary:
    #!/usr/bin/env bash
    set -euo pipefail
    failed=0

    # Only octogit/git.go (and tests) may import go-git.
    hits=$(grep -rn '"github.com/go-git/' --include='*.go' . | grep -v '^\./octogit/git\.go:' | grep -v '_test\.go:' || true)
    if [ -n "$hits" ]; then
        echo "==> only octogit/git.go may import go-git:"
        echo "$hits" | sed 's/^/    /'
        failed=1
    fi

    # octogit is Git-only: never import age, octoage, or progress.
    age_hits=$(go list -deps ./octogit/... 2>/dev/null | grep -E 'filippo\.io/age|github\.com/octocompose/octo/(octoage|progress)' || true)
    if [ -n "$age_hits" ]; then
        echo "==> octogit must not import age, octoage, or progress:"
        echo "$age_hits" | sed 's/^/    /'
        failed=1
    fi

    # progress is standalone: never import octogit or go-git.
    prog_hits=$(go list -deps ./progress/... 2>/dev/null | grep -E 'github\.com/go-git/|github\.com/octocompose/octo/octogit' || true)
    if [ -n "$prog_hits" ]; then
        echo "==> progress must not import octogit or go-git:"
        echo "$prog_hits" | sed 's/^/    /'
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
