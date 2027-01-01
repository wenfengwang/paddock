"use client";

import type { SessionQuestionAskedItem } from "@paddockai/client";
import { useQuestionForm, useSession } from "@paddockai/react";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Textarea } from "@/components/ui/textarea";
import { answerText, questionStateText } from "@/components/paddock/format";

export function QuestionCard({ questionId }: { questionId: string }) {
  const form = useQuestionForm(questionId);
  const open = form.state === "pending";
  return (
    <form
      aria-label="Question"
      className="flex flex-col gap-3 rounded-lg border bg-card p-3 text-sm"
      onSubmit={(e) => {
        e.preventDefault();
        void form.submit();
      }}
    >
      {form.questions.map((q) => {
        const answer = form.draft[q.id];
        const options = q.options.map((o) => {
          const id = `${questionId}-${q.id}-${o.id}`;
          return (
            <div key={o.id} className="flex items-start gap-2">
              {q.multiSelect ? (
                <Checkbox
                  id={id}
                  checked={answer?.optionIds.includes(o.id) ?? false}
                  onCheckedChange={() => form.toggleOption(q.id, o.id)}
                />
              ) : (
                <RadioGroupItem id={id} value={o.id} />
              )}
              <Label htmlFor={id} className="flex flex-col items-start gap-0.5 font-normal">
                {o.label}
                {o.description && <span className="text-xs text-muted-foreground">{o.description}</span>}
              </Label>
            </div>
          );
        });
        return (
          <fieldset key={q.id} disabled={!open || form.submitting} className="flex flex-col gap-2">
            <legend className="mb-1 font-medium">
              {q.header && <span className="mr-2 text-muted-foreground">{q.header}</span>}
              {q.prompt}
            </legend>
            {q.multiSelect ? (
              options
            ) : (
              <RadioGroup
                aria-label={q.prompt}
                value={answer?.optionIds[0] ?? ""}
                onValueChange={(value) => form.toggleOption(q.id, String(value))}
              >
                {options}
              </RadioGroup>
            )}
            {q.freeText && (
              <Textarea
                aria-label={`Answer to ${q.prompt}`}
                rows={2}
                value={answer?.text ?? ""}
                onChange={(e) => form.setText(q.id, e.target.value)}
              />
            )}
          </fieldset>
        );
      })}
      {form.error && (
        <p role="alert" className="text-xs text-destructive">
          {form.error.message}
        </p>
      )}
      <div className="flex gap-2">
        <Button type="submit" size="sm" disabled={!form.canSubmit}>
          Answer
        </Button>
        <Button type="button" size="sm" variant="ghost" disabled={!form.canSubmit} onClick={() => void form.dismiss()}>
          Dismiss
        </Button>
      </div>
    </form>
  );
}

export function PendingQuestions() {
  const { session } = useSession();
  const questions = session?.summary.pendingQuestions ?? [];
  if (questions.length === 0) return null;
  return (
    <section aria-label="Pending questions" className="flex flex-col gap-1">
      {questions.length > 1 && <span className="text-xs text-muted-foreground">1 of {questions.length} questions</span>}
      <QuestionCard key={questions[0]!.id} questionId={questions[0]!.id} />
    </section>
  );
}

export function QuestionSummary({ item }: { item: SessionQuestionAskedItem }) {
  return (
    <div className="flex flex-col gap-1 rounded-lg border border-dashed p-3 text-sm">
      {item.data.questions.map((q) => {
        const answer = answerText(q, item.answer);
        return (
          <p key={q.id}>
            <span className="font-medium">{q.prompt}</span>
            {answer && <span className="text-muted-foreground"> · {answer}</span>}
          </p>
        );
      })}
      <span className="text-xs text-muted-foreground">{questionStateText[item.state] ?? item.state}</span>
    </div>
  );
}
