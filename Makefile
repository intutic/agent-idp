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

# controller-gen reads the root module's own packages only (every marker lives under api/, internal/
# and cmd/): with ./... it would load each nested module under sdk/ and images/ too, and fail on one
# that needs a newer Go than the root's (arc-kagent-bridge imports kagent's module) under CI's
# GOTOOLCHAIN=local.
.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./api/...;./internal/...;./cmd/..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./api/...;./internal/...;./cmd/..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest test-images ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: test-images
test-images: ## Run the tests of the nested Go modules (the SDK and arc-kagent-bridge under sdk/, harness-echo and the test doubles under images/, the sandbox providers under providers/), which ./... does not reach, of images/arc-shim, of the TypeScript SDK (sdk/ts/arc) and of the Harbor plug-in (sdk/python/agentidp-harbor).
	@# GOTOOLCHAIN=auto: arc-kagent-bridge imports kagent's module, which needs a newer Go than the root's.
	@for mod in $$(dirname $$(ls sdk/go/*/go.mod sdk/go/*/cmd/*/go.mod images/*/go.mod)); do (cd $$mod && GOTOOLCHAIN=auto go vet ./... && GOTOOLCHAIN=auto go test ./...) || exit 1; done
	@# Out-of-tree sandbox providers (providers/*): each its own kubebuilder project, whose make test
	@# fetches its own envtest assets.
	@for p in providers/*/Makefile; do $(MAKE) -C "$${p%/Makefile}" test || exit 1; done
	@# The arc-shim every Python catalog harness is built on: standard library only, so no venv.
	cd images/arc-shim && python3 -W ignore::ResourceWarning -m unittest -q test_arc_shim test_families
	@# The model onboarding step's registry handling (its dependencies stubbed).
	cd images/model-onboard && python3 -m unittest -q test_onboard test_export_adapter
	@# A harness image's own adapter tests, beside its main.py.
	@for t in images/harness-*/test_main.py; do (cd $$(dirname $$t) && PYTHONPATH=../arc-shim python3 -m unittest -q test_main) || exit 1; done
	@# The TypeScript ARC SDK (Node 24): its typecheck (tests and example too) and its tests.
	cd sdk/ts/arc && npm ci --ignore-scripts --no-audit --no-fund && npm run -s typecheck && npm test
	@# The Harbor environment plug-in, against its pinned Harbor, in a venv under bin/ (uv).
	. hack/versions.env && uv venv -q --allow-existing -p 3.12 $(LOCALBIN)/harbor-venv \
		&& VIRTUAL_ENV=$(LOCALBIN)/harbor-venv uv pip install -q "harbor==$$HARBOR_VERSION" -e "sdk/python/agentidp-harbor[test]" \
		&& cd sdk/python/agentidp-harbor && $(LOCALBIN)/harbor-venv/bin/python -m pytest -q -p no:cacheprovider \
		&& cd ../../../images/harbor-runner && $(LOCALBIN)/harbor-venv/bin/python -m pytest -q -p no:cacheprovider test_run.py

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= agentidp-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter, at the root and in each out-of-tree provider (providers/*)
	"$(GOLANGCI_LINT)" run
	@for p in providers/*/go.mod; do (cd "$${p%/go.mod}" && "$(GOLANGCI_LINT)" run) || exit 1; done

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: console
console: ## Build the console (Node) into internal/apiserver/console/dist for go:embed; the container build does this itself.
	cd console && npm ci --no-audit --no-fund && npm run build

.PHONY: proto
proto: ## Regenerate pkg/platformpb (the platform API's gRPC/Connect service) from proto/; needs protoc.
	GOBIN="$(LOCALBIN)" go install google.golang.org/protobuf/cmd/protoc-gen-go
	GOBIN="$(LOCALBIN)" go install connectrpc.com/connect/cmd/protoc-gen-connect-go
	hack/gen-platform-proto.sh

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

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
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name agent-idp-builder
	$(CONTAINER_TOOL) buildx use agent-idp-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm agent-idp-builder
	rm Dockerfile.cross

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

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.21.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.14.0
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
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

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

##@ Agent-IDP Dev Environment

.PHONY: verify-generate
verify-generate: manifests generate helm-sync check-no-binaries check-rbac-sync check-chart-gates check-webhook-sync check-user-roles check-crd-kustomization check-arc-check check-harness-catalog check-mcp-wire-sync check-pin-sync check-gofmt ## CI drift guard: fail if generated code/manifests are out of date.
	@git diff --exit-code -- api/ config/crd charts/agent-idp/crds || { \
		echo "Generated files are out of date. Run 'make manifests generate helm-sync' and commit the diff."; \
		exit 1; \
	}

.PHONY: check-gofmt
check-gofmt: ## Fail if a tracked Go file is not gofmt-clean, build-tagged ones (test/e2e) included: lint loads packages without their tags.
	@out="$$(gofmt -l $$(git ls-files '*.go'))"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

.PHONY: check-mcp-wire-sync
check-mcp-wire-sync: ## Fail if the MCP envelope (mcpwire.go + test) differs between cmd/memory-mcp, images/mock-mcp and images/puter-mcp.
	hack/check-mcp-wire-sync.sh

.PHONY: check-harness-catalog
check-harness-catalog: ## Fail if the files generated from hack/harness-catalog.yaml (the chart's harnessClasses, docs/guides/harness-catalog.md) are stale; regenerate with hack/gen-harness-catalog.py.
	python3 hack/gen-harness-catalog.py --check

.PHONY: check-arc-check
check-arc-check: ## Fail if docs/rfcs/followups/arc_check.go.txt (the flattened checker sent upstream) is stale; regenerate with hack/gen-arc-check.py.
	python3 hack/gen-arc-check.py --check

.PHONY: check-crd-kustomization
check-crd-kustomization: manifests ## Fail if config/crd/kustomization.yaml does not list exactly the CRDs under config/crd/bases (make install/deploy would install an incomplete API).
	python3 hack/check-crd-kustomization.py

.PHONY: check-pin-sync
check-pin-sync: ## Fail if an image pinned in hack/versions.env is copied stale into the operator's defaults or the chart (hack/check-pin-sync.py).
	python3 hack/check-pin-sync.py

.PHONY: check-webhook-sync
check-webhook-sync: manifests ## Fail if the chart's webhook registrations drifted from config/webhook/manifests.yaml (see hack/check-webhook-sync.py — a v1alpha1 leftover there would reject every create at failurePolicy=fail).
	python3 hack/check-webhook-sync.py

.PHONY: check-user-roles
check-user-roles: manifests ## Fail if a CRD lacks viewer/editor/admin roles in config/rbac or the chart, or they drift (see hack/check-user-roles.py). Requires helm on PATH.
	python3 hack/check-user-roles.py

.PHONY: check-no-binaries
check-no-binaries: ## Fail if a compiled executable is tracked (a `go build` inside a package-main module drops one in the source tree).
	bash hack/check-no-binaries.sh

.PHONY: check-rbac-sync
check-rbac-sync: manifests ## M13: fail if charts/agent-idp/templates/operator/rbac.yaml drifted from config/rbac/role.yaml (previously silent — see hack/check-rbac-sync.py).
	python3 hack/check-rbac-sync.py

.PHONY: check-chart-gates
check-chart-gates: ## M17: fail if charts/agent-idp's externalSecrets.enabled values gate stops rendering store+N when on / nothing when off (see hack/check-chart-gates.py). Requires helm on PATH.
	python3 hack/check-chart-gates.py

DEV_KIND_CLUSTER ?= agentidp

.PHONY: ai-conformance
ai-conformance: ## M25: run the e2e gates cited by docs/conformance/k8s-ai-conformance-self-assessment.md against the dev kind cluster.
	E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=$(DEV_KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -timeout 210m -ginkgo.v \
		-ginkgo.timeout=205m -ginkgo.focus="M5:|M5b:|M9:|M11:|M12e:|M15:|M16:|M19:|M21:|M22:|M24:|M25:|M31:|M36:|M37:|M37b:|M53:|M54:"

.PHONY: agent-conformance
agent-conformance: ## M25: check one agent against the Agent Runtime Contract, e.g. make agent-conformance URL=http://.../a2a/ns/name/
	go run ./cmd/agent-conformance --url "$(URL)"

.PHONY: fleet-up
fleet-up: ## M23/M23b: add the OCM fleet lane (hub = the dev kind cluster, plus EU/US kind spokes and one tenant-reserved spoke). Run hack/kind/bootstrap.sh first.
	hack/fleet/bootstrap-fleet.sh

.PHONY: fleet-up-karmada
fleet-up-karmada: ## Fleet v2 F4: the Karmada fleet lane (Karmada on the dev kind cluster, plus the same three spokes in Pull mode). Run hack/kind/bootstrap.sh first, and fleet-down if the OCM lane is up.
	hack/fleet/bootstrap-fleet-karmada.sh

# The mixed lane's own spoke: Karmada-registered, in a jurisdiction (CH) no other fleet spec asks for.
MIXED_KARMADA_SPOKE ?= agentidp-spoke-ch

.PHONY: fleet-up-mixed
fleet-up-mixed: ## Fleet v2 F6 (M23e): the OCM lane plus one Karmada-registered spoke (CH), so one agent can span both backends. Run hack/kind/bootstrap.sh first.
	hack/fleet/bootstrap-fleet.sh
	KARMADA_SPOKES="$(MIXED_KARMADA_SPOKE):CH:ch-north" SUBSTRATE_SPOKES= hack/fleet/bootstrap-fleet-karmada.sh

.PHONY: fleet-up-vcluster
fleet-up-vcluster: ## Provider-hub slice 10 (M23i): the OCM lane plus a vCluster spoke (SG) on the hub's kind cluster. Run hack/kind/bootstrap.sh first.
	hack/fleet/bootstrap-fleet.sh
	hack/fleet/bootstrap-fleet-vcluster.sh

.PHONY: fleet-up-multikueue
fleet-up-multikueue: ## M23j: the OCM lane, with the hub's Kueue a MultiKueue manager and the EU and US spokes its workers (builds on a multiKueue kueue-job PipelineClass). Run hack/kind/bootstrap.sh first.
	hack/fleet/bootstrap-fleet.sh
	hack/fleet/setup-multikueue.sh

.PHONY: fleet-up-multikueue-karmada
fleet-up-multikueue-karmada: ## M23j on the Karmada lane: the same MultiKueue manager and workers, each tenant's worker queues sent through Karmada. Run hack/kind/bootstrap.sh first, and fleet-down if the OCM lane is up.
	hack/fleet/bootstrap-fleet-karmada.sh
	FLEET_BACKEND=karmada hack/fleet/setup-multikueue.sh

.PHONY: fleet-down
fleet-down: ## M23: delete the fleet lane's spoke kind clusters (the hub's OCM cluster manager and Karmada control plane are left in place).
	-$(KIND) delete cluster --name agentidp-spoke-eu
	-$(KIND) delete cluster --name agentidp-spoke-us
	-$(KIND) delete cluster --name agentidp-spoke-$(or $(RESERVED_TENANT),acme)
	-$(KIND) delete cluster --name $(MIXED_KARMADA_SPOKE)
	@# The hub's records of the deleted spokes; bring-up joins and accepts them afresh.
	-$(KUBECTL) --kubeconfig "$${FLEET_KUBECONFIG:-$${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}" --context kind-$(DEV_KIND_CLUSTER) delete fleetcluster,managedcluster agentidp-spoke-eu agentidp-spoke-us agentidp-spoke-$(or $(RESERVED_TENANT),acme) $(MIXED_KARMADA_SPOKE) --ignore-not-found --wait=false
	@# A deleted spoke's work agent never drops OCM's cleanup finalizer from its ManifestWorks and
	@# work RoleBinding, so its ManagedCluster and the hub's namespace for it would stay Terminating
	@# for good (and M16 waits for no namespace to be). Drop it from what is being deleted, up to 2 min.
	-@hub="$(KUBECTL) --kubeconfig $${FLEET_KUBECONFIG:-$${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig} --context kind-$(DEV_KIND_CLUSTER)"; \
	  for _ in $$(seq 24); do left=""; \
	    for ns in agentidp-spoke-eu agentidp-spoke-us agentidp-spoke-$(or $(RESERVED_TENANT),acme) $(MIXED_KARMADA_SPOKE); do \
	      $$hub get managedcluster "$$ns" >/dev/null 2>&1 && left=1; \
	      for obj in $$($$hub -n "$$ns" get manifestworks.work.open-cluster-management.io,rolebindings -o jsonpath='{range .items[?(@.metadata.deletionTimestamp)]}{.kind}/{.metadata.name}{" "}{end}' 2>/dev/null); do \
	        $$hub -n "$$ns" patch "$$obj" --type=json -p '[{"op":"remove","path":"/metadata/finalizers"}]' >/dev/null 2>&1; \
	      done; \
	    done; [ -z "$$left" ] && break; sleep 5; \
	  done
	@# The vCluster lane's spoke (hack/fleet/bootstrap-fleet-vcluster.sh): its port-forward, records and vCluster.
	-@pid_file="$${TMPDIR:-/tmp}/agentidp-vcluster/agentidp-spoke-vc.pid"; \
	  if [ -f "$$pid_file" ]; then loop="$$(cat "$$pid_file")"; kids="$$(pgrep -P "$$loop")"; \
	    kill "$$loop" 2>/dev/null; [ -z "$$kids" ] || kill $$kids 2>/dev/null; rm -f "$$pid_file"; fi
	-$(KUBECTL) --kubeconfig "$${FLEET_KUBECONFIG:-$${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}" --context kind-$(DEV_KIND_CLUSTER) delete fleetcluster,managedcluster agentidp-spoke-vc --ignore-not-found --wait=false
	-helm --kubeconfig "$${FLEET_KUBECONFIG:-$${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}" --kube-context kind-$(DEV_KIND_CLUSTER) -n vc-agentidp-spoke-vc uninstall agentidp-spoke-vc --ignore-not-found
	-$(KUBECTL) --kubeconfig "$${FLEET_KUBECONFIG:-$${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}" --context kind-$(DEV_KIND_CLUSTER) delete ns vc-agentidp-spoke-vc --ignore-not-found --wait=false
	@# OCM keeps a deleted cluster's namespace while its lease is there.
	-$(KUBECTL) --kubeconfig "$${FLEET_KUBECONFIG:-$${TMPDIR:-/tmp}/agentidp-fleet.kubeconfig}" --context kind-$(DEV_KIND_CLUSTER) delete ns agentidp-spoke-eu agentidp-spoke-us agentidp-spoke-$(or $(RESERVED_TENANT),acme) $(MIXED_KARMADA_SPOKE) agentidp-spoke-vc --ignore-not-found --wait=false
	@# The Karmada lane's port-forward to karmada-apiserver (hack/fleet/bootstrap-fleet-karmada.sh).
	-@pid_file="$(or $(KARMADA_DATA),$${TMPDIR:-/tmp}/agentidp-karmada)-work/port-forward.pid"; \
	  if [ -f "$$pid_file" ]; then loop="$$(cat "$$pid_file")"; kids="$$(pgrep -P "$$loop")"; \
	    kill "$$loop" 2>/dev/null; [ -z "$$kids" ] || kill $$kids 2>/dev/null; rm -f "$$pid_file"; fi

.PHONY: kind-up
kind-up: kustomize ## Stand up the M0-M3 sanity-check kind cluster + cert-manager + our CRDs/operator.
	@case "$$($(KIND) get clusters 2>/dev/null)" in \
		*"$(DEV_KIND_CLUSTER)"*) echo "Kind cluster '$(DEV_KIND_CLUSTER)' already exists." ;; \
		*) $(KIND) create cluster --name $(DEV_KIND_CLUSTER) --config hack/kind/kind.yaml ;; \
	esac
	$(KUBECTL) apply -f https://github.com/cert-manager/cert-manager/releases/download/$${CERT_MANAGER_VERSION:-v1.21.1}/cert-manager.yaml
	$(KUBECTL) -n cert-manager wait --for=condition=Available --timeout=120s deployment --all
	$(MAKE) install

.PHONY: kind-down
kind-down: ## Tear down the dev kind cluster.
	$(KIND) delete cluster --name $(DEV_KIND_CLUSTER)

.PHONY: kind-clean
kind-clean: kind-down ## Run when a lane is done: kind-down, plus its registry, our :dev images, Docker's unused build cache and loose Go binaries.
	docker rm -fv kind-registry 2>/dev/null || true
	docker images --format '{{.Repository}}:{{.Tag}}' | awk '/^(ghcr\.io\/intutic|localhost:5001)\/.*:dev$$/ || $$0 == "$(IMG)"' | xargs -r docker rmi
	docker builder prune -af
	git clean -fX -- bin/manager cover.out $(notdir $(wildcard cmd/*)) images/harness-echo/harness-echo images/mock-mcp/mock-mcp sdk/go/arc/cmd/arc-kagent-bridge/arc-kagent-bridge

.PHONY: kind-load
kind-load: docker-build ## Build the operator image and load it into the dev kind cluster.
	$(KIND) load docker-image $(IMG) --name $(DEV_KIND_CLUSTER)

.PHONY: kind-reload
kind-reload: kind-load ## Reload the operator image + manifests into the dev kind cluster.
	$(MAKE) deploy
	$(KUBECTL) -n agentidp-system rollout restart deployment -l control-plane=controller-manager

.PHONY: harness-images
harness-images: ## Build the catalog harness images (images/harness-*, on images/arc-shim); HARNESS_IMAGES narrows, TAG overrides :dev.
	hack/build-harness-images.sh $(HARNESS_IMAGES)

.PHONY: harness-conformance
harness-conformance: ## Run the Agent Runtime Contract checker against mockllm: IMAGE=<ref> checks any image (yours, already built), ARC_A2A_VERSIONS=0.3 in its class's versions only; otherwise the catalog harness images are built first (HARNESS_IMAGES narrows).
ifdef IMAGE
	ARC_A2A_VERSIONS="$(ARC_A2A_VERSIONS)" hack/harness-conformance.sh $(IMAGE)
else
	CHECK=1 hack/build-harness-images.sh $(HARNESS_IMAGES)
endif

.PHONY: sandbox-conformance
sandbox-conformance: ## M63: check a SandboxClass against the Sandbox Provider Contract in the current kubeconfig's cluster: CLASS=<name> [NAMESPACE=<onboarded ns, for a Substrate class>] [IMAGE=<sh+python3, by digest on Substrate>] [CALLER_IMAGE=] [START_TIMEOUT=15m]. Writes docs/conformance/sandbox/<class>.yaml.
	@test -n "$(CLASS)" || { echo "CLASS=<SandboxClass> is required"; exit 2; }
	go run ./cmd/sandbox-conformance --class $(CLASS) $(if $(NAMESPACE),--namespace $(NAMESPACE)) $(if $(IMAGE),--image $(IMAGE)) $(if $(CALLER_IMAGE),--caller-image $(CALLER_IMAGE)) $(if $(START_TIMEOUT),--start-timeout $(START_TIMEOUT))

.PHONY: helm-sync
helm-sync: manifests ## Copy generated CRDs into the Helm chart.
	@mkdir -p charts/agent-idp/crds
	cp config/crd/bases/*.yaml charts/agent-idp/crds/

.PHONY: e2e-fast
e2e-fast: ## Fast kind e2e lane (mockllm-backed, no heavy GPU/vLLM images). Run hack/kind/bootstrap.sh first.
e2e-fast: ## Budget 190m (185m for ginkgo): 235 specs took 164m30s on a new cluster, half a minute short of the last limit (2026-12-25; 143m on 2026-12-22). M62's Kubeflow builds add about 2m where Kubeflow Pipelines is installed (2026-11-15). Before that, 165m: go test's own 10m default killed the lane mid-M14 once Substrate joined it; every onboarded namespace then added a Substrate pool start and a ~100s teardown, and 75m cut off M18 (2026-09-24). 100m held 151 specs in 96m (2026-10-24); the task, approval, connector and sandbox-service specs (M38, M39, M42, M44) add about 20m, and the write API, posture and push specs (M41, M45, M46) with M38's unattended task about 25m more (2026-10-25).
	# -ginkgo.skip is what actually keeps the "[nightly]" specs out of this lane: -focus matches
	# the whole spec text, and every nightly spec's text also contains its "M8:" prefix, so
	# without the skip the fast lane ran the ~16m real-vLLM round-trip too (found 2026-09-22
	# while parameterising that spec over serving engines; it had been silently running in CI).
	# It also skips the fleet specs ($(E2E_FLEET_SPECS)): they skip themselves without a fleet
	# lane, but with one up they add ~50 specs and overran the budget (2026-10-23). Run them with
	# make e2e-fleet. M23a, single-cluster residency, stays in.
	E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=agentidp go test -tags=e2e ./test/e2e/ -v -ginkgo.v \
		-ginkgo.focus="M[0-9]+[a-z]?:" -ginkgo.skip='\[nightly\]|$(E2E_FLEET_SPECS)' -ginkgo.timeout=185m -timeout 190m

# The core specs: one gate per part of the platform that needs no backend beyond bootstrap's and no
# harness image beyond echo, chat and langgraph. Small enough for GitHub's free runner (test-e2e.yml).
E2E_CORE_SPECS := (M4b|M5b|M6|M9|M11|M11b|M15|M19|M22|M26|M28|M28b|M30|M33|M39|M41|M44|M45|M53):

.PHONY: e2e-core
e2e-core: ## The core of e2e-fast (sandboxes, guardrails, metering, gateway, workflows, API, kagent): about 27m of its 165m. What GitHub runs.
	E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=agentidp go test -tags=e2e ./test/e2e/ -v -ginkgo.v \
		-ginkgo.focus='$(E2E_CORE_SPECS)' -ginkgo.skip='\[nightly\]' -ginkgo.timeout=115m -timeout 120m

.PHONY: e2e-nightly
e2e-nightly: ## The "[nightly]" specs e2e-fast skips: real vLLM on CPU, every catalog harness, a twenty-minute turn.
e2e-nightly: ## Run hack/kind/bootstrap.sh first, with WITH_AIBRIX=1, WITH_PUTER=1 and WITH_OPENCOST=1 or M61, M65, M68b and M68c skip. The 25 harness images it leaves out are built and loaded here.
e2e-nightly: ## Budget 305m (300m for ginkgo): the whole set took 225m on 2026-12-23 (M31b 47m, M25b 36m, M68c 33m), 157 specs run and 9 skipped for want of a GPU or GKE. The images take about 25 minutes more the first time, and bootstrap, images and run together up to 110 GB of disk.
	KIND_CLUSTER=agentidp hack/build-harness-images.sh --load $$(hack/gen-harness-catalog.py images --tier nightly)
	E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=agentidp go test -tags=e2e ./test/e2e/ -v -ginkgo.v \
		-ginkgo.focus='\[nightly\]' -ginkgo.skip='$(E2E_FLEET_SPECS)' -ginkgo.timeout=300m -timeout 305m

.PHONY: e2e-full
e2e-full: ## e2e-fast, then e2e-nightly even if a fast spec failed: about 6h10, each half on its own budget. One shared limit was outgrown three times, the last at 110m when e2e-fast alone took 143m (2026-12-22).
	rc=0; $(MAKE) e2e-fast || rc=1; $(MAKE) e2e-nightly || rc=1; exit $$rc

# The fleet specs: M23 and M23b-M23f (M23a is single-cluster residency, not a fleet spec).
E2E_FLEET_SPECS := M23[b-k]?:

.PHONY: e2e-fleet
e2e-fleet: ## The fleet specs (M23, M23b-M23f) against whichever fleet lane is up: fleet-up, fleet-up-karmada or fleet-up-mixed. The lanes' own kubeconfig and Karmada paths come from FLEET_KUBECONFIG and KARMADA_KUBECONFIG, as the bootstraps write them.
	E2E_SKIP_MANAGER_BUILD=true KIND_CLUSTER=agentidp go test -tags=e2e ./test/e2e/ -v -ginkgo.v \
		-ginkgo.focus='$(E2E_FLEET_SPECS)' -ginkgo.timeout=110m -timeout 115m
