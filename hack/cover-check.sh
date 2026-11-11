#!/usr/bin/env sh
# Fails when a hand-written package drops below the floor, reading the coverage
# profile `make test` already wrote rather than running the tests again.
#
# The floor guards against erosion; it is not a target to chase. Only internal/
# packages are measured: generated code (api/), the manager entrypoint (cmd/),
# the render tool and the test helpers carry no logic whose coverage means
# anything, and including them would make the number move for reasons nobody
# should act on.
set -eu

profile="${1:-cover.out}"
floor="${COVER_FLOOR:-80}"
# Packages with no tests of their own, by design.
skip_pattern="${COVER_SKIP:-internal/testutil}"

[ -f "$profile" ] || {
	echo "cover-check: $profile not found — run 'make test' first" >&2
	exit 1
}

awk -F'[: ]' -v floor="$floor" -v skip="$skip_pattern" '
	NR > 1 {
		path = $1
		sub(/^[^ ]*osrm-operator\//, "", path)
		n = split(path, part, "/")
		pkg = ""
		for (i = 1; i < n; i++) pkg = pkg (i > 1 ? "/" : "") part[i]
		stmts[pkg] += $(NF - 1)
		if ($NF > 0) covered[pkg] += $(NF - 1)
	}
	END {
		failed = 0
		for (pkg in stmts) {
			if (pkg !~ /^internal\//) continue
			if (pkg ~ skip) continue
			pct = 100 * covered[pkg] / stmts[pkg]
			status = (pct < floor) ? "BELOW FLOOR" : "ok"
			printf "%-30s %5.1f%%  %s\n", pkg, pct, status
			if (pct < floor) failed = 1
		}
		if (failed) {
			printf "\ncover-check: a package is below the %s%% floor.\n", floor
			print "Add tests, or move the logic to a package whose tests cover it."
			exit 1
		}
	}
' "$profile"
