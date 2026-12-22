// A context's code uses the program's console, before anything else has.
const vm = require("vm");
const context = vm.createContext({ console, require });
vm.runInContext('console.log("text"); console.log("two", "strings")', context);
vm.runInContext('console.log(require("path").posix.join("a", "b"))', context);
vm.runInContext('console.log(1, { a: 1 }); console.log("after")', context);
console.log("outside");
