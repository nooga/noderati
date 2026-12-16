// Argument validation of buffer, events, timers, process, util, v8, os,
// dgram and diagnostics_channel; want.txt is this script's output under
// real Node (v26.3.0).
import { Buffer, isAscii, isUtf8 } from "node:buffer";
import EventEmitter from "node:events";
import util from "node:util";
import v8 from "node:v8";
import os from "node:os";
import dgram from "node:dgram";
import dc from "node:diagnostics_channel";

const out = [];
const t = (label, f) => {
  try { f(); out.push(label + " ok"); } catch (e) { out.push(label + " " + [e.name, e.code, e.message].join("|")); }
};
const buf = Buffer.from("abcd");
t("alloc str", () => Buffer.alloc("x"));
t("alloc neg", () => Buffer.alloc(-1));
t("alloc NaN", () => Buffer.alloc(NaN));
t("allocUnsafe big", () => Buffer.allocUnsafe(2 ** 53));
t("allocUnsafeSlow obj", () => Buffer.allocUnsafeSlow({}));
t("byteLength num", () => Buffer.byteLength(1));
t("concat str", () => Buffer.concat("x"));
t("concat item", () => Buffer.concat([buf, 1]));
t("concat len", () => Buffer.concat([buf], -1));
t("copy target", () => buf.copy("x"));
t("copy targetStart", () => buf.copy(Buffer.alloc(4), -1));
t("copy sourceStart", () => buf.copy(Buffer.alloc(4), 0, 10));
t("copy sourceEnd", () => buf.copy(Buffer.alloc(4), 0, 0, -1));
t("copy ok", () => buf.copy(Buffer.alloc(4), 0, 1, 3));
t("isAscii num", () => isAscii(1));
t("isUtf8 str", () => isUtf8("x"));
const ee = new EventEmitter();
t("on", () => ee.on("x", 1));
t("once", () => ee.once("x", null));
t("prependOnceListener", () => ee.prependOnceListener("x", {}));
t("removeListener", () => ee.removeListener("x", "f"));
t("setMaxListeners", () => ee.setMaxListeners(-1));
t("setMaxListeners str", () => ee.setMaxListeners("1"));
t("static setMaxListeners", () => EventEmitter.setMaxListeners(1, {}));
t("static setMaxListeners neg", () => EventEmitter.setMaxListeners(-2));
t("static setMaxListeners signal", () => EventEmitter.setMaxListeners(5, new AbortController().signal));
t("setImmediate", () => setImmediate(1));
t("nextTick", () => process.nextTick("x"));
t("deprecate code", () => util.deprecate(() => {}, "m", 1));
t("deprecate ok", () => util.deprecate(() => {}, "m"));
t("setFlagsFromString", () => v8.setFlagsFromString(1));
t("getPriority str", () => os.getPriority("x"));
t("getPriority big", () => os.getPriority(2 ** 40));
t("getPriority null", () => os.getPriority(null));
t("setPriority prio str", () => os.setPriority(0, "x"));
t("setPriority range", () => os.setPriority(0, 99));
t("setPriority frac", () => os.setPriority(-20.5));
t("createSocket type", () => dgram.createSocket("x"));
t("createSocket none", () => dgram.createSocket());
t("createSocket recvBufferSize", () => dgram.createSocket({ type: "udp4", recvBufferSize: "x" }));
t("createSocket sendBufferSize", () => dgram.createSocket({ type: "udp4", sendBufferSize: -1 }));
t("channel num", () => dc.channel(1));
t("channel null", () => dc.channel(null));
t("channel subscribe", () => dc.channel("modvalidate").subscribe(1));
t("dc subscribe", () => dc.subscribe("modvalidate", null));
t("tracingChannel num", () => dc.tracingChannel(1));
t("tracingChannel undefined", () => dc.tracingChannel(undefined));
t("tracingChannel empty", () => dc.tracingChannel({}));
t("tracingChannel start", () => dc.tracingChannel({ start: "" }));
t("tracingChannel name", () => { if (dc.tracingChannel("q").asyncEnd.name !== "tracing:q:asyncEnd") throw new Error("name"); });
t("traceCallback no subscribers", () => dc.tracingChannel("q").traceCallback(() => {}, 0, {}, null, 1));
t("onInit", () => v8.promiseHooks.onInit(1));
t("onSettled", () => v8.promiseHooks.onSettled("x"));
t("createHook before", () => v8.promiseHooks.createHook({ before: 1 }));
t("createHook after", () => v8.promiseHooks.createHook({ after: {} }));
// Printed for node; the Go test takes the completion value.
const result = out.join("\n");
console.log(result);
result;
