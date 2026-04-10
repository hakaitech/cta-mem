VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -ldflags "-X cta-mem/cmd.Version=$(VERSION)"
BIN := cta-mem
INSTALL_DIR := $(HOME)/sandbox/bin

.PHONY: build install clean test

build:
	go build $(LDFLAGS) -o $(BIN) .

install: build
	cp $(BIN) $(INSTALL_DIR)/$(BIN)
	@echo "Installed $(INSTALL_DIR)/$(BIN) ($(VERSION))"

clean:
	rm -f $(BIN)

test:
	go vet ./...
