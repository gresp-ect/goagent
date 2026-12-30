BINARY := bin/goc

.PHONY: build vet test clean

build:
	go build -trimpath -ldflags="-s -w" -o $(BINARY) .

vet:
	go vet ./...

test:
	go test ./...

clean:
	rm -rf bin .gocode
