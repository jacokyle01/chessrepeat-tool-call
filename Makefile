VERSION ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
IMAGE   ?= chessrepeat-tool-call:$(VERSION)

# Debian and Ubuntu put the binary here, which is not on a non-login PATH.
STOCKFISH ?= $(shell command -v stockfish 2>/dev/null || echo /usr/games/stockfish)

.PHONY: help build test race lint run docker clean

help: ## Show available targets
	@grep -hE '^[a-z-]+:.*?## ' $(MAKEFILE_LIST) | awk -F':.*?## ' '{printf "  \033[36m%-10s\033[0m %s\n", $$1, $$2}'

build: ## Compile to bin/chessrepeat-tool-call
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o bin/chessrepeat-tool-call ./cmd/chessrepeat-tool-call

test: ## Run the test suite (engine tests skip without stockfish)
	go test ./...

race: ## Run the test suite under the race detector
	go test -race ./...

lint: ## Vet and check formatting
	go vet ./...
	@test -z "$$(gofmt -l cmd internal)" || { echo "gofmt needed:"; gofmt -l cmd internal; exit 1; }

run: ## Serve on :8081 using the local stockfish
	STOCKFISH_PATH=$(STOCKFISH) go run ./cmd/chessrepeat-tool-call

docker: ## Build the container image
	docker build -t $(IMAGE) .

clean: ## Remove build output
	rm -rf bin
