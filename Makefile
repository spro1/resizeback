CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0

.PHONY: generate test build survey
generate: ## generate deepcopy, CRDs and RBAC
	$(CONTROLLER_GEN) object paths=./api/...
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:dir=config/crd
	$(CONTROLLER_GEN) rbac:roleName=resizeback paths=./internal/... output:rbac:dir=config/rbac

test:
	go vet ./... && go test ./...

build:
	go build -o bin/ ./cmd/...

survey: ## measure key detection on public charts
	hack/survey.sh
