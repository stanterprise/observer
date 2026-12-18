import type { Completion, CompletionResult } from "@codemirror/autocomplete";
import type { Diagnostic } from "@codemirror/lint";
import { apiUrl } from "@/lib/config";

interface OqlCompletionItem {
  label: string;
  kind: string;
  detail?: string;
  apply: string;
}

interface OqlDiagnostic {
  code: string;
  message: string;
  start?: number;
  end?: number;
}

// Offsets are UTF-8 byte positions, matching the Go parser.
export interface OqlCompletionResponse {
  from: number;
  to: number;
  clientFilter: boolean;
  items: OqlCompletionItem[];
  diagnostics: OqlDiagnostic[];
}

const encoder = new TextEncoder();

export function utf16ToUtf8Offset(text: string, index: number): number {
  return encoder.encode(text.slice(0, index)).length;
}

export function utf8ToUtf16Offset(text: string, byteOffset: number): number {
  let bytes = 0;
  let index = 0;
  while (index < text.length && bytes < byteOffset) {
    const codePoint = text.codePointAt(index) ?? 0;
    bytes +=
      codePoint < 0x80
        ? 1
        : codePoint < 0x800
          ? 2
          : codePoint < 0x10000
            ? 3
            : 4;
    index += codePoint > 0xffff ? 2 : 1;
  }
  return index;
}

export async function fetchOqlCompletion(
  oql: string,
  cursor: number,
  signal?: AbortSignal,
): Promise<OqlCompletionResponse> {
  const response = await fetch(apiUrl("/search/complete"), {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      scope: "runs",
      oql,
      cursor: utf16ToUtf8Offset(oql, cursor),
    }),
    signal,
  });
  if (!response.ok) {
    throw new Error(`OQL completion failed with status ${response.status}`);
  }
  return (await response.json()) as OqlCompletionResponse;
}

const completionTypes: Record<string, string> = {
  keyword: "keyword",
  scope: "class",
  field: "property",
  operator: "keyword",
  punctuation: "text",
  marker: "variable",
  value: "constant",
};

export function toCompletionResult(
  text: string,
  response: OqlCompletionResponse,
  applyItem: (item: OqlCompletionItem) => Completion["apply"],
): CompletionResult | null {
  if (response.items.length === 0) return null;
  return {
    from: utf8ToUtf16Offset(text, response.from),
    to: utf8ToUtf16Offset(text, response.to),
    filter: response.clientFilter,
    validFor: response.clientFilter ? /^\w*$/ : undefined,
    options: response.items.map((item, index) => ({
      label: item.label,
      type: completionTypes[item.kind] ?? "text",
      detail: item.detail,
      apply: applyItem(item),
      // Server-filtered items arrive in the order the server chose.
      boost: response.clientFilter ? undefined : -index,
    })),
  };
}

export function toLintDiagnostics(
  text: string,
  diagnostics: OqlDiagnostic[],
): Diagnostic[] {
  return diagnostics.map((diagnostic) => {
    const from =
      diagnostic.start === undefined
        ? 0
        : utf8ToUtf16Offset(text, diagnostic.start);
    const to =
      diagnostic.end === undefined
        ? text.length
        : utf8ToUtf16Offset(text, diagnostic.end);
    return {
      from,
      to: Math.max(from, to),
      severity: "error",
      message: diagnostic.message,
      source: diagnostic.code,
    };
  });
}
