VERSION ?= dev
LDFLAGS = -s -w -X main.version=$(VERSION)
ARCHES = amd64 arm64
GOLANGCI_LINT_VERSION = $(shell cat hack/golangci-lint.version)

.PHONY: build
build: $(addprefix bin/thrashguard-linux-,$(ARCHES))

bin/thrashguard-linux-%: FORCE
	CGO_ENABLED=0 GOOS=linux GOARCH=$* go build -trimpath -ldflags "$(LDFLAGS)" -o $@ ./cmd/thrashguard

.PHONY: FORCE
FORCE:

.PHONY: test
test:
	go test -race ./...

.PHONY: vet
vet:
	go vet ./...
	GOOS=linux go vet -tags cgrouptest,e2e ./...

# The linter is installed into bin/ and run with GOOS=linux, so the Linux-only files are linted on any host.
.PHONY: lint
lint:
	GOBIN=$(CURDIR)/bin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	GOOS=linux bin/golangci-lint run

# Per-package and total coverage of the unit tests. Linux-only code is covered on Linux only, so
# the numbers of a macOS run are lower than the ones of CI.
.PHONY: cover
cover:
	go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -n 1

FUZZTIME ?= 30s

.PHONY: fuzz
fuzz:
	go test -run '^$$' -fuzz FuzzParsePressureFull -fuzztime $(FUZZTIME) ./internal/cgroup
	go test -run '^$$' -fuzz FuzzParseLimit -fuzztime $(FUZZTIME) ./internal/cgroup
	go test -run '^$$' -fuzz FuzzParseCounters -fuzztime $(FUZZTIME) ./internal/cgroup
	go test -run '^$$' -fuzz FuzzParsePath -fuzztime $(FUZZTIME) ./internal/kube

# The cgroup tests need root, a cgroup v2 filesystem with a writable subtree and a Linux kernel, so they run in
# a privileged container. On a non-Linux machine that container is inside colima or another VM.
CGROUPTEST = docker run --rm --privileged --cgroupns=host -v $(CURDIR):/src -w /src -e GOFLAGS=-buildvcs=false \
	golang:1.27-alpine go test -count=1 -v

.PHONY: test-cgroup
test-cgroup:
	$(CGROUPTEST) -tags cgrouptest ./internal/cgroup

# A real thrash: a process in a small memory.max cgroup that reads a file larger than the limit, and a healthy
# control. Needs the same privileged container.
.PHONY: e2e
e2e:
	$(CGROUPTEST) -tags e2e -timeout 10m ./test/e2e

.PHONY: chart
chart:
	helm lint charts/thrashguard
	helm template ci charts/thrashguard > /dev/null
