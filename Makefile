VERSION ?= dev
LDFLAGS = -s -w -X main.version=$(VERSION)
ARCHES = amd64 arm64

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
	GOOS=linux go vet ./...

.PHONY: chart
chart:
	helm lint charts/thrashguard
	helm template ci charts/thrashguard > /dev/null
