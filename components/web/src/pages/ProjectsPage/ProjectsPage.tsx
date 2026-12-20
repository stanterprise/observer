import { useCallback, useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import {
  AlertCircle,
  ChevronDown,
  ChevronRight,
  FolderTree,
  LoaderCircle,
  Pencil,
  Plus,
  Trash2,
} from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import Dialog from "@/components/Dialog";
import { PageTitle } from "@/components/PageTitle";
import { ProjectDialog } from "@/components/metrics/ConfigDialogs";
import { FavoriteToggle } from "@/components/metrics/FavoriteToggle";
import {
  createProject,
  deleteProject,
  errorMessage,
  listProjects,
  projectTree,
  updateProject,
  type ProjectSummary,
} from "@/lib/projects";
import {
  deleteProjectMessage,
  iconButton,
  primaryButton,
  primaryButtonStyle,
} from "./shared";

type EditorState =
  | { mode: "create"; parentId: string | null }
  | { mode: "edit"; project: ProjectSummary };

export function ProjectsPage() {
  const [projects, setProjects] = useState<ProjectSummary[]>([]);
  const [truncated, setTruncated] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set());
  const [editor, setEditor] = useState<EditorState | null>(null);
  const [pendingDelete, setPendingDelete] = useState<ProjectSummary | null>(
    null,
  );
  const [deleting, setDeleting] = useState(false);

  const load = useCallback(async () => {
    try {
      const list = await listProjects();
      setProjects(list.projects);
      setTruncated(list.truncated);
      setError(null);
    } catch (failure) {
      setError(errorMessage(failure, "Failed to load projects"));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const tree = useMemo(() => projectTree(projects), [projects]);

  const handleDelete = async () => {
    if (!pendingDelete) return;
    setDeleting(true);
    try {
      await deleteProject(pendingDelete.id);
      await load();
    } catch (failure) {
      setError(deleteProjectMessage(failure));
    } finally {
      setPendingDelete(null);
      setDeleting(false);
    }
  };

  const toggle = (id: string) =>
    setCollapsed((previous) => {
      const next = new Set(previous);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  const renderLevel = (parentId: string | null, depth: number) =>
    (tree.get(parentId) ?? []).map((project) => {
      const children = tree.get(project.id) ?? [];
      const open = !collapsed.has(project.id);
      return (
        <li key={project.id}>
          <div
            className="flex items-center gap-2 py-2 pr-4 transition-colors hover:bg-(--stitch-surface-low)"
            style={{ paddingLeft: `${1 + depth * 1.5}rem` }}
          >
            {children.length > 0 ? (
              <button
                type="button"
                className="inline-flex h-6 w-6 items-center justify-center rounded text-(--stitch-on-surface-muted) hover:text-(--stitch-on-surface)"
                aria-label={`${open ? "Collapse" : "Expand"} ${project.name}`}
                aria-expanded={open}
                onClick={() => toggle(project.id)}
              >
                {open ? (
                  <ChevronDown className="h-4 w-4" />
                ) : (
                  <ChevronRight className="h-4 w-4" />
                )}
              </button>
            ) : (
              <span className="inline-block h-6 w-6" />
            )}
            <FavoriteToggle
              projectId={project.id}
              projectName={project.name}
              favorite={project.favorite}
              onChange={(favorite) =>
                setProjects((current) =>
                  current.map((item) =>
                    item.id === project.id ? { ...item, favorite } : item,
                  ),
                )
              }
            />
            <div className="min-w-0 flex-1">
              <Link
                to={`/projects/${encodeURIComponent(project.id)}`}
                className="font-medium text-(--stitch-on-surface) hover:text-(--stitch-primary)"
              >
                {project.name}
              </Link>
              <span className="ml-3 text-xs text-(--stitch-on-surface-subtle)">
                {project.metricCount} metric
                {project.metricCount === 1 ? "" : "s"}
                {project.childCount > 0 &&
                  ` · ${project.childCount} sub-project${project.childCount === 1 ? "" : "s"}`}
              </span>
            </div>
            <div className="flex shrink-0 items-center gap-1">
              <button
                type="button"
                className={iconButton}
                aria-label={`Add sub-project to ${project.name}`}
                title="Add sub-project"
                onClick={() =>
                  setEditor({ mode: "create", parentId: project.id })
                }
              >
                <Plus className="h-4 w-4" />
              </button>
              <button
                type="button"
                className={iconButton}
                aria-label={`Edit ${project.name}`}
                title="Edit or move"
                onClick={() => setEditor({ mode: "edit", project })}
              >
                <Pencil className="h-4 w-4" />
              </button>
              <button
                type="button"
                className={`${iconButton} hover:text-(--status-failure)`}
                aria-label={`Delete ${project.name}`}
                title="Delete"
                onClick={() => setPendingDelete(project)}
              >
                <Trash2 className="h-4 w-4" />
              </button>
            </div>
          </div>
          {open && children.length > 0 && (
            <ul>{renderLevel(project.id, depth + 1)}</ul>
          )}
        </li>
      );
    });

  return (
    <div className="space-y-6">
      <PageTitle title="Projects" />
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <FolderTree className="h-6 w-6 text-(--stitch-primary)" />
            <h1 className="text-3xl font-bold text-(--stitch-on-surface)">
              Projects
            </h1>
          </div>
          <p className="text-(--stitch-on-surface-muted)">
            Organize quality metrics. Each metric measures the runs selected by
            a saved filter; nesting does not roll up child metrics.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Link
            to="/scorecards"
            className="inline-flex items-center gap-2 rounded-md px-3 py-2 text-sm font-medium text-(--stitch-primary) hover:bg-(--stitch-primary-soft)"
          >
            Scorecards
          </Link>
          <button
            type="button"
            onClick={() => setEditor({ mode: "create", parentId: null })}
            className={primaryButton}
            style={primaryButtonStyle}
          >
            <Plus className="h-4 w-4" />
            New project
          </button>
        </div>
      </div>

      {error && (
        <Card className="border border-(--status-failure-border) bg-(--status-failure-soft)">
          <CardContent className="flex items-center gap-2 py-4 text-(--status-failure)">
            <AlertCircle className="h-5 w-5 shrink-0" />
            <span role="alert" className="font-medium">
              {error}
            </span>
          </CardContent>
        </Card>
      )}

      <Card>
        <CardContent className="p-0">
          {loading ? (
            <div className="flex items-center justify-center gap-2 py-16 text-(--stitch-on-surface-muted)">
              <LoaderCircle className="h-5 w-5 animate-spin" />
              Loading projects…
            </div>
          ) : projects.length === 0 ? (
            <div className="space-y-2 px-6 py-16 text-center text-(--stitch-on-surface-muted)">
              <p className="font-medium text-(--stitch-on-surface)">
                No projects yet
              </p>
              <p className="text-sm">
                Create a project, then add metrics that reference your saved{" "}
                <Link to="/filters" className="text-(--stitch-primary)">
                  filters
                </Link>
                .
              </p>
            </div>
          ) : (
            <ul className="py-2">{renderLevel(null, 0)}</ul>
          )}
        </CardContent>
      </Card>
      {truncated && (
        <p className="text-xs text-(--status-warning)">
          The project list is truncated; not every project is shown.
        </p>
      )}

      {editor && (
        <ProjectDialog
          title={editor.mode === "create" ? "New project" : "Edit project"}
          confirmLabel={editor.mode === "create" ? "Create project" : "Save"}
          project={editor.mode === "edit" ? editor.project : undefined}
          defaultParentId={editor.mode === "create" ? editor.parentId : null}
          onClose={() => setEditor(null)}
          onSave={async (input) => {
            if (editor.mode === "edit") {
              await updateProject(editor.project.id, input);
            } else {
              await createProject(input);
            }
            setEditor(null);
            await load();
          }}
        />
      )}

      {pendingDelete && (
        <Dialog
          title="Delete project"
          text={`Delete “${pendingDelete.name}”? Projects that still have sub-projects or metrics cannot be deleted; move or delete those first.`}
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
