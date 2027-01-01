"use client";

import { useSession } from "@paddockai/react";
import { Button } from "@/components/ui/button";
import { connectionText } from "@/components/paddock/format";
import { cn } from "@/lib/utils";

export function ConnectionBanner({ className }: { className?: string }) {
  const { connection, retryInMs, error, reconnect } = useSession();
  const text = connectionText(connection, retryInMs);
  if (!text) return null;
  const failed = (connection === "connecting" || connection === "error") && error;
  return (
    <div
      role="status"
      className={cn(
        "flex items-center justify-center gap-2 px-3 py-1.5 text-xs",
        failed ? "bg-destructive/10 text-destructive" : "bg-muted text-muted-foreground",
        className,
      )}
    >
      <span>{text}</span>
      {failed && <span>{failed.message}</span>}
      {connection === "error" && (
        <Button size="xs" variant="outline" onClick={reconnect}>
          Retry
        </Button>
      )}
    </div>
  );
}
