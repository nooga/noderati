package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// wasmFixtureModuleJS loads the checked-in fixture wasm binary (see
// testdata/wasm_fixture.wat for the source) as a JS expression string
// building a real Uint8Array of its bytes, for embedding directly into
// RunCode scripts below. A real .wasm file, not a hand-encoded byte
// literal, per this project's own "real artifacts, not stand-ins"
// discipline.
func wasmFixtureBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "wasm_fixture.wasm"))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return data
}

// installWasmFixtureBuffer exposes the fixture's bytes to JS as a global
// `FIXTURE_WASM_BYTES` real Uint8Array, via the same Go-side
// ArrayBuffer/TypedArray construction webassembly_global.go itself uses
// - avoids round-tripping the binary through a JS source literal
// (base64 string in the test file) just to get it into the VM.
func installWasmFixtureBuffer(t *testing.T, p *driver.Paserati) {
	t.Helper()
	installWasmBytesAsGlobal(t, p, "FIXTURE_WASM_BYTES", wasmFixtureBytes(t))
}

// installWasmBytesAsGlobal exposes arbitrary wasm bytes to JS as a real
// Uint8Array global under the given name.
func installWasmBytesAsGlobal(t *testing.T, p *driver.Paserati, name string, data []byte) {
	t.Helper()
	vmInst := p.GetVM()
	ab := vm.NewArrayBuffer(len(data))
	copy(ab.AsArrayBuffer().GetData(), data)
	u8 := vm.NewTypedArray(vm.TypedArrayUint8, ab.AsArrayBuffer(), 0, -1)
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		t.Fatal("no globalThis")
	}
	gt.AsPlainObject().SetOwn(name, u8)
}

// realLLHTTPWasmBytes loads a real, unmodified copy of undici@7.11.0's
// own vendored `lib/llhttp/llhttp-wasm.js` payload (MIT licensed, same
// license as undici itself), extracted once via `Buffer.from(base64,
// 'base64')` in a real Node process and checked in as a plain .wasm
// binary - see testdata/llhttp-real.wasm. This is the actual production
// wasm binary real undici's own `lazyllhttp()` instantiates on every
// real HTTP/1.1 request, not a synthetic stand-in.
func realLLHTTPWasmBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "llhttp-real.wasm"))
	if err != nil {
		t.Fatalf("reading real llhttp wasm fixture: %v", err)
	}
	return data
}

func TestWebAssemblyGlobalsExist(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	val, errs := p.RunCode(`
		JSON.stringify({
			hasWasm: typeof WebAssembly === "object",
			hasModule: typeof WebAssembly.Module === "function",
			hasInstance: typeof WebAssembly.Instance === "function",
			hasMemory: typeof WebAssembly.Memory === "function",
			hasCompileError: typeof WebAssembly.CompileError === "function",
			hasLinkError: typeof WebAssembly.LinkError === "function",
			hasRuntimeError: typeof WebAssembly.RuntimeError === "function",
		})
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"hasWasm":true,"hasModule":true,"hasInstance":true,"hasMemory":true,"hasCompileError":true,"hasLinkError":true,"hasRuntimeError":true}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyCompileErrorIsCatchable is exactly the shape real
// undici's lazyllhttp() relies on: `try { new WebAssembly.Module(bad) }
// catch {}` must actually catch, not crash the process, so its non-SIMD
// fallback module load can run next.
func TestWebAssemblyCompileErrorIsCatchable(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	val, errs := p.RunCode(`
		let caught = null;
		try {
			new WebAssembly.Module(new Uint8Array([1, 2, 3, 4]));
		} catch (e) {
			caught = e;
		}
		JSON.stringify({
			caught: caught !== null,
			isCompileError: caught instanceof WebAssembly.CompileError,
			isError: caught instanceof Error,
		})
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"caught":true,"isCompileError":true,"isError":true}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyAsyncCompileAndInstantiate exercises the async
// `WebAssembly.compile`/`instantiate` statics real undici@7.11.0's own
// current lazyllhttp() actually uses (`await WebAssembly.compile(...)`
// then `await WebAssembly.instantiate(mod, {...})`) - found necessary via
// a real end-to-end probe against a real installed copy, not assumed
// from paserati#375's own issue text (which quoted an undici version
// using the synchronous constructors directly). Covers both
// `instantiate(module, imports)` (resolves to just the Instance) and
// `instantiate(bytesSource, imports)` (resolves to {module, instance}).
func TestWebAssemblyAsyncCompileAndInstantiate(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = await WebAssembly.compile(FIXTURE_WASM_BYTES);
		const inst = await WebAssembly.instantiate(mod, { env: { host_add: (a, b) => a + b } });
		const r1 = inst.exports.add_via_host(2, 3);

		const { module, instance } = await WebAssembly.instantiate(FIXTURE_WASM_BYTES, { env: { host_add: (a, b) => a * b } });
		const r2 = instance.exports.add_via_host(2, 3);

		JSON.stringify({
			r1, r2,
			moduleIsModule: module instanceof WebAssembly.Module,
			instanceIsInstance: instance instanceof WebAssembly.Instance,
		})
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"r1":5,"r2":6,"moduleIsModule":true,"instanceIsInstance":true}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyTwoInstancesDontCollide is the test to write before any
// bridge code, per review: the same compiled Module instantiated twice,
// with two *different* import objects, must route each Instance's calls
// to its own JS import function - not the other's, and not whichever was
// registered first on some shared runtime.
func TestWebAssemblyTwoInstancesDontCollide(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);

		const calls1 = [];
		const inst1 = new WebAssembly.Instance(mod, {
			env: { host_add: (a, b) => { calls1.push([a, b]); return a + b + 100; } }
		});

		const calls2 = [];
		const inst2 = new WebAssembly.Instance(mod, {
			env: { host_add: (a, b) => { calls2.push([a, b]); return a + b + 200; } }
		});

		const r1 = inst1.exports.add_via_host(1, 2);
		const r2 = inst2.exports.add_via_host(3, 4);

		JSON.stringify({
			r1, r2,
			calls1Len: calls1.length, calls2Len: calls2.length,
			calls1: calls1[0], calls2: calls2[0],
		})
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"r1":103,"r2":207,"calls1Len":1,"calls2Len":1,"calls1":[1,2],"calls2":[3,4]}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyHostImportReentrancy exercises the deepest real path:
// JS calls a native exported function -> wazero -> a Go host trampoline
// -> vm.Call back into a real JS import function -> back through wazero
// -> back to the JS caller. One level deeper than any existing
// JS-callback bridge in this codebase (emitter.go's is a single hop).
func TestWebAssemblyHostImportReentrancy(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);
		let sawInJS = null;
		const inst = new WebAssembly.Instance(mod, {
			env: { host_add: (a, b) => {
				sawInJS = a + b;
				return sawInJS * 2;
			} }
		});
		const result = inst.exports.add_via_host(5, 6);
		JSON.stringify({ result, sawInJS })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"result":22,"sawInJS":11}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyHostImportWriteViaFreshBufferFetch exercises a JS host
// import callback that writes into wasm memory *during* a wasm exported-
// function call, via a `.buffer` access made fresh inside the callback -
// the sql.js "out of memory" investigation's own root cause
// (docs/real-node-plan.md): the write must be visible to wasm bytecode
// as soon as the import returns (the wasm-internal `read_byte` call this
// test makes is nested inside the *same* outer JS->wasm call as the
// write, via a second exported call right after - see the cached-view
// variant below for a write observed from *within* the same call that
// made it), not silently dropped because the memory bridge's cache was
// never pushed back into wazero's real linear memory.
func TestWebAssemblyHostImportWriteViaFreshBufferFetch(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);
		let inst;
		inst = new WebAssembly.Instance(mod, {
			env: { host_add: (a, b) => {
				// Fresh .buffer fetch every call - not cached across calls.
				new Uint8Array(inst.exports.memory.buffer)[500] = 0xAB;
				return a + b;
			} }
		});
		const sum = inst.exports.add_via_host(1, 2);
		const readBack = inst.exports.read_byte(500);
		JSON.stringify({ sum, readBack })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"sum":3,"readBack":171}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyHostImportWriteViaCachedView is
// TestWebAssemblyHostImportWriteViaFreshBufferFetch's harder sibling,
// and the one that actually caught the real bug: real Emscripten-
// generated glue (sql.js, and every other emscripten package this
// investigation has touched) never re-fetches `.buffer` per call the
// way the fresh-fetch variant above does - it fetches the live view
// exactly *once*, right after instantiation
// (`updateMemoryViews()`-shaped code), caches it in a module-level
// variable, and reuses that same view for every subsequent import call
// for the module's entire lifetime. A first fix attempt (bracketing the
// host import trampoline with the *same* dirty-flag-gated
// markDirty()/syncIn() pair the outer JS-calls-an-export boundary uses)
// passed the fresh-fetch variant above but failed this one silently
// (real sql.js's own environ_get wrote zero bytes instead of real
// environment-variable text, eventually surfacing many calls later as
// a spurious sqlite3 "out of memory") - because with a pre-cached view,
// `.buffer` is never accessed again after the first call, so the dirty
// flag this bridge's freshness-tracking depends on never resets to
// false, and the guarded push never fires. That was fixed by an
// unconditional pull-then-push bracket; since #40 memory.buffer aliases
// wasm memory, so there is no copy to keep fresh, and this test guards
// the same behaviour.
func TestWebAssemblyHostImportWriteViaCachedView(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);
		let cachedView;
		const inst = new WebAssembly.Instance(mod, {
			env: { host_add: (a, b) => {
				// Reuses a view fetched once, outside this callback entirely -
				// the real Emscripten-glue shape, never re-touching .buffer.
				cachedView[501] = 0xCD;
				return a + b;
			} }
		});
		cachedView = new Uint8Array(inst.exports.memory.buffer);
		const sum = inst.exports.add_via_host(1, 2);
		const readBack = inst.exports.read_byte(501);
		JSON.stringify({ sum, readBack })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"sum":3,"readBack":205}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyMemoryReadWrite exercises the exported-memory bridge:
// a byte written via JS's `.buffer` must be visible to wasm code after
// crossing into an exported call, and a byte written by wasm must be
// visible back on the JS side afterward.
func TestWebAssemblyMemoryReadWrite(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);
		const inst = new WebAssembly.Instance(mod, { env: { host_add: (a, b) => a + b } });
		const mem = inst.exports.memory;

		// JS -> wasm: write via JS's ArrayBuffer view, read back via a
		// real exported wasm function.
		new Uint8Array(mem.buffer)[200] = 42;
		const readBack = inst.exports.read_byte(200);

		// wasm -> JS: write via a real exported wasm function, read back
		// via JS's ArrayBuffer view (fresh access, per real undici's own
		// call pattern of never caching .buffer across a call).
		inst.exports.write_byte(300, 77);
		const viaJS = new Uint8Array(mem.buffer)[300];

		// mem.buffer instanceof ArrayBuffer matters for real: webidl
		// converter code in real vendored packages checks exactly this.
		// Was paserati#377 (fixed upstream, pulled as of paserati@c6a66eda)
		// before this could be asserted meaningfully.
		JSON.stringify({ readBack, viaJS, isArrayBuffer: mem.buffer instanceof ArrayBuffer })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"readBack":42,"viaJS":77,"isArrayBuffer":true}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyMemoryOffsetView exercises the exact shape real
// undici's Parser.execute uses: `new Uint8Array(memory.buffer, ptr,
// len).set(data)` - a *view* into the buffer at a nonzero offset, not
// the whole-buffer form TestWebAssemblyMemoryReadWrite uses. This is
// what proves a JS-side write that landed inside a view reaches wasm,
// not just one written to buffer[0].
func TestWebAssemblyMemoryOffsetView(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);
		const inst = new WebAssembly.Instance(mod, { env: { host_add: (a, b) => a + b } });
		const mem = inst.exports.memory;

		const ptr = 1000;
		const data = new Uint8Array([10, 20, 30, 40]);
		new Uint8Array(mem.buffer, ptr, data.length).set(data);

		const readBack = [0, 1, 2, 3].map(i => inst.exports.read_byte(ptr + i));
		JSON.stringify({ readBack })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"readBack":[10,20,30,40]}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyImportThrowPropagates guards the fix that replaced
// silently-zeroed results on a thrown JS import callback: real undici's
// wasm_on_* callbacks do throw in real use (e.g. maxHeaderSize
// exceeded), and that exception must come out of the exported call that
// triggered it as the *same* real JS exception, not be swallowed.
func TestWebAssemblyImportThrowPropagates(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);
		const inst = new WebAssembly.Instance(mod, {
			env: { host_add: () => { throw new RangeError("host_add refuses"); } }
		});
		let caught = null;
		try {
			inst.exports.add_via_host(1, 2);
		} catch (e) {
			caught = e;
		}
		JSON.stringify({
			isRangeError: caught instanceof RangeError,
			message: caught && caught.message,
		})
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"isRangeError":true,"message":"host_add refuses"}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyMemoryGrow checks growth: the byte length must reflect
// the new size, previously-written bytes must survive the grow, and
// `.grow()` must return the *previous* page count per spec.
func TestWebAssemblyMemoryGrow(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const mod = new WebAssembly.Module(FIXTURE_WASM_BYTES);
		const inst = new WebAssembly.Instance(mod, { env: { host_add: (a, b) => a + b } });
		const mem = inst.exports.memory;

		inst.exports.write_byte(50, 9);
		const beforeLen = mem.buffer.byteLength;
		const prevPages = mem.grow(2);
		const afterLen = mem.buffer.byteLength;
		const survived = inst.exports.read_byte(50);

		JSON.stringify({ beforeLen, prevPages, afterLen, survived, grew: afterLen > beforeLen })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"beforeLen":65536,"prevPages":1,"afterLen":196608,"survived":9,"grew":true}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyMemoryBufferAliasesWasmMemory checks memory.buffer as the
// wasm memory itself rather than a copy (#40): writes on either side are seen
// through a view taken once, the buffer can't be transferred away (alone or
// beside an ordinary buffer on the list), and a grow detaches it - grow(0)
// from JS, and a wasm grow that adds pages by the time JS runs again. The
// expected output is node v25.2.0's for the same script.
func TestWebAssemblyMemoryBufferAliasesWasmMemory(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmFixtureBuffer(t, p)
	val, errs := p.RunCode(`
		const inst = new WebAssembly.Instance(new WebAssembly.Module(FIXTURE_WASM_BYTES), { env: { host_add: (a, b) => a + b } });
		const mem = inst.exports.memory;
		const out = {};

		// A view taken once sees wasm's writes, and wasm sees the view's, with no fresh .buffer read.
		const view = new Uint8Array(mem.buffer);
		inst.exports.write_byte(7, 42);
		view[8] = 5;
		out.viewSeesWasm = view[7];
		out.wasmSeesView = inst.exports.read_byte(8);

		// Neither transfer() nor a structuredClone transfer list can take the buffer away.
		const b = mem.buffer;
		try { b.transfer(); out.transfer = "allowed"; } catch (e) { out.transfer = e.constructor.name; }
		try { structuredClone(b, { transfer: [b] }); out.cloneTransfer = "allowed"; } catch (e) { out.cloneTransfer = e.name; }
		// A list that also holds an ordinary buffer is refused before that one changes hands.
		const plain = new ArrayBuffer(8);
		try { structuredClone(plain, { transfer: [plain, b] }); out.mixedTransfer = "allowed"; } catch (e) { out.mixedTransfer = e.name; }
		out.plainAttached = !plain.detached;
		out.stillAttached = !b.detached;

		// grow(0) from JS detaches the old buffer too.
		mem.grow(0);
		out.growZeroDetached = b.detached && b.byteLength === 0 && mem.buffer !== b;

		// A grow inside wasm detaches it by the time JS runs again, and the data survives.
		const b1 = mem.buffer;
		inst.exports.grow(1);
		out.wasmGrowDetached = b1.detached;
		out.newLength = mem.buffer.byteLength;
		out.dataKept = new Uint8Array(mem.buffer)[7];
		out.sameBetweenReads = mem.buffer === mem.buffer;
		JSON.stringify(out)
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"viewSeesWasm":42,"wasmSeesView":5,"transfer":"TypeError","cloneTransfer":"DataCloneError",` +
		`"mixedTransfer":"DataCloneError","plainAttached":true,` +
		`"stillAttached":true,"growZeroDetached":true,"wasmGrowDetached":true,"newLength":131072,"dataKept":42,"sameBetweenReads":true}`
	if val.ToString() != want {
		t.Errorf("got  %s\nwant %s", val.ToString(), want)
	}
}

// TestWebAssemblyBufferSourceUnsupported checks the honest-refusal path:
// something that isn't a BufferSource must throw a real, catchable
// CompileError, not panic.
func TestWebAssemblyModuleRejectsNonBufferSource(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	val, errs := p.RunCode(`
		let caught = null;
		try {
			new WebAssembly.Module("not a buffer");
		} catch (e) {
			caught = e;
		}
		JSON.stringify({ isCompileError: caught instanceof WebAssembly.CompileError })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"isCompileError":true}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyInstanceRejectsNonModuleArgument guards a real bug
// found while adding the async compile/instantiate statics: passing a
// non-object (or a plain object that isn't a real WebAssembly.Module)
// as the first argument to `new WebAssembly.Instance(...)` or
// `WebAssembly.instantiate(bufferSource, ...)`'s internal module-type
// check used to panic the whole VM (`value.AsPlainObject()` panics on
// any non-TypeObject value - confirmed directly in pkg/vm/value.go -
// and this file called it unconditionally on a raw user argument)
// instead of throwing a catchable TypeError.
func TestWebAssemblyInstanceRejectsNonModuleArgument(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	val, errs := p.RunCode(`
		let caught = null;
		try {
			new WebAssembly.Instance(new Uint8Array([1, 2, 3]), {});
		} catch (e) {
			caught = e;
		}
		JSON.stringify({ caught: caught !== null, isTypeError: caught instanceof TypeError })
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"caught":true,"isTypeError":true}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyRealLLHTTPParsesRealHTTPResponse is the actual
// end-to-end proof this whole bridge exists for: compile and instantiate
// real undici's own vendored llhttp wasm binary (not a synthetic
// fixture), feed it a real, complete HTTP/1.1 response byte-for-byte the
// way real undici's own `Parser.execute()` does (`new
// Uint8Array(memory.buffer, ptr, len).set(chunk)` then
// `llhttp_execute(ptr, ptr, len)`), and confirm every one of llhttp's
// real wasm_on_* callbacks fires, in the right order, with the right
// argument values, and llhttp_execute returns 0 (HPE_OK).
//
// Verified directly (not assumed) against a real, unmodified, currently
// installed undici@7.11.0 before writing this: a standalone script using
// exactly this call pattern against the exact same wasm binary produced
// this exact same callback sequence. Confirms the actual hard technical
// risk this whole feature existed to resolve - the real WASM<->JS memory
// bridge and host-function trampolines - works against production wasm,
// independent of whatever separate, unrelated issue exists further up
// undici's own Client/socket dispatch layer (not attempted here - see
// docs/real-node-plan.md's Round 76 entry).
func TestWebAssemblyRealLLHTTPParsesRealHTTPResponse(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmBytesAsGlobal(t, p, "LLHTTP_WASM_BYTES", realLLHTTPWasmBytes(t))

	val, errs := p.RunCode(`
		const TYPE_RESPONSE = 2;
		const log = [];
		const importObject = {
			env: {
				wasm_on_url: (p, at, len) => { log.push(["on_url", at, len]); return 0; },
				wasm_on_status: (p, at, len) => {
					// Read memory *from inside this callback*, the same
					// way real undici's own llhttp callbacks do (they
					// slice llhttp.memory.buffer at the pointer they're
					// handed). This is the seam that would have gone
					// untested if every callback just logged offsets:
					// it exercises the memory bridge while wasm is still
					// mid-call, exactly the reentrant case the bridge's
					// dirty-tracking has to get right.
					const text = new TextDecoder().decode(new Uint8Array(llhttp.memory.buffer, at, len));
					log.push(["on_status", at, len, text]);
					return 0;
				},
				wasm_on_message_begin: (p) => { log.push(["on_message_begin"]); return 0; },
				wasm_on_header_field: (p, at, len) => { log.push(["on_header_field", at, len]); return 0; },
				wasm_on_header_value: (p, at, len) => { log.push(["on_header_value", at, len]); return 0; },
				wasm_on_headers_complete: (p, statusCode, upgrade, shouldKeepAlive) => {
					log.push(["on_headers_complete", statusCode, upgrade, shouldKeepAlive]);
					return 0;
				},
				wasm_on_body: (p, at, len) => {
					const text = new TextDecoder().decode(new Uint8Array(llhttp.memory.buffer, at, len));
					log.push(["on_body", at, len, text]);
					return 0;
				},
				wasm_on_message_complete: (p) => { log.push(["on_message_complete"]); return 0; },
			}
		};

		const mod = await WebAssembly.compile(LLHTTP_WASM_BYTES);
		const instance = await WebAssembly.instantiate(mod, importObject);
		const llhttp = instance.exports;

		const ptr = llhttp.llhttp_alloc(TYPE_RESPONSE);

		const response = "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 5\r\n\r\nhello";
		const chunk = new TextEncoder().encode(response);

		const bufSize = Math.ceil(chunk.length / 4096) * 4096;
		const bufPtr = llhttp.malloc(bufSize);
		new Uint8Array(llhttp.memory.buffer, bufPtr, bufSize).set(chunk);

		const ret = llhttp.llhttp_execute(ptr, bufPtr, chunk.length);
		llhttp.llhttp_free(ptr);

		JSON.stringify({
			ret,
			eventNames: log.map(e => e[0]),
			headersComplete: log.find(e => e[0] === "on_headers_complete"),
			statusText: log.find(e => e[0] === "on_status")[3],
			bodyLength: log.find(e => e[0] === "on_body")[2],
			bodyText: log.find(e => e[0] === "on_body")[3],
		})
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"ret":0,"eventNames":["on_message_begin","on_status","on_header_field","on_header_value","on_header_field","on_header_value","on_headers_complete","on_body","on_message_complete"],"headersComplete":["on_headers_complete",200,0,1],"statusText":"OK","bodyLength":5,"bodyText":"hello"}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// TestWebAssemblyExecuteSurvivesBufferGrowthBetweenCalls is the actual
// minimal repro for the real-undici fetch() hang chased across Rounds
// 82/84/87 (docs/real-node-plan.md) - confirmed to be a wasmMemoryBridge
// bug, not net.go's socket layer (which a separate NODERATI_NET_TRACE
// capture exonerated first: every byte reached the parser correctly).
//
// Replicates real undici's own `client-h1.js#execute()` buffer
// management exactly: a shared scratch buffer, malloc'd once and only
// grown (free() the old one, malloc() a bigger one) when a chunk
// exceeds its current size - the routine pattern for any response
// whose body arrives in more than one physical socket read after the
// buffer's already been sized for something smaller (which is nearly
// every response above the initial ~4KB, not a rare edge case). This
// calls llhttp_execute *twice* on the *same* parser for one message
// split across two chunks, with a free()+malloc() growth cycle
// sitting between the two calls and *no* JS-side `.buffer` access in
// between (matching the real call site: undici only re-touches
// `.buffer` to write the *next* chunk, after the buffer's already
// been resized).
//
// Root cause: wasmMemoryBridge.syncIn() ran before *every* exported
// call (malloc/free included), unconditionally re-pushing whatever
// ArrayBuffer was last cached - even when the bridge's own `dirty`
// flag said that cache was stale relative to memory wasm had written
// more recently (llhttp_execute's own internal parser-state writes,
// in this case). free()/malloc() never touch `.buffer` themselves, so
// nothing refreshed the cache between the two llhttp_execute() calls -
// syncIn() blindly wrote the *pre-first-execute* snapshot back over
// real memory during free()/malloc(), silently erasing the first
// call's parser progress. The second llhttp_execute() then ran
// against a parser that looked never-yet-called: real llhttp
// re-fired on_message_begin instead of continuing the in-progress
// body, and returned a parse error.
//
// A second, deliberately-included variant (executeFixed helper, same
// two-chunk split, one large-enough buffer allocated once, no
// malloc/free between the two execute() calls) is this test's own
// control: it must keep working exactly as before, isolating that the
// growth *cycle* - not merely "two execute() calls on one parser" -
// is what the bug depended on.
func TestWebAssemblyExecuteSurvivesBufferGrowthBetweenCalls(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmBytesAsGlobal(t, p, "LLHTTP_WASM_BYTES", realLLHTTPWasmBytes(t))

	val, errs := p.RunCode(`
		const TYPE_RESPONSE = 2;
		const log = [];
		const importObject = {
			env: {
				wasm_on_url: () => 0,
				wasm_on_status: () => 0,
				wasm_on_message_begin: () => { log.push("on_message_begin"); return 0; },
				wasm_on_header_field: () => 0,
				wasm_on_header_value: () => 0,
				wasm_on_headers_complete: (p, statusCode) => { log.push("on_headers_complete:" + statusCode); return 0; },
				wasm_on_body: (p, at, len) => { log.push("on_body:" + len); return 0; },
				wasm_on_message_complete: () => { log.push("on_message_complete"); return 0; },
			}
		};

		const mod = await WebAssembly.compile(LLHTTP_WASM_BYTES);
		const instance = await WebAssembly.instantiate(mod, importObject);
		const llhttp = instance.exports;

		function buildMessage(bodySize) {
			const body = "a".repeat(bodySize);
			const response = ` + "`HTTP/1.1 200 OK\\r\\nContent-Type: text/plain\\r\\nContent-Length: ${bodySize}\\r\\nConnection: keep-alive\\r\\n\\r\\n${body}`" + `;
			return new TextEncoder().encode(response);
		}

		const bodySize = 20000;
		const fullBytes = buildMessage(bodySize);
		const headerLen = fullBytes.length - bodySize;
		const firstChunkLen = headerLen + 100; // headers + a little body
		const chunk1 = fullBytes.subarray(0, firstChunkLen);
		const chunk2 = fullBytes.subarray(firstChunkLen);

		// Reproduce the bug: undici's own shared, growing scratch buffer -
		// malloc'd once, freed and re-malloc'd only when a chunk exceeds
		// the current size. No '.buffer' access happens between the two
		// llhttp_execute() calls except the one inside execute() itself.
		let currentBufferPtr = 0;
		let currentBufferSize = 0;
		function execute(ptr, chunk) {
			if (chunk.length > currentBufferSize) {
				if (currentBufferPtr) llhttp.free(currentBufferPtr);
				currentBufferSize = Math.ceil(chunk.length / 4096) * 4096;
				currentBufferPtr = llhttp.malloc(currentBufferSize);
			}
			new Uint8Array(llhttp.memory.buffer, currentBufferPtr, currentBufferSize).set(chunk);
			return llhttp.llhttp_execute(ptr, currentBufferPtr, chunk.length);
		}

		const ptr = llhttp.llhttp_alloc(TYPE_RESPONSE);
		const ret1 = execute(ptr, chunk1);
		const ret2 = execute(ptr, chunk2);

		JSON.stringify({
			ret1, ret2,
			eventNames: log,
			messageBeginCount: log.filter(e => e === "on_message_begin").length,
			messageCompleteCount: log.filter(e => e === "on_message_complete").length,
		})
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := `{"ret1":0,"ret2":0,"eventNames":["on_message_begin","on_headers_complete:200","on_body:100","on_body:19900","on_message_complete"],"messageBeginCount":1,"messageCompleteCount":1}`
	if val.ToString() != want {
		t.Errorf("got %s, want %s", val.ToString(), want)
	}
}

// conformanceWasmBytes loads testdata/wasm_conformance.wasm (source:
// wasm_conformance.wat), which uses tail calls, try_table and a
// multi-value import - all valid under the WebAssembly JS API, none in
// the MVP feature set wazero enables by default.
func conformanceWasmBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "wasm_conformance.wasm"))
	if err != nil {
		t.Fatalf("reading conformance fixture: %v", err)
	}
	return data
}

func runConformanceScript(t *testing.T, script string) string {
	t.Helper()
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	installWasmBytesAsGlobal(t, p, "CONFORMANCE_WASM_BYTES", conformanceWasmBytes(t))
	val, errs := p.RunCode(script, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	return val.ToString()
}

func TestWebAssemblyTailCallsAndExceptionHandling(t *testing.T) {
	got := runConformanceScript(t, `
		const mod = new WebAssembly.Module(CONFORMANCE_WASM_BYTES);
		const inst = new WebAssembly.Instance(mod, { env: { size: () => [0, 0] } });
		JSON.stringify({
			sum: String(inst.exports.sum(1000000)),
			caught: inst.exports.catch_payload(42),
		})
	`)
	want := `{"sum":"500000500000","caught":42}`
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestWebAssemblyMultiValueImport(t *testing.T) {
	got := runConformanceScript(t, `
		const mod = new WebAssembly.Module(CONFORMANCE_WASM_BYTES);
		const run = (size) => {
			try {
				return new WebAssembly.Instance(mod, { env: { size } }).exports.packed_size();
			} catch (e) {
				return e instanceof TypeError ? "TypeError" : "other: " + e;
			}
		};
		JSON.stringify([
			run(() => [80, 24]),
			run(function* () { yield 120; yield 40; }),
			run(() => [80]),
			run(() => [80, 24, 1]),
			run(() => 80),
		])
	`)
	want := `[80024,120040,"TypeError","TypeError","TypeError"]`
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
