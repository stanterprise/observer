import { useCallback, useEffect, useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";
import {
  AlertCircle,
  ChevronRight,
  FolderTree,
  Gauge,
  LoaderCircle,
  Pencil,
  Plus,
  Trash2,
} from "lucide-react";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/Card";
import Dialog from "@/components/Dialog";
import { PageTitle } from "@/components/PageTitle";
import {
  MetricDialog,
  ProjectDialog,
} from "@/components/metrics/ConfigDialogs";
import {
  LiveMetricCard,
  WindowControls,
} from "@/components/metrics/MetricStatus";
import {
  ApiError,
  createMetric,
  createProject,
  deleteProject,
  errorMessage,
  getProject,
  updateProject,
  type ProjectDetail,
} from "@/lib/projects";
import { useMetricCatalog, useSharedAnchor } from "@/lib/useMetricEvaluation";
import { FavoriteToggle } from "@/components/metrics/FavoriteToggle";
import {
  deleteProjectMessage,
  iconButton,
  primaryButton,
  primaryButtonStyle,
  secondaryButton,
} from "./shared";

type Editor = "edit" | "child" | "metric" | null;

export function ProjectDetailPage() {
  const { projectId = "" } = useParams();
  const navigate = useNavigate();
  const [project, setProject] = useState<ProjectDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [notFound, setNotFound] = useState(false);
  const [editor, setEditor] = useState<Editor>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const { catalog, error: catalogError } = useMetricCatalog();
  const [preset, setPreset] = useState<string | null>(null);
  const { anchor, advance } = useSharedAnchor(
    catalog?.anchorGranularitySeconds,
  );
  const activePreset = preset ?? catalog?.defaultWindow ?? "30d";

  const load = useCallback(async () => {
    try {
      setProject(await getProject(projectId));
      setError(null);
      setNotFound(false);
    } catch (failure) {
      if (failure instanceof ApiError && failure.status === 404) {
        setNotFound(true);
      } else {
        setError(errorMessage(failure, "Failed to load project"));
      }
    } finally {
      setLoading(false);
    }
  }, [projectId]);

  useEffect(() => {
    setLoading(true);
    void load();
  }, [load]);

  const handleDelete = async () => {
    if (!project) return;
    setDeleting(true);
    try {
      await deleteProject(project.id);
      navigate(
        project.parentId
          ? `/projects/${encodeURIComponent(project.parentId)}`
          : "/projects",
      );
    } catch (failure) {
      setError(deleteProjectMessage(failure));
      setConfirmDelete(false);
      setDeleting(false);
    }
  };

  if (loading && !project) {
    return (
      <div className="flex items-center justify-center gap-2 py-16 text-(--stitch-on-surface-muted)">
        <LoaderCircle className="h-5 w-5 animate-spin" />
        Loading project…
      </div>
    );
  }
  if (notFound || !project) {
    return (
      <div className="space-y-4 py-16 text-center text-(--stitch-on-surface-muted)">
        <PageTitle title="Project not found" />
        <p className="font-medium text-(--stitch-on-surface)">
          {notFound ? "Project not found" : (error ?? "Project unavailable")}
        </p>
        <Link to="/projects" className="text-(--stitch-primary)">
          Back to projects
        </Link>
      </div>
    );
  }

  const types = new Map((catalog?.types ?? []).map((type) => [type.id, type]));

  return (
    <div className="space-y-6">
      <PageTitle title={project.name} />
      <nav
        aria-label="Breadcrumb"
        className="flex flex-wrap items-center gap-1 text-sm text-(--stitch-on-surface-muted)"
      >
        <Link to="/projects" className="hover:text-(--stitch-primary)">
          Projects
        </Link>
        {project.ancestors.map((ancestor) => (
          <span key={ancestor.id} className="inline-flex items-center gap-1">
            <ChevronRight className="h-3.5 w-3.5" aria-hidden="true" />
            <Link
              to={`/projects/${encodeURIComponent(ancestor.id)}`}
              className="hover:text-(--stitch-primary)"
            >
              {ancestor.name}
            </Link>
          </span>
        ))}
      </nav>

      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 space-y-1">
          <div className="flex items-center gap-2">
            <FolderTree className="h-6 w-6 shrink-0 text-(--stitch-primary)" />
            <h1 className="truncate text-3xl font-bold text-(--stitch-on-surface)">
              {project.name}
            </h1>
            <FavoriteToggle
              projectId={project.id}
              projectName={project.name}
              favorite={project.favorite}
              onChange={(favorite) =>
                setProject((current) => current && { ...current, favorite })
              }
            />
          </div>
          {project.description && (
            <p className="text-(--stitch-on-surface-muted)">
              {project.description}
            </p>
          )}
        </div>
        <div className="flex items-center gap-1">
          <button
            type="button"
            className={iconButton}
            aria-label="Edit project"
            title="Edit or move"
            onClick={() => setEditor("edit")}
          >
            <Pencil className="h-4 w-4" />
          </button>
          <button
            type="button"
            className={`${iconButton} hover:text-(--status-failure)`}
            aria-label="Delete project"
            title="Delete"
            onClick={() => setConfirmDelete(true)}
          >
            <Trash2 className="h-4 w-4" />
          </button>
        </div>
      </div>

      {(error || catalogError) && (
        <Card className="border border-(--status-failure-border) bg-(--status-failure-soft)">
          <CardContent className="flex items-center gap-2 py-4 text-(--status-failure)">
            <AlertCircle className="h-5 w-5 shrink-0" />
            <span role="alert" className="font-medium">
              {error ?? catalogError}
            </span>
          </CardContent>
        </Card>
      )}

      <section className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h2 className="flex items-center gap-2 text-lg font-semibold text-(--stitch-on-surface)">
            <Gauge className="h-5 w-5 text-(--stitch-primary)" />
            Metrics
          </h2>
          <div className="flex flex-wrap items-center gap-3">
            {catalog && (
              <WindowControls
                windows={catalog.windows}
                preset={activePreset}
                onPresetChange={setPreset}
                anchor={anchor}
                onAdvance={advance}
              />
            )}
            <button
              type="button"
              className={primaryButton}
              style={primaryButtonStyle}
              onClick={() => setEditor("metric")}
            >
              <Plus className="h-4 w-4" />
              Add metric
            </button>
          </div>
        </div>
        {project.metrics.length === 0 ? (
          <Card>
            <CardContent className="py-10 text-center text-sm text-(--stitch-on-surface-muted)">
              This project has no metrics. Add one to measure the runs selected
              by a saved filter.
            </CardContent>
          </Card>
        ) : (
          <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
            {project.metrics.map((metric) => (
              <LiveMetricCard
                key={metric.id}
                metric={metric}
                type={types.get(metric.type)}
                preset={activePreset}
                anchor={anchor}
              />
            ))}
          </div>
        )}
      </section>

      <Card>
        <CardHeader className="flex flex-row items-center justify-between gap-3">
          <CardTitle className="text-lg">Sub-projects</CardTitle>
          <button
            type="button"
            className={secondaryButton}
            onClick={() => setEditor("child")}
          >
            <Plus className="h-4 w-4" />
            Add sub-project
          </button>
        </CardHeader>
        <CardContent className="p-0">
          {project.children.length === 0 ? (
            <p className="px-6 pb-6 text-sm text-(--stitch-on-surface-muted)">
              No sub-projects.
            </p>
          ) : (
            <ul className="divide-y divide-(--stitch-outline)">
              {project.children.map((child) => (
                <li key={child.id}>
                  <Link
                    to={`/projects/${encodeURIComponent(child.id)}`}
                    className="flex items-center justify-between px-6 py-3 transition-colors hover:bg-(--stitch-surface-low)"
                  >
                    <span className="font-medium text-(--stitch-on-surface)">
                      {child.name}
                    </span>
                    <span className="text-xs text-(--stitch-on-surface-subtle)">
                      {child.metricCount} metric
                      {child.metricCount === 1 ? "" : "s"}
                      {child.childCount > 0 &&
                        ` · ${child.childCount} sub-project${child.childCount === 1 ? "" : "s"}`}
                    </span>
                  </Link>
                </li>
              ))}
            </ul>
          )}
        </CardContent>
      </Card>

      {editor === "edit" && (
        <ProjectDialog
          title="Edit project"
          confirmLabel="Save"
          project={project}
          onClose={() => setEditor(null)}
          onSave={async (input) => {
            await updateProject(project.id, input);
            setEditor(null);
            await load();
          }}
        />
      )}
      {editor === "child" && (
        <ProjectDialog
          title="New sub-project"
          confirmLabel="Create project"
          defaultParentId={project.id}
          onClose={() => setEditor(null)}
          onSave={async (input) => {
            await createProject(input);
            setEditor(null);
            await load();
          }}
        />
      )}
      {editor === "metric" && (
        <MetricDialog
          title="Add metric"
          confirmLabel="Create metric"
          onClose={() => setEditor(null)}
          onSave={async (input) => {
            await createMetric(project.id, input);
            setEditor(null);
            await load();
          }}
        />
      )}
      {confirmDelete && (
        <Dialog
          title="Delete project"
          text={`Delete “${project.name}”? Projects that still have sub-projects or metrics cannot be deleted; move or delete those first.`}
          icon={<AlertCircle className="h-5 w-5" />}
          confirmVariant="danger"
          disabled={deleting}
          onConfirm={() => void handleDelete()}
          onCancel={() => {
            if (!deleting) setConfirmDelete(false);
          }}
          onSuccessButtonContent={deleting ? "Deleting..." : "Delete"}
        />
      )}
    </div>
  );
}
