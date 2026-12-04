# Go needs nothing from here: web/dist is committed, so `go build ./...` works without Node.
.PHONY: ui ui-e2e

# Rebuild the web UI into web/dist. Commit the result; CI fails when it differs.
ui:
	cd web && npm ci && npm run typecheck && npm run build

# The web UI end-to-end test: a real server and agent on Docker, driven by Playwright.
ui-e2e:
	web/e2e/run.sh
