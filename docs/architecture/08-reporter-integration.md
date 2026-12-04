# Reporter Integration

## Playwright Reporter

The available reporter is the published [`@stanterprise/playwright-reporter`](https://www.npmjs.com/package/@stanterprise/playwright-reporter). It uses a gRPC client generated from the shared protobuf definitions.

It reports event families for:

- RunStarted / RunFinished
- TestStarted / TestFinished
- StepStarted / StepFinished
- AttachmentAdded

Current reporter configuration uses `grpcAddress`:

```typescript
reporter: [
  ["@stanterprise/playwright-reporter", { grpcAddress: "localhost:50051" }],
];
```

The reporter supports retries with exponential backoff, attachment handling, sharding metadata, and custom run metadata. See the [public reporter guide](https://observer.stanterprise.com/docs/integrations/playwright-reporter/) for the full current option list.

## Event Delivery

- Events are sent over gRPC to ingestion and published to NATS JetStream.
- The reporter retries transient gRPC failures with exponential backoff.
- Attachments are handled by the reporter and stored through the configured local or S3-compatible storage driver.
- Earlier design notes specified 64–256 KB attachment chunks and a local spillover queue when the broker is offline. Those details are not guaranteed by the current reporter contract.

## Ordering and Delivery Contract (for reporter authors)

The processor relies on these assumptions. They are **verified only for the Playwright reporter**; the pytest and Mocha reporters have not been checked against them.

- **Sequential per source.** A reporter sends its events one at a time, in order, and awaits each RPC (or its final failure) before sending the next. Ordering across the events of one test is then preserved end to end (one partition per test, `MaxAckPending=1`).
- **Duplicates are possible.** Retrying a call after a timeout can deliver an event twice. Identical retries are de-duplicated by JetStream through `Nats-Msg-Id` within its default **2-minute** window; beyond that the processor's idempotent handlers absorb them. Retry the *same* request, not a modified one.
- **Gaps are tolerated.** If the reporter drops an event after exhausting retries (the Playwright reporter uses a 1 s deadline per call, 3 retries with 100/200/400 ms back-off on `UNAVAILABLE`, `DEADLINE_EXCEEDED`, `INTERNAL`, `UNKNOWN`), the run is still processed; the missing step or test is simply absent.
- **`run.end` is last.** Send it after every other event of that execution. Ingestion fans it out to all partitions and the run is finalized when every partition has applied its earlier events, or after `RUN_END_BARRIER_TIMEOUT` as a partial finalization. Events sent after `run.end` are accepted as *late events*.
- **Keys:** events need a non-empty `run_id` (otherwise they are dead-lettered); test and step events must carry the test id consistently, and `retry_index` identifies the attempt (failures and errors are attached to the attempt of their own `retry_index`).
- **Publish deadline:** ingestion's publish latency must stay well below the reporter's 1 s deadline; monitor `observer_ingestion_publish_duration_seconds` ([runbook](../PROCESSOR_RUNBOOK.md#observability)).

## Marker Strings

Keep `OBSERVER_MARKER` and the reporter's Marker string unchanged; no
reporter-side parsing or protobuf changes are needed. The pinned protobuf
currently carries run-start metadata rather than a dedicated Marker field.
Observer reads uppercase `MARKER`, or lowercase `marker` only if uppercase is
absent. An explicitly empty uppercase string takes precedence.

For example, `nightly,product=listings,product=search,build=00123` produces four
Markers. Commas separate entries; the first equals sign separates key/value.
Whitespace is trimmed, empty tokens are ignored, empty values are standalone,
and duplicate pairs are removed. Malformed entries are skipped with diagnostics
without rejecting valid execution results.

Initialization is creation-only: all shards should send consistent Marker
strings, because later shards and same-ID reruns cannot change a collection.
See the [complete contract](../markers.md), including historical delimiter
compatibility and structured REST/UI edits.

## Legacy Configuration

Early examples used `OBSERVER_ENDPOINT`, `OBSERVER_TOKEN`, or an `endpoint` option. These are not current reporter settings; use `grpcAddress` and the `STANTERPRISE_*` environment variables documented in the public guide.

## Other Frameworks

- Pytest and Mocha reporters are in progress.
- JUnit and Jest reporter integrations remain future work.
- Do not treat a shared event protocol as proof that a framework reporter is already available.
