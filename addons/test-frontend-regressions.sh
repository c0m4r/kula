#!/usr/bin/env bash

set -e

GREEN="\033[0;32m"
CYAN="\033[0;36m"
RESET="\033[0m"

cd "$(dirname "$0")/.."

if command -v node &>/dev/null && { [ -n "${KULA_CHROMIUM:-}" ] || command -v chromium &>/dev/null || command -v chromium-browser &>/dev/null || command -v google-chrome &>/dev/null || command -v google-chrome-stable &>/dev/null; }; then
    echo -e "${CYAN}Running frontend browser regressions...${RESET}"
    node --experimental-websocket internal/web/testdata/history_dashboard_test.mjs
    node --experimental-websocket internal/web/testdata/history_performance_test.mjs
    # Builds kula with the Go toolchain unless KULA_BINARY names a binary.
    node --experimental-websocket internal/web/testdata/live_dashboard_test.mjs
    node --experimental-websocket internal/web/testdata/session_expiry_test.mjs
    node --experimental-websocket internal/web/testdata/ai_panel_test.mjs
    # Builds kula-hub too, unless KULA_HUB_BINARY names a binary.
    node --experimental-websocket internal/hub/testdata/hub_test.mjs
else
    echo -e "${CYAN}Skipping frontend browser regressions (Node.js or Chromium/Chrome not installed)${RESET}"
fi

echo -e "\n🎉 All checks ${GREEN}passed!${RESET}"
