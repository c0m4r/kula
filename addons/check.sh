#!/usr/bin/env bash
# addons/check.sh - The full gate: govulncheck, gofmt, go vet, the tests with the
# race detector, golangci-lint. All of it must pass before a change is done.

set -e

usage() {
    echo "Usage: ./addons/check.sh [-v|--verbose]"
    echo ""
    echo "Options:"
    echo "  -v, --verbose  List every test, the skipped ones too (go test -v)"
    echo "  -h, --help     Show this help message"
}

test_flags=(-race)
for arg in "$@"; do
    case "$arg" in
        -v|--verbose) test_flags+=(-v) ;;
        -h|--help) usage; exit 0 ;;
        *) echo "Unknown option: $arg" >&2; usage >&2; exit 2 ;;
    esac
done

GREEN="\033[0;32m"
CYAN="\033[0;36m"
RED="\033[0;31m"
RESET="\033[0m"

cd "$(dirname "$0")/.."

# Runs a tool at the version and hashes pinned in addons/tools/, never one that
# is installed. Go fetches and builds it the first time, and keeps it.
pinned() { # NAME ARGS...
    go tool -modfile="addons/tools/$1.mod" "$@"
}

echo -e "${CYAN}Running govulncheck...${RESET}"
pinned govulncheck ./...

echo -e "${CYAN}Checking gofmt...${RESET}"
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
    echo -e "${RED}The following files need formatting (run: gofmt -w .):${RESET}"
    echo "$unformatted"
    exit 1
fi
echo "All files are properly formatted"

echo -e "${CYAN}Running go vet...${RESET}"
go vet ./...

echo -e "${CYAN}Running go test...${RESET}"
# Go repeats a package's last result until something its tests looked at
# changes. These tests of kula-scan start the real Kula and so look at all of
# it: in a run of their own, a change to Kula repeats them alone, not the rest
# of the scanner's. Every test is in exactly one of the two runs.
real_kula='^(TestScanJudgesTheRealKula|TestScanJudgesAKulaWithoutTheUI|TestWebSocketChecksFitInOneSlot)$'
go test "${test_flags[@]}" -skip "$real_kula" ./...
go test "${test_flags[@]}" -run "$real_kula" ./cmd/kula-scan

echo -e "${CYAN}Running golangci-lint...${RESET}"
pinned golangci-lint run ./...

echo -e "\n🎉 All checks ${GREEN}passed!${RESET}"
