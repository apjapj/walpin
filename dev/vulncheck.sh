#!/usr/bin/env bash
# Runs govulncheck on walpin in the development container, with the Go version walpin is built with.
# It installs the tool into .cache/bin on first use (a download from the Go module proxy) and asks
# vuln.go.dev for the current list. Exit 0: nothing that walpin calls is known to be vulnerable.
set -euo pipefail
cd "$(dirname "$0")/.."
exec dev/run.sh sh -c 'GOBIN=/src/.cache/bin go install golang.org/x/vuln/cmd/govulncheck@latest && go version && /src/.cache/bin/govulncheck ./...'
