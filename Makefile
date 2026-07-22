.PHONY: build run test clean fmt fmt-check vet check

build:
	go build -o bin/balaur ./cmd/server

run:
	go run ./cmd/server

test:
	go test ./... -v

fmt:
	gofmt -w .

# fmt-check fails (non-zero) if any file is not gofmt-clean, without modifying
# files. Suitable for a pre-commit hook or CI step.
fmt-check:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "These files need gofmt (run 'make fmt'):"; echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	go vet ./...

# check is the pre-merge gate: formatting, vet, and tests must all pass.
check: fmt-check vet test

clean:
	rm -rf bin/
