"use client";

import { useEffect, useState } from "react";
import type { Attachment, Item, UserTextMessage } from "@paddockai/client";
import { useComposer, usePaddock, useSession, type Composer, type PendingInput } from "@paddockai/react";
import { Paperclip } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Details } from "@/components/paddock/details";
import { fileSize, inputLabel, inputStateText, pendingText } from "@/components/paddock/format";
import { cn } from "@/lib/utils";

type FileInfo = Pick<Attachment, "name" | "mediaType" | "size">;

function Thumbnail({ messageId, attachment }: { messageId: string; attachment: FileInfo }) {
  const client = usePaddock();
  const sessionId = useSession().session?.id;
  const [url, setUrl] = useState<string | null>(null);
  useEffect(() => {
    if (!sessionId) return;
    let objectUrl: string | null = null;
    let live = true;
    client
      .session(sessionId)
      .readAttachment(messageId, attachment.name)
      .then((file) => {
        if (!live) return;
        objectUrl = URL.createObjectURL(new Blob([file.data as BlobPart], { type: attachment.mediaType }));
        setUrl(objectUrl);
      })
      .catch(() => undefined);
    return () => {
      live = false;
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [client, sessionId, messageId, attachment.name, attachment.mediaType]);
  if (!url) return null;
  return <img src={url} alt={attachment.name} className="max-h-40 rounded-md border object-contain" />;
}

function AttachmentList({ messageId, attachments }: { messageId: string | null; attachments: readonly FileInfo[] }) {
  if (attachments.length === 0) return null;
  return (
    <ul className="flex flex-col gap-1">
      {attachments.map((a) => (
        <li key={a.name} className="flex flex-col gap-1">
          {messageId && a.mediaType.startsWith("image/") && <Thumbnail messageId={messageId} attachment={a} />}
          <span className="flex items-center gap-1 text-xs text-muted-foreground">
            <Paperclip className="size-3" />
            {a.name} · {fileSize(a.size)}
          </span>
        </li>
      ))}
    </ul>
  );
}

export function InputNote({ item, message }: { item: Item; message: { kind: string; text?: string } }) {
  const state = inputStateText[item.state];
  return (
    <div className="flex flex-col items-center gap-0.5 text-center text-xs text-muted-foreground">
      <span>
        {inputLabel[message.kind]}
        {state && ` · ${state}`}
      </span>
      {message.text && <span className="whitespace-pre-wrap">{message.text}</span>}
    </div>
  );
}

export function UserMessage({ item, message }: { item: Item; message: UserTextMessage }) {
  const { text, attachments = [] } = message;
  const state = inputStateText[item.state];
  const delivery = attachments.map((a, i) => [a.name, item.deliveries?.[i]]);
  return (
    <div
      className={cn(
        "ml-auto flex max-w-[85%] flex-col gap-1.5 rounded-2xl bg-muted px-4 py-2.5 text-sm",
        item.state !== "accepted" && item.state !== "queued" && "opacity-60",
      )}
    >
      {text && <p className="whitespace-pre-wrap">{text}</p>}
      <AttachmentList messageId={item.id} attachments={attachments} />
      {state && <span className="text-xs text-muted-foreground">{state}</span>}
      <Details facts={{ delivery: delivery.length > 0 && Object.fromEntries(delivery) }} />
    </div>
  );
}

export function PendingMessage({ messageId }: { messageId: string }) {
  const composer = useComposer();
  const pending = composer.pending.find((p) => p.messageId === messageId);
  if (!pending) return null;
  return <PendingBubble pending={pending} composer={composer} />;
}

export function PendingBubble({
  pending,
  composer,
}: {
  pending: PendingInput;
  composer: Pick<Composer, "retry" | "discard">;
}) {
  return (
    <div className="ml-auto flex max-w-[85%] flex-col gap-1.5 rounded-2xl bg-muted px-4 py-2.5 text-sm opacity-70">
      {pending.text && <p className="whitespace-pre-wrap">{pending.text}</p>}
      <AttachmentList messageId={null} attachments={pending.attachments} />
      <div className="flex items-center gap-2 text-xs text-muted-foreground">
        <span className={pending.state === "failed" ? "text-destructive" : undefined}>
          {pendingText[pending.state]}
        </span>
        {pending.state === "failed" && (
          <>
            <Button size="xs" variant="outline" onClick={() => composer.retry(pending.messageId)}>
              Retry
            </Button>
            <Button size="xs" variant="ghost" onClick={() => composer.discard(pending.messageId)}>
              Discard
            </Button>
          </>
        )}
      </div>
    </div>
  );
}
