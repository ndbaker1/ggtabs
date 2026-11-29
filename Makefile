# Makefile for ggtabs
#
# One artifact, two roles. The same image runs the controller (/manager) and the
# managed workloads.
#
# Everything here is idempotent: `make quickstart` can be re-run any time to roll
# out the current state of the repo.

DOCKER_REPO ?= ttl.sh/ggtabs-$(shell whoami)
VERSION     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
IMAGE       ?= $(DOCKER_REPO):$(VERSION)

KIND_CLUSTER ?= ggtabs
NAMESPACE    ?= default
CLUSTER_NAME ?= ggtabs-demo
CONTROLLER_GEN_VERSION := v0.16.0

.PHONY: quickstart build push kind deploy undeploy status generate test clean help

## Build the single image (controller, agent, tabc)
build:
	@docker build -t $(IMAGE) .

## Build and push the image to $(DOCKER_REPO)
push: build
	@docker push $(IMAGE)

## Create the kind cluster (if needed) and load the image
kind: build
	@kind create cluster --name $(KIND_CLUSTER) --wait 60s >/dev/null 2>&1 || true
	@kind load docker-image $(IMAGE) --name $(KIND_CLUSTER)

## Apply CRDs, upgrade the Helm release, apply the sample GgtabsCluster, restart pods
deploy: generate
	@kubectl apply -f config/crd/bases/
	@helm upgrade --install ggtabs ./chart/ggtabs \
		--namespace $(NAMESPACE) \
		--set image.repository=$(DOCKER_REPO) \
		--set image.tag=$(VERSION) \
		--set image.pullPolicy=IfNotPresent \
		--wait --timeout 120s
	@kubectl apply -f config/samples/ggtabs_v1alpha1_ggtabscluster.yaml
	@kubectl apply -f config/agent/runtimeclass.yaml -f config/agent/rbac.yaml
	@# The cluster's own DaemonSets (kube-proxy, kindnet) match every node,
	@# and a tab has room for exactly one pod: keep them off tabs.
	@for ds in kube-proxy kindnet; do \
		kubectl -n kube-system patch daemonset $$ds --type=merge -p \
		'{"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"ggtabs.dev/tab","operator":"DoesNotExist"}]}]}}}}}}}' >/dev/null 2>&1 || true; \
	done
	@sed "s|IMAGE|$(IMAGE)|" config/agent/daemonset.yaml | kubectl apply -f -
	@kubectl apply -f config/agent/ggml-rpc.yaml
	@kubectl rollout restart daemonset/ggtabs-agent -n $(NAMESPACE) >/dev/null
	@kubectl rollout status daemonset/ggtabs-agent -n $(NAMESPACE) --timeout=120s
	@kubectl rollout restart deployment/ggtabs -n $(NAMESPACE) >/dev/null
	@kubectl rollout status deployment/ggtabs -n $(NAMESPACE) --timeout=120s
	@kubectl delete pods -l app.kubernetes.io/managed-by=ggtabs,app.kubernetes.io/component=inference-gateway -n $(NAMESPACE) --ignore-not-found >/dev/null

## Build, load into kind, and deploy everything
quickstart: kind deploy

## Remove everything this Makefile created
undeploy:
	@kubectl delete -f config/samples/ggtabs_v1alpha1_ggtabscluster.yaml --ignore-not-found
	@helm uninstall ggtabs --namespace $(NAMESPACE) --ignore-not-found || true

## Show the GgtabsCluster, controller, and managed resources
status:
	@kubectl get ggtabsclusters -A
	@kubectl get pods -n $(NAMESPACE) -l app.kubernetes.io/name=ggtabs
	@kubectl get deployments,services -n $(NAMESPACE) -l app.kubernetes.io/managed-by=ggtabs

## Regenerate CRD manifests and deepcopy code
generate:
	@which controller-gen >/dev/null 2>&1 || go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
	@controller-gen crd:crdVersions=v1 paths="./api/..." output:crd:artifacts:config=config/crd/bases
	@controller-gen object paths="./api/..."
	@mkdir -p chart/ggtabs/crds
	@cp config/crd/bases/ggtabs.example.com_ggtabsclusters.yaml chart/ggtabs/crds/

## Run tests
test:
	@go test -race ./...

## Remove local build artifacts
clean:
	@rm -rf bin/ coverage.out manifests.yaml

## Show available targets
help:
	@echo "Available targets:"
	@awk '/^## / {help=$$0; gsub(/^## /, "", help); next} /^[a-zA-Z_-]+:/ {if (help) {printf "  \033[36m%-12s\033[0m %s\n", $$1, help; help=""}}' $(MAKEFILE_LIST)
