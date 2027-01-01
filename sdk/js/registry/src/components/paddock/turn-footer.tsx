import type { TurnHead } from "@paddockai/client";
import { Details } from "@/components/paddock/details";
import { turnFacts, userState, userStateClass, userStateText } from "@/components/paddock/format";

export function TurnFooter({ turn }: { turn: TurnHead }) {
  const state = userState(turn);
  const facts = turnFacts(turn.stats);
  return (
    <footer className="flex flex-col gap-1 text-xs text-muted-foreground">
      <div className="flex flex-wrap items-center gap-x-2">
        {state !== "done" && <span className={userStateClass[state]}>{userStateText[state]}</span>}
        {facts.length > 0 && <span>{facts.join(" · ")}</span>}
      </div>
      <Details
        facts={{
          state: turn.state,
          reason: turn.reason,
          results: turn.results,
        }}
      />
    </footer>
  );
}
