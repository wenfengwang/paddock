# @paddockai/react-dom

The browser interaction hooks for `@paddockai/react`. Web only; React Native apps do not install it.

- `useStickToBottom(scrollRef, { threadId? })`: keeps a timeline at its bottom while the agent writes, stops when the user scrolls up, resumes at the bottom, on End, on `scrollToBottom()` or on a send; loads earlier turns near the top (or from the load-earlier button) and keeps the entry being read in place.
- `useComposerInput(composer)`: Enter sends and Shift+Enter breaks the line; an Enter while an input method composes never sends; `focus()` focuses synchronously so iOS Safari opens the keyboard; pasted or dropped files become attachments.

Both return props to spread on your own elements; they render nothing, add no text and no styles. `@paddockai/react` and `react` are peer dependencies, and `@paddockai/react-dom` is released with the same version as `@paddockai/react`.

```tsx
"use client";
import { useRef } from "react";
import { SessionScope, useComposer, useTimeline } from "@paddockai/react";
import { useComposerInput, useStickToBottom } from "@paddockai/react-dom";

function Conversation({ sessionId }: { sessionId: string }) {
  return (
    <SessionScope sessionId={sessionId}>
      <Timeline />
      <Composer />
    </SessionScope>
  );
}

function Timeline() {
  const viewportRef = useRef<HTMLDivElement>(null);
  const scroll = useStickToBottom(viewportRef);
  const { entries } = useTimeline();
  return (
    <div ref={viewportRef} {...scroll.viewportProps} className="overflow-y-auto">
      <div ref={scroll.contentRef}>
        <button {...scroll.loadMoreProps}>Load earlier</button>
        {entries.map((e) => (
          <Row key={e.id} entry={e} />
        ))}
      </div>
      {!scroll.following && <button onClick={scroll.scrollToBottom}>Jump to latest</button>}
    </div>
  );
}

function Composer() {
  const composer = useComposer();
  const input = useComposerInput(composer);
  return (
    <form onSubmit={(e) => (e.preventDefault(), composer.send())}>
      <textarea {...input.inputProps} aria-label="Message" />
      <button disabled={!composer.canSend}>Send</button>
    </form>
  );
}
```
