# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

# The docs site's API reference is generated from the Go types, like the CRDs, so it
# cannot drift from them. CI fails when the committed page differs (go-gates.yml).
.PHONY: api-docs
api-docs: crd-ref-docs ## Generate the API reference page of the docs site (docs/reference/api.md) from api/.
	"$(CRD_REF_DOCS)" --source-path=./api --config=hack/api-docs/config.yaml --renderer=markdown \
		--templates-dir=hack/api-docs/templates --output-path=docs/reference/api.md --log-level=ERROR

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: cover-check
cover-check: ## Fail if a hand-written internal package drops below the coverage floor (override with COVER_FLOOR).
	./hack/cover-check.sh cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= osrm-operator-test-e2e

# E2E_KUBECONFIG pins every e2e command to the test cluster in a file of its own, instead
# of going through the caller's kubectl context. Two reasons: the already-exists branch
# below leaves that context alone, so a re-run would otherwise deploy the operator — and
# install a CSI driver — into whichever cluster the caller last used; and creating the
# cluster would hijack the caller's current context for the rest of their session. The
# suite's own kubectl calls inherit KUBECONFIG from the `test-e2e` recipe, so they follow
# the same pin.
# The `.kubeconfig` suffix is deliberate: it is what .gitignore's credential rule matches,
# so the file cannot be committed even if the blanket bin/ ignore is ever narrowed.
E2E_KUBECONFIG ?= $(LOCALBIN)/$(KIND_CLUSTER).kubeconfig

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@mkdir -p "$(dir $(E2E_KUBECONFIG))"
	# Match the listed cluster names exactly: a substring match would treat a
	# `foo-$(KIND_CLUSTER)` cluster as ours, skip creation, and then fail on the
	# exact-name kubeconfig lookup below.
	@if $(KIND) get clusters 2>/dev/null | grep -qxF "$(KIND_CLUSTER)"; then \
		echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation."; \
	else \
		echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
		umask 077 && $(KIND) create cluster --name $(KIND_CLUSTER) --kubeconfig "$(E2E_KUBECONFIG)"; \
	fi
	# The kubeconfig carries cluster credentials, so keep it owner-only — the redirect
	# would otherwise create it with the caller's umask, commonly world-readable.
	@umask 077 && $(KIND) get kubeconfig --name $(KIND_CLUSTER) > "$(E2E_KUBECONFIG)"
	@chmod 600 "$(E2E_KUBECONFIG)"
	# The dataset controller watches VolumeSnapshot and every build ends in one, so the
	# snapshot stack is a prerequisite for exercising an OSRMDataset at all — not an
	# optional extra. Installed here, before the suite deploys the manager.
	KUBECONFIG="$(E2E_KUBECONFIG)" $(MAKE) kind-install-snapshot

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KUBECONFIG="$(E2E_KUBECONFIG)" KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) \
		go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)
	@rm -f "$(E2E_KUBECONFIG)"

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

.PHONY: render-manifests
render-manifests: ## Render the controller-generated resources (Job/PVC/Snapshot) to dist/generated for static scanning.
	go run ./hack/render dist/generated

.PHONY: govulncheck
govulncheck: govulncheck-bin ## Scan for vulnerabilities Go code actually reaches, stdlib included.
	"$(GOVULNCHECK)" ./...

.PHONY: kube-linter
kube-linter: kube-linter-bin kustomize manifests generate render-manifests helm-lint chart-drift render-chart ## Static-scan the install bundle, the rendered Helm chart + generated resources with kube-linter.
	mkdir -p dist
	"$(KUSTOMIZE)" build config/default > dist/install.yaml
	"$(KUBE_LINTER)" lint --config .kube-linter.yaml dist/install.yaml dist/chart-rendered dist/generated

.PHONY: helm-lint
helm-lint: helm-bin ## Lint the Helm chart in both RBAC modes (cluster-wide and watchNamespace).
	"$(HELM)" lint --strict $(HELM_CHART_DIR)
	"$(HELM)" lint --strict $(HELM_CHART_DIR) --set watchNamespace=$(HELM_LINT_WATCH_NAMESPACE)

.PHONY: chart-drift
chart-drift: helm-bin manifests ## Fail if the Helm chart's CRDs or manager rules differ from config/.
	./hack/chart-drift.sh "$(HELM)" $(HELM_CHART_DIR)

.PHONY: render-chart
render-chart: helm-bin ## Render the Helm chart (cluster-wide, watchNamespace, every optional object) to dist/chart-rendered for static scanning.
	rm -rf dist/chart-rendered && mkdir -p dist/chart-rendered
	"$(HELM)" template $(HELM_RELEASE) $(HELM_CHART_DIR) --namespace $(HELM_NAMESPACE) \
		> dist/chart-rendered/cluster-wide.yaml
	"$(HELM)" template $(HELM_RELEASE) $(HELM_CHART_DIR) --namespace $(HELM_NAMESPACE) \
		--set watchNamespace=$(HELM_LINT_WATCH_NAMESPACE) > dist/chart-rendered/watch-namespace.yaml
	"$(HELM)" template $(HELM_RELEASE) $(HELM_CHART_DIR) --namespace $(HELM_NAMESPACE) \
		--set rbac.helpers.enabled=true --set networkPolicy.enabled=true --set prometheus.enabled=true \
		--set snapshotClass.create=true --set snapshotClass.cloud=gcp \
		> dist/chart-rendered/all-options.yaml
	"$(HELM)" template $(HELM_RELEASE) $(HELM_CHART_DIR) --namespace $(HELM_NAMESPACE) \
		--set snapshotClass.create=true --set snapshotClass.driver=hostpath.csi.k8s.io \
		--set snapshotClass.parameters.encrypted=true --set snapshotClass.parameters.iops=3000 \
		> dist/chart-rendered/snapshot-class-driver.yaml

.PHONY: trivy-scan
trivy-scan: ## Scan Go dependencies (and for leaked secrets) with Trivy; fails on fixable vulns. Expects trivy on PATH (CI uses trivy-action; see go-gates.yml).
	"$(TRIVY)" fs --scanners vuln,secret --exit-code 1 --ignore-unfixed .

.PHONY: security
security: kube-linter trivy-scan ## Run all static security scans.

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager ./cmd

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name osrm-operator-builder
	$(CONTAINER_TOOL) buildx use osrm-operator-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} .
	- $(CONTAINER_TOOL) buildx rm osrm-operator-builder

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Local Development (Kind)

# DEV_IMG is the image tag used for local Kind development. It intentionally
# avoids the ":latest" tag so imagePullPolicy defaults to IfNotPresent and the
# image loaded into the Kind node is used instead of being pulled from a registry.
DEV_IMG ?= osrm-operator:dev

# DEV_KIND_CLUSTER is your own persistent Kind cluster for manual testing. It is
# deliberately separate from KIND_CLUSTER (used by the ephemeral test-e2e cluster,
# which gets deleted on cleanup) so the two never collide. Override to match your
# cluster, e.g. `make kind-deploy DEV_KIND_CLUSTER=desktop`.
DEV_KIND_CLUSTER ?= kind

.PHONY: kind-load
kind-load: ## Build the manager image and load it into the Kind cluster (override with DEV_KIND_CLUSTER=<name>).
	$(MAKE) docker-build IMG=$(DEV_IMG)
	$(KIND) load docker-image $(DEV_IMG) --name $(DEV_KIND_CLUSTER)

.PHONY: kind-deploy
kind-deploy: kind-load ## Build+load the image, install CRDs, and deploy the operator into your Kind cluster.
	$(MAKE) install
	$(MAKE) deploy IMG=$(DEV_IMG)
	# The image tag is fixed (:dev), so `kubectl apply` sees an unchanged Deployment and
	# never rolls out. Force a restart so the freshly loaded image is actually picked up.
	"$(KUBECTL)" -n osrm-operator-system rollout restart deployment/osrm-operator-controller-manager
	"$(KUBECTL)" -n osrm-operator-system rollout status deployment/osrm-operator-controller-manager

.PHONY: kind-redeploy
kind-redeploy: kind-load ## Rebuild+reload the image and restart the running controller (fast iteration loop).
	"$(KUBECTL)" -n osrm-operator-system rollout restart deployment/osrm-operator-controller-manager

.PHONY: kind-undeploy
kind-undeploy: ## Remove the operator and CRDs from your Kind cluster.
	$(MAKE) undeploy ignore-not-found=true
	$(MAKE) uninstall ignore-not-found=true

# external-snapshotter version — keep in sync with the client/v8 dependency in go.mod.
SNAPSHOTTER_VERSION ?= v8.6.0
# csi-driver-host-path provides a snapshot-capable CSI driver + a `csi-hostpath-sc`
# StorageClass, for local snapshot testing (the default rancher.io/local-path cannot snapshot).
CSI_HOSTPATH_VERSION ?= v1.15.0

.PHONY: kind-install-snapshot
kind-install-snapshot: ## Install the snapshot stack (external-snapshotter + csi-driver-host-path) into the cluster the current kubeconfig points at.
	# external-snapshotter: CRDs + snapshot-controller
	"$(KUBECTL)" apply -k "https://github.com/kubernetes-csi/external-snapshotter/client/config/crd?ref=$(SNAPSHOTTER_VERSION)"
	"$(KUBECTL)" apply -k "https://github.com/kubernetes-csi/external-snapshotter/deploy/kubernetes/snapshot-controller?ref=$(SNAPSHOTTER_VERSION)"
	# csi-driver-host-path (snapshot-capable) — its deploy.sh installs the CSI driver and a
	# VolumeSnapshotClass (but NOT a StorageClass). The deploy.sh entrypoints and their manifest
	# dirs are in-repo symlinks that raw.githubusercontent.com cannot resolve (piping the URL 404s),
	# so shallow-clone the tag and run the script from the working tree where the symlinks resolve.
	@tmpdir=$$(mktemp -d) && trap 'rm -rf "$$tmpdir"' EXIT && \
		git clone --quiet --depth 1 --branch "$(CSI_HOSTPATH_VERSION)" \
			-c advice.detachedHead=false \
			https://github.com/kubernetes-csi/csi-driver-host-path.git "$$tmpdir" && \
		"$$tmpdir/deploy/kubernetes-latest/deploy.sh"
	# The StorageClass our sample datasets reference — the piece deploy.sh omits. The
	# VolumeSnapshotClass is deliberately NOT applied here: deploy.sh already created an
	# equivalent csi-hostpath-snapclass, and re-applying our label-less copy over it strips
	# the driver's app.kubernetes.io labels, which is how its own teardown selects the class.
	"$(KUBECTL)" apply -f config/samples/csi_hostpath_storageclass.yaml

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
CUSTOM_GCL_CONFIG := .custom-gcl.yml
KUBE_LINTER ?= $(LOCALBIN)/kube-linter
HELM ?= $(LOCALBIN)/helm
GOVULNCHECK ?= $(LOCALBIN)/govulncheck
CRD_REF_DOCS ?= $(LOCALBIN)/crd-ref-docs
# Trivy is expected on PATH (like kubectl/kind); CI installs a pinned version (see go-gates.yml).
TRIVY ?= trivy

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
HELM_VERSION ?= v4.3.2
CONTROLLER_TOOLS_VERSION ?= v0.21.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.12.2
# The plain binary is named for its version, the custom build for the plugin
# definition that produced it too, so an existing binary is recognised rather than
# rebuilt. bin/golangci-lint is a symlink to whichever one applies. The custom step
# used to overwrite that symlink with a plain binary, which left nothing to
# recognise and cost a full rebuild on every run once bin/ came from a cache.
GOLANGCI_LINT_PLAIN = $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)
CUSTOM_GCL_HASH = $(shell shasum -a 256 $(CUSTOM_GCL_CONFIG) 2>/dev/null | cut -c1-12)
GOLANGCI_LINT_CUSTOM = $(LOCALBIN)/golangci-lint-custom-$(GOLANGCI_LINT_VERSION)-$(CUSTOM_GCL_HASH)
KUBE_LINTER_VERSION ?= v0.8.3
GOVULNCHECK_VERSION ?= v1.7.0
CRD_REF_DOCS_VERSION ?= v0.3.0
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
# The plugin definition is a prerequisite so editing it rebuilds the binary; wildcard
# keeps the target valid when the file is absent and the plain linter is used.
$(GOLANGCI_LINT): $(LOCALBIN) $(wildcard $(CUSTOM_GCL_CONFIG))
	@set -e; \
	if [ -f "$(CUSTOM_GCL_CONFIG)" ]; \
		then wanted="$(GOLANGCI_LINT_CUSTOM)"; \
		else wanted="$(GOLANGCI_LINT_PLAIN)"; \
	fi; \
	if [ ! -x "$$wanted" ]; then \
		if [ ! -x "$(GOLANGCI_LINT_PLAIN)" ]; then \
			echo "Downloading github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)"; \
			mkdir -p "$(LOCALBIN)/.gcl"; \
			GOBIN="$(LOCALBIN)/.gcl" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION); \
			mv -f "$(LOCALBIN)/.gcl/golangci-lint" "$(GOLANGCI_LINT_PLAIN)"; \
			rmdir "$(LOCALBIN)/.gcl"; \
		fi; \
		if [ "$$wanted" != "$(GOLANGCI_LINT_PLAIN)" ]; then \
			echo "Building custom golangci-lint with plugins..."; \
			"$(GOLANGCI_LINT_PLAIN)" custom --destination "$(LOCALBIN)" --name golangci-lint-custom; \
			mv -f "$(LOCALBIN)/golangci-lint-custom" "$$wanted"; \
		fi; \
	fi; \
	ln -sf "$$(realpath "$$wanted")" "$(GOLANGCI_LINT)"

.PHONY: govulncheck-bin
govulncheck-bin: $(GOVULNCHECK) ## Download govulncheck locally if necessary.
$(GOVULNCHECK): $(LOCALBIN)
	$(call go-install-tool,$(GOVULNCHECK),golang.org/x/vuln/cmd/govulncheck,$(GOVULNCHECK_VERSION))

.PHONY: crd-ref-docs
crd-ref-docs: $(CRD_REF_DOCS) ## Download crd-ref-docs locally if necessary.
$(CRD_REF_DOCS): $(LOCALBIN)
	$(call go-install-tool,$(CRD_REF_DOCS),github.com/elastic/crd-ref-docs,$(CRD_REF_DOCS_VERSION))

.PHONY: helm-bin
helm-bin: $(HELM) ## Download helm locally if necessary.
$(HELM): $(LOCALBIN)
	$(call go-install-tool,$(HELM),helm.sh/helm/v4/cmd/helm,$(HELM_VERSION))

.PHONY: kube-linter-bin
kube-linter-bin: $(KUBE_LINTER) ## Download kube-linter locally if necessary.
$(KUBE_LINTER): $(LOCALBIN)
	$(call go-install-tool,$(KUBE_LINTER),golang.stackrox.io/kube-linter/cmd/kube-linter,$(KUBE_LINTER_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

##@ Helm Deployment

## Namespace to deploy the Helm release
HELM_NAMESPACE ?= osrm-operator-system
## Name of the Helm release
HELM_RELEASE ?= osrm-operator
## Path to the Helm chart directory
HELM_CHART_DIR ?= charts/chart
## Additional arguments to pass to helm commands
HELM_EXTRA_ARGS ?=
## Namespace the static checks render the chart's watchNamespace mode with
HELM_LINT_WATCH_NAMESPACE ?= osrm-lint

.PHONY: helm-deploy
helm-deploy: helm-bin ## Deploy manager to the K8s cluster via Helm. Specify an image with IMG=<repository>:<tag>.
	img="$(IMG)"; "$(HELM)" upgrade --install $(HELM_RELEASE) $(HELM_CHART_DIR) \
		--namespace $(HELM_NAMESPACE) \
		--create-namespace \
		--set manager.image.repository="$${img%:*}" \
		--set manager.image.tag="$${img##*:}" \
		--wait \
		--timeout 5m \
		$(HELM_EXTRA_ARGS)

.PHONY: helm-uninstall
helm-uninstall: helm-bin ## Uninstall the Helm release from the K8s cluster.
	"$(HELM)" uninstall $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-status
helm-status: helm-bin ## Show Helm release status.
	"$(HELM)" status $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-history
helm-history: helm-bin ## Show Helm release history.
	"$(HELM)" history $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: helm-rollback
helm-rollback: helm-bin ## Rollback to previous Helm release.
	"$(HELM)" rollback $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)
