// Real commander: options, subcommands, variadic args, defaults, custom
// parsing, help text and the error path, parsed from fixed argv arrays
// with exitOverride so nothing calls process.exit (compatboard probe).
import { Command, InvalidArgumentError } from "commander";

function make() {
  const program = new Command();
  program
    .name("tool")
    .description("a probe CLI")
    .version("1.2.3")
    .exitOverride()
    .configureOutput({ writeOut: (s) => process.stdout.write("[out] " + s), writeErr: (s) => process.stdout.write("[err] " + s) })
    .option("-d, --debug", "debug output")
    .option("-p, --port <n>", "port", (v) => {
      const n = parseInt(v, 10);
      if (Number.isNaN(n)) throw new InvalidArgumentError("not a number");
      return n;
    }, 8080)
    .option("--no-color", "disable color");
  program
    .command("copy <src> <dests...>")
    .option("-f, --force")
    .action((src, dests, opts) => console.log("copy", src, JSON.stringify(dests), JSON.stringify(opts)));
  return program;
}

for (const argv of [
  ["-d", "-p", "3000", "copy", "a", "b", "c", "-f"],
  ["--no-color", "copy", "x", "y"],
  ["--help"],
  ["--version"],
  ["-p", "abc"],
  ["copy"],
  ["bogus"],
]) {
  const program = make();
  console.log("argv:", JSON.stringify(argv));
  try {
    program.parse(argv, { from: "user" });
    console.log("opts:", JSON.stringify(program.opts()));
  } catch (e) {
    console.log("exit:", e.code, e.exitCode);
  }
}
