import { ApiError, errorMessage } from "@/lib/projects";

export const primaryButton =
  "inline-flex items-center gap-2 rounded-md px-4 py-2 text-sm font-medium text-(--stitch-on-primary) shadow-sm transition-all hover:brightness-105 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) focus-visible:ring-offset-2 disabled:opacity-60";
export const primaryButtonStyle = {
  backgroundImage:
    "linear-gradient(135deg, var(--stitch-primary), var(--stitch-primary-end))",
};
export const secondaryButton =
  "inline-flex items-center gap-2 rounded-md border border-(--stitch-outline) bg-(--stitch-surface-low) px-3 py-2 text-sm font-medium text-(--stitch-on-surface) transition-colors hover:bg-(--stitch-surface-highest) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) disabled:opacity-60";
export const iconButton =
  "inline-flex h-9 w-9 items-center justify-center rounded-md text-(--stitch-on-surface-muted) transition-colors hover:bg-(--stitch-surface-highest) hover:text-(--stitch-on-surface) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary)";

/** Explains why a project could not be deleted, naming what still depends on it. */
export function deleteProjectMessage(failure: unknown): string {
  if (failure instanceof ApiError && failure.code === "project_not_empty") {
    const parts: string[] = [];
    const children = failure.body.children ?? 0;
    const metrics = failure.body.metrics ?? 0;
    if (children)
      parts.push(`${children} sub-project${children === 1 ? "" : "s"}`);
    if (metrics) parts.push(`${metrics} metric${metrics === 1 ? "" : "s"}`);
    return `This project still has ${parts.join(" and ") || "dependents"}. Move or delete them before deleting the project.`;
  }
  return errorMessage(failure, "Failed to delete project");
}
