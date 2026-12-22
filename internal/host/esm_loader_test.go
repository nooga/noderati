package host

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nooga/paserati/pkg/driver"
)

func detectedFormat(t *testing.T, source string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "file.js")
	writeFile(t, file, source)
	format, err := loaderFor(New([]string{"noderati"})).fileFormat(file)
	if err != nil {
		t.Fatal(err)
	}
	return format
}

type files map[string]string

// runEntry writes files to a new directory, runs entry there as the
// program, and returns the host with what it threw.
func runEntry(t *testing.T, tree files, entry string) (*driver.Paserati, string) {
	t.Helper()
	root := t.TempDir()
	for name, content := range tree {
		writeFile(t, filepath.Join(root, name), content)
	}
	main := filepath.Join(root, entry)
	p := New([]string{"noderati", main})
	p.SetSkipTypeCheck(true)
	_, errs := RunEntryFile(p, main)
	if len(errs) > 0 {
		return p, errs[0].Error()
	}
	return p, ""
}

// checkEntry runs entry, which leaves its findings in globalThis.result.
func checkEntry(t *testing.T, tree files, entry, want string) {
	t.Helper()
	p, thrown := runEntry(t, tree, entry)
	if thrown != "" {
		t.Fatalf("%s threw: %s", entry, thrown)
	}
	got, errs := p.RunCode("globalThis.result", driver.RunOptions{Script: true})
	if len(errs) > 0 {
		t.Fatal(errs[0])
	}
	if got.ToString() != want {
		t.Errorf("%s: got  %s\nwant %s", entry, got.ToString(), want)
	}
}

// A module is identified by its URL: the query and hash count, the way the
// path was written does not.
func TestESMCacheIdentity(t *testing.T) {
	checkEntry(t, files{
		"sub/counter.mjs": `globalThis.runs = (globalThis.runs ?? 0) + 1; export const run = globalThis.runs; export const url = import.meta.url;`,
		"sub/c.cjs":       `globalThis.cjsRuns = (globalThis.cjsRuns ?? 0) + 1; module.exports = { run: globalThis.cjsRuns };`,
		"main.mjs": `
			import { createRequire } from "node:module";
			import * as plain from "./sub/counter.mjs";
			import * as dotted from "./sub/../sub/./counter.mjs";
			import * as query from "./sub/counter.mjs?a=1";
			import * as sameQuery from "./sub/counter.mjs?a=1";
			import * as hash from "./sub/counter.mjs#a";
			const absolute = await import(new URL("./sub/counter.mjs", import.meta.url).href);
			const encoded = await import("./sub/%63ounter.mjs");
			const require = createRequire(import.meta.url);
			const cjs = require("./sub/c.cjs"), imported = await import("./sub/c.cjs");
			globalThis.result = JSON.stringify([
				plain === dotted, plain === absolute, plain === query, query === sameQuery, query === hash,
				encoded.run, query.url.endsWith("counter.mjs?a=1"), hash.url.endsWith("counter.mjs#a"),
				imported.default === cjs, globalThis.cjsRuns,
			]);`,
	}, "main.mjs", `[true,true,false,true,false,1,true,true,true,1]`)
}

// Nothing runs when a static import, however deep, cannot be resolved.
func TestMissingStaticImportStopsEntry(t *testing.T) {
	p, thrown := runEntry(t, files{
		"a.mjs":    `globalThis.ran = true;`,
		"b.mjs":    `import "./missing.mjs";`,
		"main.mjs": `import "./a.mjs"; import "./b.mjs";`,
	}, "main.mjs")
	if !strings.Contains(thrown, "Cannot find module") || !strings.Contains(thrown, "missing.mjs") {
		t.Errorf("threw %q", thrown)
	}
	if ran, _ := p.RunCode("globalThis.ran", driver.RunOptions{Script: true}); !ran.IsUndefined() {
		t.Error("a.mjs ran")
	}
	checkEntry(t, files{
		"types.mjs": `import "./missing.mjs";`,
		"main.mjs": `/** @import {X} from "no-such-types" */
			/** @import {Y} from "./types.mjs" */
			globalThis.result = "ran";`,
	}, "main.mjs", "ran")
}

func TestESMDataURLs(t *testing.T) {
	checkEntry(t, files{"main.mjs": `
		const a = await import("data:text/javascript,export default 1; export const url = import.meta.url");
		const b = await import("data:text/javascript;base64," + btoa("export default 2"));
		const c = await import("data:text/javascript,import fs from 'fs'; export default typeof fs.readFileSync");
		const d = await import("data:text/javascript,import './x.mjs'").catch((e) => e);
		globalThis.result = JSON.stringify([a.default, a.url.startsWith("data:text/javascript,"), b.default, c.default, typeof d]);`,
	}, "main.mjs", `[1,true,2,"function","object"]`)
}

// Each entry is an import from the package's sibling and what it yields: the
// default export, or the error's code.
func TestESMPackageResolution(t *testing.T) {
	checkEntry(t, files{
		"node_modules/p/package.json": `{"name":"p","exports":{
			".":{"import":"./esm.mjs","require":"./cjs.cjs"},
			"./star/*":"./lib/*.mjs", "./star/private/*":null, "./star/a*":"./lib/special.mjs",
			"./list":[{"browser":"./no.mjs"},"./lib/x.mjs"],
			"./outside":"../q.mjs", "./gone":"./gone.mjs", "./none":{"browser":"./x.mjs"}}}`,
		"node_modules/p/esm.mjs":                 `import self from "p/list"; export default "esm+" + self;`,
		"node_modules/p/cjs.cjs":                 `module.exports = "cjs";`,
		"node_modules/p/lib/x.mjs":               `export default "x";`,
		"node_modules/p/lib/special.mjs":         `export default "special";`,
		"node_modules/p/lib/private/x.mjs":       `export default "private";`,
		"node_modules/main/package.json":         `{"main":"lib"}`,
		"node_modules/main/lib/index.js":         `module.exports = "main-index";`,
		"node_modules/main/sub.js":               `module.exports = "sub";`,
		"node_modules/broken/package.json":       `{"name":`,
		"node_modules/broken/index.js":           ``,
		"package.json":                           `{"name":"app","type":"module","imports":{"#x":"p","#lib/*":"./lib/*","#up":"../x.js"}}`,
		"lib/in.js":                              `export default "in";`,
		"dir/index.js":                           ``,
		"node_modules/legacy/package.json":       `{"type":"module"}`,
		"node_modules/legacy/index.js":           `export default "legacy";`,
		"node_modules/@scope/pkg/package.json":   `{"exports":"./a.mjs"}`,
		"node_modules/@scope/pkg/a.mjs":          `export default "scoped";`,
		"node_modules/@scope/pkg/deep/other.mjs": `export default "deep";`,
		"main.js": `
			import { createRequire } from "node:module";
			const out = [createRequire(import.meta.url)("p")];
			for (const s of ["p", "p/star/x", "p/star/abc", "p/star/private/x", "p/list", "p/outside", "p/gone", "p/none",
				"p/lib/x.mjs", "main", "main/sub.js", "main/sub", "broken", "#x", "#lib/in.js", "#nope", "#up", "#", "legacy",
				"@scope/pkg", "@scope/pkg/deep/other.mjs", "@scope", "./dir", "./lib/in", "./lib%2fin.js", "nope", "node:nope"]) {
				out.push(await import(s).then((ns) => ns.default, (e) => e.code));
			}
			globalThis.result = out.join("\n");`,
	}, "main.js", strings.Join([]string{
		"cjs", "esm+x", "x", "special", "ERR_PACKAGE_PATH_NOT_EXPORTED", "x", "ERR_INVALID_PACKAGE_TARGET",
		"ERR_MODULE_NOT_FOUND", "ERR_PACKAGE_PATH_NOT_EXPORTED",
		"ERR_PACKAGE_PATH_NOT_EXPORTED", "main-index", "sub", "ERR_MODULE_NOT_FOUND", "ERR_INVALID_PACKAGE_CONFIG",
		"esm+x", "in", "ERR_PACKAGE_IMPORT_NOT_DEFINED", "ERR_INVALID_PACKAGE_TARGET", "ERR_INVALID_MODULE_SPECIFIER", "legacy",
		"scoped", "ERR_PACKAGE_PATH_NOT_EXPORTED", "ERR_INVALID_MODULE_SPECIFIER",
		"ERR_UNSUPPORTED_DIR_IMPORT", "ERR_MODULE_NOT_FOUND", "ERR_INVALID_MODULE_SPECIFIER",
		"ERR_MODULE_NOT_FOUND", "ERR_UNKNOWN_BUILTIN_MODULE",
	}, "\n"))
}

func TestESMFormats(t *testing.T) {
	checkEntry(t, files{
		"esm/package.json": `{"type":"module"}`,
		"esm/a.js":         `export default typeof require;`,
		"esm/a.cjs":        `module.exports = typeof require;`,
		"cjs/package.json": `{"type":"commonjs"}`,
		"cjs/a.js":         `module.exports = "cjs";`,
		"plain.js":         `export default "detected";`,
		"file.txt":         ``,
		"main.mjs": `
			const out = [];
			for (const s of ["./esm/a.js", "./esm/a.cjs", "./cjs/a.js", "./plain.js", "./file.txt"]) {
				out.push(await import(s).then((ns) => ns.default, (e) => e.code));
			}
			globalThis.result = out.join();`,
	}, "main.mjs", "undefined,function,cjs,detected,ERR_UNKNOWN_FILE_EXTENSION")
}

func TestScanCJSExports(t *testing.T) {
	cases := []struct {
		source    string
		names     string
		reexports string
	}{
		{`exports.a = 1; module.exports.b = 2; exports["c d"] = 3;`, "a,b,c d", ""},
		{`module.exports = { a, b: c, "c": d, d }`, "a,b,c,d", ""},
		{`module.exports = { a, b: 1, c }`, "a", ""}, // stops at what is not a name
		{`Object.defineProperty(exports, "a", { enumerable: true, get: function () { return q.a; } });`, "a", ""},
		{`Object.defineProperty(exports, "a", { value: 1 });`, "a", ""},
		{`Object.defineProperty(exports, "a", { get() { return compute(); } });`, "", ""},
		{`module.exports = require("./x");`, "", "./x"},
		{`__exportStar(require("./x"), exports); __export(require("./y"));`, "", "./x,./y"},
		{`module.exports = { ...require("./x"), a }`, "a", "./x"},
		{`// exports.no = 1
		  /* exports.no = 1 */ "exports.no = 1"; ` + "`exports.no = 1`" + `; /exports.no = 1/.test(x); exports.yes = 1`, "yes", ""},
	}
	for _, c := range cases {
		got := scanCJSExports(c.source)
		if strings.Join(got.names, ",") != c.names || strings.Join(got.reexports, ",") != c.reexports {
			t.Errorf("%s\n got names %q, reexports %q; want %q, %q", c.source, got.names, got.reexports, c.names, c.reexports)
		}
	}
}

func TestESMNamedImportsFromCJS(t *testing.T) {
	tree := files{
		"b.cjs":    `exports.fromB = "b";`,
		"a.cjs":    `module.exports = require("./b.cjs"); exports.a = 1;`,
		"main.mjs": `import d, { fromB } from "./a.cjs"; import * as ns from "./a.cjs"; globalThis.result = [d === ns.default, fromB, Object.keys(ns)].join();`,
		"bad.mjs":  `import { missing as m, fromB } from "./b.cjs";`,
	}
	checkEntry(t, tree, "main.mjs", "true,b,a,default,fromB,module.exports")
	_, thrown := runEntry(t, tree, "bad.mjs")
	for _, want := range []string{"Named export 'missing' not found. The requested module './b.cjs' is a CommonJS module",
		"const { missing: m, fromB } = pkg;"} {
		if !strings.Contains(thrown, want) {
			t.Errorf("threw %q, want it to contain %q", thrown, want)
		}
	}
}

func TestRequireESMRules(t *testing.T) {
	checkEntry(t, files{
		"plain.mjs":   `export const a = 1;`,
		"default.mjs": `export default "d"; export const a = 1;`,
		"custom.mjs":  `export default 1; export { value as "module.exports" }; const value = "custom";`,
		"tla.mjs":     `await 0; export default 1;`,
		"cycle.mjs":   `import "./back.cjs"; export default 1;`,
		"back.cjs":    `try { require("./cycle.mjs"); globalThis.cycle = "no error"; } catch (e) { globalThis.cycle = e.code; }`,
		"main.cjs": `
			const plain = require("./plain.mjs"), withDefault = require("./default.mjs");
			const code = (f) => { try { f(); } catch (e) { return e.code; } };
			require("./cycle.mjs");
			globalThis.result = JSON.stringify([
				plain.a, plain === require("./plain.mjs"), "__esModule" in plain,
				withDefault.default, withDefault.__esModule, require("./custom.mjs"),
				code(() => require("./tla.mjs")), globalThis.cycle,
			]);`,
	}, "main.cjs", `[1,true,false,"d",true,"custom","ERR_REQUIRE_ASYNC_MODULE","ERR_REQUIRE_CYCLE_MODULE"]`)
}

func TestImportMeta(t *testing.T) {
	checkEntry(t, files{
		"dep.mjs": `export default import.meta.main;`,
		"main.mjs": `
			import dep from "./dep.mjs";
			const { dirname, filename, main, resolve, url } = import.meta;
			globalThis.result = JSON.stringify([
				filename === dirname + "/main.mjs", main, dep, resolve("fs"),
				resolve("./missing.mjs") === new URL("./missing.mjs", url).href,
			]);`,
	}, "main.mjs", `[true,true,false,"node:fs",true]`)
}

// ShadowRealm imports resolve against the working directory, not the calling
// module.
func TestShadowRealmImportValue(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "dep.mjs"), []byte(`export const x = "cwd";`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	checkEntry(t, files{
		"dep.mjs":  `export const x = "beside the caller";`,
		"main.mjs": `globalThis.result = await new ShadowRealm().importValue("./dep.mjs", "x");`,
	}, "main.mjs", "cwd")
}

func TestPermissionTurnsAddonsOff(t *testing.T) {
	if !parseLoaderFlags([]string{"--permission"}).noAddons {
		t.Error("--permission left addons on")
	}
	if parseLoaderFlags([]string{"--permission", "--allow-addons"}).noAddons {
		t.Error("--allow-addons was ignored")
	}
}

// registerHooks() takes part in import, last registered first.
func TestSyncHooksInImport(t *testing.T) {
	checkEntry(t, files{
		"real.mjs": `export default "real";`,
		"main.mjs": `
			import { registerHooks } from "node:module";
			const log = [];
			const first = registerHooks({
				resolve(specifier, context, next) {
					if (specifier === "virtual:x") return { url: "virtual:x", format: "module", shortCircuit: true };
					return next(specifier, context);
				},
				load(url, context, next) {
					if (url === "virtual:x") return { format: "module", source: "export default 'virtual'", shortCircuit: true };
					const loaded = next(url, context);
					log.push(loaded.format);
					return loaded;
				},
			});
			const second = registerHooks({ resolve: (s, c, next) => next(s === "alias" ? "virtual:x" : s, c) });
			const out = [(await import("alias")).default, (await import("./real.mjs")).default];
			second.deregister();
			out.push(await import("alias?").then(() => "found", (e) => e.code), ...log);
			globalThis.result = out.join();`,
	}, "main.mjs", "virtual,real,ERR_MODULE_NOT_FOUND,module")
}

// register() hooks may be asynchronous and run on a thread of their own.
func TestAsyncHooks(t *testing.T) {
	checkEntry(t, files{
		"hooks.mjs": `
			import { setTimeout as sleep } from "node:timers/promises";
			let prefix;
			export async function initialize(data) { await sleep(1); prefix = data.prefix; }
			export async function resolve(specifier, context, nextResolve) {
				if (specifier.startsWith(prefix)) {
					await sleep(1);
					return { url: specifier, shortCircuit: true, format: "commonjs" };
				}
				if (specifier === "stuck") return { url: "virtual:stuck" };
				return nextResolve(specifier);
			}
			export async function load(url, context, nextLoad) {
				if (url.startsWith(prefix)) {
					return { format: context.format, shortCircuit: true, source: Buffer.from("exports.from = __filename") };
				}
				return nextLoad(url);
			}`,
		"main.mjs": `
			import { register } from "node:module";
			register("./hooks.mjs", import.meta.url, { data: { prefix: "virtual:" } });
			const { from } = await import("virtual:x");
			const stuck = await import("stuck").catch((e) => e);
			const missing = await import("./missing.mjs").catch((e) => e);
			globalThis.result = [from, typeof initialize, stuck.code, stuck.message.includes("hooks.mjs 'resolve'"),
				missing.code, missing instanceof Error].join();`,
	}, "main.mjs", "virtual:x,undefined,ERR_LOADER_CHAIN_INCOMPLETE,true,ERR_MODULE_NOT_FOUND,true")
}

func TestPreload(t *testing.T) {
	root := t.TempDir()
	for name, content := range (files{
		"r.cjs":     `globalThis.order = ["require"];`,
		"i.mjs":     `await 0; globalThis.order.push("import");`,
		"hooks.mjs": `export const resolve = (s, c, next) => next(s === "virtual" ? c.parentURL + "i.mjs" : s, c);`,
	}) {
		writeFile(t, filepath.Join(root, name), content)
	}
	t.Chdir(root)
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	if errs := Preload(p, []string{"./r.cjs"}, []string{"./hooks.mjs"}, []string{"virtual"}); len(errs) > 0 {
		t.Fatal(errs[0])
	}
	val, errs := RunEvalSource(p, "[eval]", "order.join()", false)
	if len(errs) > 0 || val.ToString() != "require,import" {
		t.Errorf("order = %v, %v", val, errs)
	}
}

func TestSplitNodeOptions(t *testing.T) {
	got := SplitNodeOptions(`--import ./a.mjs  --require "./with space.js" --x="a\"b"`)
	want := []string{"--import", "./a.mjs", "--require", "./with space.js", `--x=a"b`}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// import() refuses a module for its attributes as an import declaration does.
func TestImportAttributes(t *testing.T) {
	checkEntry(t, files{
		"d.json":  `{"a":1}`,
		"m.mjs":   `export default 1`,
		"bad.mjs": `import d from "./d.json";`,
		"main.mjs": `
			import d from "./d.json" with { type: "json" };
			const code = (p) => p.then((m) => m.default, (e) => e.code);
			globalThis.result = JSON.stringify([
				d,
				(await import("./d.json", { with: { type: "json" } })).default === d,
				await code(import("./d.json")),
				await code(import("./d.json", { with: { type: "css" } })),
				await code(import("./m.mjs", { with: { type: "json" } })),
				await code(import("./m.mjs", { with: { other: "x" } })),
				await code(import("./m.mjs")),
				await code(import("./bad.mjs")),
			]);`,
	}, "main.mjs", `[{"a":1},true,"ERR_IMPORT_ATTRIBUTE_MISSING","ERR_IMPORT_ATTRIBUTE_UNSUPPORTED",`+
		`"ERR_IMPORT_ATTRIBUTE_TYPE_INCOMPATIBLE","ERR_IMPORT_ATTRIBUTE_UNSUPPORTED",1,"ERR_IMPORT_ATTRIBUTE_MISSING"]`)
	if _, thrown := runEntry(t, files{"d.json": `1`, "main.mjs": "\nimport \"./d.json\";"}, "main.mjs"); !strings.Contains(thrown, "ERR_IMPORT_ATTRIBUTE_MISSING") {
		t.Errorf("a static import without its attribute threw %q", thrown)
	}
}

// The engine's name for a module's variable, with a NUL byte in it, does not
// get into messages.
func TestTDZMessage(t *testing.T) {
	checkEntry(t, files{"main.mjs": `
		const early = () => x;
		try { early(); } catch (e) { globalThis.result = e.message; }
		const x = 1;`,
	}, "main.mjs", "Cannot access 'x' before initialization")
}
