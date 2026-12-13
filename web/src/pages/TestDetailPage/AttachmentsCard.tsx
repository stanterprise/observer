import { useEffect, useState } from "react";
import { Card, CardHeader, CardTitle, CardContent } from "@/components/Card";
import {
  getAttachmentUrl,
  decodeInlineContent,
  getInlineMediaUrl,
  formatBytes,
  type ActiveAttachment,
  type AttachmentMetadata,
} from "./utils";

type AttachmentsCardProps = {
  attachments: AttachmentMetadata[];
  setActiveAttachment: (attachment: ActiveAttachment | null) => void;
  loading?: boolean;
  error?: string | null;
};

type TextPreview = { text: string; truncated: boolean };

async function fetchTextPreview(
  url: string,
  full: boolean,
  signal?: AbortSignal,
): Promise<TextPreview> {
  const response = await fetch(`${url}?preview=${full ? "full" : "1"}`, {
    signal,
  });
  if (!response.ok) {
    if (response.status === 413) {
      throw new Error(
        "This file exceeds the 16 MiB text viewing limit. Use Open to download it.",
      );
    }
    throw new Error(`Unable to load attachment text (${response.status})`);
  }
  const data: unknown = await response.json();
  if (
    typeof data !== "object" ||
    data === null ||
    !("text" in data) ||
    typeof data.text !== "string" ||
    !("truncated" in data) ||
    typeof data.truncated !== "boolean"
  ) {
    throw new Error("Invalid attachment text response");
  }
  return { text: data.text, truncated: data.truncated };
}

function TextAttachmentPreview({
  url,
  content,
}: {
  url?: string;
  content: string;
}) {
  const [data, setData] = useState<TextPreview>({
    text: content,
    truncated: false,
  });
  const [expanded, setExpanded] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string>();
  const [retry, setRetry] = useState(0);

  useEffect(() => {
    setExpanded(false);
    setError(undefined);
    if (!url) {
      setData({ text: content, truncated: false });
      return;
    }
    const controller = new AbortController();
    setLoading(true);
    fetchTextPreview(url, false, controller.signal)
      .then((data) => {
        if (!controller.signal.aborted) setData(data);
      })
      .catch((error: unknown) => {
        if (controller.signal.aborted) return;
        console.error("Failed to load attachment preview", error);
        setError(
          error instanceof Error
            ? error.message
            : "Unable to load attachment text",
        );
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [url, content, retry]);

  const showAll = async () => {
    if (expanded) {
      setExpanded(false);
      return;
    }
    if (data.truncated && url) {
      setLoading(true);
      setError(undefined);
      try {
        setData(await fetchTextPreview(url, true));
      } catch (error) {
        console.error("Failed to load full attachment text", error);
        setError(
          error instanceof Error
            ? error.message
            : "Unable to load attachment text",
        );
        return;
      } finally {
        setLoading(false);
      }
    }
    setExpanded(true);
  };

  const snippet = data.text.slice(0, 400).split("\n").slice(0, 12).join("\n");
  const hasMore = data.truncated || snippet.length < data.text.length;
  return (
    <div className="mt-3 bg-(--stitch-surface-low) rounded p-3">
      {error && (
        <div role="alert" className="text-sm text-(--stitch-error)">
          {error}
          <button
            type="button"
            onClick={() => setRetry(retry + 1)}
            className="ml-3 underline"
          >
            Retry
          </button>
        </div>
      )}
      <pre
        className={`text-xs text-(--stitch-on-surface-muted) whitespace-pre-wrap wrap-break-word ${expanded ? "max-h-96 overflow-auto" : ""}`}
      >
        {data.text
          ? expanded
            ? data.text
            : snippet
          : loading
            ? "Loading preview..."
            : error
              ? ""
              : "Empty text file"}
      </pre>
      {hasMore && (
        <button
          type="button"
          onClick={showAll}
          disabled={loading}
          aria-expanded={expanded}
          className="mt-2 text-sm font-medium text-(--stitch-primary) hover:underline disabled:opacity-50"
        >
          {loading ? "Loading..." : expanded ? "Show less" : "Show all"}
        </button>
      )}
    </div>
  );
}

export default function AttachmentsCard({
  attachments,
  setActiveAttachment,
  loading = false,
  error = null,
}: AttachmentsCardProps) {
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-lg">Attachments</CardTitle>
        <p className="text-sm text-(--stitch-on-surface-muted) mt-1">
          {attachments.length} attachment
          {attachments.length > 1 ? "s" : ""} associated with this test
        </p>
      </CardHeader>
      <CardContent>
        {loading && (
          <p className="text-sm text-(--stitch-on-surface-muted)">
            Loading attachments...
          </p>
        )}
        {error && (
          <p role="alert" className="text-sm text-(--stitch-error)">
            {error}
          </p>
        )}
        <div className="space-y-3">
          {attachments.map((attachment, index) => {
            const url = getAttachmentUrl(attachment);
            const storageType = attachment.storage || "inline";
            const mimeType =
              typeof attachment.mime_type === "string"
                ? attachment.mime_type.split(";")[0].trim().toLowerCase()
                : "";
            const isText =
              mimeType.startsWith("text/") ||
              mimeType === "application/json" ||
              mimeType === "application/xml" ||
              mimeType.endsWith("+json") ||
              mimeType.endsWith("+xml");
            const content = isText ? decodeInlineContent(attachment) : "";
            const isImage =
              typeof attachment.mime_type === "string" &&
              attachment.mime_type.startsWith("image/");
            const isVideo =
              typeof attachment.mime_type === "string" &&
              attachment.mime_type.startsWith("video/");
            const isAudio =
              typeof attachment.mime_type === "string" &&
              attachment.mime_type.startsWith("audio/");
            const inlineMediaUrl = getInlineMediaUrl(attachment);
            const mediaUrl = url || inlineMediaUrl;
            const canPreview = isImage || isVideo || isAudio;
            const handleAttachmentClick = () => {
              if (!canPreview) return;
              setActiveAttachment({
                attachment,
                url,
                inlineUrl: inlineMediaUrl,
                isImage,
                isVideo,
                isAudio,
                contentText: content,
              });
            };

            return (
              <div
                key={`${attachment.storage_key || attachment.uri || attachment.name || "attachment"}-${index}`}
                className="border border-(--stitch-outline) rounded-lg p-4 bg-(--stitch-surface-card)"
              >
                <div className="flex items-start justify-between gap-4">
                  <div className="min-w-0">
                    <p className="font-medium text-(--stitch-on-surface) truncate">
                      {typeof attachment.name === "string"
                        ? attachment.name
                        : "Attachment"}
                    </p>
                    <p className="text-xs text-(--stitch-on-surface-subtle) mt-1">
                      {attachment.mime_type || "unknown"} •{" "}
                      {formatBytes(attachment.size)} • {storageType}
                    </p>
                  </div>
                  <div className="flex items-center gap-2">
                    {url && (
                      <a
                        href={url}
                        target="_blank"
                        rel="noreferrer"
                        className="inline-flex items-center px-3 py-1.5 text-sm font-medium text-(--stitch-primary) border border-(--status-running-border) rounded-md hover:bg-(--stitch-primary-soft) transition-colors"
                      >
                        Open
                      </a>
                    )}
                    {canPreview && (
                      <button
                        type="button"
                        onClick={handleAttachmentClick}
                        className="inline-flex items-center px-3 py-1.5 text-sm font-medium text-(--stitch-on-surface) border border-(--stitch-outline) rounded-md hover:bg-(--stitch-surface-low) transition-colors"
                      >
                        View
                      </button>
                    )}
                  </div>
                </div>
                {isImage && mediaUrl && (
                  <button
                    type="button"
                    onClick={handleAttachmentClick}
                    className="mt-3 block"
                  >
                    <img
                      src={mediaUrl}
                      alt={
                        typeof attachment.name === "string"
                          ? attachment.name
                          : "Attachment"
                      }
                      className="max-h-64 rounded-md border border-(--stitch-outline) bg-(--stitch-surface-low)"
                    />
                  </button>
                )}
                {isText && url && (
                  <TextAttachmentPreview url={url} content={content} />
                )}
              </div>
            );
          })}
        </div>
      </CardContent>
    </Card>
  );
}
