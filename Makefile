BINARY := bin/jtao-bridge

.PHONY: build test test-race install clean

build:
	CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o $(BINARY) ./cmd/jtao-bridge

test:
	go test ./...

test-race:
	go test -race ./...

install: build
	mkdir -p $${HOME}/.local/bin
	rm -f $${HOME}/.local/bin/jtao-bridge
	cp $(BINARY) $${HOME}/.local/bin/jtao-bridge

clean:
	rm -rf bin/
