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
