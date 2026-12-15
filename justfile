# octo development commands
#
# Quick start:
#   just build          # Build ~/go/bin/octo-git-verify
#   just test           # Run tests with coverage, then report it
#   just test-log       # Plain text of the newest run's log
#   just pre-commit     # tidy + boundary + lint + test

set shell := ["bash", "-euo", "pipefail", "-c"]
set positional-arguments
set dotenv-load

VERSION := env("VERSION", `git describe --tags --always --long --dirty="-dirty" 2>/dev/null || echo dev`)

import 'just/build.just'
import 'just/test.just'
import 'just/checks.just'

[private]
default:
    @just --list
