# Run Search

Observer's Explore page at `/explore` is the run list and server-driven search
experience. `/runs` redirects to it; run detail routes under `/runs/{runId}`
remain unchanged. Explore takes OQL as its only input and stores the submitted
query in the `q` URL parameter, so links can be bookmarked or shared and
browser back/forward restores the query. A blank query lists every run, newest
first. Results include run lifecycle status and optional `statistics` alongside
the existing name, markers and start time. `statistics` contains test outcome
counts and a `duration` in milliseconds; the Query service loads statistics
for the current page in one batch. The table shows a run's lifecycle status
(running, pending, or complete) separately from its test breakdown, so there is
no redundant result column. Explore does not auto-refresh. Marker editing and
run deletion are available for selected results on the current page only.
Selection is cleared when the query or page changes.

Search keeps the same public API origin and paths. API forwards only the three
search routes to the private [Query component](../components/query/README.md).
Saved Filters remain in API. This adds no authentication or authorization
layer; Projects are a future view, not an access grant.

## Saved filters

Choose **Save as filter** in Explore to store the current editor query, with an
optional name, as a reusable filter. The **Filters** page at `/filters`
(replacing the former Markers browse page; `/markers` redirects there) lists
filters newest first with their created and updated times, and lets you open a
filter in Explore, edit its name and OQL, create a new one, or delete it.
Deleting a filter never affects test runs. Marker statistics remain available
at `/markers/stats` through marker chips.

Filters store OQL text verbatim, so relative times such as
`NOW() - INTERVAL '7 days'` are re-evaluated each time the filter is opened.
OQL is validated by the same parser as search before it is saved; invalid
queries return HTTP 400 with `diagnostics`. Filters are shared by everyone who
can reach the API—there are no owners or permissions.

| Method   | Path                | Body / response                                               |
| -------- | ------------------- | ------------------------------------------------------------- |
| `GET`    | `/api/filters`      | `{filters: [...], count}`                                     |
| `POST`   | `/api/filters`      | `{name?, scope?, oql}` → `201` with the filter                |
| `GET`    | `/api/filters/{id}` | the filter, or `404`                                          |
| `PUT`    | `/api/filters/{id}` | `{name?, scope?, oql}` replaces both fields → `200`, or `404` |
| `DELETE` | `/api/filters/{id}` | `204`, or `404`                                               |

A filter is `{id, name, scope, oql, createdAt, updatedAt}`. A blank or missing
name is stored as `null` (shown as “Untitled filter”); names are limited to 200
characters. `scope` defaults to `runs` and must agree with a `SELECT` clause.
Migration `000006` creates the PostgreSQL `saved_filters` table.

## Structured query

The structured query is the canonical form; Explore sends OQL instead, which
Query compiles into it. Send a versioned semantic query and execution options
to `POST /api/search`:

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

| Field          | Operators                         | Meaning                                                                       |
| -------------- | --------------------------------- | ----------------------------------------------------------------------------- |
| `id`           | `eq`, `in`                        | Exact, case-sensitive run ID                                                  |
| `name`         | `eq`, `contains`, `like`, `ilike` | Exact name, case-insensitive literal substring, or SQL `LIKE`/`ILIKE` pattern |
| `startedAt`    | `eq`, `gt`, `gte`, `lt`, `lte`    | RFC3339 timestamp with explicit offset, normalized to UTC                     |
| `markers`      | `has`, `in`                       | Basic marker (a marker key with no value)                                     |
| `marker.<key>` | `eq`, `in`, `exists`              | String value membership for a case-sensitive marker key                       |

`marker.<key> exists` matches any association for the key, including a
basic marker. Marker equality and membership match if any associated value
matches; they do not multiply a run when several associations match. `NOT`
complements the matching population, including runs where an optional field is
missing. `contains` treats `%` and `_` literally. `like` (case-sensitive) and
`ilike` (case-insensitive) use `%` and `_` as wildcards and `\` as the escape
character; a pattern cannot end with an unescaped backslash. Marker values and keys are strings; case is preserved.

Timestamps are instants. `gte` and `lte` are inclusive; `gt` and `lt` are
exclusive. Runs without `startedAt` sort last in either direction. A run ID
tie-breaker makes ordering deterministic.

## OQL

OQL is the Explore input. It is a SQL-like `SELECT <scope> WHERE
<condition> ORDER BY ... LIMIT ...` query that Query parses into the
structured query above; it never runs as raw SQL. `SELECT` names the result
scope so later scopes (tests, steps, suites, attempts) can share the grammar;
`runs` is currently the only scope.

```json
{
  "oql": "SELECT runs WHERE marker.env = 'prod' AND started_at >= NOW() - INTERVAL '7 days' ORDER BY started_at DESC LIMIT 50"
}
```

Provide exactly one of `query` or `oql`. The `SELECT` clause is optional when the
request body sets `scope`; if both are present they must match. Explore puts the
OQL in `?q=...` and applies its clauses directly. API callers can continue to
use structured `sort` and `page` options; request-level `sort` can also be used
with OQL that omits `ORDER BY`, but supplying both is rejected. `LIMIT` caps
total results, while `page.limit` controls page size (default 50, maximum 200).

```text
query      := ["SELECT" scope] [where-clause] [order-clause] [limit-clause]
where-clause := "WHERE" condition | condition
scope      := "runs"
condition  := or-expr
or-expr    := and-expr ("OR" and-expr)*
and-expr   := not-expr ("AND" not-expr)*
not-expr   := "NOT" not-expr | "(" condition ")" | predicate
predicate  := field ("=" | ">" | ">=" | "<" | "<=") string
            | field ["NOT"] ("LIKE" | "ILIKE") string
            | field ["NOT"] "IN" "(" string ("," string)* ")"
            | field "IS" ["NOT"] "NULL"
field      := "id" | "name" | "started_at" | "marker" | "marker." key
order-clause := "ORDER" "BY" ("started_at" | "id") ["ASC" | "DESC"]
limit-clause := "LIMIT" positive-integer
timestamp  := string | "NOW()" ["-" "INTERVAL" string]
```

| OQL field      | Operators                        | Example                               |
| -------------- | -------------------------------- | ------------------------------------- |
| `id`           | `=`, `[NOT] IN`                  | `id IN ('run-1', 'run-2')`            |
| `name`         | `=`, `[NOT] LIKE`, `[NOT] ILIKE` | `name ILIKE 'checkout%'`              |
| `started_at`   | `=`, `>`, `>=`, `<`, `<=`        | `started_at < '2026-12-01T00:00:00Z'` |
| `marker`       | `=`, `[NOT] IN`                  | `marker = 'nightly'`                  |
| `marker.<key>` | `=`, `[NOT] IN`, `IS [NOT] NULL` | `marker.env IN ('prod', 'stage')`     |

Marker semantics:

- `marker = 'nightly'` matches only the basic marker `nightly` (empty value);
  it does not match `nightly=true`.
- `marker.env = 'prod'` matches the key/value marker `env=prod`.
- `marker.env IS NOT NULL` matches any marker with key `env`, including a basic
  `env` marker; `IS NULL` is its negation.

`NOT` binds more tightly than `AND`, which binds more tightly than `OR`.
Keywords, scope names, and field names are case-insensitive; marker keys and values are
case-sensitive. Strings use single quotes, with `''` for a literal quote.
Double quotes delimit identifiers, so marker keys outside
`[A-Za-z_][A-Za-z0-9_]*` are written as `marker."build-id"` (with `""` for a
literal double quote). `!=` and `<>` are not supported; use `NOT (...)`. Timestamps must be RFC3339
with an explicit offset. Relative timestamps are also supported for
`started_at`: use `NOW()` for the request time, or
`NOW() - INTERVAL '7 days'` (minutes, hours, days, or weeks; maximum 10 years).
The server evaluates relative times once, returns that evaluation as `asOf`,
and clients must send that value unchanged alongside the cursor to keep later
pages anchored to the same instant. A blank condition is a browse request.

`ORDER BY` accepts `started_at` or `id`; omitted direction defaults to `ASC`.
Ordering by `started_at` adds `id ASC` as a stable tie-breaker. Without an
`ORDER BY`, runs default to `started_at DESC, id ASC`. `LIMIT` is a
total-result cap from 1 to 200, independent of page size. Without `LIMIT`, the
query is bounded only by pagination.

Explore links encode the complete submitted query, including its filter,
ordering, limit and relative-time expression:

```text
/explore?q=SELECT%20runs%20WHERE%20started_at%20%3E%3D%20NOW()%20-%20INTERVAL%20'7%20days'%20ORDER%20BY%20started_at%20DESC%20LIMIT%2050
```

Opening a shared link evaluates relative times at that visit. Pagination keeps
the current evaluation through the API's `asOf` field; refreshing or reopening
the link starts a fresh evaluation.

Capabilities are discoverable at `GET /api/search/scopes/runs`. Each field
reports its structured API `name` and its OQL spelling in `oql`; they differ
for `startedAt` (`started_at` in OQL) and `markers` (`marker`). Query errors
return HTTP 400 with diagnostics containing a code, message, and OQL source
span in UTF-8 byte offsets when available.

### Editor suggestions

The Explore OQL editor (CodeMirror 6, loaded only on that page) asks the Go
parser what may come next, so suggestions always follow the same grammar as
search. `Ctrl+Space` opens suggestions and `Ctrl/⌘+Enter` runs the search.

```http
POST /api/search/complete
{"scope": "runs", "oql": "SELECT runs WHERE marker.env IN ('pr", "cursor": 36}
```

```json
{
  "from": 33,
  "to": 36,
  "clientFilter": false,
  "items": [
    {
      "label": "prod",
      "kind": "value",
      "detail": "Value of env",
      "apply": "'prod' "
    }
  ],
  "diagnostics": [
    {
      "code": "syntax_error",
      "message": "unterminated string literal",
      "start": 33,
      "end": 36
    }
  ]
}
```

- `cursor`, `from` and `to` are UTF-8 byte offsets; `cursor` defaults to the
  end of the input and must fall on a character boundary (otherwise HTTP 400).
  Replace `from`–`to` with an item's `apply` text.
- `diagnostics` are the full-query parse diagnostics, used for inline errors.
- `clientFilter: true` (keywords, scopes, fields and operators) means the
  items are not narrowed by the typed prefix and the client may filter and
  reuse them. `false` (marker keys, values and timestamps) means the server
  already filtered by the case-sensitive prefix, so the client should ask
  again as the user types.
- Marker suggestions return at most 20 distinct keys or values, using a 2-second
  timeout. If marker data cannot be read, the response is still HTTP 200 with
  grammar suggestions only.

Migration `000005` adds the prefix indexes behind marker suggestions
(`idx_run_markers_key_value_prefix`, and `idx_run_markers_basic_key_prefix`
for basic markers). It uses a plain `CREATE INDEX`, which blocks writes to
`run_markers` while it builds; on a large deployment, apply it during a quiet
period.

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

| Path                                              |   Time | Queries | Response bytes |
| ------------------------------------------------- | -----: | ------: | -------------: |
| Search, first request after loading the dataset   | 8.3 ms |       4 |         13,238 |
| Search, average of three subsequent requests      | 6.8 ms |       4 |         13,238 |
| Existing marker-filtered run-list repository path | 5.7 ms |       4 |         29,661 |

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
strings were migrated as literal basic markers: for example,
`product=listings` in old metadata is matched by `marker = 'product=listings'`, not by the key/value marker
`product=listings` created by current reporter input. Search does not change
reporter or protobuf contracts.

## Validation

```bash
go test ./internal/search ./components/api/internal/api
OBSERVER_POSTGRES_TEST=1 go test -count=1 ./internal/search -run TestSearchPostgresIntegration
cd components/web && npm run build
```
