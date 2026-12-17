// Real ajv@8: schema compilation to JS source, type coercion, defaults,
// formats, custom keywords, $ref and the error shape (compatboard probe).
import Ajv from "ajv";
import addFormats from "ajv-formats";

const ajv = new Ajv({ allErrors: true, coerceTypes: true, useDefaults: true });
addFormats(ajv);
ajv.addKeyword({
  keyword: "even",
  type: "number",
  validate: (schema, data) => !schema || data % 2 === 0,
  errors: false,
});
ajv.addSchema({ $id: "defs", definitions: { id: { type: "integer", minimum: 1 } } });

const validate = ajv.compile({
  type: "object",
  required: ["id", "email"],
  additionalProperties: false,
  properties: {
    id: { $ref: "defs#/definitions/id" },
    email: { type: "string", format: "email" },
    when: { type: "string", format: "date-time" },
    n: { type: "number", even: true },
    role: { enum: ["admin", "user"], default: "user" },
    tags: { type: "array", items: { type: "string" }, maxItems: 2, uniqueItems: true },
  },
});

const good = { id: "7", email: "a@b.co", when: "2024-02-29T10:00:00Z", n: "4" };
console.log("valid:", validate(good), JSON.stringify(good));
for (const bad of [
  { id: 0, email: "nope", n: 3, extra: 1, tags: ["a", "a", "b"] },
  { id: "x" },
  "str",
]) {
  console.log("valid:", validate(bad));
  console.log(JSON.stringify(validate.errors.map((e) => [e.instancePath, e.keyword, e.message])));
}
console.log(ajv.errorsText(validate.errors));
console.log("source:", validate.toString().length > 100);
console.log("getSchema:", typeof ajv.getSchema("defs"), ajv.validate("defs#/definitions/id", 5));
try {
  ajv.compile({ type: "nonsense" });
} catch (e) {
  console.log("compile error:", e.message.split("\n")[0]);
}
