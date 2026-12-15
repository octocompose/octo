# Contributing to octo

- **License**: Apache 2.0, no copyright assignment. Contributions cannot include
  code licensed under the GPL, AGPL, or LGPL.
- **DCO**: Every commit that lands carries a `Signed-off-by` line
  (`git commit -s`), and only a human may sign it.
- **AI tooling**: Contributors must fully own their work. AI tools cannot be
  credited. See also [AGENTS.md](AGENTS.md).

## Philosophy

**KISS** and **Boring**: solve the problem at the size it has, prefer plain
loops and stdlib over clever pipelines, keep code direct and cheap to review.

- No non-ASCII characters in code and docs.

## Boundaries

- **Git only**: `octogit` never imports `age`, `octoage`, or `progress`.
- **Progress isolation**: `progress` never imports `octogit` or `go-git`.
- **Single go-git seam**: only `octogit/git.go` (and tests) may import
  `github.com/go-git/*`. `just boundary` enforces these rules.
- **Dependencies**: `github.com/go-git/go-git/v6`, `golang.org/x/crypto/ssh`,
  `golang.org/x/term`, and `github.com/mattn/go-runewidth` (plus `testify` in
  tests).

## Code Style

- Concise Go names; avoid `-Manager`, `-Handler`, `-Service`, `-Helper`.
- Every exported symbol gets a one-line doc comment ending with a period.
- Split define-and-test `if` across two lines (never `if err := op(); err != nil`).
- Use sentinel errors and check with `errors.Is`, never string contains.
- Use `github.com/stretchr/testify` (`require` / `assert`) and test against
  real temporary Git repos and real SSH keys (no mocks).
- Conventional commits: `<type>(<scope>): <description>` (`fix`, `feat`, `chore`).

## Build and Test Commands

```bash
just build        # Install octo-git-verify
just test         # Tests with race detector + coverage
just lint         # golangci-lint run ./...
just fix <path>   # golangci-lint run --fix <path>
just boundary     # Check go-git and no-age boundaries
just pre-commit   # tidy + boundary + lint + test
```
