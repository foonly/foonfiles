PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin

export CGO_ENABLED := 0

.PHONY: build install uninstall test clean

build:
	go build -o foonfiles .

install: build
	install -Dm755 foonfiles $(DESTDIR)$(BINDIR)/foonfiles

uninstall:
	rm -f $(DESTDIR)$(BINDIR)/foonfiles

test:
	go test ./...

clean:
	rm -f foonfiles
