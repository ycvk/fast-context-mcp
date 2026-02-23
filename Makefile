BIN_DIR := bin
BIN_NAME := fast-context-mcp
BIN_PATH := $(BIN_DIR)/$(BIN_NAME)

.PHONY: build run dev test vet clean

build:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BIN_PATH) ./cmd/$(BIN_NAME)

run: build
	./$(BIN_PATH)

dev:
	go run ./cmd/$(BIN_NAME)

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -rf $(BIN_DIR)
