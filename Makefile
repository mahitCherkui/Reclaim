include versions.env
export

DOCKER_BUILD = docker build -f deploy/docker/Dockerfile \
	--build-arg JEMALLOC_VERSION=$(JEMALLOC_VERSION) --build-arg JEMALLOC_SHA256=$(JEMALLOC_SHA256) \
	--build-arg GO_VERSION=$(GO_VERSION)
DEV_RUN = docker run --rm -v "$(CURDIR)":/src -w /src reclaim-dev:latest
KUBECTL = kubectl --context kind-$(CLUSTER_NAME)

.PHONY: help
help: ## List targets
	@grep -hE '^[a-z0-9-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

.PHONY: dev-image
dev-image: ## Build the C++ toolchain image
	$(DOCKER_BUILD) --target dev -t reclaim-dev:latest .

.PHONY: burstd-image
burstd-image: ## Build the test server image
	$(DOCKER_BUILD) --target burstd -t reclaim/burstd:dev .

.PHONY: cluster-up
cluster-up: ## Create the kind cluster (no-op if it exists)
	@kind get clusters 2>/dev/null | grep -qx $(CLUSTER_NAME) || \
		kind create cluster --name $(CLUSTER_NAME) --image $(KIND_NODE_IMAGE) --config deploy/kind/cluster.yaml --wait 120s

.PHONY: cluster-down
cluster-down: ## Delete the kind cluster
	kind delete cluster --name $(CLUSTER_NAME)

.PHONY: check-resize
check-resize: cluster-up ## Phase 0 check: resize a sample pod both ways
	./hack/check-resize.sh

.PHONY: exp1
exp1: burstd-image cluster-up ## Experiment 1: order of operations (~5 min)
	kind load docker-image reclaim/burstd:dev --name $(CLUSTER_NAME)
	python3 experiments/exp1.py

.PHONY: exp2
exp2: burstd-image ## Experiment 2: tuned allocator baseline (~22 min)
	python3 experiments/exp2.py

.PHONY: phase1-report
phase1-report: ## Rebuild results/phase1.md from the raw data
	python3 experiments/report_phase1.py

.PHONY: exp3
exp3: burstd-image cluster-up ## Experiment 3: reserved memory, prototype controller (~4 min)
	kind load docker-image reclaim/burstd:dev --name $(CLUSTER_NAME)
	python3 experiments/exp3.py
