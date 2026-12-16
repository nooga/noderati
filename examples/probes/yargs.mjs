// Real yargs@18 (ESM): options with types/defaults/aliases, commands with
// positionals, coercion, validation failures and generated help, parsed
// from fixed argv arrays with exitProcess(false) (compatboard probe).
import yargs from "yargs";

function make(argv) {
  return yargs(argv)
    .scriptName("tool")
    .exitProcess(false)
    .wrap(80)
    .option("verbose", { alias: "v", type: "boolean", default: false, describe: "chatty" })
    .option("level", { type: "number", default: 1, choices: [1, 2, 3] })
    .option("tag", { type: "array", describe: "tags" })
    .option("date", { coerce: (s) => s.split("-").map(Number) })
    .command("serve [port]", "start the server", (y) => y.positional("port", { type: "number", default: 5000 }), (a) => console.log("serve on", a.port))
    .command("greet <name..>", "greet people", () => {}, (a) => console.log("greet", JSON.stringify(a.name)))
    .demandCommand(1, "need a command")
    .strict()
    .fail((msg, err) => {
      console.log("fail:", msg ?? err?.message);
    });
}

for (const argv of [
  ["serve", "8080", "-v", "--level", "3", "--tag", "a", "b", "--date", "2024-02-29"],
  ["greet", "ada", "linus"],
  ["serve"],
  ["--level", "9", "serve"],
  ["nope"],
  [],
]) {
  console.log("argv:", JSON.stringify(argv));
  const a = await make(argv).parseAsync();
  if (a) {
    const { $0, ...rest } = a;
    console.log("parsed:", JSON.stringify(rest));
  }
}
console.log("help:");
console.log(await make([]).getHelp());
