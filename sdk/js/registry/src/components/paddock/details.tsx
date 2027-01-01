import type { ReactNode } from "react";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { cn } from "@/lib/utils";

function shown(value: unknown): boolean {
  if (value === null || value === undefined || value === false || value === "") return false;
  return !(Array.isArray(value) && value.length === 0);
}

function text(value: unknown): string {
  return typeof value === "string" ? value : JSON.stringify(value, null, 2);
}

export function Details({
  facts,
  label = "Details",
  className,
  children,
}: {
  facts: Record<string, unknown>;
  label?: ReactNode;
  className?: string;
  children?: ReactNode;
}) {
  const entries = Object.entries(facts).filter(([, v]) => shown(v));
  if (entries.length === 0 && !children) return null;
  return (
    <Collapsible className={cn("text-xs text-muted-foreground", className)}>
      <CollapsibleTrigger className="cursor-pointer select-none hover:text-foreground">{label}</CollapsibleTrigger>
      <CollapsibleContent className="mt-1 flex flex-col gap-1">
        {children}
        {entries.length > 0 && (
          <dl className="grid grid-cols-[max-content_1fr] gap-x-3 gap-y-1">
            {entries.map(([k, v]) => (
              <div key={k} className="contents">
                <dt className="font-medium">{k}</dt>
                <dd className="font-mono break-all whitespace-pre-wrap">{text(v)}</dd>
              </div>
            ))}
          </dl>
        )}
      </CollapsibleContent>
    </Collapsible>
  );
}
