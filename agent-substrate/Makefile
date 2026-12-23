CFG_DIR := internal/api
OAPI_CODEGEN_VERSION ?= v2.5.1
CONTROLLER_GEN_VERSION ?= v0.23.0

.PHONY: openapi-codegen manifests unit-test

openapi-codegen:
	go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@$(OAPI_CODEGEN_VERSION)
	cd $(CFG_DIR) && $(shell go env GOPATH)/bin/oapi-codegen --config cfg-models.yaml session-api.yaml

manifests:
	go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
	$(shell go env GOPATH)/bin/controller-gen object crd paths=./api/... output:crd:dir=helm/crds

MODULE_NAME := $(notdir $(CURDIR))

unit-test:
	go test -coverprofile=coverage.out ./...
	if [ -f coverage.out ]; then mv coverage.out ../$(MODULE_NAME)-coverage.out; fi
