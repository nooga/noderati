package host

import (
	"fmt"
	"os"

	"github.com/nooga/paserati/pkg/builtins"
	"github.com/nooga/paserati/pkg/driver"
)

// newSession is New for any thread.
func newSession(argv []string, options *sessionOptions) *driver.Paserati {
	inits := append([]builtins.BuiltinInitializer{asyncContextInitializer{options}}, builtins.GetStandardInitializers()...)
	inits = append(inits,
		NewProcessInitializer(argv),
		driver.NewHostTimerInitializer(),
	)
	p := driver.NewPaseratiWithInitializers(inits)
	newThreadState(p, options.worker)
	startNativeExportSweep(p)
	installModules(p)
	registerIPCDriver(p)
	if err := p.PreloadAllNativeModules(); err != nil {
		fmt.Fprintf(os.Stderr, "noderati: preload native modules: %v\n", err)
	}
	installBufferGlobal(p)
	installOSConstants(p)
	installProcessExtras(p)
	installBufferExtras(p)
	installBufferValidation(p)
	installMiscValidation(p)
	installUtilLazyExtras(p)
	installUtilNatives(p)
	installUtilInspect(p)
	installGlobalConsole(p)
	installTextEncoderEncodeInto(p)
	installFSPromisesAlias(p)
	installFSRealpathNative(p)
	installFSLazyExtras(p)
	installFSValidation(p)
	installFileGlobal(p)
	installEscapeGlobals(p)
	installStreamWebGlobals(p)
	installMessagingGlobals(p)
	installEventGlobals(p)
	installAbortGlobals(p)
	installWebAssemblyGlobal(p)
	installDOMExceptionGlobal(p)
	installWebGlobals(p)
	installPromiseWithResolvers(p)
	installQueueMicrotask(p)
	installSetImmediate(p)
	installTimeoutObjects(p)
	installWorkerThreadsExports(p)
	installPerfHooksGlobals(p)
	installAsyncContextAPI(p)
	p.AddResolver(NewJSShimResolver())
	p.AddResolver(NewESMResolver(p))
	p.AddResolver(NewHookResolver(p))
	installWHATWGURL(p)
	installUnhandledRejections(p)
	installNativeExportSweep(p)
	installImportMeta(p)
	installShadowRealmImport(p)
	hideHostGlobals(p.GetVM())
	// import() only runs a module once the code around it is done. Where the
	// host needs a module at once it uses ImportNow.
	p.GetVM().EvaluateImportsInJobs(true)
	return p
}

func installModules(p *driver.Paserati) {
	declarePath(p)
	declareConstants(p)
	declareOS(p)
	declareUtil(p)
	declareInspect(p)
	declareUtilTypes()
	declareFS(p)
	declareFSShims()
	declareFSWatch(p)
	declareURL(p)
	declareQuerystring(p)
	declareAssert()
	declareComparisons()
	declareUtilExtra()
	declareChildProcess()
	installChildProcessNatives(p)
	declareReadline()
	declareTTY(p)
	declareEvents()
	declareStream()
	declareBuffer(p)
	declareCrypto(p)
	declareFSPromises(p)
	declareModule()
	declareWorkerThreads(p)
	declareDiagnosticsChannel()
	declareV8(p)
	declareVM(p)
	declareHTTP()
	installHTTP1Natives(p)
	declareHTTP2()
	installHTTP2Natives(p)
	installExposeGC(p)
	installProcessEnv(p)
	declareNet()
	installNetNatives(p)
	declareTLS()
	installTLSNatives(p)
	declareAsyncHooks()
	declareConsole()
	declareTimers()
	declareDNS()
	declareDgram()
	installDNSNatives(p)
	declareZlib()
	installZlibNatives(p)

	// Ledger group B (docs/real-node-plan.md): third-party npm package
	// fakes, individually toggleable for the Phase 2 scoreboard. jiti/
	// static was the last one standing (see the note further down where
	// it used to live) - deleted 2026-09-06, leaving no fake left to
	// disable at that point. disabledSet/isDisabled (scoreboard_config.go)
	// are dead code as of that round, kept rather than deleted in case a
	// future package quirk needs the toggle mechanism back - the same
	// call this ledger already made for NODERATI_DISABLE_PATCHES in
	// cmd/scoreboard. undici's own fake (added later, during the
	// real-undici fetch() E2E investigation that starts around Round 69
	// of docs/real-node-plan.md) was deleted 2026-09-10 (Round 85) -
	// paserati#383/#385/#388/#391/#392/#394 fixed the real engine bugs
	// this investigation found blocking it, and a real, unmodified
	// undici@7.11.0 was verified working end-to-end (GET and POST, real
	// response content, a request body round-tripping through a real Go
	// HTTP server) before this deletion - see Round 84's own entry for
	// that verification and Round 85's for the deletion itself. Not
	// wired into the old isDisabled toggle mechanism above (it predates
	// the toggle being marked dead code, so it never used it) - this was
	// a plain unconditional `declareUndici()` call.
	// pi-tui's fake was deleted 2026-09-03 — paserati#195/#196 (v flag and
	// \p{Default_Ignorable_Code_Point}), #218 (new RegExp() backreference
	// fallback), and #222–#225 (arrow function `this` lost as an
	// object-literal property value; a getter on a Function-typed
	// prototype not found via inheritance — chalk's own real root cause
	// for always emitting color; \p{RGI_Emoji} and \p{Script=Value}/
	// \p{Script_Extensions=Value} regex property-escape gaps) all merged
	// upstream. Deletion required both: the CLI-invocation scoreboard
	// matching baseline (necessary but not sufficient, per the
	// twenty-third round's own note that those three invocations only
	// exercise pi-tui's import) AND a real functional exercise of the
	// actual component surface (utils.js/fuzzy.js/keys.js/keybindings.js/
	// terminal-colors.js, and the Box/Text/TruncatedText/Markdown/
	// SelectList/SettingsList/Container components' render() methods,
	// exercised via real call patterns and theme shapes copied from
	// pi-coding-agent's own real theme.js) diffed byte-for-byte against
	// real Node — see docs/real-node-plan.md's Phase 3 section. Not
	// exercised (deliberately, not by oversight): TUI's live
	// differential-render loop and raw-stdin listening, which need an
	// actual attached terminal/pty to test meaningfully on any engine —
	// that surface stays unverified by this deletion. node_modules
	// resolution now always loads the real pi-tui package.
	// @earendil-works/pi-ai and @earendil-works/pi-agent-core's fakes were
	// deleted 2026-09-05 (round 47/48): a real Fireworks end-to-end test
	// via `--provider fireworks -p "..."` with both fakes off returned
	// correct completions 3/3 runs, across both a single-word and a
	// multi-line reply — the first time this pair worked against a live
	// backend. Not verified by that deletion: the Bedrock provider path
	// specifically, which pulls in http-proxy-agent/https-proxy-agent
	// (and through them `debug`) — blocked on noderati having no `net`
	// module at all (Phase 5) and, once `net` exists, on paserati#252 (a
	// native-module reflection bug unrelated to this fake). Every other
	// provider path (openai-completions, anthropic-messages,
	// google-generative-ai, azure, mistral, openrouter, cloudflare)
	// doesn't touch either dependency. node_modules resolution now always
	// loads both real packages; the resolver helper that used to live in
	// piai.go (findPiCodingAgentNodeModulesRoots, hardcoded homebrew
	// global-install paths) was deleted 2026-09-06 (round 64, Phase 4) —
	// findPackageDir's own real-Node-style walk-up already reaches these
	// packages from wherever the importing file actually lives.
	declarePerfHooks()
	declareStringDecoder(p)
	// typebox's own top-level entry (Type.Object etc.) was deleted
	// 2026-09-02 (paserati#183 fixed, real package verified working via
	// actual functional exercise — see docs/real-node-plan.md's Phase 3
	// section) — node_modules resolution now always loads the real
	// typebox package for the bare "typebox" specifier. typebox/value's
	// fake was deleted 2026-09-02 (paserati#188 fixed, real Check/Errors
	// verified working via actual functional exercise — see
	// docs/real-node-plan.md's Phase 3 section). typebox/compile's fake
	// was deleted 2026-09-02 too, once its own two-layer block cleared:
	// paserati#190 (Unicode ID_Start/ID_Continue property escapes,
	// needed by Type.Record's key-pattern codegen) then paserati#192 (a
	// hoisted-function-reference heap-slot bug it uncovered next, hit
	// via typebox + typebox/compile both reached through dynamic
	// import() in pi-coding-agent's real startup path) — both merged
	// upstream; real Compile(...).Check/.Errors verified against the
	// actual ModelsConfigSchema shape (nested Type.Record/Type.Object/
	// Type.Optional) matching real Node exactly — see
	// docs/real-node-plan.md's Phase 3 section. node_modules resolution
	// now always loads the real typebox/compile entry point.
	// diff's fake was deleted 2026-09-02 — paserati#182 (spread of
	// arguments) and paserati#185 (String.split capture groups) both
	// merged upstream; real package verified via its exact real call
	// sites (Diff.diffLines, Diff.createTwoFilesPatch, Diff.diffWords —
	// edit-diff.js and the interactive diff.js) matching real Node's
	// output exactly — see docs/real-node-plan.md's Phase 3 section.
	// node_modules resolution now always loads the real diff package.
	// jiti/static's fake was deleted 2026-09-06 (round 63), the last
	// link in the #274->#276->#278->#283->#285 chain of engine bugs
	// this jiti pipeline investigation surfaced - real package
	// verified via the exact real call pattern lifted from
	// pi-coding-agent's own dist/core/extensions/loader.js
	// (createJiti(import.meta.url, {moduleCache:false, alias}) then
	// jiti.import(path,{default:true}) on an actual TypeScript
	// extension module), matching real Node exactly - see
	// docs/real-node-plan.md's Phase 3 section. The CLI-invocation
	// scoreboard alone couldn't tell the fake and the real package
	// apart here (none of --version/--help/-p exercise the extension
	// loader without a configured extension), the same "match is
	// necessary but not sufficient" caveat this ledger has hit before.
	// node_modules resolution now always loads the real jiti package
	// for both "jiti" and "jiti/static".
	// minimatch's fake was deleted 2026-08-31 (paserati#144 fixed, real
	// package verified working via actual functional exercise — see
	// docs/real-node-plan.md's Phase 3 section) — node_modules resolution
	// now always loads the real minimatch package.
	// glob's fake was deleted 2026-09-02 — paserati#180 (the "must call
	// super constructor" bug on glob's real minified ESM bundle) merged
	// upstream; real package verified via its exact real call pattern
	// (bare `import { globSync } from "glob"`, pi-coding-agent's own
	// options shape) — see docs/real-node-plan.md's Phase 3 section.
	// node_modules resolution now always loads the real glob package.
	// proper-lockfile's fake was deleted 2026-09-02 — real package's
	// full async (lock/unlock/check) and sync (lockSync/checkSync/
	// unlockSync) APIs both verified directly against pi-coding-agent's
	// exact real call patterns from all three real call sites
	// (auth-storage.js, settings-manager.js, trust-manager.js) — see
	// docs/real-node-plan.md's Phase 3 section. node_modules resolution
	// now always loads the real proper-lockfile package.
	declareMiscModules()
	declareTestRunner()
	declareWASI()
	declareREPL()
	declareURLPattern()
	declareWebGlobals()
	declareCJSInterop(p)
}
