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

export class FilterRequestError extends Error {
  readonly diagnostics: FilterDiagnostic[];

  constructor(message: string, diagnostics: FilterDiagnostic[] = []) {
    super(message);
    this.name = "FilterRequestError";
    this.diagnostics = diagnostics;
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(apiUrl(path), {
    ...init,
    headers: init?.body ? { "Content-Type": "application/json" } : undefined,
  });
  if (!response.ok) {
    const failure = (await response.json().catch(() => null)) as {
      error?: string;
      diagnostics?: FilterDiagnostic[];
    } | null;
    throw new FilterRequestError(
      failure?.error ?? `Filter request failed (${response.status})`,
      failure?.diagnostics ?? [],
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
