#!/usr/bin/env sh
# Fails when the Helm chart no longer matches the manifests it was scaffolded from.
#
# `make manifests` regenerates the CRDs and the manager rules under config/, but the
# chart under charts/chart holds its own copies, refreshed only by re-running the
# kubebuilder helm plugin, plus one hand-written copy: the cluster-reads ClusterRole.
# Without this check a CRD or RBAC change would ship in the kustomize install and
# silently not in the chart. Blank lines are ignored: the plugin appends a few to
# every template.
set -eu

helm="${1:?usage: chart-drift.sh <helm binary> <chart dir>}"
chart="${2:?usage: chart-drift.sh <helm binary> <chart dir>}"
cd "$(dirname "$0")/.."
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
drift=0

normalize() {
	sed '/^---$/d;/^# Source/d;/^$/d' "$1"
}

# compare <label> <expected file> <actual file>
compare() {
	normalize "$2" > "$work/want"
	normalize "$3" > "$work/got"
	if ! diff -u "$work/want" "$work/got" > "$work/diff"; then
		echo "chart-drift: $1 differs from $chart" >&2
		cat "$work/diff" >&2
		drift=1
	fi
}

# rules_of <file>: the rules list of an RBAC manifest.
rules_of() {
	sed -n '/^rules:/,$p' "$1"
}

# rule_blocks_for <file> <resource>...: the "- apiGroups:" blocks of a rules list
# that name one of the resources, in file order.
rule_blocks_for() {
	file="$1"
	shift
	awk -v wanted="$*" '
		BEGIN { n = split(wanted, list, " "); for (i = 1; i <= n; i++) want["  - " list[i]] = 1 }
		/^- apiGroups:/ { if (keep) printf "%s", block; block = ""; keep = 0 }
		/^- / || /^  / { block = block $0 "\n"; if ($0 in want) keep = 1 }
		END { if (keep) printf "%s", block }
	' "$file"
}

for crd in config/crd/bases/*.yaml; do
	name="$(basename "$crd" .yaml)"
	# crd.keep=false drops the helm.sh/resource-policy annotation, the one line the
	# chart adds to a generated CRD.
	"$helm" template drift "$chart" --set crd.keep=false \
		--show-only "templates/crd/${name#*_}.${name%%_*}.yaml" > "$work/crd"
	compare "$crd" "$crd" "$work/crd"
done

# A CRD removed from config/ must leave the chart too.
for template in "$chart"/templates/crd/*.yaml; do
	name="$(basename "$template" .yaml)"
	if [ ! -f "config/crd/bases/${name#*.}_${name%%.*}.yaml" ]; then
		echo "chart-drift: $template has no CRD in config/crd/bases" >&2
		drift=1
	fi
done

rules_of config/rbac/role.yaml > "$work/config-rules"
"$helm" template drift "$chart" --show-only templates/rbac/manager-role.yaml > "$work/manager-role"
rules_of "$work/manager-role" > "$work/chart-rules"
compare "config/rbac/role.yaml rules" "$work/config-rules" "$work/chart-rules"

rule_blocks_for "$work/config-rules" storageclasses volumesnapshotclasses > "$work/config-reads"
"$helm" template drift "$chart" --set watchNamespace=drift \
	--show-only templates/rbac/cluster-reads.yaml > "$work/cluster-reads"
rules_of "$work/cluster-reads" | sed '/^---$/,$d;1d' > "$work/chart-reads"
compare "cluster-reads rules (storageclasses, volumesnapshotclasses in config/rbac/role.yaml)" \
	"$work/config-reads" "$work/chart-reads"

if [ "$drift" -ne 0 ]; then
	echo "chart-drift: re-run the helm plugin or fix cluster-reads.yaml (see charts/chart/README.md, Maintaining the chart)" >&2
	exit 1
fi
echo "chart-drift: chart matches config/"
