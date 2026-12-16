// Real zod@4: object/array/union/discriminated schemas, transforms,
// refinements, coercion, defaults, safeParse error trees and JSON Schema
// output (compatboard probe).
import { z } from "zod";

const User = z.object({
  id: z.number().int().positive(),
  name: z.string().min(2).max(20),
  email: z.email(),
  role: z.enum(["admin", "user"]).default("user"),
  tags: z.array(z.string()).max(3).optional(),
  joined: z.coerce.date(),
});
const Shape = z.discriminatedUnion("kind", [
  z.object({ kind: z.literal("circle"), r: z.number() }),
  z.object({ kind: z.literal("rect"), w: z.number(), h: z.number() }),
]);
const Password = z.string().refine((s) => /\d/.test(s), { message: "needs a digit" }).transform((s) => s.length);

const ok = User.parse({ id: 1, name: "Ada", email: "ada@example.com", joined: "2024-02-29T00:00:00Z" });
console.log("parse:", JSON.stringify(ok));
const bad = User.safeParse({ id: -1, name: "A", email: "nope", role: "root", tags: ["a", "b", "c", "d"], joined: "never" });
console.log("issues:", JSON.stringify(bad.error.issues.map((i) => [i.path.join("."), i.code, i.message])));
console.log("tree:", JSON.stringify(z.treeifyError(bad.error)));
console.log("pretty:\n" + z.prettifyError(bad.error));
console.log("shape:", JSON.stringify(Shape.parse({ kind: "rect", w: 2, h: 3 })), Shape.safeParse({ kind: "tri" }).success);
console.log("password:", Password.parse("abc1"), Password.safeParse("abc").error.issues[0].message);
console.log("union:", JSON.stringify(z.union([z.string(), z.number()]).array().parse(["a", 1])));
console.log("record:", JSON.stringify(z.record(z.string(), z.number()).safeParse({ a: 1, b: "x" }).error.issues));
console.log("json schema:", JSON.stringify(z.toJSONSchema(User.omit({ joined: true }))));
console.log("async:", await z.string().refine(async (s) => s === "yes").safeParseAsync("no").then((r) => r.success));
