import {
  lazy,
  Suspense,
  useEffect,
  useRef,
  useState,
  type FormEvent,
} from "react";
import { Link, useSearchParams } from "react-router-dom";
import {
  AlertCircle,
  ChevronLeft,
  ChevronRight,
  Clock,
  Filter,
  LoaderCircle,
  Search,
  SearchX,
  Tag,
  Trash2,
} from "lucide-react";
import { apiUrl } from "@/lib/config";
import { Badge } from "@/components/Badge";
import { Card, CardContent } from "@/components/Card";
import { MarkerChips, MarkerEditor } from "@/components/Markers";
import Dialog from "@/components/Dialog";
import { FilterDialog } from "@/components/FilterDialog";
import { PageTitle } from "@/components/PageTitle";
import { humanizeMilliseconds } from "@/utils/duration";
import type { TestStatus } from "@/types/common";
import type { TestRun } from "@/types/testRun";
import {
  createFilter,
  filterDisplayName,
  type SavedFilter,
} from "@/lib/filters";

type SearchRequest = {
  scope: "runs";
  oql: string;
};

type ExploreRun = TestRun & { startTime?: string };
type SearchResult = {
  runs: ExploreRun[];
  pagination: { limit: number; hasMore: boolean; nextCursor?: string };
  asOf?: string;
};
type SearchFailure = {
  error?: string;
  diagnostics?: {
    code: string;
    message: string;
    start?: number;
    end?: number;
  }[];
};

const OqlEditor = lazy(() => import("@/components/OqlEditor/OqlEditor"));

const OQL_PLACEHOLDER =
  "SELECT runs\nWHERE marker = 'nightly'\n  AND marker.env IN ('prod', 'stage')\n  AND name ILIKE 'checkout%'\n  AND started_at >= NOW() - INTERVAL '7 days'\nORDER BY started_at DESC\nLIMIT 50";

const OQL_EXAMPLES = [
  "SELECT runs WHERE marker = 'nightly' ORDER BY started_at DESC LIMIT 50",
  "SELECT runs WHERE marker.env = 'prod' AND started_at >= NOW() - INTERVAL '7 days' ORDER BY started_at DESC LIMIT 50",
  "SELECT runs WHERE name ILIKE 'checkout%' AND NOT marker IN ('flaky', 'quarantine') ORDER BY started_at DESC LIMIT 50",
];

function getRunLifecycleStatus(status?: string): TestStatus | "COMPLETED" {
  switch (status) {
    case "RUNNING":
      return "RUNNING";
    case "NOT_RUN":
      return "PENDING";
    case "INTERRUPTED":
      return "INTERRUPTED";
    case "PASSED":
    case "FAILED":
    case "FLAKY":
    case "SKIPPED":
    case "BROKEN":
    case "TIMEDOUT":
      return "COMPLETED";
    default:
      return "UNKNOWN";
  }
}

export default function ExplorePage() {
  const [searchParams, setSearchParams] = useSearchParams();
  const initialOql = searchParams.get("q") ?? "";
  const [oql, setOql] = useState(initialOql);
  const lastUrlQuery = useRef(initialOql);
  const pageAsOf = useRef<string | undefined>(undefined);
  const formRef = useRef<HTMLFormElement>(null);
  const [searchRequest, setSearchRequest] = useState<SearchRequest>({
    scope: "runs",
    oql: initialOql,
  });
  const [pageCursors, setPageCursors] = useState<(string | undefined)[]>([
    undefined,
  ]);
  const [pageIndex, setPageIndex] = useState(0);
  const [result, setResult] = useState<SearchResult | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<SearchFailure | null>(null);
  const [selectedRuns, setSelectedRuns] = useState<Set<string>>(new Set());
  const [showDeleteConfirm, setShowDeleteConfirm] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [showSaveFilter, setShowSaveFilter] = useState(false);
  const [savedFilter, setSavedFilter] = useState<SavedFilter | null>(null);

  useEffect(() => {
    const urlQuery = searchParams.get("q") ?? "";
    if (urlQuery === lastUrlQuery.current) return;
    lastUrlQuery.current = urlQuery;
    setOql(urlQuery);
    pageAsOf.current = undefined;
    setSelectedRuns(new Set());
    setPageCursors([undefined]);
    setPageIndex(0);
    setSearchRequest({ scope: "runs", oql: urlQuery });
  }, [searchParams]);

  useEffect(() => {
    const controller = new AbortController();
    const cursor = pageCursors[pageIndex];
    setLoading(true);
    setError(null);
    setResult(null);
    const body = {
      ...searchRequest,
      page: { ...(cursor ? { cursor } : {}) },
      ...(pageAsOf.current ? { asOf: pageAsOf.current } : {}),
    };

    void fetch(apiUrl("/search"), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      signal: controller.signal,
    })
      .then(async (response) => {
        if (!response.ok) {
          const failure = (await response
            .json()
            .catch(() => null)) as SearchFailure | null;
          throw failure ?? { error: `Search failed (${response.status})` };
        }
        return (await response.json()) as SearchResult;
      })
      .then((data) => {
        pageAsOf.current = data.asOf;
        setResult({
          ...data,
          runs: data.runs.map((run) => ({
            ...run,
            name: run.name ?? "",
            markers: run.markers ?? [],
          })),
        });
      })
      .catch((failure: unknown) => {
        if (controller.signal.aborted) return;
        setError(
          typeof failure === "object" && failure !== null
            ? (failure as SearchFailure)
            : { error: "Search failed" },
        );
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });

    return () => controller.abort();
  }, [pageCursors, pageIndex, searchRequest]);

  const clearSelection = () => setSelectedRuns(new Set());

  const handleSearch = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    clearSelection();
    pageAsOf.current = undefined;
    setPageCursors([undefined]);
    setPageIndex(0);
    const query = oql.trim() === "" ? "" : oql;
    lastUrlQuery.current = query;
    setSearchParams(query ? { q: query } : {});
    setSearchRequest({ scope: "runs", oql: query });
  };

  const toggleRun = (runId: string) => {
    setSelectedRuns((previous) => {
      const next = new Set(previous);
      if (next.has(runId)) next.delete(runId);
      else next.add(runId);
      return next;
    });
  };

  const togglePageSelection = () => {
    const pageRuns = result?.runs ?? [];
    if (selectedRuns.size === pageRuns.length) {
      clearSelection();
      return;
    }
    setSelectedRuns(new Set(pageRuns.map((run) => run.id)));
  };

  const handleMarkersUpdated = () => {
    clearSelection();
    setPageCursors([undefined]);
    setPageIndex(0);
  };

  const handleDeleteSelected = async () => {
    setDeleting(true);
    try {
      const response = await fetch(apiUrl("/runs/delete"), {
        method: "DELETE",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ runIds: [...selectedRuns] }),
      });
      if (!response.ok)
        throw new Error(`Failed to delete runs (${response.status})`);
      clearSelection();
      setShowDeleteConfirm(false);
      setPageCursors([undefined]);
      setPageIndex(0);
    } catch (failure) {
      setError({
        error:
          failure instanceof Error ? failure.message : "Failed to delete runs",
      });
    } finally {
      setDeleting(false);
    }
  };

  const goToNextPage = () => {
    const nextCursor = result?.pagination.nextCursor;
    if (!nextCursor) return;
    clearSelection();
    setPageCursors((previous) => [
      ...previous.slice(0, pageIndex + 1),
      nextCursor,
    ]);
    setPageIndex((previous) => previous + 1);
  };

  const goToPreviousPage = () => {
    if (pageIndex === 0) return;
    clearSelection();
    setPageIndex((previous) => previous - 1);
  };

  const selected = (result?.runs ?? []).filter((run) =>
    selectedRuns.has(run.id),
  );
  const diagnostics = error?.diagnostics ?? [];

  const pageRuns = result?.runs ?? [];
  const allSelected =
    pageRuns.length > 0 && selectedRuns.size === pageRuns.length;
  const headerCell =
    "px-6 py-3 text-left text-xs font-medium uppercase tracking-wider text-(--stitch-on-surface-muted)";
  const checkboxClass =
    "h-4 w-4 cursor-pointer rounded border-(--stitch-outline) text-(--stitch-primary) focus:ring-(--stitch-primary)";
  const pagerButton =
    "inline-flex items-center gap-1 rounded-md px-3 py-2 text-sm font-medium text-(--stitch-on-surface-muted) transition-colors hover:bg-(--stitch-surface-highest) hover:text-(--stitch-on-surface) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) disabled:cursor-not-allowed disabled:opacity-40 disabled:hover:bg-transparent";

  return (
    <div className="space-y-6">
      <PageTitle title="Explore Test Runs" />
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <Search className="h-6 w-6 text-(--stitch-primary)" />
            <h1 className="text-3xl font-bold text-(--stitch-on-surface)">
              Explore
            </h1>
          </div>
          <p className="text-(--stitch-on-surface-muted)">
            Search run history with OQL. Results are paginated and do not
            auto-refresh.
          </p>
        </div>
        {selectedRuns.size > 0 && !loading && (
          <div className="flex gap-2">
            <MarkerEditor runs={selected} onUpdated={handleMarkersUpdated} />
            <button
              type="button"
              onClick={() => setShowDeleteConfirm(true)}
              disabled={deleting}
              className="flex items-center gap-2 rounded-md bg-(--status-failure) px-4 py-2 text-white transition-colors hover:brightness-105 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--status-failure) focus-visible:ring-offset-2"
            >
              <Trash2 className="h-4 w-4" />
              Delete ({selectedRuns.size})
            </button>
          </div>
        )}
      </div>

      <Card>
        <CardContent className="p-0">
          <form ref={formRef} onSubmit={handleSearch}>
            <div className="space-y-3 px-6 pb-5 pt-6">
              <div className="flex items-center justify-between gap-3">
                <span
                  id="oql-label"
                  className="text-[11px] font-semibold uppercase tracking-[0.12em] text-(--stitch-on-surface-subtle)"
                >
                  OQL query
                </span>
                <span className="hidden text-xs text-(--stitch-on-surface-subtle) sm:inline">
                  <kbd className="rounded bg-(--stitch-surface-low) px-1.5 py-0.5 font-mono">
                    Ctrl
                  </kbd>
                  +
                  <kbd className="rounded bg-(--stitch-surface-low) px-1.5 py-0.5 font-mono">
                    Space
                  </kbd>{" "}
                  suggestions ·{" "}
                  <kbd className="rounded bg-(--stitch-surface-low) px-1.5 py-0.5 font-mono">
                    ⌘/Ctrl
                  </kbd>
                  +
                  <kbd className="rounded bg-(--stitch-surface-low) px-1.5 py-0.5 font-mono">
                    Enter
                  </kbd>{" "}
                  run
                </span>
              </div>
              <Suspense
                fallback={
                  <textarea
                    value={oql}
                    onChange={(event) => setOql(event.target.value)}
                    rows={5}
                    maxLength={8 * 1024}
                    placeholder={OQL_PLACEHOLDER}
                    spellCheck={false}
                    aria-labelledby="oql-label"
                    aria-describedby="oql-help"
                    className="block w-full rounded-md bg-(--stitch-surface-low) p-3 font-mono text-sm text-(--stitch-on-surface)"
                  />
                }
              >
                <OqlEditor
                  value={oql}
                  onChange={setOql}
                  onSubmit={() => formRef.current?.requestSubmit()}
                  placeholder={OQL_PLACEHOLDER}
                  labelledBy="oql-label"
                  describedBy="oql-help"
                />
              </Suspense>
              <p
                id="oql-help"
                className="text-sm text-(--stitch-on-surface-muted)"
              >
                <code className="font-mono">SELECT runs WHERE …</code> — the{" "}
                <code className="font-mono">SELECT runs</code> prefix is
                optional. Add{" "}
                <code className="font-mono">ORDER BY started_at DESC</code> and{" "}
                <code className="font-mono">LIMIT 50</code> to the query; a
                blank query lists every run, newest first. Relative times use{" "}
                <code className="font-mono">NOW() - INTERVAL '7 days'</code>.
                Fields: <code className="font-mono">id</code>,{" "}
                <code className="font-mono">name</code>,{" "}
                <code className="font-mono">started_at</code>,{" "}
                <code className="font-mono">marker</code> (basic markers) and{" "}
                <code className="font-mono">marker.&lt;key&gt;</code> (key/value
                markers). Strings use single quotes; quote unusual keys like{" "}
                <code className="font-mono">marker."build-id"</code>.
              </p>
            </div>

            <div className="flex flex-col gap-4 bg-(--stitch-surface-low) px-6 py-4 sm:flex-row sm:items-end sm:justify-between">
              <div className="min-w-0 flex-1 space-y-2">
                <p className="text-[11px] font-semibold uppercase tracking-[0.12em] text-(--stitch-on-surface-subtle)">
                  Examples
                </p>
                <div className="flex flex-wrap gap-2">
                  {OQL_EXAMPLES.map((example) => (
                    <button
                      key={example}
                      type="button"
                      onClick={() => setOql(example)}
                      className="rounded border border-(--stitch-outline) bg-(--stitch-surface-card) px-3 py-1 text-left font-mono text-xs text-(--stitch-on-surface-muted) transition-colors hover:border-(--stitch-primary) hover:text-(--stitch-primary) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
                    >
                      {example}
                    </button>
                  ))}
                </div>
              </div>
              <div className="flex shrink-0 gap-2">
                <button
                  type="button"
                  onClick={() => {
                    setSavedFilter(null);
                    setShowSaveFilter(true);
                  }}
                  disabled={oql.trim() === ""}
                  title={
                    oql.trim() === ""
                      ? "Enter a query to save it as a filter"
                      : "Save this query as a reusable filter"
                  }
                  className="inline-flex items-center gap-2 rounded-md border border-(--stitch-outline) bg-(--stitch-surface-card) px-4 py-2 text-sm font-medium text-(--stitch-on-surface) transition-colors hover:bg-(--stitch-surface-highest) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) disabled:cursor-not-allowed disabled:opacity-50"
                >
                  <Filter className="h-4 w-4" />
                  Save as filter
                </button>
                <button
                  type="submit"
                  className="inline-flex items-center gap-2 rounded-md px-4 py-2 text-sm font-medium text-(--stitch-on-primary) shadow-sm transition-all hover:brightness-105 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) focus-visible:ring-offset-2"
                  style={{
                    backgroundImage:
                      "linear-gradient(135deg, var(--stitch-primary), var(--stitch-primary-end))",
                  }}
                >
                  <Search className="h-4 w-4" />
                  Search runs
                </button>
              </div>
            </div>
          </form>
        </CardContent>
      </Card>

      {savedFilter && (
        <div
          role="status"
          className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-(--status-success-border) bg-(--status-success-soft) px-4 py-3 text-sm text-(--status-success)"
        >
          <span>
            Saved filter{" "}
            <span className="font-semibold">
              {filterDisplayName(savedFilter)}
            </span>
            .
          </span>
          <Link to="/filters" className="font-medium underline">
            View filters
          </Link>
        </div>
      )}

      {showSaveFilter && (
        <FilterDialog
          title="Save as filter"
          description="Save the current query so it can be reopened from the Filters page."
          confirmLabel="Save filter"
          initialOql={oql.trim()}
          onClose={() => setShowSaveFilter(false)}
          onSave={async (input) => {
            const filter = await createFilter(input);
            setSavedFilter(filter);
            setShowSaveFilter(false);
          }}
        />
      )}

      {error && (
        <Card className="border border-(--status-failure-border) bg-(--status-failure-soft)">
          <CardContent className="space-y-2 py-4">
            <div className="flex items-center gap-2 text-(--status-failure)">
              <AlertCircle className="h-5 w-5 shrink-0" />
              <span className="font-medium">
                {error.error ?? "Search failed"}
              </span>
            </div>
            {diagnostics.length > 0 && (
              <ul className="space-y-1 pl-7 text-sm text-(--status-failure)">
                {diagnostics.map((diagnostic, index) => (
                  <li key={`${diagnostic.code}-${index}`}>
                    {diagnostic.message}{" "}
                    <span className="font-mono text-xs opacity-75">
                      {diagnostic.code}
                    </span>
                  </li>
                ))}
              </ul>
            )}
          </CardContent>
        </Card>
      )}

      {showDeleteConfirm && (
        <Dialog
          title="Delete Test Runs"
          text={`Are you sure you want to delete ${selectedRuns.size} test run${selectedRuns.size === 1 ? "" : "s"}? This action cannot be undone.`}
          icon={<AlertCircle className="h-5 w-5" />}
          onConfirm={() => void handleDeleteSelected()}
          onCancel={() => {
            if (!deleting) setShowDeleteConfirm(false);
          }}
          onSuccessButtonContent={
            deleting ? (
              "Deleting..."
            ) : (
              <>
                <Trash2 className="h-4 w-4" />
                Delete
              </>
            )
          }
          confirmVariant="danger"
          showCloseButton
          disabled={deleting}
        />
      )}

      <Card>
        <CardContent className="p-0">
          <div className="flex flex-wrap items-center justify-between gap-3 bg-(--stitch-surface-low) px-6 py-4">
            <div className="space-y-1">
              <p className="text-[11px] font-semibold uppercase tracking-[0.12em] text-(--stitch-on-surface-subtle)">
                Matching runs
              </p>
              <p className="text-sm text-(--stitch-on-surface-muted)">
                {loading
                  ? "Searching…"
                  : error
                    ? "Search did not complete"
                    : `${pageRuns.length} run${pageRuns.length === 1 ? "" : "s"} on page ${pageIndex + 1}`}
              </p>
            </div>
            {loading && (
              <LoaderCircle
                className="h-5 w-5 animate-spin text-(--stitch-primary)"
                aria-label="Searching"
              />
            )}
          </div>

          {!loading && pageRuns.length === 0 ? (
            <div className="py-12 text-center">
              <SearchX className="mx-auto h-12 w-12 text-(--stitch-on-surface-muted)" />
              <h3 className="mt-2 text-sm font-medium text-(--stitch-on-surface)">
                {error ? "No results" : "No matching runs"}
              </h3>
              <p className="mt-1 text-sm text-(--stitch-on-surface-muted)">
                {error
                  ? "Fix the error above and search again."
                  : "Try broadening your OQL query."}
              </p>
            </div>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full min-w-[1160px] table-auto divide-y divide-(--stitch-outline)">
                <thead className="bg-(--stitch-surface-card)">
                  <tr>
                    <th scope="col" className="w-12 px-6 py-3 text-left">
                      <input
                        type="checkbox"
                        checked={allSelected}
                        onChange={togglePageSelection}
                        disabled={loading}
                        className={checkboxClass}
                        aria-label="Select all runs on this page"
                      />
                    </th>
                    <th scope="col" className={headerCell}>
                      Run Name
                    </th>
                    <th scope="col" className={`${headerCell} w-36`}>
                      Status
                    </th>
                    <th scope="col" className={`${headerCell} min-w-72`}>
                      <div className="flex items-center">
                        <Tag className="mr-1 h-4 w-4 text-(--stitch-primary)" />
                        Markers
                      </div>
                    </th>
                    <th scope="col" className={`${headerCell} w-32`}>
                      Duration
                    </th>
                    <th scope="col" className={`${headerCell} w-64`}>
                      Breakdown
                    </th>
                    <th scope="col" className={`${headerCell} w-56`}>
                      <div className="flex items-center">
                        <Clock className="mr-1 h-4 w-4" />
                        Started (UTC)
                      </div>
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-(--stitch-outline) bg-(--stitch-surface-card)">
                  {pageRuns.map((run) => (
                    <tr
                      key={run.id}
                      className="transition-colors hover:bg-(--stitch-surface-low)"
                    >
                      <td className="w-12 px-6 py-4">
                        <input
                          type="checkbox"
                          checked={selectedRuns.has(run.id)}
                          onChange={() => toggleRun(run.id)}
                          disabled={loading}
                          className={checkboxClass}
                          aria-label={`Select run ${run.name || run.id}`}
                        />
                      </td>
                      <td className="max-w-152 whitespace-normal wrap-break-word px-6 py-4">
                        <Link
                          to={`/runs/${encodeURIComponent(run.id)}`}
                          className="rounded font-medium text-(--stitch-primary) hover:underline focus:outline-none focus:ring-2 focus:ring-(--stitch-primary) focus:ring-offset-2"
                        >
                          {run.name || "Unnamed run"}
                        </Link>
                        <p className="mt-1 break-all font-mono text-xs text-(--stitch-on-surface-subtle)">
                          {run.id}
                        </p>
                      </td>
                      <td className="whitespace-nowrap px-6 py-4">
                        <Badge status={getRunLifecycleStatus(run.status)} />
                      </td>
                      <td className="min-w-72 max-w-xl whitespace-normal wrap-break-word px-6 py-4">
                        <MarkerChips markers={run.markers} />
                      </td>
                      <td className="whitespace-nowrap px-6 py-4 text-sm text-(--stitch-on-surface-muted)">
                        {run.statistics
                          ? humanizeMilliseconds(run.statistics.duration ?? 0)
                          : "—"}
                      </td>
                      <td className="whitespace-nowrap px-6 py-4 text-sm">
                        {run.statistics ? (
                          <span aria-label="Test breakdown">
                            <span
                              className="font-semibold text-(--status-success)"
                              title="Passed"
                            >
                              {run.statistics.passed}
                            </span>
                            {" + "}
                            <span
                              className="font-semibold text-(--status-warning)"
                              title="Flaky"
                            >
                              {run.statistics.flaky ?? 0}
                            </span>
                            {" + "}
                            <span
                              className="font-semibold text-(--status-failure)"
                              title="Failed, broken, timed out or interrupted"
                            >
                              {(run.statistics.failed ?? 0) +
                                (run.statistics.broken ?? 0) +
                                (run.statistics.timedout ?? 0) +
                                (run.statistics.interrupted ?? 0)}
                            </span>
                            {" + "}
                            <span
                              className="font-semibold text-(--stitch-on-surface-muted)"
                              title="Skipped"
                            >
                              {run.statistics.skipped}
                            </span>
                            {" / "}
                            <span className="font-semibold text-(--stitch-primary)">
                              {run.statistics.total}
                            </span>
                          </span>
                        ) : (
                          <span className="text-(--stitch-on-surface-subtle)">
                            —
                          </span>
                        )}
                      </td>
                      <td className="whitespace-nowrap px-6 py-4 text-sm text-(--stitch-on-surface-muted)">
                        {run.startTime ? (
                          <div className="flex flex-col">
                            <span>
                              {new Date(run.startTime).toLocaleDateString(
                                undefined,
                                { timeZone: "UTC" },
                              )}
                            </span>
                            <span className="text-xs">
                              {new Date(run.startTime).toLocaleTimeString(
                                undefined,
                                { timeZone: "UTC" },
                              )}
                            </span>
                          </div>
                        ) : (
                          "N/A"
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}

          <div className="flex items-center justify-between gap-3 bg-(--stitch-surface-low) px-6 py-3">
            <button
              type="button"
              onClick={goToPreviousPage}
              disabled={pageIndex === 0 || loading}
              className={pagerButton}
            >
              <ChevronLeft className="h-4 w-4" /> Previous
            </button>
            <span className="text-xs text-(--stitch-on-surface-subtle)">
              Page {pageIndex + 1} · up to {result?.pagination.limit ?? 50} runs
            </span>
            <button
              type="button"
              onClick={goToNextPage}
              disabled={!result?.pagination.hasMore || loading}
              className={pagerButton}
            >
              Next <ChevronRight className="h-4 w-4" />
            </button>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
