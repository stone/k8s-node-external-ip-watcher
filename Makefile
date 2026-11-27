.PHONY: build clean run test fmt vet install e2e e2e-up e2e-down

BINARY_NAME=k8s-node-external-ip-watcher
VERSION?=$(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS=-ldflags "-X main.version=$(VERSION)"
KIND_CLUSTER ?= node-ip-watcher-e2e
E2E_KUBECONFIG ?= $(CURDIR)/.e2e-kubeconfig

build:
	go build $(LDFLAGS) -o $(BINARY_NAME)

clean:
	rm -f $(BINARY_NAME)
	go clean

run: build
	./$(BINARY_NAME) --config config.yaml

test:
	go test -race -v ./...

fmt:
	go fmt ./...

vet:
	go vet ./...

install:
	go install $(LDFLAGS)

build-linux:
	GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(BINARY_NAME)-linux-amd64

build-darwin:
	GOOS=darwin GOARCH=amd64 go build $(LDFLAGS) -o $(BINARY_NAME)-darwin-amd64
	GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o $(BINARY_NAME)-darwin-arm64

build-all: build-linux build-darwin

docker-build:
	docker build -t $(BINARY_NAME):$(VERSION) .

docker-run:
	docker run --rm -v $(PWD)/config.yaml:/config/config.yaml $(BINARY_NAME):$(VERSION)

e2e-up:
	kind get clusters | grep -qx $(KIND_CLUSTER) || kind create cluster --name $(KIND_CLUSTER) --wait 120s
	kind get kubeconfig --name $(KIND_CLUSTER) > $(E2E_KUBECONFIG)
	kubectl --kubeconfig $(E2E_KUBECONFIG) apply -f k8s-manifests/

e2e: build e2e-up
	E2E_KUBECONFIG=$(E2E_KUBECONFIG) E2E_BINARY=$(CURDIR)/$(BINARY_NAME) go test -tags e2e -v -count=1 -timeout 10m ./e2e/

e2e-down:
	kind delete cluster --name $(KIND_CLUSTER)
	rm -f $(E2E_KUBECONFIG)
