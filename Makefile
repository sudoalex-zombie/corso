# LibreArca build. `make dist` produces a release tarball for the installer.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GOOS    ?= linux
GOARCH  ?= amd64
OUT     := dist
PKG     := librearca-$(VERSION)-$(GOOS)-$(GOARCH)

ENGINE_LDFLAGS := -s -w -X github.com/sudoalex-zombie/corso/src/internal/version.Version=$(VERSION)
SERVER_LDFLAGS := -s -w -X github.com/sudoalex-zombie/corso/server/internal/product.Version=$(VERSION)

.PHONY: all web engine server test dist clean

all: engine server

web:
	cd server/web && npm ci --no-audit --no-fund && npm run build

engine:
	cd src && CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags "$(ENGINE_LDFLAGS)" -o ../$(OUT)/$(PKG)/librearca-engine .

server: web
	cd server && CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags "$(SERVER_LDFLAGS)" -o ../$(OUT)/$(PKG)/librearca ./cmd/librearca

test:
	cd server && go vet ./... && go test ./...
	cd src && go test ./...

dist: engine server
	mkdir -p $(OUT)/$(PKG)/deploy
	cp deploy/install.sh $(OUT)/$(PKG)/
	cp deploy/librearca.service deploy/librearca.logrotate $(OUT)/$(PKG)/deploy/
	cp LICENSE README.md $(OUT)/$(PKG)/
	tar -C $(OUT) -czf $(OUT)/$(PKG).tar.gz $(PKG)
	cd $(OUT) && sha256sum $(PKG).tar.gz > $(PKG).tar.gz.sha256
	@echo "built $(OUT)/$(PKG).tar.gz"

clean:
	rm -rf $(OUT)
