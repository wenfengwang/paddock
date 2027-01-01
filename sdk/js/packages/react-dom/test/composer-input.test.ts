// SPDX-License-Identifier: Apache-2.0

import { createElement as h } from "react";
import { act, create } from "react-test-renderer";
import { describe, expect, it, vi } from "vitest";
import { useComposerInput, type ComposerInput, type ComposerInputSource } from "../src/index";

function source(o: Partial<ComposerInputSource> = {}): ComposerInputSource {
  return { text: "hi", setText: vi.fn(), canSend: true, send: vi.fn(), addAttachments: vi.fn(), ...o };
}

function mount(s: ComposerInputSource): ComposerInput {
  let value: ComposerInput | undefined;
  function Probe() {
    value = useComposerInput(s);
    return null;
  }
  act(() => {
    create(h(Probe));
  });
  return value as ComposerInput;
}

function key(o: { key?: string; shiftKey?: boolean; metaKey?: boolean; isComposing?: boolean; keyCode?: number }) {
  return {
    key: o.key ?? "Enter",
    shiftKey: o.shiftKey ?? false,
    altKey: false,
    ctrlKey: false,
    metaKey: o.metaKey ?? false,
    keyCode: o.keyCode ?? 13,
    nativeEvent: { isComposing: o.isComposing ?? false },
    preventDefault: vi.fn(),
  };
}

type KeyEvent = Parameters<ComposerInput["inputProps"]["onKeyDown"]>[0];

describe("useComposerInput", () => {
  it("binds the text", () => {
    const s = source();
    const input = mount(s);
    expect(input.inputProps.value).toBe("hi");
    input.inputProps.onChange({ target: { value: "hey" } } as never);
    expect(s.setText).toHaveBeenCalledWith("hey");
  });

  it("sends on Enter and always takes the Enter it handles", () => {
    const s = source();
    const e = key({});
    mount(s).inputProps.onKeyDown(e as unknown as KeyEvent);
    expect(e.preventDefault).toHaveBeenCalled();
    expect(s.send).toHaveBeenCalledTimes(1);

    const blocked = source({ canSend: false });
    const e2 = key({});
    mount(blocked).inputProps.onKeyDown(e2 as unknown as KeyEvent);
    expect(e2.preventDefault).toHaveBeenCalled();
    expect(blocked.send).not.toHaveBeenCalled();
  });

  it.each([
    ["Shift+Enter", { shiftKey: true }],
    ["Cmd+Enter", { metaKey: true }],
    ["an Enter while composing", { isComposing: true }],
    ["the Enter Safari sends after composition", { keyCode: 229 }],
    ["Escape", { key: "Escape" }],
  ])("leaves %s alone", (_name, o) => {
    const s = source();
    const e = key(o);
    mount(s).inputProps.onKeyDown(e as unknown as KeyEvent);
    expect(e.preventDefault).not.toHaveBeenCalled();
    expect(s.send).not.toHaveBeenCalled();
  });

  it("keeps its handlers while only the text changes", () => {
    const s = source();
    let value: ComposerInput | undefined;
    let text = "a";
    function Probe() {
      value = useComposerInput({ ...s, text });
      return null;
    }
    let root: ReturnType<typeof create> | undefined;
    act(() => {
      root = create(h(Probe));
    });
    const first = value as ComposerInput;
    text = "ab";
    act(() => root?.update(h(Probe)));
    expect(value?.inputProps.value).toBe("ab");
    expect(value?.inputProps.onKeyDown).toBe(first.inputProps.onKeyDown);
    expect(value?.focus).toBe(first.focus);
  });
});
