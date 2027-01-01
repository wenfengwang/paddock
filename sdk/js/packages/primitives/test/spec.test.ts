// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import ts from "typescript";
import { describe, expect, it } from "vitest";

const here = fileURLToPath(new URL(".", import.meta.url));
const spec = readFileSync(new URL("../../../../../design/spec/351-agent-directory.md", import.meta.url), "utf8");
const samples = [...spec.matchAll(/^```ts\n([\s\S]*?)^```$/gm)].map((m) => m[1]!);
const functions = samples.filter((code) => /^export default async \(req, agent\) => /m.test(code));
const schedules = samples.filter((code) => /^export default schedule\(/m.test(code));

const asHandler = (code: string) => `import type { Handler } from "@paddockai/primitives/sources";
${code.replace(/^export default /m, "const handler: Handler = ")}
export default handler;
`;

function problems(options: ts.CompilerOptions, codes: string[]): string[] {
  const files = new Map(codes.map((code, i) => [`${here}sample${i}.ts`, code]));
  const all: ts.CompilerOptions = {
    ...options,
    noEmit: true,
    target: ts.ScriptTarget.ES2022,
    module: ts.ModuleKind.ESNext,
    moduleResolution: ts.ModuleResolutionKind.Bundler,
    lib: ["lib.es2022.d.ts", "lib.dom.d.ts", "lib.dom.iterable.d.ts"],
    types: ["node"],
    skipLibCheck: true,
    paths: { "@paddockai/primitives/sources": [`${here}../src/sources.ts`] },
  };
  const host = ts.createCompilerHost(all);
  const { fileExists, readFile } = host;
  host.fileExists = (name) => files.has(name) || fileExists(name);
  host.readFile = (name) => files.get(name) ?? readFile(name);
  const program = ts.createProgram([...files.keys()], all, host);
  return ts.getPreEmitDiagnostics(program).map((d) => ts.flattenDiagnosticMessageText(d.messageText, "\n"));
}

describe("the code of design/spec/351", { timeout: 60_000 }, () => {
  it("compiles as it is written", () => {
    expect([functions.length, schedules.length]).toEqual([3, 2]);
    expect(problems({ strict: true }, schedules)).toEqual([]);
    expect(problems({ strict: false }, functions.map(asHandler))).toEqual([]);
  });

  it("does not compile with a name that is not there", () => {
    const [deploys, weekly] = [functions[0]!, schedules[0]!];
    expect(problems({ strict: true }, [weekly.replace("timezone:", "tz:")])).toHaveLength(1);
    expect(
      problems({ strict: false }, [
        asHandler(deploys.replace("agent.session(", "agent.conversation(")),
        asHandler(deploys.replace(".send(", ".post(")),
        asHandler(deploys.replace("req.json()", "req.body()")),
      ]),
    ).toHaveLength(3);
  });

  it("has the types of the package", () => {
    const definitions = samples.filter((code) => /^(type Handler|interface Source)\b/m.test(code));
    const same = `import type * as sdk from "@paddockai/primitives/sources";
type Same<A, B> = (<T>() => T extends A ? 1 : 2) extends <T>() => T extends B ? 1 : 2 ? true : false;
export const agent: Same<Agent, sdk.Agent> = true;
export const handler: Same<Handler, sdk.Handler> = true;
export const source: Same<Source<string>, sdk.Source<string>> = true;
export const unknowns: Same<Source, sdk.Source> = true;
`;
    expect(definitions).toHaveLength(2);
    expect(problems({ strict: true }, [definitions.join("\n") + same])).toEqual([]);
    const other = definitions.join("\n").replace("send(text: string,", "send(text: string | number,");
    expect(problems({ strict: true }, [other + same]).length).toBeGreaterThan(0);
  });
});
