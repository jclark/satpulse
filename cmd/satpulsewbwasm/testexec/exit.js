// Preloaded by go_js_wasm_exec, so that a test binary never calls
// process.exit. In Node.js 24, process.exit can deadlock: it joins V8's
// background threads without disposing the isolate, and a thread parked
// waiting for the main thread to collect garbage then never wakes
// (nodejs/node#64274). Go's wasm_exec_node.js exits that way after every
// test binary, so CI hung about once in 50 runs. Instead, set the exit code
// and let Node.js exit normally, which disposes the isolate first. Go's
// pending timeouts would keep Node.js running, so cancel them. Remove this
// once the Node.js used in CI includes nodejs/node#66171.
"use strict";
const timers = new Set();
const { setTimeout: st, clearTimeout: ct } = globalThis;
globalThis.setTimeout = (f, ...a) => {
  const t = st((...b) => { timers.delete(t); f(...b); }, ...a);
  timers.add(t);
  return t;
};
globalThis.clearTimeout = (t) => { timers.delete(t); ct(t); };
process.exit = (code) => {
  process.exitCode = code;
  for (const t of timers) ct(t);
  timers.clear();
};
