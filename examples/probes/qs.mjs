// Real qs@6 (express's query parser): nested objects and arrays, depth and
// parameter limits, custom delimiters, array formats, encoders and
// prototype-pollution guards (compatboard probe).
import qs from "qs";

console.log(JSON.stringify(qs.parse("a[b][c]=1&a[b][d]=2&e[]=3&e[]=4&f[1]=x&f[0]=y&g=h&g=i")));
console.log(JSON.stringify(qs.parse("a[b][c][d][e][f][g]=1", { depth: 2 })));
console.log(JSON.stringify(qs.parse("a=1;b=2,3", { delimiter: ";", comma: true })));
console.log(JSON.stringify(qs.parse("?a=1&b", { ignoreQueryPrefix: true, strictNullHandling: true })));
console.log(JSON.stringify(qs.parse("x=%E2%82%AC&y=a+b&z[]=%5B%5D")));
console.log(JSON.stringify(qs.parse("a.b.c=1&a.b.d=2", { allowDots: true })));
console.log(JSON.stringify(qs.parse("a=1&a=2&a=3", { arrayLimit: 1 })));
console.log(JSON.stringify(qs.parse("__proto__[x]=1&constructor[prototype][y]=2&a[hasOwnProperty]=3")), {}.x, {}.y);
console.log(JSON.stringify(qs.parse("a=1&b=2&c=3", { parameterLimit: 2 })));

const obj = { a: { b: [1, 2, { c: "d e" }] }, n: null, u: undefined, t: true, s: "€&=" };
for (const arrayFormat of ["indices", "brackets", "repeat", "comma"]) {
  console.log(arrayFormat, qs.stringify({ k: [1, 2], o: { p: "q" } }, { arrayFormat, encode: false }));
}
console.log(qs.stringify(obj));
console.log(qs.stringify(obj, { encodeValuesOnly: true, skipNulls: true, addQueryPrefix: true }));
console.log(qs.stringify({ a: "b", c: ["d", "e"] }, { delimiter: ";", sort: (x, y) => y.localeCompare(x) }));
console.log(qs.stringify({ d: new Date(0), b: Buffer.from("hi") }, { serializeDate: (d) => d.getTime() + "" }));
console.log(qs.stringify({ a: { b: 1 } }, { allowDots: true, charset: "iso-8859-1" }));
