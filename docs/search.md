# Run Search

Observer's Explore page is available at `/explore`. It is a new, server-driven
run search experience; it does not replace the existing Test Runs page at `/`
or `/runs`. Explore does not auto-refresh. Marker editing and run deletion are
available for selected results on the current page only. Selection is cleared
when the query or page changes.

The API is part of the existing API service. It adds no service, authentication,
or authorization layer; it follows the same deployment exposure as the other
REST routes. Projects and saved Filters are future views, not access grants.

## Structured query

Send a versioned semantic query and execution options to `POST /api/search`:

```json
{
  "query": {
    "version": 1,
    "scope": "runs",
    "predicate": {
      "kind": "and",
      "children": [
        {
          "kind": "comparison",
          "field": "marker.trigger",
          "operator": "eq",
          "value": "nightly"
        },
        {
          "kind": "comparison",
          "field": "startedAt",
          "operator": "gte",
          "value": "2026-12-01T00:00:00Z"
        }
      ]
    }
  },
  "sort": [{ "field": "startedAt", "direction": "desc" }],
  "page": { "limit": 50 }
}
```

Expression kinds are `comparison`, `and`, `or`, and `not`. A comparison
contains a field, supported operator, and typed string value; `in` takes a
nonempty array of strings and `exists` takes no value. Explicit empty boolean
groups, unsupported fields/operators, unknown versions and invalid operand
types are rejected. Omit `predicate` for a bounded browse.

The initial `runs` scope supports:

| Field | Operators | Meaning |
|---|---|---|
| `id` | `eq`, `in` | Exact, case-sensitive run ID |
| `name` | `eq`, `contains` | Exact name or case-insensitive literal substring |
| `startedAt` | `eq`, `gt`, `gte`, `lt`, `lte` | RFC3339 timestamp with explicit offset, normalized to UTC |
| `markers` | `has` | Standalone marker key |
| `marker.<key>` | `eq`, `in`, `exists` | String value membership for a case-sensitive marker key |

`marker.<key> exists` matches any association for the key, including a
standalone marker. Marker equality and membership match if any associated value
matches; they do not multiply a run when several associations match. `NOT`
complements the matching population, including runs where an optional field is
missing. Name substring matching treats `%` and `_` literally, not as SQL
wildcards. Marker values and keys are strings; case is preserved.

Timestamps are instants. `gte` and `lte` are inclusive; `gt` and `lt` are
exclusive. Runs without `startedAt` sort last in either direction. A run ID
tie-breaker makes ordering deterministic.

## OQL

OQL is an alternative input to the same API and engine:

```json
{
  "scope": "runs",
  "oql": "marker.trigger = \"nightly\" AND startedAt >= \"2026-12-01T00:00:00Z\"",
  "sort": [{ "field": "startedAt", "direction": "desc" }],
  "page": { "limit": 50 }
}
```

Provide exactly one of `query` or `oql`. The first grammar supports:

```text
expression   := or-expression
or-expression := and-expression ("OR" and-expression)*
and-expression := unary-expression ("AND" unary-expression)*
unary-expression := "NOT" unary-expression
                  | "(" expression ")"
                  | comparison
comparison  := field ("=" | ">" | ">=" | "<" | "<=" | "CONTAINS" | "HAS") string
             | field "IN" "(" string ("," string)* ")"
             | field "EXISTS"
```

`NOT` binds more tightly than `AND`, which binds more tightly than `OR`.
Keywords are case-insensitive; field names and marker keys are case-sensitive.
Strings use double quotes and support `\"`, `\\`, `\n`, `\r`, and `\t`.
Dynamic marker keys in OQL use identifiers that start with a letter or
underscore and continue with letters, digits, or underscores; keys that do not
fit that syntax can still be queried with the structured form. A blank OQL
expression is a browse request. OQL is not SQL and does not accept raw SQL
expressions or relative date functions.

Capabilities are discoverable at `GET /api/search/scopes/runs`. Query errors
return HTTP 400 with diagnostics containing a code, message, and OQL source
span in UTF-8 byte offsets when available.

## Pagination and limits

The page limit defaults to 50 and may be from 1 through 200. Responses contain
run summaries and markers only—never tests, attempts, steps, or attachments.
`pagination.hasMore` indicates whether a next page exists; use
`pagination.nextCursor` as `page.cursor` in the same query and sort. The
opaque cursor is bound to the normalized query, sort and trusted constraints;
it is not an authorization credential. Exact totals and snapshot consistency
are not provided.

The engine enforces a 5-second database timeout, maximum expression depth 12,
100 expression nodes, 100 values per `IN`, 1 KiB per literal, and 8 KiB of OQL.
The API request body is capped at 128 KiB. Serialized responses are capped at
1 MiB; oversized responses return HTTP 413 rather than silently truncating
matches. Marker and summary materialization also has conservative internal
bounds to keep work and memory controlled.

## Performance smoke check

The opt-in PostgreSQL integration test also seeds 10,000 synthetic runs and
15,000 marker associations, then records query counts, response sizes, timings,
and `EXPLAIN (ANALYZE, BUFFERS)` for a combined name/date/marker query. One
local run against PostgreSQL 16 in an OrbStack container on a 16 GB macOS host
reported:

| Path | Time | Queries | Response bytes |
|---|---:|---:|---:|
| Search, first request after loading the dataset | 8.3 ms | 4 | 13,238 |
| Search, average of three subsequent requests | 6.8 ms | 4 | 13,238 |
| Existing marker-filtered run-list repository path | 5.7 ms | 4 | 29,661 |

The search plan used `idx_run_markers_pair_digest`, followed by primary-key
lookups into `runs`; its measured database execution time was 3.9 ms with
9,172 shared-buffer hits. The old run-list comparison applies only a marker
filter, while the search request additionally filters name and start time, so
their latency is not an apples-to-apples comparison. This small, warm-cache
synthetic run is a smoke check, not a production latency guarantee or a
representative deployment benchmark.

## Marker compatibility

The query engine reads the existing PostgreSQL `run_markers` collection. Ensure
migration `000002` is applied in the target deployment. Historical metadata
strings were migrated as literal standalone keys: for example,
`product=listings` in old metadata is not the same as the structured marker
`product=listings` created by current reporter input. Search does not change
reporter or protobuf contracts.

## Validation

```bash
go test ./internal/search ./components/api/internal/api
OBSERVER_POSTGRES_TEST=1 go test -count=1 ./internal/search -run TestSearchPostgresIntegration
cd components/web && npm run build
```
