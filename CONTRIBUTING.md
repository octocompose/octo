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

## Code design

Eight rules. A1 is why the rest exist; most of them push in one direction: fewer
hops and plainer types.

### A1. Code is written once and read many times

Keep it simple. Every helper is a jump, and every jump is a frame the reader has
to hold on the way to the thing they came for. Extract only what the reader
never has to open: if understanding the caller means going into the helper,
inline it. A function with one caller almost never passes that test, unless the
caller would stop being readable without it. The same judgement applies to large
functions: stop extracting when the code becomes harder to follow. Where it
comes down to judgement, the maintainers decide.

### A2. Constraints outside, freedom inside

Preconditions belong at the boundary, and the body is then free to be direct.
Hops are the cost, not lines: a long function is fine, but a function defending
itself against its own callers is not. Checking again in the body re-decides
what the boundary already decided, and two places defining what is valid will
drift. It nests: an outer boundary constrains an inner one, and each body is
free inside what it was handed.

### A3. One struct, one domain

A type holding two unrelated concerns is a design error rather than an untidy
one; "too many fields" is how it shows up. Each field should have a clear domain
and ownership.

### A4. Sharing data is expensive

One owner per piece of data, and when it has to cross, the least of it that will
do. Every field that crosses is a field whose ownership and failure mode
somebody has to settle, and keep settled. A mutex, or a doc comment naming an
owner the code contradicts, is not an ownership boundary. Hand over a value that
says what changed - across goroutines, where this is sharpest, and between two
structs that both hold a copy.

### A5. A function does one job, including construction

Build clients at the caller or wiring boundary, where ownership and closing are
clear. Do not make a function return a client when its job is something else,
and avoid fields or lazy getters whose only purpose is deferred construction.

### A6. Abstractions are the author's call

An interface, a plugin seam, a layer - each is a bet on what will vary, and what
settles it is where the project is going, which is not in the tree. Adding one
is a decision for the maintainers. Taking one away is welcome where it is
genuinely unearned, but "I cannot see what this is for" is not the same finding
as "this is for nothing", and the difference is one question.

### A7. A parameter carries no more than the body uses

Take the values the function reads, not the object they came from. A helper that
only writes to two streams takes `stdout, stderr io.Writer` rather than a wider
config or CLI object - one parameter more, not fewer. Where the list is long,
name it: a dedicated args struct holds only the fields the callee reads.

Forwarding the wide one is an invitation: the next change reaches for a flag off
the object the function was already handed, and a helper now depends on the
caller's whole world.

### A8. Prefer free functions over methods

Write a function that takes values and returns values before reaching for a type
with methods. A struct assembled through setters and `Start`/`Stop` is several
calls into one object, each a moment where it is half set up, and it leaves open
who closes the channel and whether it may start twice:

```go
// Avoid
func (c *HealthChecker) SetDeployment(d Deployment)
func (c *HealthChecker) SetOutput(ch chan<- healthResult)
func (c *HealthChecker) Start() error
func (c *HealthChecker) Stop()

// Prefer
func checkHealth(ctx context.Context, logger *slog.Logger, client *http.Client, d Deployment) error
```

You call it and you cancel its context; starting again is another call. With no
mutable state shared, a goroutine can run it without coordinating with anyone.

Structs carry data: arguments, results, and state. State that outlives a call
travels as a plain state struct, owned by one caller and passed to the functions
that work on it. Methods earn their place when an interface asks for them,
as `progress.Processor` does. `Fetch` in `git/repo.go` is the model for the rest.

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
