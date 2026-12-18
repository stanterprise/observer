# Run Markers

Markers are lightweight run classifications represented by `{key, value}`.
An empty value means standalone. Identity is the complete case-sensitive pair;
`product=listings` and `product=search` can coexist. Markers are not JSON
containers, typed metrics, Projects, reusable Filters, or organizational entities.

## Reporter input

Keep the existing `OBSERVER_MARKER` reporter setting and string payload. Observer
does not read a service-wide environment variable to classify individual runs.
The pinned protobuf uses run-start `metadata["MARKER"]`; lowercase `marker` is
accepted only when uppercase is absent. There is no dedicated protobuf Marker
field in this version, and neither protobuf nor reporter parsing changes.

| Input | Normalized pairs |
| --- | --- |
| `nightly` | `("nightly", "")` |
| `nightly,regression` | `("nightly", ""), ("regression", "")` |
| `product=listings` | `("product", "listings")` |
| `nightly,product=listings` | `("nightly", ""), ("product", "listings")` |
| `product=listings,product=search` | Both product values |
| `build=00123` | `("build", "00123")`, not a number |
| `nightly=` | `("nightly", "")` |
| `enabled=false` | `("enabled", "false")`, not a boolean |
| `x=a=b` | `("x", "a=b")` |

Commas separate entries; the first equals sign separates key from value.
Leading/trailing whitespace is trimmed from both. Empty tokens are ignored,
empty keys are invalid, identical pairs are deduplicated, and order is
insignificant. Values remain strings and case is preserved. Quotes and
backslashes have no special meaning. JSON, escaping, quoting, type inference,
and custom delimiters are not supported.

Invalid entries are skipped and logged with run ID, token position, and reason;
the entire raw payload is not logged. PostgreSQL cannot store a null character,
so entries containing one are likewise skipped. No application-defined
key/value byte limits are imposed. Existing transport/database resource limits
still apply.

## Ownership and manual changes

The successful first creation of a logical run initializes its collection in
the same transaction as run-start persistence. Retries, further starts,
additional executions/shards, run-end aggregation, and same-ID reruns do not
change it, even if it is empty. A new run ID gets a new initial collection.

This deliberately protects UI/API additions and removals without storing
provenance or tombstones. Later shards cannot merge their different Markers.
If another event already created an empty run, a later run-start does not
initialize it. Send consistent classifications across shards, use new run IDs
for independently classified reruns, or edit existing runs manually.

The UI shows multiple chips on run list/detail pages. **Manage Markers** uses
separate key and optional value fields and lets users remove one exact stored
pair. Selecting several runs enables the same operations across that selection.
Already-present additions and already-absent removals are no-ops. Responses
update the UI immediately; no test re-execution is required.

## Structured REST contract

Run list/detail responses always contain `markers: []` or a collection:

```json
{"markers":[{"key":"nightly","value":""},{"key":"product","value":"listings"}]}
```

Deprecated Marker keys are omitted from public run metadata. Historical raw
metadata may remain in the database, but is never an authoritative fallback.

- `GET /api/markers` returns `{markers: [{key, value, count}], count}`. Each count
  is the number of distinct runs assigned that exact pair.
- `GET /api/markers/stats?key=product` selects runs with any value for that key.
- `GET /api/markers/stats?key=product&value=listings` selects the exact pair.
- Explicit `value=` selects the standalone pair; omitted `value` means any value.
  Statistics return `{key, value, runs}`, with `value: null` for key-only queries.
- `/api/runs` and `/api/tests` accept `markerKey` and optional `markerValue` with
  the same membership semantics. A key-only query counts each run once, even if
  that run has several values for the key.

Add a single assignment with `POST /api/runs/markers`; remove that exact
assignment with `DELETE /api/runs/markers`. Both accept:

```json
{"runIds":["run-123","run-456"],"marker":{"key":"product","value":"listings"}}
```

Both key and value must be strings. Additions trim key/value whitespace but do
not parse delimiters. Removals use the exact supplied stored pair, so historical
whitespace names remain removable. Invalid input returns 400. Duplicate run IDs
are collapsed. Missing runs are reported explicitly while existing runs are
modified; duplicate additions and absent removals do not increment `modified`:

```json
{"modified":1,"runs":[{"runId":"run-123","markers":[{"key":"product","value":"listings"}]}],"missingRunIds":["run-456"]}
```

An all-missing request returns zero modified runs, an empty `runs` array, and all
missing IDs. Database failures roll back the existing-run mutation transaction
and return an error, never success-shaped partial results.

**REST breaking change:** the scalar `PUT /api/runs/marker` overwrite/remove-all
contract and `/api/marker/{markerValue}/stats` route are removed. Update REST
clients and bookmarks; the web statistics route is now
`/markers/stats?key=...&value=...`. Reporter contracts remain unchanged.

## Historical migration and compatibility

Migration `000002` creates PostgreSQL `run_markers` and migrates each historical
string as one literal standalone key without trimming or parsing its contents.
For example, old `nightly,regression` remains one key containing a comma, and old
`product=listings` remains a standalone key containing an equals sign. New
reporter strings with those spellings produce different normalized identities.
Historical edge whitespace is also literal: the old key ` nightly ` differs
from the trimmed key `nightly` produced by new reporter input.

Repository examples use ordinary standalone names; this is not proof that
production names lack reserved delimiters. Run this read-only preflight before
rollout:

```sql
WITH historical AS (
  SELECT id,
         metadata ? 'MARKER' AND metadata ? 'marker' AS both_aliases,
         CASE WHEN metadata ? 'MARKER' THEN metadata->'MARKER'
              ELSE metadata->'marker' END AS payload
  FROM runs
), strings AS (
  SELECT *, CASE WHEN jsonb_typeof(payload) = 'string'
                 THEN payload #>> '{}' END AS literal
  FROM historical
)
SELECT
  count(*) FILTER (WHERE both_aliases) AS both_aliases,
  count(*) FILTER (WHERE jsonb_typeof(payload) NOT IN ('string', 'null'))
    AS non_string_payloads,
  count(*) FILTER (WHERE position(',' IN literal) > 0) AS comma_names,
  count(*) FILTER (WHERE position('=' IN literal) > 0) AS equals_names,
  count(*) FILTER (WHERE literal ~ '^[[:space:]]*$') AS blank_names,
  count(*) FILTER (WHERE literal ~ '^[[:space:]]|[[:space:]]$')
    AS edge_whitespace_names
FROM strings;
```

Resolve non-string historical payloads explicitly before migration; the
migration refuses them rather than losing formerly visible classifications or
converting JSON containers. Empty/blank/null/missing values do not create an
association. Review conflicting aliases, and check Unicode whitespace with Go
`strings.TrimSpace` when PostgreSQL locale regex behavior differs. Historical
nonblank strings are preserved byte-for-byte.

Back up the database, stop old Marker writers/processors, apply SQL migrations,
then deploy the new processor/API/web together. Mixed old/new Marker writers are
not supported: old code writes the now-nonauthoritative metadata scalar.
Validate backfill counts and exact names before reopening writes. AutoMigrate
alone does not create the SQL duplicate guards or expression indexes.

Text is unbounded by application policy. Fixed-size nonunique digest indexes
narrow candidates; every query verifies complete case-sensitive text. Digests
are not identity and collisions cannot merge distinct pairs. A database guard
serializes additions on the owning run and forces stale snapshot writers to
retry; associations are immutable and deletion cascades with the run.

Structured REST/UI can express literal commas in values and commas/equals in
keys. These cannot all round-trip through the reporter syntax; do not serialize
an arbitrary stored collection to a reporter string.

### Rollback

Stop new writers first. The down migration refuses any collection with multiple
Markers or a nonempty value because the old scalar cannot represent it without
semantic loss. Restore a backup or explicitly remediate those collections
before attempting rollback. For representable standalone collections, rollback
restores their current exact key to uppercase metadata and clears the scalar
when the collection is empty.

The existing migrate CLI `-action down` rolls back **all** versions, including
initial tables. Do not use it as a one-version production rollback. Use a
controlled one-version golang-migrate step or restore a verified backup. Do not
blindly force a dirty migration version after failure; inspect actual schema and
data and resolve the reported issue first.

## Validation

```bash
go test ./internal/markers ./internal/models ./internal/repository/postgres ./components/api/internal/api ./tests
OBSERVER_POSTGRES_TEST=1 go test ./internal/repository/postgres -run TestMarkerPostgresIntegration -count=1
OBSERVER_NATS_TEST=1 go test ./components/processor/internal/consumer -run TestMarkerNATSIntegration -count=1
cd components/web && npm run build
```

Integration switches start disposable Docker containers and clean them up.
Alternatively, NATS transport tests accept an approved `NATS_TEST_URL` and use a
unique stream/subject prefix. PostgreSQL tests never use a production DSN.
