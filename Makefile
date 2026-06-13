# hackrf-logger — build, test, run.
#
# Single binary:
#   hackrf-logger (cmd/hackrf-logger) — the RF capture system; needs cgo + libhackrf:
#                   macOS:  brew install hackrf
#                   Linux:  sudo apt-get install libhackrf-dev pkg-config

LOGGER    := hackrf-logger
GOFLAGS   :=
export CGO_ENABLED := 1

.PHONY: all build test vet fmt fmtcheck run clean install tidy

all: fmtcheck vet test build

build:
	go build $(GOFLAGS) -o $(LOGGER) ./cmd/hackrf-logger

# Hardware tests self-skip without a HackRF. Set HACKRF_HARDWARE=1 to require one.
test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmtcheck:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then echo "Needs gofmt:"; echo "$$unformatted"; exit 1; fi

# Run a live capture against an attached HackRF (Ctrl-C to stop).
run: build
	./$(LOGGER)

tidy:
	go mod tidy

install: build
	install -m 0755 $(LOGGER) /usr/local/bin/$(LOGGER)

clean:
	rm -f $(LOGGER)
	rm -rf dist
