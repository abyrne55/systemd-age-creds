.PHONY: build build-all test clean install

VERSION ?= dev
LDFLAGS := -ldflags="-X main.Version=$(VERSION)"

# Default - native platform
build:
	go build $(LDFLAGS)

# Native build only - cross-compilation handled by CI matrix

# Local installation (Linux)
install: build
	sudo install -m 755 systemd-age-creds /usr/local/bin/systemd-age-creds
	sudo mkdir -p /etc/systemd/system
	sudo cp systemd/systemd-age-creds.socket /etc/systemd/system/
	# The unit expects the RPM's /usr/bin path
	sed 's|^ExecStart=/usr/bin/|ExecStart=/usr/local/bin/|' systemd/systemd-age-creds.service \
		| sudo tee /etc/systemd/system/systemd-age-creds.service >/dev/null
	sudo systemctl daemon-reload

test:
	go test -v ./...

clean:
	rm -f systemd-age-creds systemd-age-creds-*
	go clean
