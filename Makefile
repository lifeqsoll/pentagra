.PHONY: test build run fmt vet clean

test:
	./scripts/go.sh test ./... -count=1

build:
	./scripts/go.sh build -trimpath -o bin/penta ./cmd/penta

run:
	./scripts/go.sh run ./cmd/penta

fmt:
	./scripts/go.sh fmt ./...

vet:
	./scripts/go.sh vet ./...

clean:
	rm -rf bin
