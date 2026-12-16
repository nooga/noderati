// Real lodash@4 (the CommonJS build, loaded through ESM interop): a broad
// sweep of collection, object, string, function and lang helpers with
// deterministic inputs (compatboard probe).
import _ from "lodash";

const users = [
  { user: "barney", age: 36, active: true, tags: ["a", "b"] },
  { user: "fred", age: 40, active: false, tags: ["b"] },
  { user: "pebbles", age: 1, active: true, tags: [] },
];
const out = {
  version: _.VERSION,
  sortBy: _.map(_.sortBy(users, ["age"]), "user"),
  groupBy: _.groupBy([6.1, 4.2, 6.3], Math.floor),
  partition: _.partition(users, "active").map((p) => p.map((u) => u.user)),
  chunk: _.chunk(_.range(7), 3),
  uniqBy: _.uniqBy([2.1, 1.2, 2.3], Math.floor),
  flatMapDeep: _.flatMapDeep(users, "tags"),
  merge: _.merge({ a: [{ b: 2 }, { d: 4 }] }, { a: [{ c: 3 }, { e: 5 }] }),
  get: [_.get({ a: [{ b: { c: 3 } }] }, "a[0].b.c"), _.get({}, "x.y", "dflt")],
  set: _.set({}, "a[0].b.c", 4),
  pick: _.pick({ a: 1, b: "2", c: 3 }, ["a", "c"]),
  omitBy: _.omitBy({ a: 1, b: "2", c: 3 }, _.isNumber),
  cloneDeepEq: _.isEqual(_.cloneDeep(users), users),
  strings: [_.camelCase("Foo Bar-baz"), _.kebabCase("fooBar"), _.snakeCase("Foo Bar"), _.startCase("--foo-bar--"), _.capitalize("FRED"), _.padStart("5", 3, "0"), _.truncate("hi-diddly-ho there, neighborino", { length: 24, separator: " " })],
  template: _.template("hello <%= user %>! <%- '<b>' %>")({ user: "fred" }),
  escape: _.escape("fred, barney, & <pebbles>"),
  zipObjectDeep: _.zipObjectDeep(["a.b[0].c", "a.b[1].d"], [1, 2]),
  intersectionBy: _.intersectionBy([2.1, 1.2], [2.3, 3.4], Math.floor),
  countBy: _.countBy(["one", "two", "three"], "length"),
  keyBy: _.keyBy(users, "user").fred.age,
  sumBy: _.sumBy(users, "age"),
  isTypes: [_.isPlainObject({}), _.isPlainObject(Object.create(null)), _.isArrayLike("abc"), _.isTypedArray(new Uint8Array(2)), _.isEmpty(new Map()), _.isNative(Array.prototype.push)],
};
console.log(JSON.stringify(out, null, 1));

const memo = _.memoize((n) => n * 2);
memo(2); memo(2);
console.log("memo cache size:", memo.cache.size);
const once = _.once(() => Math.random());
console.log("once stable:", once() === once());
const curried = _.curry((a, b, c) => a + b + c);
console.log("curry:", curried(1)(2)(3), curried(1, 2)(3));
let calls = 0;
const deb = _.debounce(() => calls++, 20);
deb(); deb(); deb();
await new Promise((r) => setTimeout(r, 60));
console.log("debounce calls:", calls);
console.log("chain:", _.chain(users).filter("active").map("user").join("+").value());
