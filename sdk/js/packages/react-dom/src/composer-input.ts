// SPDX-License-Identifier: Apache-2.0

import {
  useMemo,
  useRef,
  useState,
  type ChangeEvent,
  type ClipboardEvent,
  type DragEvent,
  type KeyboardEvent,
  type RefCallback,
} from "react";

type Field = HTMLTextAreaElement | HTMLInputElement;

/** What useComposerInput drives; useComposer() returns one. */
export interface ComposerInputSource {
  text: string;
  setText(text: string): void;
  canSend: boolean;
  send(): void;
  addAttachments(files: ReadonlyArray<File>): void;
}

export interface ComposerInput {
  /** Spread on the textarea or input. */
  inputProps: {
    ref: RefCallback<Field>;
    value: string;
    onChange(event: ChangeEvent<Field>): void;
    onKeyDown(event: KeyboardEvent<Field>): void;
    onPaste(event: ClipboardEvent<Field>): void;
    onDragOver(event: DragEvent<Field>): void;
    onDrop(event: DragEvent<Field>): void;
  };
  /** Focuses the input now; call it inside the user's event handler so iOS Safari opens the keyboard. */
  focus(): void;
}

function sends(event: KeyboardEvent<Field>): boolean {
  if (event.key !== "Enter" || event.shiftKey || event.altKey || event.ctrlKey || event.metaKey) return false;
  return !event.nativeEvent.isComposing && event.keyCode !== 229;
}

/**
 * The composer's input: Enter sends when canSend and Shift+Enter breaks the line; an Enter while an input method is
 * composing never sends; pasted or dropped files become attachments.
 */
export function useComposerInput(composer: ComposerInputSource): ComposerInput {
  const { text, setText, canSend, send, addAttachments } = composer;
  const field = useRef<Field | null>(null);
  const [{ ref, focus }] = useState(() => ({
    ref: (el: Field | null) => void (field.current = el),
    focus: () => field.current?.focus(),
  }));
  const handlers = useMemo(() => {
    const attach = (event: ClipboardEvent<Field> | DragEvent<Field>, data: DataTransfer | null) => {
      const files = Array.from(data?.files ?? []);
      if (files.length === 0) return;
      event.preventDefault();
      addAttachments(files);
    };
    return {
      onChange: (event: ChangeEvent<Field>) => setText(event.target.value),
      onKeyDown: (event: KeyboardEvent<Field>) => {
        if (!sends(event)) return;
        event.preventDefault();
        if (canSend) send();
      },
      onPaste: (event: ClipboardEvent<Field>) => attach(event, event.clipboardData),
      onDragOver: (event: DragEvent<Field>) => {
        if (!event.dataTransfer || !Array.from(event.dataTransfer.types).includes("Files")) return;
        event.preventDefault();
        event.dataTransfer.dropEffect = "copy";
      },
      onDrop: (event: DragEvent<Field>) => attach(event, event.dataTransfer),
    };
  }, [setText, canSend, send, addAttachments]);
  return useMemo(() => ({ inputProps: { ref, value: text, ...handlers }, focus }), [ref, text, handlers, focus]);
}
