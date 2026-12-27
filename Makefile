BINARY := tars
BUILD_DIR := bin

.PHONY: build test race build-arm64 run run-daemon up down restart status logs clean

build:
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 go build -trimpath -o $(BUILD_DIR)/$(BINARY) ./cmd/tars

test:
	go test -v ./...

race:
	go test -race -v ./...

build-arm64:
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o $(BUILD_DIR)/$(BINARY)-linux-arm64 ./cmd/tars

run: build
	./$(BUILD_DIR)/$(BINARY)

run-daemon: build
	./$(BUILD_DIR)/$(BINARY) --daemon

up: build
	./scripts/tars-ctl.sh up

down:
	./scripts/tars-ctl.sh down

restart: build
	./scripts/tars-ctl.sh restart

status:
	./scripts/tars-ctl.sh status

logs:
	./scripts/tars-ctl.sh logs tars

clean:
	rm -rf $(BUILD_DIR)
