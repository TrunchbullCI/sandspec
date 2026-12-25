INSTANCE ?= simbox
GO ?= go

.PHONY: check test lima helper test-lima

check:
	$(GO) vet ./...
	GOOS=linux $(GO) vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)

# Runs anywhere; needs no sandbox.
test:
	$(GO) test -race ./...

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
