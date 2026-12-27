INSTANCE ?= simbox
GO ?= go

.PHONY: check test lima helper test-lima test-linux

check:
	$(GO) vet ./...
	GOOS=linux $(GO) vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)

# Runs anywhere; needs no sandbox. test-lima and test-linux run the tests that
# need root.
test:
	$(GO) test -race $$($(GO) list ./... | grep -vE "/(internal/box|isolation)$$")

# Creates the Linux VM on a Mac if needed and installs the helper in it.
lima:
	limactl list $(INSTANCE) >/dev/null 2>&1 || limactl create --tty=false --name=$(INSTANCE) lima/simbox.yaml
	test "$$(limactl list $(INSTANCE) --format '{{.Status}}')" = Running || limactl start --tty=false $(INSTANCE)
	$(MAKE) helper

helper:
	CGO_ENABLED=0 GOOS=linux $(GO) build -trimpath -ldflags=-s -o bin/linux/simbox ./cmd/simbox
	limactl copy bin/linux/simbox $(INSTANCE):/tmp/simbox
	limactl shell --workdir / $(INSTANCE) sudo install -m 0755 /tmp/simbox /usr/local/bin/simbox

# Runs the Linux tests inside the VM.
test-lima: helper
	CGO_ENABLED=0 GOOS=linux $(GO) test -c -o bin/linux/ ./internal/box ./isolation
	limactl copy bin/linux/box.test bin/linux/isolation.test $(INSTANCE):/tmp/
	limactl shell --workdir /tmp $(INSTANCE) sudo /tmp/box.test -test.v
	limactl shell --workdir /tmp $(INSTANCE) sudo /tmp/isolation.test -test.v

# Runs the same tests on this machine. Only for a throwaway Linux VM.
test-linux:
	mkdir -p bin/linux
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags=-s -o bin/linux/simbox ./cmd/simbox
	CGO_ENABLED=0 $(GO) test -c -o bin/linux/ ./internal/box ./isolation
	sudo install -m 0755 bin/linux/simbox /usr/local/bin/simbox
	sudo bin/linux/box.test -test.v
	sudo bin/linux/isolation.test -test.v
