BIN     := supervisord_exporter
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test vet run clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) .

test:
	go test -race -cover ./...

vet:
	go vet ./...

run: build
	./$(BIN)

clean:
	rm -f $(BIN)
