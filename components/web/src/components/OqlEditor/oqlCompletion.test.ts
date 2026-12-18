import { expect, it } from "vitest";
import {
  toCompletionResult,
  toLintDiagnostics,
  utf16ToUtf8Offset,
  utf8ToUtf16Offset,
} from "./oqlCompletion";

const text = "marker.région = '🚀n";

it("converts between editor UTF-16 offsets and server UTF-8 offsets", () => {
  const rocket = text.indexOf("🚀");
  expect(utf16ToUtf8Offset(text, rocket)).toBe(rocket + 1);
  expect(utf16ToUtf8Offset(text, text.length)).toBe(rocket + 1 + 4 + 1);
  expect(utf8ToUtf16Offset(text, rocket + 1)).toBe(rocket);
  expect(utf8ToUtf16Offset(text, rocket + 5)).toBe(rocket + 2);
  for (let index = 0; index <= text.length; index++) {
    if (index === rocket + 1) continue;
    expect(utf8ToUtf16Offset(text, utf16ToUtf8Offset(text, index))).toBe(index);
  }
});

it("maps server completions without client filtering for data values", () => {
  const quote = text.indexOf("'");
  const result = toCompletionResult(
    text,
    {
      from: utf16ToUtf8Offset(text, quote),
      to: utf16ToUtf8Offset(text, text.length),
      clientFilter: false,
      items: [
        { label: "'🚀nightly'", kind: "value", apply: "'🚀nightly' " },
        { label: "'🚀night'", kind: "value", apply: "'🚀night' " },
      ],
      diagnostics: [],
    },
    (item) => item.apply,
  );
  expect(result).toMatchObject({
    from: quote,
    to: text.length,
    filter: false,
    validFor: undefined,
  });
  expect(result?.options.map((option) => option.boost)).toEqual([-0, -1]);

  const keywords = toCompletionResult(
    "SEL",
    {
      from: 0,
      to: 3,
      clientFilter: true,
      items: [{ label: "SELECT", kind: "keyword", apply: "SELECT " }],
      diagnostics: [],
    },
    (item) => item.apply,
  );
  expect(keywords).toMatchObject({ filter: true });
  expect(keywords?.validFor).toBeInstanceOf(RegExp);
});

it("maps byte-ranged diagnostics and whole-query diagnostics", () => {
  const rocket = text.indexOf("🚀");
  expect(
    toLintDiagnostics(text, [
      {
        code: "syntax_error",
        message: "unterminated string",
        start: rocket + 1,
        end: rocket + 5,
      },
      { code: "missing_scope", message: "scope is required" },
    ]),
  ).toEqual([
    expect.objectContaining({ from: rocket, to: rocket + 2 }),
    expect.objectContaining({ from: 0, to: text.length }),
  ]);
});
