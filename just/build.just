# Building and running octo-git-verify.

# Install the octo-git-verify binary, stamped with VERSION.
build:
    go install -ldflags "-X main.version={{ VERSION }}" ./cmd/octo-git-verify

# Run octo-git-verify from source with the same version stamp as `just build`.
[doc("Run octo-git-verify from source: just run --help")]
run *args:
    @go run -ldflags "-X main.version={{ VERSION }}" ./cmd/octo-git-verify {{ args }}
