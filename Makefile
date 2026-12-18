.DEFAULT_GOAL := help
.PHONY: help bootstrap dev

help: ## Show development targets
	@printf "  %-16s %s\n" "bootstrap" "Install mise tools, local env and web dependencies"
	@printf "  %-16s %s\n" "dev" "Start local infrastructure and Go services"

bootstrap: ## Install mise tools, local env and web dependencies
	@command -v mise >/dev/null 2>&1 || { echo "Install mise first: https://mise.jdx.dev/getting-started.html" >&2; exit 1; }
	mise trust -y .
	mise install --locked --monorepo
	@test -f .env || cp .env.example .env
	mise run //components/web:install
	mise exec -- hk install

dev: ## Start local infrastructure and Go services
	mise run dev:up
