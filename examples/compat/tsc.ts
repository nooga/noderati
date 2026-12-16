// Runs the real TypeScript 5.8 compiler CLI (tsc.js) as a child of the
// current runtime (process.execPath: node or noderati) and checks
// --version and --help (compatboard probe).
import { spawnSync } from "node:child_process";
import path from "node:path";

const tscPath = path.resolve(import.meta.dirname, "../node_modules/typescript/lib/tsc.js");

function runTsc(...args: string[]): string {
  const result = spawnSync(process.execPath, [tscPath, ...args], { encoding: "utf8" });
  if (result.status !== 0) {
    throw new Error(`tsc ${args.join(" ")} failed (status ${result.status}): ${result.stderr}`);
  }
  return result.stdout;
}

const version = runTsc("--version");
if (!version.includes("Version")) {
  throw new Error(`unexpected --version output: ${version}`);
}
console.log(version.trim());

const help = runTsc("--help");
if (!help.includes("tsc: The TypeScript Compiler")) {
  throw new Error("unexpected --help output");
}
console.log("ok tsc");
