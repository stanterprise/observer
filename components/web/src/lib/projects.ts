import { apiUrl } from "@/lib/config";

export type Project = {
  id: string;
  parentId: string | null;
  name: string;
  description: string | null;
  favorite: boolean;
  createdAt: string;
  updatedAt: string;
};

export type ProjectSummary = Project & {
  childCount: number;
  metricCount: number;
};

export type MetricSummary = {
  id: string;
  projectId: string;
  filterId: string;
  type: string;
  name: string;
  description: string | null;
  calculationRevision: number;
  sortOrder: number;
  createdAt: string;
  updatedAt: string;
  filterName: string | null;
  filterOql: string;
  projectName: string;
};

export type ProjectDetail = ProjectSummary & {
  ancestors: Project[];
  children: ProjectSummary[];
  metrics: MetricSummary[];
};

export type ProjectList = {
  projects: ProjectSummary[];
  truncated: boolean;
  maxDepth: number;
};

export type MetricTypeDefinition = {
  id: string;
  displayName: string;
  description: string;
  unit: "percent" | "count" | "milliseconds";
  scope: string;
  defaultDirection: "higher" | "lower" | "";
  algorithmVersion: number;
};

export type WindowPreset = {
  id: string;
  label: string;
  resolution: string;
  buckets: number;
};

export type MetricCatalog = {
  types: MetricTypeDefinition[];
  windows: WindowPreset[];
  defaultWindow: string;
  anchorGranularitySeconds: number;
};

export type ThresholdVersion = {
  id: string;
  sequence: number;
  effectiveFrom: string;
  disabled: boolean;
  direction?: "higher" | "lower";
  a?: number;
  b?: number;
  c?: number;
  createdAt: string;
};

export type ThresholdInput = (
  | { disabled: true }
  | {
      disabled: false;
      direction: "higher" | "lower";
      a: number;
      b: number;
      c: number;
    }
) & {
  expectedSequence: number;
  /** RFC 3339; omitted means now. Must be after the latest version. */
  effectiveFrom?: string;
};

export type ThresholdSegment = {
  from: string;
  to: string;
  versionId: string;
  sequence: number;
  disabled: boolean;
  direction?: "higher" | "lower";
  a?: number;
  b?: number;
  c?: number;
};

export type Evaluation = {
  grade?: "A" | "B" | "C" | "D";
  state: "good" | "okay" | "danger" | "bad" | "unrated" | "no_data";
  policyVersionId?: string;
  policyEffectiveFrom?: string;
  asOf: string;
};

export type GradedObservation = {
  status: "ok" | "no_data";
  value: number | null;
  sampleCount: number;
  matchedRunCount: number;
  numerator?: number;
  denominator?: number;
  evaluation: Evaluation;
};

export type SeriesPoint = GradedObservation & { start: string; end: string };

export type Calculation = {
  state: "ready" | "refreshing" | "pending" | "error";
  freshness?: "fresh" | "stale";
  calculatedAt?: string;
  freshUntil?: string;
  usableUntil?: string;
  retryAfterSeconds?: number;
  error?: string;
};

export type MetricWindow = {
  preset?: string;
  start: string;
  end: string;
  resolution: string;
  anchor: string;
  cutoff: string;
  open: boolean;
};

export type MetricEvaluation = {
  metricId: string;
  type: string;
  unit: MetricTypeDefinition["unit"];
  calculationRevision: number;
  algorithmVersion: number;
  window: MetricWindow;
  relativeFilter: boolean;
  calculation: Calculation;
  summary?: GradedObservation;
  series?: SeriesPoint[];
  thresholds: ThresholdSegment[];
};

export type MetricDependency = {
  metricId: string;
  metricName: string;
  projectId: string;
  projectName: string;
};

export type ApiErrorBody = {
  error?: string;
  code?: string;
  diagnostics?: { code: string; message: string }[];
  children?: number;
  metrics?: number;
  dependents?: MetricDependency[];
};

export class ApiError extends Error {
  readonly status: number;
  readonly code?: string;
  readonly body: ApiErrorBody;

  constructor(status: number, body: ApiErrorBody, fallback: string) {
    super(body.error || fallback);
    this.name = "ApiError";
    this.status = status;
    this.code = body.code;
    this.body = body;
  }
}

export function errorMessage(failure: unknown, fallback: string): string {
  return failure instanceof Error ? failure.message : fallback;
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(apiUrl(path), {
    ...init,
    headers: init?.body ? { "Content-Type": "application/json" } : undefined,
  });
  if (!response.ok) {
    const body = ((await response.json().catch(() => null)) ??
      {}) as ApiErrorBody;
    throw new ApiError(
      response.status,
      body,
      `Request failed (${response.status})`,
    );
  }
  if (response.status === 204) return undefined as T;
  return (await response.json()) as T;
}

const id = encodeURIComponent;

export async function listProjects(
  view?: "favorites" | "scorecards",
): Promise<ProjectList> {
  const data = await request<Partial<ProjectList>>(
    view ? `/projects?view=${view}` : "/projects",
  );
  return {
    projects: data.projects ?? [],
    truncated: data.truncated ?? false,
    maxDepth: data.maxDepth ?? 32,
  };
}

export function getProject(projectId: string): Promise<ProjectDetail> {
  return request<ProjectDetail>(`/projects/${id(projectId)}`);
}

export type ProjectInput = {
  name: string;
  description: string | null;
  parentId: string | null;
};

export function createProject(input: ProjectInput): Promise<Project> {
  return request<Project>("/projects", {
    method: "POST",
    body: JSON.stringify(input),
  });
}

export function updateProject(
  projectId: string,
  patch: Partial<ProjectInput> & { favorite?: boolean },
): Promise<Project> {
  return request<Project>(`/projects/${id(projectId)}`, {
    method: "PATCH",
    body: JSON.stringify(patch),
  });
}

export function deleteProject(projectId: string): Promise<void> {
  return request<void>(`/projects/${id(projectId)}`, { method: "DELETE" });
}

let catalogPromise: Promise<MetricCatalog> | null = null;

export function getMetricCatalog(): Promise<MetricCatalog> {
  catalogPromise ??= request<MetricCatalog>("/metrics/types").catch(
    (failure) => {
      catalogPromise = null;
      throw failure;
    },
  );
  return catalogPromise;
}

export function getMetric(metricId: string): Promise<MetricSummary> {
  return request<MetricSummary>(`/metrics/${id(metricId)}`);
}

export type MetricInput = {
  name: string;
  description: string | null;
  filterId: string;
  type: string;
};

export function createMetric(
  projectId: string,
  input: MetricInput,
): Promise<MetricSummary> {
  return request<MetricSummary>(`/projects/${id(projectId)}/metrics`, {
    method: "POST",
    body: JSON.stringify(input),
  });
}

export type MetricPatch = Partial<
  Pick<MetricInput, "name" | "description" | "filterId">
> & { projectId?: string; sortOrder?: number };

export function updateMetric(
  metricId: string,
  patch: MetricPatch,
): Promise<MetricSummary> {
  return request<MetricSummary>(`/metrics/${id(metricId)}`, {
    method: "PATCH",
    body: JSON.stringify(patch),
  });
}

export function deleteMetric(metricId: string): Promise<void> {
  return request<void>(`/metrics/${id(metricId)}`, { method: "DELETE" });
}

export async function listThresholds(
  metricId: string,
): Promise<ThresholdVersion[]> {
  const data = await request<{ versions: ThresholdVersion[] }>(
    `/metrics/${id(metricId)}/thresholds`,
  );
  return data.versions ?? [];
}

export function appendThreshold(
  metricId: string,
  input: ThresholdInput,
): Promise<ThresholdVersion> {
  return request<ThresholdVersion>(`/metrics/${id(metricId)}/thresholds`, {
    method: "POST",
    body: JSON.stringify(input),
  });
}

export function deleteThreshold(
  metricId: string,
  versionId: string,
): Promise<void> {
  return request<void>(`/metrics/${id(metricId)}/thresholds/${id(versionId)}`, {
    method: "DELETE",
  });
}

/** An evaluation response, including retryable pending/overload outcomes. */
export type EvaluationOutcome =
  | { kind: "ready"; evaluation: MetricEvaluation }
  | {
      kind: "pending";
      evaluation?: MetricEvaluation;
      retryAfterMs: number;
      message: string;
    };

export async function evaluateMetric(
  metricId: string,
  options: { preset: string; anchor: string; refresh?: boolean },
  signal?: AbortSignal,
): Promise<EvaluationOutcome> {
  const query = new URLSearchParams({
    preset: options.preset,
    anchor: options.anchor,
  });
  const path = `/metrics/${id(metricId)}/evaluation${options.refresh ? "/refresh" : ""}?${query}`;
  const response = await fetch(apiUrl(path), {
    method: options.refresh ? "POST" : "GET",
    signal,
  });
  const body = (await response.json().catch(() => null)) as
    (MetricEvaluation & ApiErrorBody) | null;
  const retryAfter = Number(response.headers.get("Retry-After"));
  const retryAfterMs =
    (Number.isFinite(retryAfter) && retryAfter > 0 ? retryAfter : 2) * 1000;
  if (response.status === 200 && body?.calculation) {
    return { kind: "ready", evaluation: body };
  }
  if (
    response.status === 202 ||
    response.status === 429 ||
    response.status === 503
  ) {
    return {
      kind: "pending",
      evaluation: body?.calculation ? body : undefined,
      retryAfterMs,
      message:
        response.status === 202
          ? "Calculating…"
          : "Metric calculation capacity is busy; retrying.",
    };
  }
  throw new ApiError(
    response.status,
    body ?? {},
    response.status === 504
      ? "Metric calculation timed out"
      : `Metric evaluation failed (${response.status})`,
  );
}

/** The shared rolling anchor: now floored to the server's anchor granularity. */
export function currentAnchor(granularitySeconds = 300, now = Date.now()) {
  const step = granularitySeconds * 1000;
  return new Date(Math.floor(now / step) * step).toISOString();
}

export function formatMetricValue(
  value: number | null | undefined,
  unit: MetricTypeDefinition["unit"],
  countFractionDigits = 0,
): string {
  if (value === null || value === undefined) return "—";
  if (unit === "percent") return `${value.toFixed(1)}%`;
  if (unit === "count")
    return value.toLocaleString(undefined, {
      maximumFractionDigits: countFractionDigits,
    });
  return formatDuration(value);
}

export function formatDuration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)} ms`;
  const fractionalSeconds = ms / 1000;
  if (fractionalSeconds < 60)
    return `${fractionalSeconds.toFixed(fractionalSeconds < 10 ? 2 : 1)} s`;
  const seconds = Math.round(fractionalSeconds);
  const minutes = Math.floor(seconds / 60);
  const rest = seconds % 60;
  if (minutes < 60) return `${minutes}m ${rest}s`;
  return `${Math.floor(minutes / 60)}h ${minutes % 60}m`;
}

export function projectTree(projects: ProjectSummary[]) {
  const byParent = new Map<string | null, ProjectSummary[]>();
  const ids = new Set(projects.map((project) => project.id));
  for (const project of projects) {
    // A project whose parent is outside the filtered or truncated list is shown as a root.
    const parent =
      project.parentId && ids.has(project.parentId) ? project.parentId : null;
    const siblings = byParent.get(parent) ?? [];
    siblings.push(project);
    byParent.set(parent, siblings);
  }
  return byParent;
}

/** Projects that may become the parent of projectId: everything except itself and descendants. */
export function eligibleParents(
  projects: ProjectSummary[],
  projectId: string | null,
): ProjectSummary[] {
  if (!projectId) return projects;
  const tree = projectTree(projects);
  const excluded = new Set<string>([projectId]);
  const stack = [projectId];
  while (stack.length) {
    for (const child of tree.get(stack.pop()!) ?? []) {
      if (!excluded.has(child.id)) {
        excluded.add(child.id);
        stack.push(child.id);
      }
    }
  }
  return projects.filter((project) => !excluded.has(project.id));
}

export function projectPath(
  projects: ProjectSummary[],
  project: ProjectSummary,
): string {
  const byId = new Map(projects.map((item) => [item.id, item]));
  const names = [project.name];
  let parent = project.parentId ? byId.get(project.parentId) : undefined;
  while (parent && names.length < 64) {
    names.unshift(parent.name);
    parent = parent.parentId ? byId.get(parent.parentId) : undefined;
  }
  return names.join(" / ");
}

/** Projects in depth-first tree order (siblings by name) with their full paths. */
export function flattenProjectTree(
  projects: ProjectSummary[],
): { project: ProjectSummary; path: string }[] {
  const tree = projectTree(projects);
  const ordered: { project: ProjectSummary; path: string }[] = [];
  const visit = (parentId: string | null, prefix: string) => {
    for (const project of tree.get(parentId) ?? []) {
      const path = prefix ? `${prefix} / ${project.name}` : project.name;
      ordered.push({ project, path });
      visit(project.id, path);
    }
  };
  visit(null, "");
  return ordered;
}
