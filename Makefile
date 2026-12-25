.PHONY: all build test test-js test-tinygo vet fmt lint vuln clean interop interop-js-test interop-stress interop-fault interop-chain interop-certs interop-certs-clean

# Build tag conventions for tests/interop/:
#   interop           — default interop suite, runs against default compose
#   interop_multicast — Scout / multicast-enabled scenarios
#   stress            — scale / large payload / high-rate; opt-in, nightly CI
#   fault             — toxiproxy fault injection; opt-in
#   chain             — two-router topology; opt-in

all: build test

build:
	go build ./...

test:
	go test -race ./...
	go test -race -tags zenoh_unstable ./zenoh/...

# js/wasm tests, run by Node.js. env -i because Go's js runtime refuses to
# start with a large environment.
GO_TEST_JS = env -i HOME="$$HOME" PATH="$$PATH:$$(go env GOROOT)/lib/wasm" GOOS=js GOARCH=wasm go test

test-js:
	GOOS=js GOARCH=wasm go vet -tags interop ./...
	$(GO_TEST_JS) -count=1 -run WSJS -v ./internal/link

# TinyGo runs from its Docker image; set TINYGO=tinygo to use an installed one.
TINYGO_IMAGE := tinygo/tinygo:0.45.0@sha256:55310a4043437608fe15e75b8dfbd4df2681664e9d563b38d3e9d60f138a1353
TINYGO_CACHE := $(HOME)/.cache/zenoh-go-client-tinygo
TINYGO = docker run --rm -u "$$(id -u):$$(id -g)" -e GOTOOLCHAIN=local \
	-v "$(TINYGO_CACHE):/cache" -e XDG_CACHE_HOME=/cache -e HOME=/tmp \
	-v "$$(go env GOMODCACHE):/gomodcache:ro" -e GOMODCACHE=/gomodcache \
	-v "$(CURDIR):/src" -w /src $(TINYGO_IMAGE) tinygo
TINYGO_GUESTS := hosted riscv-qemu pico2-w esp32-coreboard-v2

# Builds a program with TinyGo and lets it talk to this client over TCP and
# serial lines. The build without an operating system gets little memory, so
# that a session keeps fitting a microcontroller; its test is skipped without
# qemu-system-riscv32. The programs for real boards are built, but not run. Use
# -j to build in parallel.
test-tinygo: $(TINYGO_GUESTS:%=tinygo-guest-%)
	go test -race -tags tinygo_guest -count=1 -timeout 2m -v ./tests/tinygo

.PHONY: $(TINYGO_GUESTS:%=tinygo-guest-%)
$(TINYGO_GUESTS:%=tinygo-guest-%): tinygo-guest-%:
	go mod download
	mkdir -p tests/tinygo/bin $(TINYGO_CACHE)
	$(TINYGO) build $(if $(filter hosted,$*),,-target=$(if $(filter riscv-qemu,$*),tests/tinygo/small.json,$*)) -size=short -o tests/tinygo/bin/$*$(if $(filter hosted riscv-qemu,$*),,.elf) ./$(if $(filter hosted riscv-qemu,$*),tests/tinygo/guest,examples/z_put)

vet:
	go vet ./...

fmt:
	gofmt -w .

# golangci-lint covers go vet and staticcheck. gofmt runs on its own because
# golangci-lint skips files that are not built for the host, such as ws_js.go.
# The modules under tools/ keep the dependencies of the tools out of go.mod.
# Dependabot updates them.
lint:
	@test -z "$$(gofmt -l .)" || ( echo "Code is not formatted. Run 'make fmt'"; exit 1 )
	go tool -modfile=tools/golangci-lint/go.mod golangci-lint run ./...

# Reports known vulnerabilities that this module can reach, including those
# in the standard library of the Go version in use.
vuln:
	go tool -modfile=tools/govulncheck/go.mod govulncheck -tags zenoh_unstable ./...

clean:
	go clean ./...

# Test PKI for zenohd's TLS listener, generated only when a file is
# missing (an interrupted run, a stray rm), which replaces the whole set.
# zenohd reads the files at startup, so both regenerating and cleaning
# stop it first; otherwise it would keep serving certificates the tests
# no longer trust.
INTEROP_CERTS := tests/interop/certs
INTEROP_CERT_FILES := ca.pem server-cert.pem server-key.pem client-cert.pem client-key.pem

interop-certs:
	@for f in $(INTEROP_CERT_FILES); do \
		test -f $(INTEROP_CERTS)/$$f || { \
			$(MAKE) --no-print-directory interop-down && \
			go run ./tests/interop/gencerts $(INTEROP_CERTS) && exit 0; exit 1; }; \
	done

interop-certs-clean: interop-down
	rm -rf $(INTEROP_CERTS)

# Bring up zenohd + python for interop tests. tests/interop/sock is
# created here so the bind mount is not a root-owned directory docker
# made.
interop-up: interop-certs
	mkdir -p tests/interop/sock
	docker compose -f tests/docker-compose.yml up -d --build --wait

interop-down:
	docker compose -f tests/docker-compose.yml down

interop-test: interop-up
	go test -race -tags interop -count=1 -v ./tests/interop/...

# A js/wasm client against zenohd's WebSocket listener. Needs Node.js 22 or
# later for its WebSocket.
interop-js-test: interop-up
	$(GO_TEST_JS) -tags interop -count=1 -timeout 1m -run JSWasm -v ./tests/interop

# Peer mode without a router: the Python container dials the Go peer on the
# host, for which the override adds a route. The python service depends on
# zenohd, so that runs too.
interop-peer-test: interop-certs
	mkdir -p tests/interop/sock
	docker compose -f tests/docker-compose.yml -f tests/docker-compose.peer.yml up -d --build --wait
	ZENOH_PEER_INTEROP=1 go test -race -tags interop -count=1 -timeout 2m -run 'Peer' -v ./tests/interop/...

# Multicast-enabled zenohd (host networking, Linux only) for Scout
# tests and peer-multicast pub/sub interop. The compose file also
# brings up a host-networked Python sidecar that the multicast pub/sub
# interop test drives via `docker compose exec`.
interop-multicast-up:
	docker compose -f tests/docker-compose.multicast.yml up -d --build --wait

interop-multicast-down:
	docker compose -f tests/docker-compose.multicast.yml down

interop-multicast-test: interop-multicast-up
	go test -race -tags interop_multicast -count=1 -v ./tests/interop/...

# Stress suite: large payloads, 100+ entities, high-rate publish. Runs on
# the default compose; ~minutes scale, not for every-commit CI. The second
# run is for the tests that are too slow under -race.
interop-stress: interop-up
	go test -race -tags "interop stress" -count=1 -timeout 30m -v ./tests/interop/... ./tests/stress/...
	go test -tags "interop stress" -count=1 -timeout 5m -run Stress -v ./tests/interop/...

# Fault-injection suite: toxiproxy-driven latency / bandwidth / half-open
# / unreachable scenarios. Uses its own compose (zenohd + toxiproxy).
interop-fault-up:
	docker compose -f tests/docker-compose.fault.yml up -d --build --wait

interop-fault-down:
	docker compose -f tests/docker-compose.fault.yml down

interop-fault-test: interop-fault-up
	go test -race -tags "interop fault" -count=1 -timeout 10m -run 'Fault' -v ./tests/interop/...

# Two-router chain suite: pub/sub/get and alias resolution across
# zenohd1 → zenohd2.
interop-chain-up:
	docker compose -f tests/docker-compose.chain.yml up -d --build --wait

interop-chain-down:
	docker compose -f tests/docker-compose.chain.yml down

interop-chain-test: interop-chain-up
	go test -race -tags "interop chain" -count=1 -timeout 5m -run 'Chain' -v ./tests/interop/...
