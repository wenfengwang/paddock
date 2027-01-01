"use client";

import { useRef } from "react";
import { useTimeline } from "@paddockai/react";
import { useStickToBottom } from "@paddockai/react-dom";
import { ArrowDown } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Entries } from "@/components/paddock/turn-view";
import { cn } from "@/lib/utils";

export function Timeline({ className }: { className?: string }) {
  const { entries, error } = useTimeline();
  const viewportRef = useRef<HTMLDivElement>(null);
  const { viewportProps, contentRef, loadMoreProps, following, scrollToBottom } = useStickToBottom(viewportRef);
  return (
    <div className={cn("relative min-h-0", className)}>
      <div ref={viewportRef} {...viewportProps} aria-label="Conversation" className="h-full overflow-y-auto">
        <div ref={contentRef} className="mx-auto flex w-full max-w-3xl flex-col gap-5 px-4 py-6">
          <div className="flex justify-center">
            <Button variant="ghost" size="sm" {...loadMoreProps}>
              Load earlier
            </Button>
            {error && <span className="text-xs text-destructive">{error.message}</span>}
          </div>
          <Entries entries={entries} />
        </div>
      </div>
      {!following && (
        <Button
          size="icon-sm"
          variant="outline"
          aria-label="Scroll to bottom"
          className="absolute right-4 bottom-4 rounded-full"
          onClick={scrollToBottom}
        >
          <ArrowDown />
        </Button>
      )}
    </div>
  );
}
