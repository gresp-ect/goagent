BINARY := bin/goc

.PHONY: build vet test demo clean

build:
	go build -o $(BINARY) .

vet:
	go vet ./...

test:
	go test ./...

demo: build
	$(BINARY) demo

clean:
	rm -rf bin .gocode
