BIN := bin/kube-gpu-gameday
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)

.PHONY: build test check demo clean

build:
	go build -ldflags "-s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)" -o $(BIN) ./cmd/kube-gpu-gameday

test:
	go test -race ./...

check:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...
	go test -race ./...

# No cluster needed: validate every example and print a dry-run plan.
demo: build
	for f in examples/*.yaml; do $(BIN) validate -f $$f || exit 1; done
	$(BIN) run -f examples/mokka-xid79-ecc.yaml --dry-run

clean:
	rm -rf bin dist out
