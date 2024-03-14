.PHONY: setup build test replay demo
SHELL := /bin/bash
export PG_BIN

setup:
	go mod download
	@$(if $(PG_BIN),$(PG_BIN)/,)initdb --version

build:
	go build -o bin/pilot ./cmd/pilot

# Each suite gets its own temporary PostgreSQL cluster. The race detector runs in child processes too.
test:
	go vet ./...
	nice go test -race -count=1 -p 3 -parallel 6 ./...

replay: build
	bin/pilot replay

# KEEP=1 make demo leaves the dashboard running until Ctrl-C.
demo: build
	scripts/demo.sh
