import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { AlertCircle, LoaderCircle } from "lucide-react";
import { Card, CardContent } from "@/components/Card";
import {
  ApiError,
  errorMessage,
  getProject,
  type MetricTypeDefinition,
  type ProjectDetail,
} from "@/lib/projects";
import { FavoriteToggle } from "./FavoriteToggle";
import { LiveMetricCard } from "./MetricStatus";

type Section =
  | { status: "loading" }
  | { status: "ready"; project: ProjectDetail }
  | { status: "missing" }
  | { status: "error"; message: string };

/** One project's heading, favorite star and live metric cards. */
export function ProjectScorecard({
  projectId,
  preset,
  anchor,
  types,
  onFavoriteChange,
}: {
  projectId: string;
  preset: string;
  anchor: string;
  types: Map<string, MetricTypeDefinition>;
  onFavoriteChange?: (favorite: boolean) => void;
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
        <CardContent className="flex items-center gap-2 py-3 text-sm text-(--status-warning)">
          <AlertCircle className="h-4 w-4" />
          {section.status === "missing"
            ? "This project no longer exists."
            : section.message}
        </CardContent>
      </Card>
    );
  }

  const { project } = section;
  return (
    <section className="space-y-3" aria-label={project.name}>
      <div className="flex items-center gap-1">
        <FavoriteToggle
          projectId={project.id}
          projectName={project.name}
          favorite={project.favorite}
          onChange={onFavoriteChange}
        />
        <h2 className="min-w-0 truncate text-lg font-semibold text-(--stitch-on-surface)">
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
        <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-3">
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
