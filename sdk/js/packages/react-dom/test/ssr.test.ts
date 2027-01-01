// SPDX-License-Identifier: Apache-2.0

import { createElement as h, useRef } from "react";
import { renderToString } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { PaddockClient } from "@paddockai/client";
import { PaddockProvider, SessionScope, useComposer } from "@paddockai/react";
import { useComposerInput, useStickToBottom } from "../src/index";

describe("server rendering", () => {
  it("renders the initial values and opens nothing", () => {
    const watch = vi.fn();
    const client = { session: () => ({ watch, history: vi.fn() }), agent: () => ({}) } as unknown as PaddockClient;
    function Page() {
      const ref = useRef<HTMLDivElement>(null);
      const scroll = useStickToBottom(ref);
      const input = useComposerInput(useComposer());
      return h(
        "div",
        { ref, ...scroll.viewportProps, "data-following": String(scroll.following) },
        h("button", scroll.loadMoreProps, "Earlier"),
        h("div", { ref: scroll.contentRef }),
        h("textarea", input.inputProps),
      );
    }
    const html = renderToString(h(PaddockProvider, { client }, h(SessionScope, { sessionId: "ses_1" }, h(Page))));
    expect(html).toContain('role="log"');
    expect(html).toContain('tabindex="0"');
    expect(html).toContain('aria-relevant="additions"');
    expect(html).toContain('data-following="true"');
    expect(html).toMatch(/<button type="button" hidden=""/);
    expect(watch).not.toHaveBeenCalled();
  });
});
