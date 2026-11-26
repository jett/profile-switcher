.PHONY: build install test clean

build:
	go build -o bin/ ./cmd/...

install:
	go install ./cmd/...

test:
	go vet ./...
	go test ./...

clean:
	rm -rf bin
