#!/usr/bin/env bash
# Rebuilds the web panel's stylesheet from internal/panel/web/app.src.css.
# The compiled internal/panel/web/static/app.css is committed, so building
# Abr needs only Go; run this after changing templates or the source CSS.
# Pass --watch to rebuild on every change while working on the panel.
set -euo pipefail

cd "$(dirname "$0")/.."
# Tailwind resolves @import "tailwindcss" from the project's node_modules.
if [[ ! -d node_modules/tailwindcss || ! -d node_modules/@tailwindcss/cli ]]; then
  npm install --no-audit --no-fund
fi
mode=(--minify)
if [[ ${1:-} == --watch ]]; then
  mode=(--watch)
fi
node_modules/.bin/tailwindcss \
  --input internal/panel/web/app.src.css \
  --output internal/panel/web/static/app.css \
  "${mode[@]}"
