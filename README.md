# octo

Shared Go libraries for OctoCompose:

- `octogit/` - Git trust-chain library: SSH-signed commit verification against
  an in-repo `signing/` key hierarchy, maintainer-signed store edits, monotonic
  revocations, and top-down `delegations/` tree verification. Git-only (never
  imports `age` or `octoage`).
- `octoage/` - (planned) `age` recipient/identity resolution and per-hop
  re-encryption on `octogit`-verified trees.
- `progress/` - live multi-task terminal progress (`TTY`, `Plain`, `JSON`,
  `Quiet`) with refcounted foreign-output suspension and leveled log printing.
- `cmd/octo-git-verify/` - thin pre-receive / CI binary wrapping
  `octogit.Verify` and `octogit.LoadPinHash`.

## Layout

```text
octo/
  octogit/
    git.go              # go-git plumbing: the only file importing go-git
    store.go            # signing/ and delegations/ layout: parse, hash, write
    verify.go           # single-repo verification (genesis or delta walk) + signature check
    tree.go             # delegations/, top-down chain from pinned root to leaf
  progress/             # terminal progress (TTY, Plain, JSON, Quiet)
  cmd/octo-git-verify/  # thin pre-receive / CI binary
```

## Development

```bash
just build       # Install octo-git-verify
just test        # Run tests with race detector + coverage
just lint        # golangci-lint run ./...
just boundary    # Verify go-git isolation and no-age boundary in octogit/
just pre-commit  # tidy + boundary + lint + test
```

## License

Apache 2.0. See [LICENSE](LICENSE).

`progress/` is derived from [Docker Compose](https://github.com/docker/compose)
`cmd/display/` (Copyright Docker Compose CLI authors, Apache 2.0).
