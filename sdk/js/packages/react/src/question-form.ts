// SPDX-License-Identifier: Apache-2.0

import type { Question, QuestionAnswer } from "@paddockai/client";
import { asActionError } from "./errors";
import type { SessionStore } from "./session-store";

const noQuestions: readonly Question[] = [];

export function questionForm(store: SessionStore, id: string) {
  const { drafts } = store;

  function edit(subQuestionId: string, change: (q: Question, answer: QuestionAnswer) => QuestionAnswer): void {
    const { questions, draft } = form();
    const q = questions.find((x) => x.id === subQuestionId);
    const answer = draft[subQuestionId] ?? { optionIds: [] };
    const changed = q ? change(q, answer) : answer;
    if (changed !== answer) drafts.setQuestion(id, { answers: { ...draft, [subQuestionId]: changed } });
  }

  const toggleOption = (subQuestionId: string, optionId: string): void =>
    edit(subQuestionId, (q, answer) => {
      if (!q.options.some((o) => o.id === optionId)) return answer;
      const others = answer.optionIds.filter((x) => x !== optionId);
      if (others.length < answer.optionIds.length) return { ...answer, optionIds: others };
      return { ...answer, optionIds: q.multiSelect ? [...others, optionId] : [optionId] };
    });

  const setText = (subQuestionId: string, text: string): void =>
    edit(subQuestionId, (q, answer) => (q.freeText ? { ...answer, text } : answer));

  async function send(answer: { answers: Record<string, QuestionAnswer> } | { dismiss: true }): Promise<void> {
    if (!form().canSubmit) return;
    drafts.setQuestion(id, { submitting: true, error: null });
    try {
      await store.handle.answer(id, answer);
      drafts.setQuestion(id, { answers: {}, submitting: false });
    } catch (e) {
      drafts.setQuestion(id, { submitting: false, error: asActionError(e) });
    }
  }

  const submit = (): Promise<void> => send({ answers: { ...form().draft } });
  const dismiss = (): Promise<void> => send({ dismiss: true });

  function form() {
    const found = store.items.get(id);
    const item = found?.type === "session.question.asked" ? found : undefined;
    const pending = item ? undefined : store.question(id);
    const state = item ? item.state : pending && ("pending" as const);
    const { answers: draft, submitting, error } = drafts.question(id);
    return {
      questions: (item?.data ?? pending)?.questions ?? noQuestions,
      state,
      draft,
      toggleOption,
      setText,
      canSubmit: state === "pending" && !submitting,
      submit,
      dismiss,
      submitting,
      error,
    };
  }

  return form;
}
