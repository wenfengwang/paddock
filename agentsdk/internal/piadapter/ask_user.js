// SPDX-License-Identifier: Apache-2.0

const option = {
  type: "object",
  properties: {
    id: { type: "string", description: "Unique within its question" },
    label: { type: "string", description: "The choice's short text" },
    description: { type: "string", description: "Explains the choice" },
  },
  required: ["id", "label"],
};

const question = {
  type: "object",
  properties: {
    id: { type: "string", description: "Unique within the call; the answers are keyed by it" },
    header: { type: "string", description: "A short label for the question" },
    prompt: { type: "string", description: "The question" },
    options: { type: "array", items: option, description: "The choices offered; empty for a question answered only with text" },
    multiSelect: { type: "boolean", description: "Several options may be chosen" },
    freeText: { type: "boolean", description: "A typed answer is allowed" },
  },
  required: ["id", "prompt"],
};

function describe(q, a) {
  const parts = (a?.optionIds ?? []).map((id) => (q.options ?? []).find((o) => o.id === id)?.label ?? id);
  if (a?.text) parts.push(a.text);
  return `${q.prompt} ${parts.length > 0 ? parts.join(", ") : "(no answer)"}`;
}

export default function (pi) {
  pi.registerTool({
    name: "ask_user",
    label: "Ask user",
    description:
      "Ask the user one or more questions and wait for the answers. Each question offers options, allows a typed answer, or both.",
    promptSnippet: "Ask the user questions and wait for the answers",
    parameters: {
      type: "object",
      properties: { questions: { type: "array", items: question, minItems: 1 } },
      required: ["questions"],
    },
    executionMode: "sequential",
    async execute(toolCallId, params, signal, _onUpdate, ctx) {
      const value = await ctx.ui.input("paddock.ask_user", JSON.stringify({ toolCallId, questions: params.questions }), { signal });
      if (value === undefined) {
        return { content: [{ type: "text", text: "The questions were not answered." }], details: {} };
      }
      const answers = JSON.parse(value);
      const text = params.questions.map((q) => describe(q, answers[q.id])).join("\n");
      return { content: [{ type: "text", text }], details: { answers } };
    },
  });
}
