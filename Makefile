.PHONY: build dist test run vet lint clean measure measure-runner bench perf-check

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
STATICCHECK := v0.8.2
PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

# One binary is both the server (`frg serve`) and the runner (`frg runner`).
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/frg ./cmd/frg

# Cross-compile for every platform in PLATFORMS into dist/.
dist:
	@mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		echo "dist/frg-$$os-$$arch$$ext"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="$(LDFLAGS)" \
			-o dist/frg-$$os-$$arch$$ext ./cmd/frg || exit 1; \
	done

test:
	go test ./...

vet:
	go vet ./...

# Formatting, vet and staticcheck; CI runs this too.
lint: vet
	@out=$$(gofmt -l cmd internal); [ -z "$$out" ] || { echo "not formatted (run gofmt -w):"; echo "$$out"; exit 1; }
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK) ./...

# Startup time, idle memory and idle CPU of a minimal server (Linux).
# Settings: RUNS, IDLE, REPOS, WEB, METRICS (see scripts/measure-idle.sh).
measure:
	scripts/measure-idle.sh

# Separate server vs. runner RSS and idle CPU measurement (Linux).
# Settings: RUNNERS, IDLE, EXECUTOR (see scripts/measure-runner.sh).
measure-runner:
	scripts/measure-runner.sh

# Reproducible Go benchmark suite (see scripts/perf-bench.sh).
bench:
	scripts/perf-bench.sh

# Run benchmarks and compare against the architecture's recorded baseline JSON.
perf-check:
	BASELINE=docs/perf-baselines/linux-$$(go env GOARCH).json scripts/perf-bench.sh

run: build
	./bin/frg serve

clean:
	rm -rf bin dist
