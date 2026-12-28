#!/usr/bin/env bash

set -e

GREEN="\033[0;32m"
CYAN="\033[0;36m"
RED="\033[0;31m"
RESET="\033[0m"

cd "$(dirname "$0")/.."

has_browser() {
    [ -n "${KULA_CHROMIUM:-}" ] && return
    local name
    for name in chromium chromium-browser google-chrome google-chrome-stable; do
        command -v "$name" &>/dev/null && return
    done
    return 1
}

# Without them nothing here can run, which is not a pass.
missing=()
command -v node &>/dev/null || missing+=("Node.js")
has_browser || missing+=("Chromium/Chrome (or KULA_CHROMIUM)")
if [ ${#missing[@]} -gt 0 ]; then
    echo -e "${RED}No browser regression was run. Not found:${RESET}" >&2
    printf '  %s\n' "${missing[@]}" >&2
    exit 1
fi

echo -e "${CYAN}Running frontend browser regressions...${RESET}"
node --experimental-websocket internal/web/testdata/history_dashboard_test.mjs
node --experimental-websocket internal/web/testdata/history_performance_test.mjs
# Builds kula with the Go toolchain unless KULA_BINARY names a binary.
node --experimental-websocket internal/web/testdata/live_dashboard_test.mjs
node --experimental-websocket internal/web/testdata/session_expiry_test.mjs
node --experimental-websocket internal/web/testdata/ai_panel_test.mjs
# Builds kula-hub too, unless KULA_HUB_BINARY names a binary.
node --experimental-websocket internal/hub/testdata/hub_test.mjs

echo -e "\n🎉 All browser regressions ${GREEN}passed!${RESET}"
