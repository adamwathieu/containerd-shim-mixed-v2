BINARY := containerd-shim-mixed-v2
INSTALL_DIR ?= /usr/local/bin

.PHONY: build test install clean

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/$(BINARY) ./cmd/$(BINARY)

test:
	go test -v -race ./...

install: build
	install -m 0755 bin/$(BINARY) $(INSTALL_DIR)/$(BINARY)

clean:
	rm -rf bin/
