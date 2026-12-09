# filharmony-common: the shared library and the fhctl CLI.

.PHONY: all test clean

all:
	@mkdir -p bin
	@if [ -d cmd/fhctl ]; then go build -o bin/fhctl ./cmd/fhctl; fi

# test builds nothing into bin/: a running miner may be using it.
test:
	go vet ./...
	go test -race -timeout 30m ./...

clean:
	rm -rf bin
