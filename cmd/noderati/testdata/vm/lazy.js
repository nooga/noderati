const vm = require('vm');
const util = require('util');
console.log(vm.runInNewContext('util.inspect({ a: [1] })', { util }));
console.log(util.inspect({ b: new Map([[1, 2]]) }));
console.log(vm.runInNewContext('new URL("http://a/b?c=1").search + new TextDecoder().decode(new TextEncoder().encode("x"))', { URL, TextDecoder, TextEncoder }));
console.log(new URL('http://a/b?c=1').searchParams.get('c'), structuredClone({ a: 1 }) instanceof Object);
