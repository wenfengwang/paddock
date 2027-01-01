// SPDX-License-Identifier: Apache-2.0

import {
  useEffect,
  useLayoutEffect,
  useMemo,
  useState,
  type MouseEvent,
  type RefCallback,
  type RefObject,
} from "react";
import { useThread, useTimeline, type Entry } from "@paddockai/react";

const edge = 64;
const gesture = 300;
const viewportProps = { tabIndex: 0, role: "log", "aria-relevant": "additions" } as const;

const useLayout = typeof document === "undefined" ? useEffect : useLayoutEffect;

export interface StickToBottom {
  /** Put on the element whose direct children are the timeline's entries; the load-earlier button, or an element wrapping it, may be its first child. */
  contentRef: RefCallback<HTMLElement>;
  /** Spread on the scroll container. */
  viewportProps: { tabIndex: 0; role: "log"; "aria-relevant": "additions" };
  following: boolean;
  scrollToBottom(): void;
  /** Spread on the app's "load earlier" button. */
  loadMoreProps: {
    type: "button";
    hidden: boolean;
    disabled: boolean;
    "aria-busy": boolean;
    onClick(event: MouseEvent<HTMLElement>): void;
  };
}

function bottomOf(el: Element): number {
  return el.scrollHeight - el.clientHeight;
}

function innerScrollsUp(target: EventTarget | null, viewport: HTMLElement): boolean {
  for (let el = target instanceof Element ? target : null; el && el !== viewport; el = el.parentElement) {
    if (el.scrollTop <= 0 || bottomOf(el) <= 1) continue;
    const overflow = getComputedStyle(el).overflowY;
    if (overflow === "auto" || overflow === "scroll") return true;
  }
  return false;
}

function pagesUp(event: KeyboardEvent): boolean {
  const { key, ctrlKey: ctrl, metaKey: meta, altKey: alt } = event;
  if (key === "PageUp") return !ctrl && !meta && !alt;
  if (key === "Home") return !meta && !alt;
  if (key === " ") return event.shiftKey && !ctrl && !meta && !alt;
  if (key === "ArrowUp") return !ctrl && meta !== alt && /Mac|iP(hone|ad)/.test(navigator.platform);
  return false;
}

type Timeline = Pick<ReturnType<typeof useThread>, "entries" | "hasMore" | "loadingMore" | "loadMore">;

class Stick {
  timeline: Timeline;
  readonly #notify: (following: boolean) => void;
  #following = true;
  #source: unknown = null;
  #pending: Set<string> | null = null;
  #scroll: HTMLElement | null = null;
  #content: HTMLElement | null = null;
  #listeners = new AbortController();
  readonly #observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(() => this.#settle());
  #anchor: { el: Element; offset: number } | null = null;
  #lastTop = 0;
  #expected = NaN;
  #touchY = 0;
  #pause: ReturnType<typeof setTimeout> | undefined;
  #pauseTop = 0;

  constructor(timeline: Timeline, notify: (following: boolean) => void) {
    this.timeline = timeline;
    this.#notify = notify;
  }

  setScroll(el: HTMLElement | null): void {
    if (el === this.#scroll) return;
    this.#listeners.abort();
    this.#listeners = new AbortController();
    this.#scroll = el;
    this.#observe();
    if (!el) return;
    this.#lastTop = el.scrollTop;
    const { signal } = this.#listeners;
    const passive = { passive: true, signal };
    el.addEventListener("scroll", () => this.#scrolled(el), passive);
    el.addEventListener("wheel", (event) => event.deltaY < 0 && this.#pulled(el, event), passive);
    el.addEventListener("touchstart", (event) => (this.#touchY = event.touches[0]?.clientY ?? 0), passive);
    el.addEventListener("touchmove", (event) => this.#touched(el, event), passive);
    el.addEventListener("keydown", (event) => this.#pressed(el, event), { signal });
  }

  readonly setContent = (el: HTMLElement | null): void => {
    this.#content = el;
    this.#observe();
  };

  dispose(): void {
    this.#resume();
    this.setScroll(null);
    this.#observer?.disconnect();
  }

  update(mainEntries: readonly Entry[]): void {
    const { entries, loadMore } = this.timeline;
    if (this.#source !== loadMore) {
      this.#source = loadMore;
      this.#pending = null;
      this.#anchor = null;
      this.#follow(true);
    }
    const before = this.#pending;
    if (!before && entries.length === 0) return;
    this.#pending = new Set(mainEntries.filter((e) => e.kind === "pending").map((e) => e.id));
    if (!before || [...this.#pending].some((id) => !before.has(id))) this.toBottom();
    else this.#settle();
  }

  readonly toBottom = (): void => {
    this.#follow(true);
    this.#settle();
  };

  readonly clicked = (event: MouseEvent<HTMLElement>): void => {
    event.preventDefault();
    this.#load();
  };

  #load(): void {
    const { hasMore, loadingMore, loadMore } = this.timeline;
    if (!hasMore || loadingMore) return;
    if (!this.#following || this.#pause) this.#capture(true);
    void loadMore();
  }

  #observe(): void {
    this.#observer?.disconnect();
    for (const el of [this.#scroll, this.#content]) if (el) this.#observer?.observe(el);
  }

  #settle(): void {
    const el = this.#scroll;
    if (!el) return;
    if (!this.#following) this.#restore(el);
    else if (!this.#pause) this.#setTop(el, bottomOf(el));
  }

  #setTop(el: HTMLElement, top: number): void {
    if (Math.abs(el.scrollTop - top) >= 1) el.scrollTop = top;
    this.#expected = this.#lastTop = el.scrollTop;
  }

  #follow(following: boolean): void {
    this.#resume();
    if (this.#following === following) return;
    this.#following = following;
    if (!following) this.#capture();
    this.#notify(following);
  }

  #suspend(from = this.#lastTop): void {
    if (!this.#following) return;
    if (!this.#pause) this.#pauseTop = from;
    clearTimeout(this.#pause);
    this.#pause = setTimeout(() => {
      this.#pause = undefined;
      this.#settle();
    }, gesture);
  }

  #resume(): void {
    clearTimeout(this.#pause);
    this.#pause = undefined;
  }

  #capture(loading = this.timeline.loadingMore): void {
    this.#anchor = null;
    if (!this.#scroll || !this.#content) return;
    const top = this.#scroll.getBoundingClientRect().top;
    const { children } = this.#content;
    let lo = 0;
    let hi = children.length;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if ((children[mid] as Element).getBoundingClientRect().bottom > top) hi = mid;
      else lo = mid + 1;
    }
    const el = children[lo === 0 && children.length > 1 && loading ? 1 : lo];
    if (el) this.#anchor = { el, offset: el.getBoundingClientRect().top - top };
  }

  #restore(scroll: HTMLElement): void {
    const anchor = this.#anchor;
    if (!anchor || anchor.el.parentElement !== this.#content) return this.#capture();
    const delta = anchor.el.getBoundingClientRect().top - scroll.getBoundingClientRect().top - anchor.offset;
    if (Math.abs(delta) >= 1) this.#setTop(scroll, scroll.scrollTop + delta);
  }

  #scrolled(el: HTMLElement): void {
    const top = el.scrollTop;
    const previous = this.#lastTop;
    const ours = Math.abs(top - this.#expected) < 1;
    this.#lastTop = top;
    this.#expected = NaN;
    if (ours) return;
    const fromBottom = (this.#pause ? this.#pauseTop : bottomOf(el)) - top;
    if (fromBottom > edge) {
      if (top < previous) this.#follow(false);
    } else if (top >= previous) this.toBottom();
    else this.#suspend(previous);
    if (!this.#following) this.#capture();
    if (top < previous && top <= edge) this.#load();
  }

  #pulled(el: HTMLElement, event: Event): void {
    if (bottomOf(el) > 1 && !innerScrollsUp(event.target, el)) this.#suspend();
  }

  #touched(el: HTMLElement, event: TouchEvent): void {
    const y = event.touches[0]?.clientY ?? this.#touchY;
    if (y > this.#touchY) this.#pulled(el, event);
    this.#touchY = y;
  }

  #pressed(el: HTMLElement, event: KeyboardEvent): void {
    if (event.target !== el) return;
    if (event.key === "End") this.toBottom();
    else if (bottomOf(el) <= 1) return;
    else if (pagesUp(event)) this.#follow(false);
    else if (event.key === "ArrowUp") this.#suspend();
  }
}

/**
 * Keeps a timeline in the nearest SessionScope at its bottom while new content arrives, until the user scrolls up;
 * scrolling back to the bottom, End, scrollToBottom() or a send from useComposer() resumes. Near the top it loads
 * earlier turns and keeps the entry being read where it was.
 */
export function useStickToBottom(
  scrollRef: RefObject<HTMLElement | null>,
  options?: { threadId?: string },
): StickToBottom {
  const main = useTimeline();
  const timeline = useThread(options?.threadId ?? "main");
  const { entries, hasMore, loadingMore, loadMore } = timeline;
  const [following, setFollowing] = useState(true);
  const [stick] = useState(() => new Stick(timeline, setFollowing));

  useLayout(() => {
    stick.timeline = timeline;
    stick.setScroll(scrollRef.current);
  });
  useEffect(() => () => stick.dispose(), [stick]);
  useLayout(() => stick.update(main.entries), [stick, loadMore, entries, main.entries]);

  return useMemo(
    () => ({
      contentRef: stick.setContent,
      viewportProps,
      following,
      scrollToBottom: stick.toBottom,
      loadMoreProps: {
        type: "button" as const,
        hidden: !hasMore,
        disabled: loadingMore,
        "aria-busy": loadingMore,
        onClick: stick.clicked,
      },
    }),
    [stick, following, hasMore, loadingMore],
  );
}
