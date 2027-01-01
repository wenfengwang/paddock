"use client";

import type { AssistantTextMessage, Item } from "@paddockai/client";
import { useTurn } from "@paddockai/react";
import { Streamdown } from "streamdown";
import { Details } from "@/components/paddock/details";
import { cutText } from "@/components/paddock/format";

export function AssistantText({ item, message }: { item: Item; message: AssistantTextMessage }) {
  const { turn } = useTurn(item.turnId ?? "");
  const stopReason = turn?.modelMessageStops[item.modelMessageId ?? ""];
  const cut = cutText[item.state];
  const { text, phase } = message;
  if (cut) return <Details label={`${cut} reply`} facts={{ text, phase, stopReason }} />;
  return (
    <div aria-busy={item.state === "streaming"} className="flex flex-col gap-1 text-sm">
      <Streamdown>{text}</Streamdown>
      <Details facts={{ phase, stopReason }} />
    </div>
  );
}
