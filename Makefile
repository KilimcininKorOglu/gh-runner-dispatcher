BIN := bin/gh-runner-dispatcher

.PHONY: build build-linux test vet lint fmt tidy clean

build: ## Build for this machine
	go build -o $(BIN) ./cmd/gh-runner-dispatcher

build-linux: ## Build a static linux/amd64 binary for the server
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o $(BIN)-linux-amd64 ./cmd/gh-runner-dispatcher

test: ## Run the tests without the test cache, with the race detector
	go test -count=1 -race ./...

vet: ## Run go vet
	go vet ./...

lint: ## Run golangci-lint (gocyclo limit 10)
	golangci-lint run ./...

fmt: ## Format the code
	gofmt -w cmd internal

tidy: ## Tidy go.mod
	go mod tidy

clean: ## Remove build output
	rm -rf bin
