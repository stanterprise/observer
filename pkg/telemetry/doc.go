// Package telemetry instruments the Observer services with OpenTelemetry
// metrics. It serves them to Prometheus on /metrics, pushes them to an
// OpenTelemetry collector over OTLP, and serves the /healthz and /readyz
// endpoints that Kubernetes and Docker Compose probe.
//
// The package is a library: nothing starts until a service calls Setup. The
// typed metric helpers (Processor, Ingestion, MongoPoolMonitor,
// RegisterPostgresPool) and the readiness registry can be used from anywhere at
// any time. Before Setup and after Shutdown the helpers record nothing and cost
// a few atomic operations, so code can be instrumented without knowing whether
// the process runs with telemetry.
//
// # Usage
//
// A service calls Setup at startup and Shutdown on exit. Setup returns an error
// if the metrics port is taken or the OTLP configuration is invalid; the
// caller decides whether that is fatal.
//
//	tel, err := telemetry.Setup(ctx, telemetry.ConfigFromEnv("observer-processor"))
//	if err != nil {
//		logger.Error("telemetry is disabled", "error", err)
//	} else {
//		defer func() {
//			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
//			defer cancel()
//			if err := tel.Shutdown(ctx); err != nil {
//				logger.Warn("telemetry shutdown", "error", err)
//			}
//		}()
//	}
//
// Dependencies report their health and their pools, and the hot paths record
// their outcomes:
//
//	telemetry.AddReadinessCheck("mongodb", func(ctx context.Context) error {
//		return mongoClient.Ping(ctx, nil)
//	})
//	telemetry.RegisterPostgresPool("main", sqlDB)
//	clientOptions.SetPoolMonitor(telemetry.MongoPoolMonitor())
//
//	started := time.Now()
//	err := handle(msg)
//	telemetry.Processor().MessageHandled(eventType, telemetry.ResultOK, time.Since(started))
//
// When graceful shutdown starts, call SetDraining before stopping the work:
// /readyz then fails at once, so the orchestrator stops sending traffic while
// the in-flight work drains.
//
// # HTTP endpoints
//
// The server listens on METRICS_PORT (Config.MetricsAddr):
//
//   - /metrics serves the metrics below in the Prometheus text format, together
//     with the Go runtime and process collectors and a target_info series that
//     carries the resource (service_name, service_version).
//   - /healthz is the liveness probe. It answers 200 as long as the process
//     serves HTTP.
//   - /readyz is the readiness probe. It answers 200 {"status":"ok"} while every
//     check registered with AddReadinessCheck passes, and 503
//     {"status":"unavailable","failures":{"name":"reason"}} otherwise. After
//     SetDraining it answers 503 {"status":"draining"}. The checks run in
//     parallel, each with a 2s timeout, and their result is cached for a
//     second, so that probes cannot overload a dependency.
//
// # Environment
//
// ConfigFromEnv and Setup read these variables:
//
//   - METRICS_PORT: the port of the HTTP server, 9090 when unset or empty. "0"
//     picks a free port (see Telemetry.Addr); "off", "false", "none",
//     "disabled" and "-1" disable the server; a host:port value is used as is.
//   - OTEL_SERVICE_NAME: the service.name resource attribute; it takes
//     precedence over the name passed to ConfigFromEnv.
//   - OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, OTEL_EXPORTER_OTLP_ENDPOINT: enable
//     the OTLP exporter; the metrics-specific variable wins. Without either, no
//     OTLP exporter is created. The value is an http:// or https:// URL or a
//     bare host:port. Over OTLP/HTTP the general variable is a base URL to which
//     /v1/metrics is appended, the metrics-specific one is used as it is.
//   - OTEL_EXPORTER_OTLP_METRICS_PROTOCOL, OTEL_EXPORTER_OTLP_PROTOCOL: grpc
//     (the default) or http/protobuf; Setup rejects anything else.
//   - OTEL_METRIC_EXPORT_INTERVAL: the OTLP export interval in milliseconds,
//     15000 by default.
//   - OTEL_EXPORTER_OTLP_HEADERS, _TIMEOUT, _COMPRESSION, _INSECURE,
//     _CERTIFICATE, _CLIENT_CERTIFICATE and _CLIENT_KEY, each also with a
//     _METRICS_ infix, and OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE:
//     handled by the OTLP exporters as the OpenTelemetry specification
//     describes. A bare host:port endpoint uses TLS unless
//     OTEL_EXPORTER_OTLP_INSECURE is true; an http:// URL never does.
//   - OTEL_RESOURCE_ATTRIBUTES: further resource attributes. service.name and
//     service.version from Config take precedence.
//
// # Metrics
//
// The tables list the names as Prometheus serves them. Over OTLP the same
// instruments carry the OpenTelemetry names, without the _total suffix of
// counters and the _seconds suffix of histograms with the unit s (for example
// observer_processor_messages and observer_processor_handler_duration);
// backends that turn OTLP metrics into Prometheus names derive the names below
// again.
//
// Processor, see ProcessorMetrics:
//
//	observer_processor_messages_total{type,result}              counter    messages handled; result is ok, nak, dlq, term or skipped
//	observer_processor_handler_duration_seconds{type}           histogram  time spent in the handler, 1ms to 30s
//	observer_processor_inflight_handlers                        gauge      handlers running now
//	observer_processor_workers                                  gauge      configured handler slots
//	observer_processor_event_age_seconds{type}                  histogram  now minus the envelope timestamp when handling starts, to 1h
//	observer_processor_pending_messages{partition}              gauge      messages not yet delivered; partition -1 is the legacy consumer
//	observer_processor_ack_pending_messages{partition}          gauge      messages delivered and not yet acknowledged
//	observer_processor_redeliveries_total{type}                 counter    messages delivered more than once
//	observer_processor_naks_total{type,class}                   counter    negative acknowledgements; class is data or infra
//	observer_processor_dlq_total{type,reason}                   counter    dead-lettered messages; reason is permanent or exhausted
//	observer_processor_late_events_total{type}                  counter    events that arrived after their run's barrier finalized
//	observer_processor_partition_mismatch_total{type}           counter    messages whose key hashes to another partition
//	observer_processor_barrier_pending                          gauge      run-end barriers not finalized yet
//	observer_processor_barrier_finalized_total{partial}         counter    finalized barriers; partial is true or false
//	observer_processor_stats_recompute_duration_seconds         histogram  time to recompute the statistics of a run
//	observer_processor_stats_recompute_total{result}            counter    recomputations; result is ok or error
//	observer_processor_stats_dirty_runs                         gauge      runs waiting for a statistics recomputation
//	observer_processor_mongo_op_duration_seconds{op}            histogram  MongoDB operation time
//	observer_processor_mongo_ops_total{op,result}               counter    MongoDB operations; result is ok or error
//	observer_processor_flush_steps                              histogram  steps written per flush
//	observer_processor_flush_bytes                              histogram  bytes written per flush
//	observer_processor_flush_duration_seconds                   histogram  time per flush
//	observer_processor_heavy_flush_waiters                      gauge      flushes waiting for a heavy-flush slot
//	observer_processor_pg_op_duration_seconds{op}               histogram  PostgreSQL statement or transaction time
//
// Ingestion, see IngestionMetrics:
//
//	observer_ingestion_publish_duration_seconds{type}           histogram  time to publish to the broker, 1ms to 2s
//	observer_ingestion_publish_total{type,result}               counter    publishes; result is ok, duplicate or error
//	observer_ingestion_runend_fanout_duration_seconds           histogram  time to publish a run-end marker to every partition
//	observer_ingestion_inflight_requests                        gauge      requests being served
//
// PostgreSQL pools, see RegisterPostgresPool; pool is the name passed to it and
// the values are the database/sql DBStats of the pool:
//
//	observer_postgres_pool_open_connections{pool}               gauge      established connections, in use and idle
//	observer_postgres_pool_in_use_connections{pool}             gauge      connections in use
//	observer_postgres_pool_idle_connections{pool}               gauge      idle connections
//	observer_postgres_pool_max_open_connections{pool}           gauge      configured limit, 0 is unlimited
//	observer_postgres_pool_wait_count_total{pool}               counter    requests that had to wait for a connection
//	observer_postgres_pool_wait_duration_seconds_total{pool}    counter    total time spent waiting for a connection
//
// MongoDB pools, see MongoPoolMonitor; pool is "mongodb" unless
// MongoPoolMonitorFor names it:
//
//	observer_mongodb_pool_open_connections{pool}                gauge      established connections: created minus closed
//	observer_mongodb_pool_in_use_connections{pool}              gauge      connections checked out
//	observer_mongodb_pool_idle_connections{pool}                gauge      open connections that are not checked out
//	observer_mongodb_pool_pending_checkouts{pool}               gauge      checkouts waiting for a connection
//	observer_mongodb_pool_connections_created_total{pool}       counter    connections created
//	observer_mongodb_pool_connections_closed_total{pool,reason} counter    reason is idle, stale, pool_closed, conn_error, error or other
//	observer_mongodb_pool_checkout_failures_total{pool,reason}  counter    reason is timeout (wait queue), pool_closed, conn_error or other
//	observer_mongodb_pool_checkout_duration_seconds{pool}       histogram  time to check a connection out
//
// # Labels
//
// The type and op labels carry values chosen by the caller, such as event types
// and operation names. A metric accepts at most 128 distinct values of such a
// label, each at most 128 bytes long; further values are reported as "other"
// and an empty value as "unknown", so that input derived from untrusted data
// cannot create time series without bound. The closed-set labels (result,
// class, reason, partial) report values outside their set as "other". The
// partition label is a partition number from -1 (the legacy consumer) to
// MaxPartitions-1; other partitions are ignored.
//
// # Gauges
//
// The gauges that the process sets itself (workers, inflight handlers, barrier
// and statistics backlog, heavy-flush waiters, inflight requests) are reported
// once something has written them. A service that never calls
// ProcessorMetrics.SetBarrierPending therefore does not export a misleading
// zero. ProcessorMetrics.SetWorkers also starts the inflight handlers gauge, so
// that an idle processor reports 0 handlers rather than none. The lag of a
// partition is reported from the last ProcessorMetrics.SetPartitionLag until
// ProcessorMetrics.ClearPartitionLag removes it.
//
// # Lifecycle
//
// Setup is idempotent: while a Telemetry is running, further calls return it and
// ignore their configuration, so that the services of an all-in-one process
// share one set of metrics and one HTTP server. Shutdown flushes the OTLP
// exporter and stops the HTTP server, bounded by its context and in any case by
// ten seconds; afterwards Setup starts a new instance. Setup does not replace
// the global OpenTelemetry meter provider: Telemetry.MeterProvider returns the
// provider to instrument other libraries.
package telemetry
