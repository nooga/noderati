// noderati-internal:misc-validate - argument checks of Node's lib/util.js
// and lib/os.js (MIT, Node.js contributors) for the Go-native
// functions of those modules; installMiscValidation (misc_validate.go)
// runs them in front of the Go bodies. Each validator gets the call's
// this and arguments, throws Node's error, and may return replacement
// arguments.
import { validateInt32, validateString } from "noderati-internal:validators";

export const util = {
  deprecate(fn, msg, code) {
    if (code !== undefined) validateString(code, "code");
  },
};

export const os = {
  getPriority(pid) {
    if (pid === undefined) return [0];
    validateInt32(pid, "pid");
  },
  setPriority(pid, priority) {
    if (priority === undefined) {
      priority = pid;
      pid = 0;
    }
    validateInt32(pid, "pid");
    validateInt32(priority, "priority", -20, 19);
    return [pid, priority];
  },
};
