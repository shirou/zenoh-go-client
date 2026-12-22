.PHONY: all build test vet fmt lint vuln clean interop interop-stress interop-fault interop-chain interop-certs interop-certs-clean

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

vet:
	go vet ./...

fmt:
	gofmt -w .

# golangci-lint covers go vet and staticcheck. gofmt runs on its own because
# golangci-lint skips files that are not built for the host, such as ws_js.go.
# golangci-lint has its own mod file so that its dependencies stay out of
# go.mod. Update it with:
#   go get -tool -modfile=golangci-lint.mod github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest
lint:
	@test -z "$$(gofmt -l .)" || ( echo "Code is not formatted. Run 'make fmt'"; exit 1 )
	go tool -modfile=golangci-lint.mod golangci-lint run ./...

# Reports known vulnerabilities that this module can reach, including those
# in the standard library of the Go version in use. Its own mod file is for
# the same reason as golangci-lint's. Update it with:
#   go get -tool -modfile=govulncheck.mod golang.org/x/vuln/cmd/govulncheck@latest
vuln:
	go tool -modfile=govulncheck.mod govulncheck -tags zenoh_unstable ./...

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
# the default compose; ~minutes scale, not for every-commit CI.
interop-stress: interop-up
	go test -race -tags "interop stress" -count=1 -timeout 30m -v ./tests/interop/... ./tests/stress/...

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
