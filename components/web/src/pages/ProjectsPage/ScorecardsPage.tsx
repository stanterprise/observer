import { useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import {
  AlertCircle,
  LayoutDashboard,
  LoaderCircle,
  Settings2,
  X,
} from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import { PageTitle } from "@/components/PageTitle";
import {
  LiveMetricCard,
  WindowControls,
} from "@/components/metrics/MetricStatus";
import {
  ApiError,
  errorMessage,
  getProject,
  listProjects,
  loadDashboardSelection,
  projectPath,
  saveDashboardSelection,
  type MetricTypeDefinition,
  type ProjectDetail,
  type ProjectSummary,
} from "@/lib/projects";
import { useMetricCatalog, useSharedAnchor } from "@/lib/useMetricEvaluation";
import { secondaryButton } from "./shared";

type Section =
  | { status: "loading" }
  | { status: "ready"; project: ProjectDetail }
  | { status: "missing" }
  | { status: "error"; message: string };

function ProjectSection({
  projectId,
  preset,
  anchor,
  types,
  onRemove,
}: {
  projectId: string;
  preset: string;
  anchor: string;
  types: Map<string, MetricTypeDefinition>;
  onRemove: () => void;
}) {
  const [section, setSection] = useState<Section>({ status: "loading" });

  useEffect(() => {
    let active = true;
    getProject(projectId)
      .then((project) => active && setSection({ status: "ready", project }))
      .catch((failure) => {
        if (!active) return;
        setSection(
          failure instanceof ApiError && failure.status === 404
            ? { status: "missing" }
            : {
                status: "error",
                message: errorMessage(failure, "Failed to load project"),
              },
        );
      });
    return () => {
      active = false;
    };
  }, [projectId]);

  if (section.status === "loading") {
    return (
      <div className="flex items-center gap-2 text-sm text-(--stitch-on-surface-muted)">
        <LoaderCircle className="h-4 w-4 animate-spin" />
        Loading project…
      </div>
    );
  }
  if (section.status !== "ready") {
    return (
      <Card className="border border-(--status-warning-border) bg-(--status-warning-soft)">
        <CardContent className="flex items-center justify-between gap-3 py-3 text-sm text-(--status-warning)">
          <span className="flex items-center gap-2">
            <AlertCircle className="h-4 w-4" />
            {section.status === "missing"
              ? "A selected project no longer exists."
              : section.message}
          </span>
          <button
            type="button"
            onClick={onRemove}
            className="font-medium underline-offset-2 hover:underline"
          >
            Remove from dashboard
          </button>
        </CardContent>
      </Card>
    );
  }

  const { project } = section;
  return (
    <section className="space-y-3" aria-label={project.name}>
      <div className="flex items-baseline justify-between gap-3">
        <h2 className="text-lg font-semibold text-(--stitch-on-surface)">
          <span className="text-(--stitch-on-surface-subtle)">
            {project.ancestors.map((ancestor) => `${ancestor.name} / `)}
          </span>
          <Link
            to={`/projects/${encodeURIComponent(project.id)}`}
            className="hover:text-(--stitch-primary)"
          >
            {project.name}
          </Link>
        </h2>
        <button
          type="button"
          onClick={onRemove}
          className="inline-flex items-center gap-1 text-xs text-(--stitch-on-surface-muted) hover:text-(--stitch-on-surface)"
          aria-label={`Remove ${project.name} from dashboard`}
        >
          <X className="h-3.5 w-3.5" />
          Remove
        </button>
      </div>
      {project.metrics.length === 0 ? (
        <p className="text-sm text-(--stitch-on-surface-muted)">
          No metrics in this project.{" "}
          <Link
            to={`/projects/${encodeURIComponent(project.id)}`}
            className="text-(--stitch-primary)"
          >
            Add one
          </Link>
          .
        </p>
      ) : (
        <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
          {project.metrics.map((metric) => (
            <LiveMetricCard
              key={metric.id}
              metric={metric}
              type={types.get(metric.type)}
              preset={preset}
              anchor={anchor}
            />
          ))}
        </div>
      )}
    </section>
  );
}

export function ScorecardsPage() {
  const [selected, setSelected] = useState<string[]>(() =>
    loadDashboardSelection(),
  );
  const [projects, setProjects] = useState<ProjectSummary[] | null>(null);
  const [listError, setListError] = useState<string | null>(null);
  const [choosing, setChoosing] = useState(false);
  const { catalog, error: catalogError } = useMetricCatalog();
  const [preset, setPreset] = useState<string | null>(null);
  const { anchor, advance } = useSharedAnchor(
    catalog?.anchorGranularitySeconds,
  );
  const activePreset = preset ?? catalog?.defaultWindow ?? "30d";
  const types = useMemo(
    () => new Map((catalog?.types ?? []).map((type) => [type.id, type])),
    [catalog],
  );

  useEffect(() => {
    listProjects()
      .then((list) => setProjects(list.projects))
      .catch((failure) =>
        setListError(errorMessage(failure, "Failed to load projects")),
      );
  }, []);

  const update = (next: string[]) => {
    setSelected(next);
    saveDashboardSelection(next);
  };
  const toggle = (projectId: string) =>
    update(
      selected.includes(projectId)
        ? selected.filter((id) => id !== projectId)
        : [...selected, projectId],
    );

  const options = (projects ?? [])
    .map((project) => ({
      id: project.id,
      label: projectPath(projects ?? [], project),
      metricCount: project.metricCount,
    }))
    .sort((left, right) => left.label.localeCompare(right.label));

  return (
    <div className="space-y-6">
      <PageTitle title="Scorecards" />
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <LayoutDashboard className="h-6 w-6 text-(--stitch-primary)" />
            <h1 className="text-3xl font-bold text-(--stitch-on-surface)">
              Scorecards
            </h1>
          </div>
          <p className="text-(--stitch-on-surface-muted)">
            Quality metrics for the projects you follow. Each grade is
            independent; there is no combined project grade.
          </p>
        </div>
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
            className={secondaryButton}
            aria-expanded={choosing}
            onClick={() => setChoosing((value) => !value)}
          >
            <Settings2 className="h-4 w-4" />
            Choose projects
          </button>
        </div>
      </div>

      {(listError || catalogError) && (
        <p role="alert" className="text-sm text-(--status-failure)">
          {listError ?? catalogError}
        </p>
      )}

      {choosing && (
        <Card>
          <CardContent className="space-y-2 py-4">
            {projects === null ? (
              <p className="text-sm text-(--stitch-on-surface-muted)">
                Loading projects…
              </p>
            ) : options.length === 0 ? (
              <p className="text-sm text-(--stitch-on-surface-muted)">
                No projects yet.{" "}
                <Link to="/projects" className="text-(--stitch-primary)">
                  Create one
                </Link>
                .
              </p>
            ) : (
              <fieldset className="grid gap-1 sm:grid-cols-2 lg:grid-cols-3">
                <legend className="sr-only">Projects on the dashboard</legend>
                {options.map((option) => (
                  <label
                    key={option.id}
                    className="flex cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-sm text-(--stitch-on-surface) hover:bg-(--stitch-surface-low)"
                  >
                    <input
                      type="checkbox"
                      checked={selected.includes(option.id)}
                      onChange={() => toggle(option.id)}
                      className="accent-(--stitch-primary)"
                    />
                    <span className="truncate">{option.label}</span>
                    <span className="ml-auto text-xs text-(--stitch-on-surface-subtle)">
                      {option.metricCount}
                    </span>
                  </label>
                ))}
              </fieldset>
            )}
          </CardContent>
        </Card>
      )}

      {selected.length === 0 ? (
        <Card>
          <CardContent className="space-y-2 py-16 text-center text-(--stitch-on-surface-muted)">
            <p className="font-medium text-(--stitch-on-surface)">
              No projects selected
            </p>
            <p className="text-sm">
              Use “Choose projects” to add projects to your dashboard.
            </p>
          </CardContent>
        </Card>
      ) : (
        <div className="space-y-8">
          {selected.map((projectId) => (
            <ProjectSection
              key={projectId}
              projectId={projectId}
              preset={activePreset}
              anchor={anchor}
              types={types}
              onRemove={() => update(selected.filter((id) => id !== projectId))}
            />
          ))}
        </div>
      )}
    </div>
  );
}
