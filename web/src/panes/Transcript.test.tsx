import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render } from "@testing-library/react";
import type { DocDetail } from "../api";
import { Transcript } from "./Transcript";

// Rendered-view fenced blocks, discriminated by the DOM react-markdown
// builds from a given document text:
//
//   a declared language gets highlight.js token spans inside `pre > code`
//   (removing rehypePlugins leaves plain text and no spans);
//   an undeclared fence still renders as `pre > code` — the structure the
//   existing `pre`/`code` rules in styles.css style as distinct monospace
//   code on --code-bg — with no token spans and no prose markup.
//
// useDoc is mocked at the hook: these claims are about what Transcript
// renders from a detail, not about the /api/doc-detail round-trip. The
// .md path makes Rendered the default view.

const { mockUseDoc } = vi.hoisted(() => ({ mockUseDoc: vi.fn() }));
vi.mock("../useDocDetail", () => ({ useDoc: mockUseDoc }));

function renderTranscript(text: string) {
  const detail: DocDetail = { path: "notes/example.md", title: "Example", text };
  mockUseDoc.mockReturnValue({
    index: "demo",
    doc: "notes/example.md",
    detail,
    reload: () => {},
  });
  return render(<Transcript />);
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("fenced code blocks in the Rendered view", () => {
  it("TestFencedBlockWithLanguageRendersHighlighted", () => {
    const text = ["# Example", "", "```go", "package main", "", "func Add(a, b int) int { return a + b }", "```", ""].join("\n");
    const { container } = renderTranscript(text);

    const code = container.querySelector("pre > code");
    expect(code).not.toBeNull();
    // rehype-highlight tags the block with the declared language and the
    // highlight.js class, and splits tokens into classed spans.
    expect(code!.className).toMatch(/language-go/);
    expect(code!.className).toMatch(/hljs/);
    expect(code!.querySelectorAll("span[class*='hljs-']").length).toBeGreaterThan(0);
    // The code itself is intact, not consumed by highlighting.
    expect(code!.textContent).toContain("func Add(a, b int) int");
    expect(code!.textContent).toContain("return a + b");
  });

  it("TestFencedBlockWithoutLanguageRendersDistinctCode", () => {
    const text = ["# Example", "", "```", "type Code string", "", "var sample Code", "```", ""].join("\n");
    const { container } = renderTranscript(text);

    // Distinct code surface: a `pre > code` inside the Rendered prose,
    // not a paragraph. jsdom does not compute styles.css, so this pins
    // the structure the existing `pre`/`code` rules style.
    expect(container.querySelector(".prose.markdown")).not.toBeNull();
    const pre = container.querySelector(".prose.markdown pre");
    expect(pre).not.toBeNull();
    const code = pre!.querySelector(":scope > code");
    expect(code).not.toBeNull();
    expect(code!.textContent).toContain("type Code string");
    expect(code!.textContent).toContain("var sample Code");

    // No language was declared, so no highlighting runs: no token spans,
    // no language class, and no prose markup inside the block.
    expect(code!.querySelectorAll("span").length).toBe(0);
    expect(code!.className).not.toMatch(/language-/);
    expect(pre!.querySelectorAll("[class*='hljs-']").length).toBe(0);
  });
});
