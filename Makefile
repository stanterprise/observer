.DEFAULT_GOAL := help
.PHONY: help bootstrap

help: ## Show bootstrap targets
	@printf "  %-16s %s\n" "bootstrap" "Install mise tools and locked web dependencies"

bootstrap: ## Install mise tools and locked web dependencies
	@command -v mise >/dev/null 2>&1 || { echo "Install mise first: https://mise.jdx.dev/getting-started.html" >&2; exit 1; }
	mise trust -y .
	mise install
	mise exec -- npm --prefix components/web ci
	mise exec -- hk install
