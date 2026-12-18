import { useCallback, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import {
  AlertCircle,
  Filter,
  LoaderCircle,
  Pencil,
  Play,
  Plus,
  Trash2,
} from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import Dialog from "@/components/Dialog";
import { FilterDialog } from "@/components/FilterDialog";
import { PageTitle } from "@/components/PageTitle";
import {
  createFilter,
  deleteFilter,
  exploreLink,
  filterDisplayName,
  listFilters,
  updateFilter,
  type SavedFilter,
} from "@/lib/filters";

type EditorState = { mode: "create" } | { mode: "edit"; filter: SavedFilter };

function formatTimestamp(value: string): string {
  return new Date(value).toLocaleString();
}

const iconButton =
  "inline-flex h-9 w-9 items-center justify-center rounded-md text-(--stitch-on-surface-muted) transition-colors hover:bg-(--stitch-surface-highest) hover:text-(--stitch-on-surface) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)";

export function FiltersPage() {
  const [filters, setFilters] = useState<SavedFilter[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [editor, setEditor] = useState<EditorState | null>(null);
  const [pendingDelete, setPendingDelete] = useState<SavedFilter | null>(null);
  const [deleting, setDeleting] = useState(false);

  const load = useCallback(async () => {
    try {
      setFilters(await listFilters());
      setError(null);
    } catch (failure) {
      setError(
        failure instanceof Error ? failure.message : "Failed to load filters",
      );
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const handleDelete = async () => {
    if (!pendingDelete) return;
    setDeleting(true);
    try {
      await deleteFilter(pendingDelete.id);
      setFilters((previous) =>
        previous.filter((filter) => filter.id !== pendingDelete.id),
      );
    } catch (failure) {
      setError(
        failure instanceof Error ? failure.message : "Failed to delete filter",
      );
    } finally {
      setPendingDelete(null);
      setDeleting(false);
    }
  };

  return (
    <div className="space-y-6">
      <PageTitle title="Filters" />
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <Filter className="h-6 w-6 text-(--stitch-primary)" />
            <h1 className="text-3xl font-bold text-(--stitch-on-surface)">
              Filters
            </h1>
          </div>
          <p className="text-(--stitch-on-surface-muted)">
            Saved OQL queries. Open one in Explore to run it against the latest
            data.
          </p>
        </div>
        <button
          type="button"
          onClick={() => setEditor({ mode: "create" })}
          className="inline-flex items-center gap-2 rounded-md px-4 py-2 text-sm font-medium text-(--stitch-on-primary) shadow-sm transition-all hover:brightness-105 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) focus-visible:ring-offset-2"
          style={{
            backgroundImage:
              "linear-gradient(135deg, var(--stitch-primary), var(--stitch-primary-end))",
          }}
        >
          <Plus className="h-4 w-4" />
          New filter
        </button>
      </div>

      {error && (
        <Card className="border border-(--status-failure-border) bg-(--status-failure-soft)">
          <CardContent className="flex items-center gap-2 py-4 text-(--status-failure)">
            <AlertCircle className="h-5 w-5 shrink-0" />
            <span className="font-medium">{error}</span>
          </CardContent>
        </Card>
      )}

      <Card>
        <CardContent className="p-0">
          {loading ? (
            <div className="flex items-center justify-center gap-2 py-16 text-(--stitch-on-surface-muted)">
              <LoaderCircle className="h-5 w-5 animate-spin" />
              Loading filters...
            </div>
          ) : filters.length === 0 ? (
            <div className="space-y-2 px-6 py-16 text-center text-(--stitch-on-surface-muted)">
              <p className="font-medium text-(--stitch-on-surface)">
                No saved filters yet.
              </p>
              <p className="text-sm">
                Build a query in{" "}
                <Link to="/explore" className="text-(--stitch-primary)">
                  Explore
                </Link>{" "}
                and choose “Save as filter”.
              </p>
            </div>
          ) : (
            <ul className="divide-y divide-(--stitch-outline)">
              {filters.map((filter) => (
                <li
                  key={filter.id}
                  className="flex flex-col gap-3 px-6 py-4 transition-colors hover:bg-(--stitch-surface-low) sm:flex-row sm:items-start sm:justify-between"
                >
                  <div className="min-w-0 flex-1 space-y-2">
                    <Link
                      to={exploreLink(filter.oql)}
                      className={
                        filter.name
                          ? "text-base font-semibold text-(--stitch-on-surface) hover:text-(--stitch-primary)"
                          : "text-base font-semibold italic text-(--stitch-on-surface-muted) hover:text-(--stitch-primary)"
                      }
                    >
                      {filterDisplayName(filter)}
                    </Link>
                    <pre className="max-h-32 overflow-auto whitespace-pre-wrap break-words rounded-md bg-(--stitch-surface-low) px-3 py-2 font-mono text-xs text-(--stitch-on-surface-muted)">
                      {filter.oql}
                    </pre>
                    <p className="text-xs text-(--stitch-on-surface-subtle)">
                      Created {formatTimestamp(filter.createdAt)}
                      {new Date(filter.updatedAt).getTime() !==
                        new Date(filter.createdAt).getTime() &&
                        ` · Updated ${formatTimestamp(filter.updatedAt)}`}
                    </p>
                  </div>
                  <div className="flex shrink-0 items-center gap-1">
                    <Link
                      to={exploreLink(filter.oql)}
                      className="inline-flex items-center gap-1.5 rounded-md px-3 py-2 text-sm font-medium text-(--stitch-primary) transition-colors hover:bg-(--stitch-primary-soft) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)"
                    >
                      <Play className="h-4 w-4" />
                      Open in Explore
                    </Link>
                    <button
                      type="button"
                      onClick={() => setEditor({ mode: "edit", filter })}
                      className={iconButton}
                      aria-label={`Edit ${filterDisplayName(filter)}`}
                      title="Edit filter"
                    >
                      <Pencil className="h-4 w-4" />
                    </button>
                    <button
                      type="button"
                      onClick={() => setPendingDelete(filter)}
                      className={`${iconButton} hover:text-(--status-failure)`}
                      aria-label={`Delete ${filterDisplayName(filter)}`}
                      title="Delete filter"
                    >
                      <Trash2 className="h-4 w-4" />
                    </button>
                  </div>
                </li>
              ))}
            </ul>
          )}
        </CardContent>
      </Card>

      {editor && (
        <FilterDialog
          title={editor.mode === "create" ? "New filter" : "Edit filter"}
          confirmLabel={editor.mode === "create" ? "Create filter" : "Save"}
          initialName={editor.mode === "edit" ? (editor.filter.name ?? "") : ""}
          initialOql={editor.mode === "edit" ? editor.filter.oql : ""}
          editableOql
          onClose={() => setEditor(null)}
          onSave={async (input) => {
            if (editor.mode === "edit") {
              const updated = await updateFilter(editor.filter.id, input);
              setFilters((previous) =>
                previous.map((filter) =>
                  filter.id === updated.id ? updated : filter,
                ),
              );
            } else {
              const created = await createFilter(input);
              setFilters((previous) => [created, ...previous]);
            }
            setEditor(null);
          }}
        />
      )}

      {pendingDelete && (
        <Dialog
          title="Delete filter"
          text={`Delete “${filterDisplayName(pendingDelete)}”? This cannot be undone. Test runs are not affected.`}
          icon={<AlertCircle className="h-5 w-5" />}
          confirmVariant="danger"
          disabled={deleting}
          onConfirm={() => void handleDelete()}
          onCancel={() => {
            if (!deleting) setPendingDelete(null);
          }}
          onSuccessButtonContent={deleting ? "Deleting..." : "Delete"}
        />
      )}
    </div>
  );
}
