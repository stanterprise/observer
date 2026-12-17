import { useEffect, useRef } from "react";
import {
  autocompletion,
  completionKeymap,
  insertCompletionText,
  startCompletion,
  type CompletionContext,
} from "@codemirror/autocomplete";
import { defaultKeymap, history, historyKeymap } from "@codemirror/commands";
import {
  HighlightStyle,
  StreamLanguage,
  syntaxHighlighting,
  type StringStream,
} from "@codemirror/language";
import { linter, lintKeymap } from "@codemirror/lint";
import { EditorState, Prec } from "@codemirror/state";
import {
  EditorView,
  keymap,
  placeholder as placeholderExtension,
} from "@codemirror/view";
import { tags } from "@lezer/highlight";
import {
  fetchOqlCompletion,
  toCompletionResult,
  toLintDiagnostics,
} from "./oqlCompletion";

interface OqlEditorProps {
  value: string;
  onChange: (value: string) => void;
  onSubmit: () => void;
  placeholder?: string;
  labelledBy: string;
  describedBy?: string;
}

const KEYWORDS = new Set([
  "select",
  "where",
  "and",
  "or",
  "not",
  "in",
  "like",
  "ilike",
  "is",
  "null",
  "order",
  "by",
  "asc",
  "desc",
  "limit",
  "now",
  "interval",
]);

interface OqlTokenState {
  quote: string | null;
}

function readQuoted(stream: StringStream, state: OqlTokenState): string {
  const quote = state.quote;
  while (!stream.eol()) {
    if (stream.next() === quote) {
      if (stream.peek() === quote) {
        stream.next();
      } else {
        state.quote = null;
        break;
      }
    }
  }
  return quote === "'" ? "string" : "propertyName";
}

const oqlLanguage = StreamLanguage.define<OqlTokenState>({
  name: "oql",
  startState: () => ({ quote: null }),
  token(stream, state) {
    if (state.quote) return readQuoted(stream, state);
    if (stream.eatSpace()) return null;
    const next = stream.peek();
    if (next === "'" || next === '"') {
      stream.next();
      state.quote = next;
      return readQuoted(stream, state);
    }
    if (stream.match(/^[A-Za-z_]\w*/)) {
      return KEYWORDS.has(stream.current().toLowerCase())
        ? "keyword"
        : "propertyName";
    }
    if (stream.match(/^(<=|>=|[=<>!-])/)) return "operator";
    if (stream.match(/^[(),.]/)) return "punctuation";
    stream.next();
    return null;
  },
});

const oqlHighlight = HighlightStyle.define([
  { tag: tags.keyword, color: "var(--stitch-primary)", fontWeight: "600" },
  { tag: tags.string, color: "var(--status-success)" },
  { tag: tags.propertyName, color: "var(--stitch-tertiary)" },
  { tag: tags.operator, color: "var(--stitch-on-surface-muted)" },
  { tag: tags.punctuation, color: "var(--stitch-on-surface-muted)" },
]);

const oqlTheme = EditorView.theme({
  "&": {
    backgroundColor: "var(--stitch-surface-low)",
    color: "var(--stitch-on-surface)",
    borderRadius: "0.25rem",
    fontSize: "0.875rem",
  },
  "&.cm-focused": {
    outline: "2px solid var(--stitch-primary)",
    outlineOffset: "1px",
  },
  ".cm-scroller": {
    fontFamily:
      'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace',
    lineHeight: "1.5",
    minHeight: "6.5rem",
  },
  ".cm-content": {
    padding: "0.75rem",
    caretColor: "var(--stitch-on-surface)",
  },
  ".cm-placeholder": { color: "var(--stitch-on-surface-subtle)" },
  ".cm-cursor": { borderLeftColor: "var(--stitch-on-surface)" },
  "&.cm-focused .cm-selectionBackground, .cm-selectionBackground": {
    backgroundColor: "var(--stitch-primary-soft)",
  },
  ".cm-tooltip": {
    backgroundColor: "var(--stitch-surface-card)",
    color: "var(--stitch-on-surface)",
    border: "1px solid var(--stitch-outline-strong)",
    borderRadius: "0.25rem",
  },
  ".cm-tooltip-autocomplete > ul": {
    fontFamily:
      'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace',
  },
  ".cm-tooltip-autocomplete > ul > li[aria-selected]": {
    backgroundColor: "var(--stitch-primary-soft)",
    color: "var(--stitch-on-surface)",
  },
  ".cm-completionDetail": {
    color: "var(--stitch-on-surface-subtle)",
    fontStyle: "normal",
    marginLeft: "0.75rem",
  },
  ".cm-diagnostic-error": { borderLeftColor: "var(--status-failure)" },
});

export default function OqlEditor({
  value,
  onChange,
  onSubmit,
  placeholder,
  labelledBy,
  describedBy,
}: OqlEditorProps) {
  const hostRef = useRef<HTMLDivElement>(null);
  const viewRef = useRef<EditorView | null>(null);
  const onChangeRef = useRef(onChange);
  const onSubmitRef = useRef(onSubmit);
  const initialValue = useRef(value);

  useEffect(() => {
    onChangeRef.current = onChange;
    onSubmitRef.current = onSubmit;
  }, [onChange, onSubmit]);

  useEffect(() => {
    if (!hostRef.current) return;

    const complete = async (context: CompletionContext) => {
      const text = context.state.doc.toString();
      const controller = new AbortController();
      context.addEventListener("abort", () => controller.abort(), {
        onDocChange: true,
      });
      try {
        const response = await fetchOqlCompletion(
          text,
          context.pos,
          controller.signal,
        );
        return toCompletionResult(
          text,
          response,
          (item) => (view, _completion, from, to) => {
            view.dispatch(
              insertCompletionText(view.state, item.apply, from, to),
            );
            // Offer the next part of the query straight away.
            window.setTimeout(() => startCompletion(view));
          },
        );
      } catch {
        return null;
      }
    };

    const view = new EditorView({
      parent: hostRef.current,
      state: EditorState.create({
        doc: initialValue.current,
        extensions: [
          Prec.highest(
            keymap.of(
              ["Mod-Enter", "Ctrl-Enter"].map((key) => ({
                key,
                run: () => {
                  onSubmitRef.current();
                  return true;
                },
              })),
            ),
          ),
          history(),
          autocompletion({
            override: [complete],
            activateOnTyping: true,
            icons: false,
          }),
          linter(
            async (view) => {
              const text = view.state.doc.toString();
              if (text.trim() === "") return [];
              try {
                const response = await fetchOqlCompletion(text, text.length);
                return toLintDiagnostics(text, response.diagnostics);
              } catch {
                return [];
              }
            },
            { delay: 500 },
          ),
          keymap.of([
            ...completionKeymap,
            ...defaultKeymap,
            ...historyKeymap,
            ...lintKeymap,
          ]),
          oqlLanguage,
          syntaxHighlighting(oqlHighlight),
          oqlTheme,
          EditorView.lineWrapping,
          placeholderExtension(placeholder ?? ""),
          EditorView.contentAttributes.of({
            "aria-labelledby": labelledBy,
            ...(describedBy ? { "aria-describedby": describedBy } : {}),
            "aria-multiline": "true",
            spellcheck: "false",
          }),
          EditorView.updateListener.of((update) => {
            if (update.docChanged) {
              onChangeRef.current(update.state.doc.toString());
            }
          }),
        ],
      }),
    });
    viewRef.current = view;
    return () => {
      view.destroy();
      viewRef.current = null;
    };
  }, [placeholder, labelledBy, describedBy]);

  useEffect(() => {
    const view = viewRef.current;
    initialValue.current = value;
    if (!view) return;
    const current = view.state.doc.toString();
    if (current !== value) {
      view.dispatch({
        changes: { from: 0, to: current.length, insert: value },
        selection: { anchor: value.length },
      });
    }
  }, [value]);

  return <div ref={hostRef} className="mt-1" />;
}
