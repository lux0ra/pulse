VERSION ?= 1.6.0
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo local)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)

.PHONY: build build-lite build-all test bench clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o pulse ./cmd/pulse

build-lite:
	CGO_ENABLED=0 go build -trimpath -tags no_tui -ldflags="$(LDFLAGS)" -o pulse-lite ./cmd/pulse

build-all:
	@mkdir -p dist
	CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/pulse_$(VERSION)_darwin_arm64      ./cmd/pulse
	CGO_ENABLED=0 GOOS=darwin  GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/pulse_$(VERSION)_darwin_amd64      ./cmd/pulse
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/pulse_$(VERSION)_linux_arm64       ./cmd/pulse
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/pulse_$(VERSION)_linux_amd64       ./cmd/pulse
	CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/pulse_$(VERSION)_windows_arm64.exe ./cmd/pulse
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/pulse_$(VERSION)_windows_amd64.exe ./cmd/pulse
	@cd dist && shasum -a 256 pulse_$(VERSION)_* > checksums.txt
	@ls -lh dist/

test:
	go vet ./...
	go test -race ./...

bench: build build-lite
	go run ./bench -pulse ./pulse -lite ./pulse-lite -enforce

clean:
	rm -rf pulse pulse.exe pulse-lite dist
