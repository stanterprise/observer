# Observer Documentation

This folder contains contributor and implementation documentation for Observer. The canonical source for end-user product guidance is the [Observer documentation website](https://observer.stanterprise.com/).

## Start here

- Project and contributor overview: [../README.md](../README.md)
- Build, test, and contribution setup: [../CONTRIBUTING.md](../CONTRIBUTING.md)
- Helm implementation and operator contract: [../DEPLOYMENT.md](../DEPLOYMENT.md)
- End-user getting started: [observer.stanterprise.com/docs/getting-started](https://observer.stanterprise.com/docs/getting-started/)

## Architecture

- Overview: [architecture/00-overview.md](architecture/00-overview.md)
- Components: [architecture/01-components.md](architecture/01-components.md)
- Data flow: [architecture/02-dataflow.md](architecture/02-dataflow.md)
- Deployment modes (AIO vs distributed): [architecture/03-modes.md](architecture/03-modes.md)
- Docker Compose details: [architecture/04-docker-compose.md](architecture/04-docker-compose.md)
- Dockerfiles: [architecture/05-dockerfile.md](architecture/05-dockerfile.md)
- Live-step buffer schema (MongoDB `live_steps`) and run-end barrier tables: [architecture/07-database-schema.md](architecture/07-database-schema.md)
- Partitioning decision (ADR 0001, fixed 64 partitions): [architecture/adr-0001-fixed-64-partitions.md](architecture/adr-0001-fixed-64-partitions.md)
- Roadmap / next steps: [architecture/10-next-steps.md](architecture/10-next-steps.md)
- Projects, Metrics and Scorecards contract, deployment and rollback: [projects-metrics-contract.md](projects-metrics-contract.md)

## Extending Observer

- Plugin development guide (reporters, storage drivers, API handlers, interceptors, event handlers): [PLUGIN_DEVELOPMENT.md](PLUGIN_DEVELOPMENT.md)

## Integrations

- Playwright reporter integration (user configuration): [observer.stanterprise.com/docs/integrations/playwright-reporter](https://observer.stanterprise.com/docs/integrations/playwright-reporter/)
- Reporter integration internals: [architecture/08-reporter-integration.md](architecture/08-reporter-integration.md)

## Operations and performance

- Processor runbook (scaling, rollout/rollback, run-end barriers, DLQ, metrics, alerts, troubleshooting): [PROCESSOR_RUNBOOK.md](PROCESSOR_RUNBOOK.md)
- Processor throughput (method, baseline, acceptance results): [PROCESSOR_THROUGHPUT.md](PROCESSOR_THROUGHPUT.md)
- Load and integrity harness: [../tests/loadgen/README.md](../tests/loadgen/README.md)

## Real-time (WebSocket)

- WebSocket endpoint and event format: [WEBSOCKET_IMPLEMENTATION.md](WEBSOCKET_IMPLEMENTATION.md)

## Web UI

- Web UI overview: [../web/README.md](../web/README.md)
- Local web development (Vite + backend): [../web/README-LOCAL-DEV.md](../web/README-LOCAL-DEV.md)
- Manual testing guide: [WEB_UI_TESTING.md](WEB_UI_TESTING.md)

## Testing

- Test suite guide: [../tests/README.md](../tests/README.md)
- Test report (coverage + notes): [TEST_REPORT.md](TEST_REPORT.md)

## CI/CD and build

- Build optimization (BuildKit/buildx): [BUILD_OPTIMIZATION.md](BUILD_OPTIMIZATION.md)
- GitHub Actions workflows: [GITHUB_ACTIONS_BUILDS.md](GITHUB_ACTIONS_BUILDS.md)
- Quick reference commands: [../BUILD_QUICK_REF.md](../BUILD_QUICK_REF.md)

## Helm release readiness

- Chart hardening checklist (release gate): [HELM_CHART_HARDENING_CHECKLIST.md](HELM_CHART_HARDENING_CHECKLIST.md)
- Detailed remediation plan: [HELM_CHART_REMEDIATION_PLAN.md](HELM_CHART_REMEDIATION_PLAN.md)
- Publish-readiness rubric: [HELM_CHART_PUBLISH_READINESS_RUBRIC.md](HELM_CHART_PUBLISH_READINESS_RUBRIC.md)

## InfoSec review

- [Distributed Kubernetes target-state security package](infosec/README.md):
  C4 diagrams, deployment/network boundaries, identity and public ingestion,
  data handling, hardening, threats, supply chain, operations, and assessment templates.
  These are expected capabilities; implementation assessment and approval are pending.

One-off homelab k3s deployment notes and the separate `observer-mcp` chart task
packets have been archived; see [archive/2026-09-copilot/](archive/2026-09-copilot/).

## Historical documents

Some older “status report” / “implementation summary” documents were generated during earlier Copilot-assisted work and are kept for archaeology only.

- Archive index: [archive/README.md](archive/README.md)
