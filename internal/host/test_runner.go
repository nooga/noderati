package host

import _ "embed"

// test_runner.go registers node:test and node:test/reporters. The runner is
// noderati's own JavaScript:
//
//	test_runner.js    test/it, describe/suite, hooks, skip/todo/only/
//	                  expectFailure, t.test subtests, t.diagnostic/plan/
//	                  assert/mock/waitFor, timeouts, the event stream
//	test_reporters.js spec, tap, dot, junit, lcov over that event stream
//	test_mock.js      mock.fn/method/getter/setter/property/timers
//	test_run.js       run() and the `noderati --test` command line, which
//	                  run each file in a child process and merge its events
//
// Results go to the spec reporter (Node's default for every destination) on
// stdout, the summary is printed when the event loop empties, and a failure
// sets process.exitCode = 1.

//go:embed test_runner.js
var testRunnerShim string

//go:embed test_reporters.js
var testReportersShim string

//go:embed test_mock.js
var testMockShim string

//go:embed test_run.js
var testRunShim string

func declareTestRunner() {
	registerJSShim("noderati-internal:test-mock", testMockShim)
	registerJSShim("noderati-internal:test-run", testRunShim)
	registerJSShim("node:test", testRunnerShim)
	registerJSShim("node:test/reporters", testReportersShim)
	registerSchemeOnlyBuiltin("test")
	registerSchemeOnlyBuiltin("test/reporters")
}
