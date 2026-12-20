import { useEffect, useState } from "react";
import { Star } from "lucide-react";
import { cn } from "@/lib/utils";
import { errorMessage, updateProject } from "@/lib/projects";

/**
 * Star toggle for a project's shared favorite flag. Updates optimistically and
 * reverts if the request fails.
 */
export function FavoriteToggle({
  projectId,
  projectName,
  favorite,
  onChange,
  className,
}: {
  projectId: string;
  projectName: string;
  favorite: boolean;
  onChange?: (favorite: boolean) => void;
  className?: string;
}) {
  const [value, setValue] = useState(favorite);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => setValue(favorite), [favorite]);

  const toggle = async () => {
    const next = !value;
    setValue(next);
    setSaving(true);
    setError(null);
    try {
      await updateProject(projectId, { favorite: next });
      onChange?.(next);
    } catch (failure) {
      setValue(!next);
      setError(errorMessage(failure, "Failed to update favorite"));
    } finally {
      setSaving(false);
    }
  };

  const label = value
    ? `Remove ${projectName} from favorites`
    : `Add ${projectName} to favorites`;
  return (
    <button
      type="button"
      onClick={() => void toggle()}
      disabled={saving}
      aria-pressed={value}
      aria-label={label}
      title={error ?? (value ? "Favorite (shown on the Dashboard)" : label)}
      className={cn(
        "inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-md transition-colors hover:bg-(--stitch-surface-highest) focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-(--stitch-primary) disabled:cursor-wait",
        value
          ? "text-(--status-warning)"
          : "text-(--stitch-on-surface-subtle) hover:text-(--stitch-on-surface)",
        error && "text-(--status-failure)",
        className,
      )}
    >
      <Star
        className="h-4.5 w-4.5"
        fill={value ? "currentColor" : "none"}
        aria-hidden="true"
      />
    </button>
  );
}
