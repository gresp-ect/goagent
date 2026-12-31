BINARY := bin/goc
GOEXE := $(shell go env GOEXE)
HOME_DIR := $(if $(HOME),$(HOME),$(USERPROFILE))
INSTALL_DIR ?= $(if $(HOME_DIR),$(HOME_DIR)/.local/bin,$(shell go env GOBIN))

.PHONY: build install vet test clean

build:
	go build -trimpath -ldflags="-s -w" -o $(BINARY)$(GOEXE) .

install:
	go build -trimpath -ldflags="-s -w" -o "$(INSTALL_DIR)/goc$(GOEXE)" .

vet:
	go vet ./...

test:
	go test ./...

clean:
	rm -rf bin .gocode
