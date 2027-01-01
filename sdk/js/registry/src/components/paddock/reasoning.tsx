"use client";

import type { AssistantReasonMessage, Item } from "@paddockai/client";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Details } from "@/components/paddock/details";
import { cutText } from "@/components/paddock/format";

export function Reasoning({ item, message }: { item: Item; message: AssistantReasonMessage }) {
  const cut = cutText[item.state];
  if (cut) return <Details label={`${cut} thinking`} facts={{ text: message.text }} />;
  return (
    <Collapsible className="text-sm text-muted-foreground" aria-busy={item.state === "streaming"}>
      <CollapsibleTrigger className="cursor-pointer select-none hover:text-foreground">
        {item.state === "streaming" ? "Thinking…" : "Thought"}
      </CollapsibleTrigger>
      <CollapsibleContent className="mt-1 border-l pl-3 whitespace-pre-wrap">{message.text}</CollapsibleContent>
    </Collapsible>
  );
}
