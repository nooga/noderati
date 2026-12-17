// Real chai@5 (a vitest dependency): expect/assert/should assertion styles,
// deep equality, chaining, plugins and AssertionError messages with
// diffs (compatboard probe).
import { expect, assert, should, use, util, AssertionError } from "chai";

const attempt = (label, fn) => {
  try {
    fn();
    console.log(label, "ok");
  } catch (e) {
    console.log(label, e.name, JSON.stringify(e.message), e.showDiff === true ? "diff" : "", e.expected !== undefined ? JSON.stringify(e.expected) : "");
  }
};

attempt("equal", () => expect(1 + 1).to.equal(2));
attempt("not equal", () => expect("a").to.equal("b"));
attempt("deep", () => expect({ a: [1, { b: 2 }], m: new Map([[1, 2]]) }).to.deep.equal({ a: [1, { b: 2 }], m: new Map([[1, 2]]) }));
attempt("deep fail", () => expect({ a: [1, { b: 2 }] }).to.deep.equal({ a: [1, { b: 3 }] }));
attempt("include", () => expect([1, 2, 3]).to.include.members([3, 1]).and.have.lengthOf(3));
attempt("string", () => expect("hello world").to.match(/wor/).and.contain("hello").and.have.length(11));
attempt("props", () => expect({ a: 1, b: { c: 2 } }).to.have.nested.property("b.c", 2).and.have.all.keys("a", "b"));
attempt("throws", () => expect(() => { throw new TypeError("bad"); }).to.throw(TypeError, /bad/));
attempt("throws fail", () => expect(() => {}).to.throw());
attempt("types", () => expect([]).to.be.an("array").that.is.empty);
attempt("closeTo", () => expect(0.1 + 0.2).to.be.closeTo(0.3, 1e-9));
attempt("within", () => expect(5).to.be.within(1, 4));
attempt("instanceof", () => expect(new Date()).to.be.instanceOf(Date).and.not.an.instanceOf(RegExp));
attempt("satisfy", () => expect(7).to.satisfy((n) => n % 2 === 0, "even"));
attempt("assert", () => assert.deepStrictEqual === undefined && assert.sameMembers([1, 2], [2, 1]));
attempt("assert fail", () => assert.strictEqual(typeof 1, "string", "types differ"));
should();
attempt("should", () => [1, 2].should.have.lengthOf(2));
attempt("should fail", () => "x".should.be.a("number"));

use((chai, utils) => {
  chai.Assertion.addMethod("answer", function () {
    this.assert(this._obj === 42, "expected #{this} to be the answer", "expected #{this} not to be the answer");
  });
  chai.Assertion.addProperty("shouty", function () {
    utils.flag(this, "shouty", true);
  });
});
attempt("plugin", () => expect(42).to.answer());
attempt("plugin fail", () => expect(41).to.answer());
console.log(util.type({}), util.type(null), util.inspect([1, { a: "b" }]), new AssertionError("x") instanceof Error);
