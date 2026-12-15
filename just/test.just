# Tests with JSON logs under work/logs and coverage via covdata.

v_test_procs := env("TEST_PROCS", "2")
v_test_timeout := env("TEST_TIMEOUT", "10m")

# Run tests, then report coverage.
[doc("Run tests, then report coverage")]
test folder="./..." *args:
    mkdir -p work/logs
    version="{{ VERSION }}"; \
      export DATE=`date +%Y%m%d-%H%M%S`; \
      export OCTOGIT_TEST_COVERDIR="${PWD}/work/covdata/${DATE}"; \
      mkdir -p "${OCTOGIT_TEST_COVERDIR}"; \
      status=0; \
      gotestsum --hide-summary=skipped --format testname --jsonfile=work/logs/${DATE}.json --packages={{ folder }} \
        --post-run-command "bash -c 'echo; echo Slowest tests; gotestsum tool slowest --num 10 --jsonfile work/logs/${DATE}.json'" \
        -- -ldflags="-X main.version=${version}" \
        -race -parallel {{ v_test_procs }} -timeout {{ v_test_timeout }} -cover -covermode atomic -coverpkg ./... -v "${@:2}" \
        -args -test.gocoverdir="${OCTOGIT_TEST_COVERDIR}" || status=$?; \
      go tool covdata textfmt -i="${OCTOGIT_TEST_COVERDIR}" -o work/logs/${DATE}-cover.out; \
      just cover work/logs/${DATE}-cover.out; \
      exit ${status}

# Run tests with the race detector (alias for `just test`, which already sets -race).
test-race folder="./..." *args="":
    @just test {{ folder }} {{ args }}

# Per-package and total statement coverage of a run.
[doc("Per-package and total statement coverage of a run")]
cover profile="":
    #!/usr/bin/env bash
    set -euo pipefail

    profile="{{ profile }}"
    if [[ -z "${profile}" ]]; then
      for candidate in work/logs/*-cover.out; do
        [[ -f "${candidate}" ]] || continue
        [[ -z "${profile}" || "${candidate}" -nt "${profile}" ]] && profile="${candidate}"
      done
    fi

    if [[ -d "${profile}" ]]; then
      dir="${profile}"
      profile="${dir%/}.out"
      go tool covdata textfmt -i="${dir}" -o "${profile}"
    fi

    if [[ -z "${profile}" || ! -f "${profile}" ]]; then
      echo "no coverage profile: run just test first" >&2
      exit 1
    fi

    echo "Profile: ${profile}"
    echo

    export TESTED
    TESTED=$(go list -f '{{ "{{" }} if or .TestGoFiles .XTestGoFiles {{ "}}" }}{{ "{{" }} .ImportPath {{ "}}" }}{{ "{{" }} end {{ "}}" }}' ./... | grep -v '^$')

    rows=$(awk '
      NR == 1 { next }
      {
        split($1, at, ":")
        pkg = at[1]
        sub(/\/[^\/]*$/, "", pkg)
        stmts[pkg] += $2
        if ($3 > 0) covered[pkg] += $2
      }
      END {
        for (pkg in stmts) printf "%s %d %d\n", pkg, stmts[pkg], covered[pkg]
      }
    ' "${profile}" | sort)

    printf '%-52s %7s %9s %9s\n' PACKAGE STMTS COVERED PERCENT

    echo "${rows}" | awk '
      BEGIN {
        split(ENVIRON["TESTED"], t, "\n")
        for (i in t) istested[t[i]] = 1
      }
      {
        printf "%-52s %7d %9d %8.1f%%\n", $1, $2, $3, $2 ? 100 * $3 / $2 : 0
        total += $2; totalCovered += $3
        if (istested[$1]) { tstmt += $2; tcov += $3 }
      }
      END {
        printf "\n%-52s %7d %9d %8.1f%%\n", "TESTED", tstmt, tcov, tstmt ? 100 * tcov / tstmt : 0
        printf "%-52s %7d %9d %8.1f%%\n", "TOTAL", total, totalCovered, total ? 100 * totalCovered / total : 0
      }
    '
