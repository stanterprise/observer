import { useEffect, useState, type FormEvent } from "react";
import { Link } from "react-router-dom";
import {
  AlertCircle,
  ChevronLeft,
  ChevronRight,
  LoaderCircle,
  Search,
  Trash2,
} from "lucide-react";
import { apiUrl } from "@/lib/config";
import { Card, CardContent } from "@/components/Card";
import { MarkerChips, MarkerEditor } from "@/components/Markers";
import Dialog from "@/components/Dialog";
import { PageTitle } from "@/components/PageTitle";
import type { TestRun } from "@/types/testRun";

type Expression = {
  kind: "and" | "or" | "not" | "comparison";
  children?: Expression[];
  child?: Expression;
  field?: string;
  operator?: string;
  value?: string | string[];
};

type SearchSort = { field: "startedAt"; direction: "asc" | "desc" };
type SearchRequest = {
  query?: { version: 1; scope: "runs"; predicate?: Expression };
  scope?: "runs";
  oql?: string;
  sort: SearchSort[];
};

type ExploreRun = TestRun & { startTime?: string };
type SearchResult = {
  runs: ExploreRun[];
  pagination: { limit: number; hasMore: boolean; nextCursor?: string };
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

const PAGE_SIZE = 50;

function utcDayStart(value: string): string {
  return new Date(`${value}T00:00:00.000Z`).toISOString();
}

function nextUTCDayStart(value: string): string {
  const date = new Date(`${value}T00:00:00.000Z`);
  date.setUTCDate(date.getUTCDate() + 1);
  return date.toISOString();
}

function makeStructuredRequest(filters: {
  name: string;
  markerKey: string;
  markerValue: string;
  markerMode: "any" | "value" | "standalone";
  fromDate: string;
  throughDate: string;
  direction: "asc" | "desc";
}): SearchRequest {
  const conditions: Expression[] = [];
  if (filters.name.trim()) {
    conditions.push({
      kind: "comparison",
      field: "name",
      operator: "contains",
      value: filters.name.trim(),
    });
  }
  if (filters.markerKey.trim()) {
    const markerField = `marker.${filters.markerKey.trim()}`;
    if (filters.markerMode === "any") {
      conditions.push({
        kind: "comparison",
        field: markerField,
        operator: "exists",
      });
    } else {
      conditions.push({
        kind: "comparison",
        field: markerField,
        operator: "eq",
        value: filters.markerMode === "standalone" ? "" : filters.markerValue,
      });
    }
  }
  if (filters.fromDate) {
    conditions.push({
      kind: "comparison",
      field: "startedAt",
      operator: "gte",
      value: utcDayStart(filters.fromDate),
    });
  }
  if (filters.throughDate) {
    conditions.push({
      kind: "comparison",
      field: "startedAt",
      operator: "lt",
      value: nextUTCDayStart(filters.throughDate),
    });
  }
  const predicate =
    conditions.length === 0
      ? undefined
      : conditions.length === 1
        ? conditions[0]
        : { kind: "and" as const, children: conditions };
  return {
    query: { version: 1, scope: "runs", ...(predicate ? { predicate } : {}) },
    sort: [{ field: "startedAt", direction: filters.direction }],
  };
}

export default function ExplorePage() {
  const [mode, setMode] = useState<"filters" | "oql">("filters");
  const [name, setName] = useState("");
  const [markerKey, setMarkerKey] = useState("");
  const [markerValue, setMarkerValue] = useState("");
  const [markerMode, setMarkerMode] = useState<"any" | "value" | "standalone">(
    "any",
  );
  const [fromDate, setFromDate] = useState("");
  const [throughDate, setThroughDate] = useState("");
  const [direction, setDirection] = useState<"asc" | "desc">("desc");
  const [oql, setOql] = useState("");
  const [formError, setFormError] = useState<string | null>(null);
  const [searchRequest, setSearchRequest] = useState<SearchRequest>({
    query: { version: 1, scope: "runs" },
    sort: [{ field: "startedAt", direction: "desc" }],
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

  useEffect(() => {
    const controller = new AbortController();
    const cursor = pageCursors[pageIndex];
    setLoading(true);
    setError(null);
    setResult(null);
    const body = {
      ...searchRequest,
      page: { limit: PAGE_SIZE, ...(cursor ? { cursor } : {}) },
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

  const applyRequest = (request: SearchRequest) => {
    setFormError(null);
    clearSelection();
    setPageCursors([undefined]);
    setPageIndex(0);
    setSearchRequest(request);
  };

  const handleSearch = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (mode === "oql") {
      applyRequest({
        scope: "runs",
        oql,
        sort: [{ field: "startedAt", direction }],
      });
      return;
    }
    if (fromDate && throughDate && throughDate < fromDate) {
      setFormError("The end date must be on or after the start date.");
      return;
    }
    applyRequest(
      makeStructuredRequest({
        name,
        markerKey,
        markerValue,
        markerMode,
        fromDate,
        throughDate,
        direction,
      }),
    );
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

  return (
    <div className="space-y-6">
      <PageTitle title="Explore Test Runs" />
      <div>
        <h1 className="text-3xl font-bold text-(--stitch-on-surface)">
          Explore
        </h1>
        <p className="mt-1 text-(--stitch-on-surface-muted)">
          Search run history with server-side filters or OQL. Results are
          paginated and do not auto-refresh.
        </p>
      </div>

      <Card>
        <CardContent className="space-y-5 pt-6">
          <div
            className="flex flex-wrap gap-2"
            role="group"
            aria-label="Search input mode"
          >
            <button
              type="button"
              onClick={() => setMode("filters")}
              aria-pressed={mode === "filters"}
              className={`rounded px-3 py-2 text-sm ${mode === "filters" ? "bg-(--stitch-primary) text-(--stitch-on-primary)" : "bg-(--stitch-surface-low) text-(--stitch-on-surface-muted)"}`}
            >
              Filters
            </button>
            <button
              type="button"
              onClick={() => setMode("oql")}
              aria-pressed={mode === "oql"}
              className={`rounded px-3 py-2 text-sm ${mode === "oql" ? "bg-(--stitch-primary) text-(--stitch-on-primary)" : "bg-(--stitch-surface-low) text-(--stitch-on-surface-muted)"}`}
            >
              OQL
            </button>
          </div>

          <form onSubmit={handleSearch} className="space-y-4">
            {mode === "filters" ? (
              <div className="grid gap-4 md:grid-cols-2 lg:grid-cols-3">
                <label className="block text-sm">
                  Run name contains
                  <input
                    value={name}
                    onChange={(event) => setName(event.target.value)}
                    className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface)"
                    maxLength={1024}
                  />
                </label>
                <label className="block text-sm">
                  Marker key
                  <input
                    value={markerKey}
                    onChange={(event) => setMarkerKey(event.target.value)}
                    className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface)"
                    maxLength={1024}
                  />
                </label>
                <div className="grid grid-cols-2 gap-3">
                  <label className="block text-sm">
                    Marker match
                    <select
                      value={markerMode}
                      onChange={(event) =>
                        setMarkerMode(event.target.value as typeof markerMode)
                      }
                      className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface)"
                    >
                      <option value="any">Any value</option>
                      <option value="value">Exact value</option>
                      <option value="standalone">Standalone</option>
                    </select>
                  </label>
                  <label className="block text-sm">
                    Marker value
                    <input
                      value={markerValue}
                      onChange={(event) => setMarkerValue(event.target.value)}
                      disabled={markerMode !== "value"}
                      className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface) disabled:opacity-50"
                      maxLength={1024}
                    />
                  </label>
                </div>
                <label className="block text-sm">
                  Started on or after (UTC)
                  <input
                    type="date"
                    value={fromDate}
                    onChange={(event) => setFromDate(event.target.value)}
                    className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface)"
                  />
                </label>
                <label className="block text-sm">
                  Started through (UTC)
                  <input
                    type="date"
                    value={throughDate}
                    onChange={(event) => setThroughDate(event.target.value)}
                    className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface)"
                  />
                </label>
              </div>
            ) : (
              <label className="block text-sm">
                OQL expression
                <textarea
                  value={oql}
                  onChange={(event) => setOql(event.target.value)}
                  rows={4}
                  maxLength={8 * 1024}
                  placeholder={
                    'marker.trigger = "nightly" AND startedAt >= "2026-12-01T00:00:00Z"'
                  }
                  className="mt-1 block w-full rounded bg-(--stitch-surface-low) p-3 font-mono text-sm text-(--stitch-on-surface)"
                />
              </label>
            )}

            <div className="flex flex-wrap items-end justify-between gap-4">
              <label className="block text-sm">
                Sort by start time
                <select
                  value={direction}
                  onChange={(event) =>
                    setDirection(event.target.value as typeof direction)
                  }
                  className="mt-1 block rounded bg-(--stitch-surface-low) p-2 text-(--stitch-on-surface)"
                >
                  <option value="desc">Newest first</option>
                  <option value="asc">Oldest first</option>
                </select>
              </label>
              <button
                type="submit"
                className="inline-flex items-center gap-2 rounded px-4 py-2 text-sm font-semibold text-(--stitch-on-primary)"
                style={{
                  backgroundImage:
                    "linear-gradient(135deg, var(--stitch-primary), var(--stitch-primary-strong))",
                }}
              >
                <Search className="h-4 w-4" />
                Search runs
              </button>
            </div>
            {formError && (
              <p role="alert" className="text-sm text-(--status-failure)">
                {formError}
              </p>
            )}
          </form>
        </CardContent>
      </Card>

      {error && (
        <Card className="border border-(--status-failure-border) bg-(--status-failure-soft)">
          <CardContent className="space-y-2 py-4">
            <p className="flex items-center gap-2 text-(--status-failure)">
              <AlertCircle className="h-5 w-5" />
              {error.error ?? "Search failed"}
            </p>
            {diagnostics.map((diagnostic, index) => (
              <p
                key={`${diagnostic.code}-${index}`}
                className="text-sm text-(--status-failure)"
              >
                {diagnostic.code}: {diagnostic.message}
                {diagnostic.start !== undefined &&
                  ` (UTF-8 bytes ${diagnostic.start}–${diagnostic.end ?? diagnostic.start})`}
              </p>
            ))}
          </CardContent>
        </Card>
      )}

      {showDeleteConfirm && (
        <Dialog
          title="Delete Test Runs"
          text={`Delete ${selectedRuns.size} selected run${selectedRuns.size === 1 ? "" : "s"}? This action cannot be undone.`}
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
          <div className="flex flex-wrap items-center justify-between gap-3 bg-(--stitch-surface-low) px-5 py-4">
            <div>
              <h2 className="font-semibold text-(--stitch-on-surface)">
                Matching runs
              </h2>
              <p className="text-sm text-(--stitch-on-surface-muted)">
                {loading
                  ? "Searching…"
                  : `${result?.runs.length ?? 0} runs on this page · Page ${pageIndex + 1}`}
              </p>
            </div>
            <div className="flex items-center gap-2">
              {selectedRuns.size > 0 && !loading && (
                <>
                  <MarkerEditor
                    runs={selected}
                    onUpdated={handleMarkersUpdated}
                  />
                  <button
                    type="button"
                    onClick={() => setShowDeleteConfirm(true)}
                    className="inline-flex items-center gap-2 rounded bg-(--status-failure) px-3 py-2 text-sm text-white"
                  >
                    <Trash2 className="h-4 w-4" />
                    Delete ({selectedRuns.size})
                  </button>
                </>
              )}
              {loading && (
                <LoaderCircle
                  className="h-5 w-5 animate-spin text-(--stitch-primary)"
                  aria-label="Searching"
                />
              )}
            </div>
          </div>

          {!loading && result?.runs.length === 0 ? (
            <div className="px-6 py-12 text-center">
              <p className="font-medium text-(--stitch-on-surface)">
                No matching runs
              </p>
              <p className="mt-1 text-sm text-(--stitch-on-surface-muted)">
                Try changing your filters or OQL expression.
              </p>
            </div>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full min-w-[760px] divide-y divide-(--stitch-outline)">
                <thead className="bg-(--stitch-surface-card)">
                  <tr className="text-left text-xs uppercase text-(--stitch-on-surface-muted)">
                    <th className="w-12 px-4 py-3">
                      <input
                        type="checkbox"
                        checked={
                          (result?.runs.length ?? 0) > 0 &&
                          selectedRuns.size === result?.runs.length
                        }
                        onChange={togglePageSelection}
                        disabled={loading}
                        aria-label="Select all runs on this page"
                      />
                    </th>
                    <th className="px-4 py-3">Run</th>
                    <th className="px-4 py-3">Started (UTC)</th>
                    <th className="px-4 py-3">Markers</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-(--stitch-outline)">
                  {(result?.runs ?? []).map((run) => (
                    <tr
                      key={run.id}
                      className="align-top hover:bg-(--stitch-surface-low)"
                    >
                      <td className="px-4 py-4">
                        <input
                          type="checkbox"
                          checked={selectedRuns.has(run.id)}
                          onChange={() => toggleRun(run.id)}
                          disabled={loading}
                          aria-label={`Select run ${run.name || run.id}`}
                        />
                      </td>
                      <td className="px-4 py-4">
                        <Link
                          to={`/runs/${encodeURIComponent(run.id)}`}
                          className="font-medium text-(--stitch-primary) hover:underline"
                        >
                          {run.name || "Unnamed run"}
                        </Link>
                        <p className="mt-1 break-all font-mono text-xs text-(--stitch-on-surface-muted)">
                          {run.id}
                        </p>
                      </td>
                      <td className="whitespace-nowrap px-4 py-4 text-sm text-(--stitch-on-surface-muted)">
                        {run.startTime
                          ? new Date(run.startTime).toLocaleString(undefined, {
                              timeZone: "UTC",
                              timeZoneName: "short",
                            })
                          : "Not recorded"}
                      </td>
                      <td className="max-w-xl px-4 py-4">
                        <MarkerChips markers={run.markers} />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}

          <div className="flex items-center justify-between gap-3 bg-(--stitch-surface-card) px-5 py-4">
            <button
              type="button"
              onClick={goToPreviousPage}
              disabled={pageIndex === 0 || loading}
              className="inline-flex items-center gap-1 rounded px-3 py-2 text-sm text-(--stitch-on-surface-muted) hover:bg-(--stitch-surface-low) disabled:opacity-40"
            >
              <ChevronLeft className="h-4 w-4" /> Previous
            </button>
            <span className="text-xs text-(--stitch-on-surface-muted)">
              Up to {PAGE_SIZE} results per page
            </span>
            <button
              type="button"
              onClick={goToNextPage}
              disabled={!result?.pagination.hasMore || loading}
              className="inline-flex items-center gap-1 rounded px-3 py-2 text-sm text-(--stitch-on-surface-muted) hover:bg-(--stitch-surface-low) disabled:opacity-40"
            >
              Next <ChevronRight className="h-4 w-4" />
            </button>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
