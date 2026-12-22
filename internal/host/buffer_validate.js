// noderati-internal:buffer-validate - argument checks of Node's
// lib/buffer.js (MIT, Node.js contributors) for the Go-implemented Buffer
// statics and methods; installBufferValidation (buffer_validate.go) runs
// them in front of the Go bodies. Each validator gets the call's this and
// arguments, throws Node's error, and may return replacement arguments.
import { codes } from "noderati-internal:errors";
import { validateArray, validateInteger, validateNumber } from "noderati-internal:validators";

const { ERR_INVALID_ARG_TYPE, ERR_OUT_OF_RANGE } = codes;
const kMaxLength = 2 ** 53 - 1;
const isUint8Array = (v) => v instanceof Uint8Array;
const isArrayBufferView = ArrayBuffer.isView;
// By tag, so that a buffer from another vm context counts.
const isAnyArrayBuffer = (v) => {
  const tag = Object.prototype.toString.call(v);
  return tag === "[object ArrayBuffer]" || tag === "[object SharedArrayBuffer]";
};

function validateOffset(value, name, min = 0, max = kMaxLength) {
  validateInteger(value, name, min, max);
}

function toInteger(n, defaultVal) {
  n = +n;
  if (!Number.isNaN(n) && n >= Number.MIN_SAFE_INTEGER && n <= Number.MAX_SAFE_INTEGER) {
    return ((n % 1) === 0 ? n : Math.floor(n));
  }
  return defaultVal;
}

export const statics = {
  alloc(size) {
    validateNumber(size, "size", 0, kMaxLength);
  },
  allocUnsafe(size) {
    validateNumber(size, "size", 0, kMaxLength);
  },
  allocUnsafeSlow(size) {
    validateNumber(size, "size", 0, kMaxLength);
  },
  byteLength(string) {
    if (typeof string !== "string" && !isArrayBufferView(string) && !isAnyArrayBuffer(string)) {
      throw new ERR_INVALID_ARG_TYPE("string", ["string", "Buffer", "ArrayBuffer"], string);
    }
  },
  concat(list, length) {
    validateArray(list, "list");
    if (list.length === 0) return;
    if (length !== undefined) validateOffset(length, "length");
    for (let i = 0; i < list.length; i++) {
      if (!isUint8Array(list[i])) {
        throw new ERR_INVALID_ARG_TYPE(`list[${i}]`, ["Buffer", "Uint8Array"], list[i]);
      }
    }
  },
};

export const proto = {
  copy(target, targetStart, sourceStart, sourceEnd) {
    const source = this;
    if (!isArrayBufferView(source)) throw new ERR_INVALID_ARG_TYPE("source", ["Buffer", "Uint8Array"], source);
    if (!isArrayBufferView(target)) throw new ERR_INVALID_ARG_TYPE("target", ["Buffer", "Uint8Array"], target);
    if (targetStart === undefined) {
      targetStart = 0;
    } else {
      targetStart = Number.isInteger(targetStart) ? targetStart : toInteger(targetStart, 0);
      if (targetStart < 0) throw new ERR_OUT_OF_RANGE("targetStart", ">= 0", targetStart);
    }
    if (sourceStart === undefined) {
      sourceStart = 0;
    } else {
      sourceStart = Number.isInteger(sourceStart) ? sourceStart : toInteger(sourceStart, 0);
      if (sourceStart < 0 || sourceStart > source.byteLength) {
        throw new ERR_OUT_OF_RANGE("sourceStart", `>= 0 && <= ${source.byteLength}`, sourceStart);
      }
    }
    if (sourceEnd === undefined) {
      sourceEnd = source.byteLength;
    } else {
      sourceEnd = Number.isInteger(sourceEnd) ? sourceEnd : toInteger(sourceEnd, 0);
      if (sourceEnd < 0) throw new ERR_OUT_OF_RANGE("sourceEnd", ">= 0", sourceEnd);
    }
    // The Go body takes plain integers.
    return [target, targetStart, sourceStart, sourceEnd];
  },
};

export const module = {
  isAscii(input) {
    if (!(isArrayBufferView(input) && !(input instanceof DataView)) && !isAnyArrayBuffer(input)) {
      throw new ERR_INVALID_ARG_TYPE("input", ["ArrayBuffer", "Buffer", "TypedArray"], input);
    }
  },
  isUtf8(input) {
    module.isAscii(input);
  },
};
