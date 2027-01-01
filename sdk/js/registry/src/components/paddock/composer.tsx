"use client";

import { useEffect, useRef, useState, type ReactNode } from "react";
import { useComposer, useSession, useThread, type Composer as ComposerState, type NewSession } from "@paddockai/react";
import { useComposerInput } from "@paddockai/react-dom";
import { ArrowUp, Paperclip, Square, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/textarea";
import { attachmentProblemText, fileSize } from "@/components/paddock/format";
import { PendingBubble } from "@/components/paddock/user-message";
import { cn } from "@/lib/utils";

function ComposerForm({
  composer,
  placeholder,
  className,
  children,
}: {
  composer: ComposerState;
  placeholder: string;
  className?: string;
  children?: ReactNode;
}) {
  const input = useComposerInput(composer);
  const fileRef = useRef<HTMLInputElement>(null);
  return (
    <form
      className={cn("flex flex-col gap-2 rounded-xl border bg-background p-2 shadow-xs", className)}
      onSubmit={(e) => {
        e.preventDefault();
        composer.send();
      }}
    >
      {composer.attachments.length > 0 && (
        <ul className="flex flex-wrap gap-1.5">
          {composer.attachments.map((a, i) => (
            <li key={`${a.name}-${i}`} className="flex items-center gap-1 rounded-md bg-muted px-2 py-0.5 text-xs">
              {a.name}
              {a.data instanceof Blob && <span className="text-muted-foreground">{fileSize(a.data.size)}</span>}
              <button
                type="button"
                aria-label={`Remove ${a.name}`}
                className="text-muted-foreground hover:text-foreground"
                onClick={() => composer.removeAttachment(i)}
              >
                <X className="size-3" />
              </button>
            </li>
          ))}
        </ul>
      )}
      {composer.attachmentProblem && (
        <p role="alert" className="text-xs text-destructive">
          {attachmentProblemText[composer.attachmentProblem]}
        </p>
      )}
      <Textarea
        {...input.inputProps}
        aria-label="Message"
        placeholder={placeholder}
        rows={2}
        className="max-h-60 min-h-10 resize-none border-0 shadow-none focus-visible:ring-0 [field-sizing:content]"
      />
      <div className="flex items-center gap-1">
        <input
          ref={fileRef}
          type="file"
          multiple
          hidden
          onChange={(e) => {
            composer.addAttachments([...(e.target.files ?? [])]);
            e.target.value = "";
          }}
        />
        <Button
          type="button"
          size="icon-sm"
          variant="ghost"
          aria-label="Attach files"
          onClick={() => fileRef.current?.click()}
        >
          <Paperclip />
        </Button>
        <div className="flex-1" />
        {children}
        <Button type="submit" size="icon-sm" aria-label="Send" disabled={!composer.canSend}>
          <ArrowUp />
        </Button>
      </div>
    </form>
  );
}

function SessionComposer({ className }: { className?: string }) {
  const composer = useComposer();
  const { canStop } = useThread("main");
  const { stop } = useSession();
  return (
    <ComposerForm composer={composer} placeholder="Send a message" className={className}>
      <Button type="button" size="sm" variant="outline" disabled={!canStop} onClick={() => void stop()}>
        <Square />
        Stop
      </Button>
    </ComposerForm>
  );
}

type NewSessionProps = {
  agentId: string;
  session?: NewSession["session"];
  onSessionCreated(sessionId: string): void;
  onPendingChange?(pending: boolean): void;
  className?: string;
};

function NewSessionComposer({ agentId, session, onSessionCreated, onPendingChange, className }: NewSessionProps) {
  const [current, setCurrent] = useState(agentId);
  const composer = useComposer({ agentId: current, session, onSessionCreated });
  const pending = composer.pending.length > 0;
  if (!pending && current !== agentId) setCurrent(agentId);
  const notify = useRef(onPendingChange);
  useEffect(() => {
    notify.current = onPendingChange;
  });
  useEffect(() => {
    if (!pending) return;
    notify.current?.(true);
    return () => notify.current?.(false);
  }, [pending]);
  return (
    <div className={cn("flex flex-col gap-3", className)}>
      {composer.pending.map((p) => (
        <PendingBubble key={p.messageId} pending={p} composer={composer} />
      ))}
      {composer.error && (
        <p role="alert" className="text-xs text-destructive">
          {composer.error.message}
        </p>
      )}
      <ComposerForm composer={composer} placeholder="Start a conversation" />
    </div>
  );
}

export function Composer(props: { agentId?: undefined; className?: string } | NewSessionProps) {
  if (props.agentId === undefined) return <SessionComposer className={props.className} />;
  return <NewSessionComposer {...props} />;
}
