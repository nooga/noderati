// Real vitest@2 through its Node API: startVitest forks real workers
// (tinypool), runs examples/vitest-sample.test.js (one passing and one
// failing test) and reports through a custom reporter that prints only
// deterministic fields (compatboard probe).
import { startVitest } from "vitest/node";

const reporter = {
  onFinished(files) {
    for (const f of files ?? []) {
      const walk = (t, depth) => {
        const err = t.result?.errors?.[0]?.message;
        console.log(`${"  ".repeat(depth)}${t.type} ${t.name}: ${t.result?.state ?? t.mode}${err ? " - " + err : ""}`);
        for (const c of t.tasks ?? []) walk(c, depth + 1);
      };
      walk(f, 0);
    }
  },
};

console.log("calling startVitest...");
const vitest = await startVitest("test", ["vitest-sample.test.js"], {
  watch: false,
  run: true,
  reporters: [reporter],
});
console.log("startVitest returned:", !!vitest);
await vitest?.close();
console.log("done");
process.exit(0);
