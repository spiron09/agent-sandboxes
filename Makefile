.PHONY: build test integration bench lint

build:
	go build -o bin/agent-sandboxes ./cmd/agent-sandboxes

test:
	go test -race ./...

# Needs a running Docker daemon.
integration:
	go test -race -tags integration -count=1 ./...

bench:
	go run ./cmd/sandbox-bench -n 30

lint:
	go vet -tags integration ./...
	gofmt -l . | tee /dev/stderr | wc -l | grep -qx ' *0'
