include versions.env
export
export PATH := $(HOME)/.local/bin:$(PATH)
COMMA := ,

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

.PHONY: images load
images: ## Build every image
	$(DOCKER_BUILD) --target burstd -t reclaim/burstd:dev .
	$(DOCKER_BUILD) --target agentd -t reclaim/agentd:dev .
	docker build -f deploy/docker/operator.Dockerfile --build-arg GO_VERSION=$(GO_VERSION) --build-arg GO_DIGEST=$(GO_DIGEST) -t reclaim/operator:dev .
	docker build -f deploy/docker/loadgen.Dockerfile --build-arg GO_VERSION=$(GO_VERSION) --build-arg GO_DIGEST=$(GO_DIGEST) -t reclaim/loadgen:dev .
load: cluster-up ## Load the images into the kind cluster
	kind load docker-image reclaim/burstd:dev reclaim/agentd:dev reclaim/operator:dev reclaim/loadgen:dev --name $(CLUSTER_NAME)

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

CPP_BUILD = cmake -S cpp -B cpp/build-$(1) -G Ninja $(2) >/dev/null && cmake --build cpp/build-$(1)
CTEST = ctest --output-on-failure -j8 --test-dir

.PHONY: test-cpp test-asan test-tsan fuzz
test-cpp: ## C++ unit and integration tests
	$(DEV_RUN) sh -c '$(call CPP_BUILD,release,-DCMAKE_BUILD_TYPE=RelWithDebInfo) && $(CTEST) cpp/build-release'
test-asan: ## C++ unit tests with AddressSanitizer, LeakSanitizer and UBSan
	$(DEV_RUN) sh -c '$(call CPP_BUILD,asan,-DCMAKE_BUILD_TYPE=Debug -DRECLAIM_SANITIZE=address$(COMMA)undefined) && $(CTEST) cpp/build-asan'
# TSan cannot map its shadow memory with 33-bit address randomization, so turn that off.
test-tsan: ## C++ unit tests with ThreadSanitizer
	$(subst --rm,--rm --security-opt seccomp=unconfined,$(DEV_RUN)) setarch -R sh -c '$(call CPP_BUILD,tsan,-DCMAKE_BUILD_TYPE=Debug -DRECLAIM_SANITIZE=thread) && $(CTEST) cpp/build-tsan'
FUZZ_SECONDS ?= 30
fuzz: ## Fuzz the socket parser (FUZZ_SECONDS=30)
	$(DEV_RUN) sh -c '$(call CPP_BUILD,fuzz,-DCMAKE_CXX_COMPILER=clang++ -DRECLAIM_FUZZ=ON -DRECLAIM_SANITIZE=address$(COMMA)undefined) --target server_fuzz && cpp/build-fuzz/tests/server_fuzz -max_total_time=$(FUZZ_SECONDS) -max_len=1024 -verbosity=0 -print_final_stats=1'

CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.22.0
.PHONY: tools generate
tools: ## Install the pinned protobuf plugins for the dev container into bin/protoc
	@test -x bin/protoc/protoc-gen-go || GO_VERSION=$(GO_VERSION) ./hack/install-protoc-plugins.sh
generate: tools ## Regenerate protobuf code, deepcopy, CRD and RBAC
	$(DEV_RUN) protoc -I proto --plugin=bin/protoc/protoc-gen-go --plugin=bin/protoc/protoc-gen-go-grpc \
		--go_out=operator --go_opt=module=github.com/mahitCherkui/reclaim/operator \
		--go-grpc_out=operator --go-grpc_opt=module=github.com/mahitCherkui/reclaim/operator \
		reclaim/v1/agent.proto
	cd operator && $(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt paths=./api/...
	cd operator && $(CONTROLLER_GEN) crd paths=./api/... output:crd:dir=../deploy/helm/reclaim/crds

.PHONY: test-go test
test-go: ## Go tests with the race detector
	cd operator && go vet ./... && go test -race ./...
	cd loadgen && go vet ./... && go test -race ./...
test: test-cpp test-asan test-tsan test-go ## Every test that needs no cluster

HELM = bin/helm
bin/helm:
	GOBIN="$(CURDIR)/bin" go install helm.sh/helm/v3/cmd/helm@v3.22.2
.PHONY: install uninstall lint-chart
# The limit per node is off here: benchmarks measure what Reclaim can free, and all share one node.
install: bin/helm images load ## Build and install Reclaim into the kind cluster
	$(KUBECTL) apply --server-side --force-conflicts -f deploy/helm/reclaim/crds # Helm never updates a CRD.
	$(HELM) --kube-context kind-$(CLUSTER_NAME) upgrade --install reclaim deploy/helm/reclaim \
		-n reclaim-system --create-namespace --set syncPeriod=2s,replicas=1,maxNodeSavingsPercent=0 --wait --timeout 120s
	$(KUBECTL) -n reclaim-system rollout restart deploy/reclaim-operator
	$(KUBECTL) -n reclaim-system rollout status deploy/reclaim-operator --timeout 120s
uninstall: bin/helm ## Restore pods, then remove Reclaim from the kind cluster
	-$(KUBECTL) delete reclaimpolicies --all -A --timeout 90s
	-$(HELM) --kube-context kind-$(CLUSTER_NAME) uninstall reclaim -n reclaim-system
	-$(KUBECTL) delete crd reclaimpolicies.reclaim.dev
lint-chart: bin/helm ## Check the Helm chart
	$(HELM) lint deploy/helm/reclaim
	$(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 | grep -q 'max-node-savings-percent=15'
	$(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 --set maxNodeSavingsPercent=0,paused=true | grep -A1 'max-node-savings-percent=0' | grep -q -- '--pause'
	$(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 --set maxNodeSavingsPercent=null | grep -q reclaim-operator-nodes
	$(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 --set prometheusCA=my-ca | grep -q 'SSL_CERT_DIR'
	! $(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 --set maxNodeSavingsPercent=0 | grep -q reclaim-operator-nodes
	$(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 --set metrics.prometheusRule=true,metrics.serviceMonitor=true,metrics.labels.release=x \
		| grep -q 'alert: ReclaimPodOOMKilled'
	$(HELM) template reclaim deploy/helm/reclaim -n here --kube-version 1.37.0 --set metrics.prometheusRule=true | grep -q 'dev", namespace="here"} == 1'
	$(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 --set 'imagePullSecrets[0].name=registry' | grep -A1 imagePullSecrets: | grep -q 'name: registry'
	! $(HELM) template reclaim deploy/helm/reclaim --kube-version 1.37.0 --set maxNodeSavingPercent=50 >/dev/null 2>&1 # A misspelled name is refused.

.PHONY: e2e
e2e: ## End-to-end test in kind (run `make install` first)
	python3 test/e2e/e2e.py
.PHONY: e2e-lifecycle
e2e-lifecycle: ## Uninstall, forgotten CRD and crashing sidecar, in kind (run `make install` first)
	python3 test/e2e/lifecycle.py
.PHONY: e2e-nodes
e2e-nodes: bin/helm images ## End-to-end test on four nodes, in its own cluster (~5 min)
	python3 test/e2e/nodes.py
.PHONY: benchmark-nodelimit
benchmark-nodelimit: bin/helm images ## Overfill nodes without and with a limit per node, in its own cluster (~15 min)
	python3 test/e2e/nodes.py --limit 15

.PHONY: dashboard test-alerts monitoring demo demo-down
dashboard: ## Regenerate the Grafana dashboard, and copy the chart's alerts to the demo stack
	python3 hack/gen-dashboard.py
	cp deploy/helm/reclaim/alerts.yaml deploy/monitoring/alerts.yaml
test-alerts: ## Check that every alert fires when it should
	docker run --rm -v "$(CURDIR)/deploy/monitoring:/m:ro" -w /m --entrypoint promtool \
		$$(sed -n 's/.*image: \(prom.prometheus:.*\)/\1/p' deploy/monitoring/monitoring.yaml) test rules alerts_test.yaml
monitoring: ## Prometheus and Grafana in the kind cluster
	$(KUBECTL) apply -k deploy/monitoring
	$(KUBECTL) -n reclaim-monitoring rollout status deploy/prometheus --timeout 180s
	$(KUBECTL) -n reclaim-monitoring rollout status deploy/grafana --timeout 180s
demo: install monitoring ## One command: cluster, operator, dashboard and a bursting service
	-$(KUBECTL) create namespace reclaim-demo
	$(HELM) --kube-context kind-$(CLUSTER_NAME) upgrade reclaim deploy/helm/reclaim -n reclaim-system \
		--reuse-values --set 'agentTLS.agentNamespaces={default$(COMMA)reclaim-demo}' --wait
	$(KUBECTL) -n reclaim-demo apply -f deploy/examples/burstd.yaml -f deploy/demo
	$(KUBECTL) -n reclaim-demo rollout status deploy/burstd --timeout 90s
	@echo "Open http://localhost:3000/d/reclaim (Ctrl-C stops the forward, not the demo)"
	$(KUBECTL) -n reclaim-monitoring port-forward svc/grafana 3000:3000
demo-down: ## Remove the demo and the monitoring stack
	-$(KUBECTL) -n reclaim-demo delete reclaimpolicies --all --timeout 90s
	-$(KUBECTL) delete namespace reclaim-demo reclaim-monitoring

.PHONY: check-dashboard
check-dashboard: ## Run every dashboard query against the running demo
	python3 hack/check-dashboard.py

.PHONY: format format-check vulncheck
format: ## Format all code
	gofmt -w operator loadgen
	docker run --rm -v "$(CURDIR):/r" -w /r reclaim-dev:latest hack/format-cpp.sh
format-check: ## Fail if C++ code is not formatted
	docker run --rm -v "$(CURDIR):/r" -w /r reclaim-dev:latest hack/format-cpp.sh --check
vulncheck: ## Look for known vulnerabilities in the Go code
	cd operator && go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
	cd loadgen && go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

.PHONY: simulate
simulate: ## Check the simulator against recorded runs and regenerate docs/simulation.md (~1 min)
	cd operator && go run ./cmd/simreport

.PHONY: report eval
report: ## Regenerate docs/performance.md, the charts and results/summary.json from results/
	python3 bench/report.py
eval: install benchmark ## Everything from scratch: install, run every benchmark, write the report (~3 h)

.PHONY: benchmark benchmark-overhead benchmark-memory benchmark-memory-defaults benchmark-learned benchmark-diagnose benchmark-latency benchmark-latency-defaults benchmark-budget benchmark-reliability benchmark-scale benchmark-faults benchmark-redis benchmark-vpa
benchmark: benchmark-overhead benchmark-memory benchmark-memory-defaults benchmark-learned benchmark-diagnose benchmark-latency benchmark-reliability benchmark-scale benchmark-faults benchmark-redis benchmark-vpa simulate report ## Every benchmark (needs `make install`; ~3 h)
.PHONY: overhead-image check-perf
overhead-image: images
	printf 'FROM reclaim/agentd:dev\nCOPY --from=reclaim/burstd:dev /usr/local /usr/local\nENV LD_LIBRARY_PATH=/usr/local/lib\n' | docker build -q -t reclaim/bench-overhead:dev -
check-perf: overhead-image ## Fail if a reading or a purge became much slower (~1 min, no cluster)
	python3 bench/overhead.py --check
benchmark-overhead: overhead-image ## Cost of one reading and of purges by size (~1 min, no cluster)
	python3 bench/overhead.py
benchmark-hugepages: burstd-image ## Does purged memory stay away with hugepages? (~6 min, no cluster; needs `make images`)
	python3 bench/hugepages.py
benchmark-purge-latency: burstd-image ## What requests feel while a purge runs (~7 min, no cluster; needs `make images`)
	python3 bench/purge_latency.py
benchmark-memory: ## Reserved and used memory per approach and traffic pattern (~40 min)
	python3 bench/memory.py --seconds 150
benchmark-learned: ## Strategy Learned against Reactive: longer, because it learns from earlier bursts (~55 min)
	python3 bench/memory.py --reps 3 --seconds 480 --at-once 3 --patterns periodic,random,idle,sustained,surge,growing \
		--arms enforce,enforce-learned,enforce-follow,enforce-follow-learned --out bench-learned.json
benchmark-memory-defaults: ## Memory with the default policy timings (~45 min)
	python3 bench/memory.py --default-timings --seconds 780 --at-once 3 --arms fixed,enforce --out bench-memory-defaults.json
benchmark-diagnose: ## Does the operator name the right reason for growing memory? (~16 min)
	python3 bench/diagnose.py
benchmark-latency: ## Cost to a busy service (~25 min)
	python3 bench/latency.py
benchmark-latency-defaults: ## The same with the default policy timings (~1 h)
	python3 bench/latency.py --default-timings --seconds 660 --reps 5 --out bench-latency-defaults.json
benchmark-budget: ## What cpuBudgetPercent saves in CPU and costs in memory (~35 min)
	python3 bench/latency.py --budget --seconds 300 --reps 5 --out bench-budget.json
benchmark-reliability: ## Many shrink and grow cycles (~16 min)
	python3 bench/reliability.py
benchmark-soak: ## The same for 2.5 hours: more than 10,000 cycles
	python3 bench/reliability.py --seconds 8700 --out bench-soak.json
benchmark-scale: ## More and more pods (~10 min)
	python3 bench/scale.py
benchmark-faults: ## Fault injection (~15 min)
	python3 bench/faults.py
benchmark-redis: ## Unmodified Redis (~5 min)
	python3 bench/redis.py
benchmark-vpa: ## Against the Vertical Pod Autoscaler (~35 min)
	python3 bench/vpa.py
