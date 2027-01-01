"use client";

import { useSession, useTask } from "@paddockai/react";
import { Button } from "@/components/ui/button";
import { Details } from "@/components/paddock/details";
import { userState, userStateClass, userStateText } from "@/components/paddock/format";

export function TaskCard({ taskId }: { taskId: string }) {
  const { task, canStop } = useTask(taskId);
  const { stop } = useSession();
  if (!task) return null;
  const state = userState(task);
  return (
    <div className="flex flex-col gap-1.5 rounded-lg border p-3 text-sm">
      <div className="flex items-center gap-2">
        <span className="min-w-0 flex-1 truncate">
          {task.description ?? task.command ?? (task.kind === "monitor" ? "Monitor" : "Background task")}
        </span>
        <span className={`text-xs ${userStateClass[state]}`}>{userStateText[state]}</span>
        {canStop && (
          <Button size="xs" variant="outline" onClick={() => void stop({ taskId })}>
            Stop
          </Button>
        )}
      </div>
      {task.command && task.description && (
        <code className="font-mono text-xs text-muted-foreground">{task.command}</code>
      )}
      {task.output?.text && (
        <pre className="max-h-40 overflow-auto rounded-md bg-muted p-2 font-mono text-xs whitespace-pre-wrap">
          {task.output.text.split("\n").slice(-6).join("\n")}
        </pre>
      )}
      <Details facts={{ state: task.state, reason: task.reason, exitCode: task.exitCode }} />
    </div>
  );
}
