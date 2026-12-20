import { apiUrl } from "@/lib/config";

export type SavedFilter = {
  id: string;
  name: string | null;
  scope: string;
  oql: string;
  createdAt: string;
  updatedAt: string;
};

export type FilterInput = { name: string; oql: string };

export type FilterDiagnostic = {
  code: string;
  message: string;
  start?: number;
  end?: number;
};

/** A Metric that references a Filter, returned when a change would break it. */
export type FilterDependent = {
  metricId: string;
  metricName: string;
  projectId: string;
  projectName: string;
};

export class FilterRequestError extends Error {
  readonly diagnostics: FilterDiagnostic[];
  readonly code?: string;
  readonly dependents: FilterDependent[];

  constructor(
    message: string,
    diagnostics: FilterDiagnostic[] = [],
    code?: string,
    dependents: FilterDependent[] = [],
    totalDependents = dependents.length,
  ) {
    super(
      dependents.length
        ? withDependents(message, dependents, totalDependents)
        : message,
    );
    this.name = "FilterRequestError";
    this.diagnostics = diagnostics;
    this.code = code;
    this.dependents = dependents;
  }
}

function withDependents(
  message: string,
  dependents: FilterDependent[],
  total: number,
) {
  const shown = dependents
    .slice(0, 5)
    .map(
      (dependent) => `“${dependent.metricName}” in ${dependent.projectName}`,
    );
  const more = total > shown.length ? ` and ${total - shown.length} more` : "";
  return `${message.replace(/\.$/, "")}. Used by ${shown.join(", ")}${more}.`;
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(apiUrl(path), {
    ...init,
    headers: init?.body ? { "Content-Type": "application/json" } : undefined,
  });
  if (!response.ok) {
    const failure = (await response.json().catch(() => null)) as {
      error?: string;
      code?: string;
      diagnostics?: FilterDiagnostic[];
      dependents?: FilterDependent[];
      totalDependents?: number;
    } | null;
    throw new FilterRequestError(
      failure?.error ?? `Filter request failed (${response.status})`,
      failure?.diagnostics ?? [],
      failure?.code,
      failure?.dependents ?? [],
      failure?.totalDependents,
    );
  }
  if (response.status === 204) return undefined as T;
  return (await response.json()) as T;
}

export async function listFilters(): Promise<SavedFilter[]> {
  const data = await request<{ filters: SavedFilter[] }>("/filters");
  return data.filters ?? [];
}

export function createFilter(input: FilterInput): Promise<SavedFilter> {
  return request<SavedFilter>("/filters", {
    method: "POST",
    body: JSON.stringify({ scope: "runs", ...input }),
  });
}

export function updateFilter(
  id: string,
  input: FilterInput,
): Promise<SavedFilter> {
  return request<SavedFilter>(`/filters/${encodeURIComponent(id)}`, {
    method: "PUT",
    body: JSON.stringify({ scope: "runs", ...input }),
  });
}

export function deleteFilter(id: string): Promise<void> {
  return request<void>(`/filters/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}

export function filterDisplayName(filter: Pick<SavedFilter, "name">): string {
  return filter.name?.trim() || "Untitled filter";
}

export function exploreLink(oql: string): string {
  return `/explore?${new URLSearchParams({ q: oql })}`;
}
