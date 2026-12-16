// Real execa@10 (child_process underneath): stdout capture, args with
// spaces, stdin input, piping, non-zero exit errors, the shell option and
// the template-string form (compatboard probe).
import { execa, execaSync, $ } from "execa";

const r1 = await execa("echo", ["hello", "two words"]);
console.log("echo:", JSON.stringify(r1.stdout), r1.exitCode, r1.failed);
const r2 = await execa("cat", { input: "from stdin\nline 2" });
console.log("cat:", JSON.stringify(r2.stdout));
const r3 = await execa("printf", ["a\\nb\\nc\\n"], { lines: true });
console.log("lines:", JSON.stringify(r3.stdout));
const r4 = await execa("echo", ["piped"]).pipe("tr", ["a-z", "A-Z"]);
console.log("pipe:", r4.stdout);
try {
  await execa("sh", ["-c", "echo oops >&2; exit 3"]);
} catch (e) {
  console.log("error:", e.exitCode, JSON.stringify(e.stderr), e.failed, e.shortMessage.split("\n")[0]);
}
const r5 = await execa("echo $((6*7))", { shell: true });
console.log("shell:", r5.stdout);
const r6 = execaSync(process.execPath, ["-e", "process.stdout.write('sync')"], { reject: false });
console.log("sync failed?", r6.failed === (r6.exitCode !== 0));
const who = "template";
const r7 = await $`echo ${who} ${["a", "b"]}`;
console.log("$:", r7.stdout);
