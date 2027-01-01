// SPDX-License-Identifier: Apache-2.0

import { readFileSync, readdirSync } from "node:fs";
import { fileURLToPath } from "node:url";
import Ajv2020 from "ajv/dist/2020";
import { describe, expect, it } from "vitest";

const root = new URL("../../../../../", import.meta.url);
const fixtures = fileURLToPath(new URL("api/fixtures/", root));
const schemaBase = "https://api.paddockai.dev/schema/v1/";
const packages = ["paddock.core.v1", "paddock.public.v1"];

function closeObjects(node: unknown, narrowing = false): void {
  if (Array.isArray(node)) {
    node.forEach((n) => closeObjects(n, narrowing));
    return;
  }
  if (node === null || typeof node !== "object") return;
  const obj = node as Record<string, unknown>;
  if ("properties" in obj && !("additionalProperties" in obj) && !narrowing) obj.additionalProperties = false;
  for (const [key, value] of Object.entries(obj)) closeObjects(value, key === "oneOf" && "properties" in obj);
}

const ajv = new Ajv2020({ allowUnionTypes: true, validateFormats: false });
const defs = new Map<string, string>();
for (const pkg of packages) {
  const schema = JSON.parse(readFileSync(fileURLToPath(new URL(`api/schema/v1/${pkg}.schema.json`, root)), "utf8"));
  closeObjects(schema.$defs);
  ajv.addSchema(schema);
  for (const name of Object.keys(schema.$defs)) if (!defs.has(name)) defs.set(name, pkg);
}

function validator(type: string) {
  const pkg = defs.get(type);
  if (!pkg) throw new Error(`no schema named ${type}`);
  return ajv.compile({ $ref: `${schemaBase}${pkg}.schema.json#/$defs/${type}` });
}

const cases = readdirSync(fixtures, { withFileTypes: true })
  .filter((d) => d.isDirectory())
  .flatMap((d) =>
    readdirSync(`${fixtures}${d.name}`)
      .filter((f) => f.endsWith(".json"))
      .map((f) => ({ type: d.name, file: `${fixtures}${d.name}/${f}`, name: `${d.name}/${f}` })),
  );

describe("the fixtures in api/fixtures", () => {
  it("exist", () => {
    expect(cases.length).toBeGreaterThan(0);
  });

  it.each(cases)("$name decodes as its type and encodes back byte for byte", ({ type, file }) => {
    const valid = validator(type);
    const want = readFileSync(file, "utf8");
    const value: unknown = JSON.parse(want);
    expect(valid(value), ajv.errorsText(valid.errors)).toBe(true);
    expect(`${JSON.stringify(value)}\n`).toBe(want);
  });

  it.each(cases)("$name fails with a key its type does not declare", ({ type, file }) => {
    const value = { ...JSON.parse(readFileSync(file, "utf8")), undeclaredKey: 1 };
    expect(validator(type)(value)).toBe(false);
  });

  const isUnknown = (file: string) => /\/unknown-(kind|type)\.json$/.test(file);
  const unions = cases.filter((c) => isUnknown(c.file)).map((c) => c.type);

  it.each(cases.filter((c) => unions.includes(c.type)))(
    "$name matches the fallback member only for an unknown kind or type",
    ({ type, file }) => {
      const value: unknown = JSON.parse(readFileSync(file, "utf8"));
      expect(validator(`Unknown${type}`)(value)).toBe(isUnknown(file));
      expect(validator(`Known${type}`)(value)).toBe(!isUnknown(file));
    },
  );
});
