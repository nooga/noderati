# Regenerates internal/host/http2.js and http2_internal.js from Node's own
# lib/internal/http2/{core,compat,util}.js plus prelude.js (the internals
# they need and the internalBinding('http2') adapter over the Go engine).
#
#   python3 scripts/http2gen/build.py /path/to/node-v26.3.0
#
# Every patch to Node's source is a rep() below and fails loudly if Node's
# text moved.
import os, re, sys
here = os.path.dirname(os.path.abspath(__file__))
repo = os.path.dirname(os.path.dirname(here))
if len(sys.argv) != 2:
    sys.exit('usage: build.py <node source checkout (v26.3.0)>')
root = os.path.join(sys.argv[1], 'lib/internal/http2/')
out_path = os.path.join(repo, 'internal/host/http2.js')
internal_path = os.path.join(repo, 'internal/host/http2_internal.js')
go_shim = open(os.path.join(here, 'constants.js')).read()

def rep(src, old, new, count=1):
    n = src.count(old)
    if n != count:
        sys.exit(f'replacement matched {n} times, want {count}: {old[:80]!r}')
    return src.replace(old, new)

prelude = open(os.path.join(here, 'prelude.js')).read()
m = re.search(r'const constants = (\{.*?\});', go_shim, re.S)
prelude = rep(prelude, '__CONSTANTS_LITERAL__', m.group(1))

util = open(root + 'util.js').read()
util = rep(util, "  stream.refreshState();\n", "  __fillStreamState(stream.refreshState()); // noderati: no shared buffer\n")

compat = open(root + 'compat.js').read()

core = open(root + 'core.js').read()
core = rep(core, """    if (!socket._handle || !socket._handle.isStreamBase) {
      socket = new JSStreamSocket(socket);
    }
""", """    // noderati: no JSStreamSocket wrapping, the session reads and writes
    // any Duplex directly (see __attachSocket).
""")
core = rep(core, """    // Process data on the next tick - a remoteSettings handler may be attached.
    // https://github.com/nodejs/node/issues/35981
    process.nextTick(() => {
      // Socket already has some buffered data - emulate receiving it
      // https://github.com/nodejs/node/issues/35475
      // https://github.com/nodejs/node/issues/34532
      if (socket.readableLength) {
        let buf;
        while ((buf = socket.read()) !== null) {
          debugSession(type, `${buf.length} bytes already in buffer`);
          this[kHandle].receive(buf);
        }
      }
    });
""", """    // noderati: data already buffered on the socket reaches the session
    // through the 'data' listener __attachSocket installs.
""")
# noderati: no JSStreamSocket wrap, so a plain Duplex may lack ref/unref
core = rep(core, "      this[kSocket].ref();", "      this[kSocket].ref?.(); // noderati: a Duplex may have none")
core = rep(core, "      this[kSocket].unref();", "      this[kSocket].unref?.(); // noderati: a Duplex may have none")
core = rep(core, """  assert(socket._handle !== undefined,
         'Internal HTTP/2 Failure. The socket is not connected. Please ' +
         'report this as a bug in Node.js');
""", "")
core = rep(core, """  if (options.remoteCustomSettings) {
    remoteCustomSettingsToBuffer(options.remoteCustomSettings);
  }
  const handle = new binding.Http2Session(type);
  handle[kOwner] = this;

  handle.consume(socket._handle);
""", """  if (options.remoteCustomSettings) {
    remoteCustomSettingsToBuffer(options.remoteCustomSettings);
    __setRemoteCustomSettingIds(options.remoteCustomSettings.slice()); // noderati
  }
  // noderati: the engine takes its limits at construction.
  const __limits = {};
  if (isUint32(options.maxSessionInvalidFrames))
    __limits.maxSessionInvalidFrames = options.maxSessionInvalidFrames;
  if (isUint32(options.maxSessionRejectedStreams))
    __limits.maxSessionRejectedStreams = options.maxSessionRejectedStreams;
  __setSessionLimits(__limits);
  const handle = new binding.Http2Session(type);
  handle[kOwner] = this;

  __attachSocket(handle, socket); // noderati: was handle.consume(socket._handle)
""")
core = rep(core, """function startFilePipe(self, fd, offset, length) {
  const handle = new FileHandle(fd, offset, length);
  handle.onread = onPipedFileHandleRead;
  handle.stream = self;

  const pipe = new StreamPipe(handle, self[kHandle]);
  pipe.onunpipe = onFileUnpipe;
  pipe.start();
""", """function startFilePipe(self, fd, offset, length) {
  // noderati: read the fd in JS and feed the stream handle.
  __startFilePipe(self, fd, offset, length, (err) => {
    if (err) self.close(NGHTTP2_INTERNAL_ERROR);
    if (self.ownsFd) fs.close(fd, () => {});
  });
""")

def factory(name, body):
    body = body.replace("'use strict';\n", '', 1)
    # noderati: the factory's `module` parameter reads back as a number
    # inside core.js's large function body (engine bug), so modules return
    # their exports instead.
    body = rep(body, "\nmodule.exports = {", "\nreturn {")
    return f"__factories[{name!r}] = function () {{\n{body}\n}};\n\n"

core = core.replace("'use strict';\n", '', 1)
core = rep(core, "\nmodule.exports = {", "\nconst __core = {")
internal = prelude + '\n' + factory('internal/http2/util', util) + factory('internal/http2/compat', compat) + """
export {
  require, internalBinding, primordials, __attachSocket, __startFilePipe,
  __setSessionLimits, __setRemoteCustomSettingIds,
};
"""
open(internal_path, 'w').write(internal)
out = """// node:http2: Node.js's lib/internal/http2/core.js (v26.3.0, MIT, Node.js
// contributors) at module scope, over the internals in http2_internal.js.
// Local changes are marked "noderati:".
import {
  require, internalBinding, primordials, __attachSocket, __startFilePipe,
  __setSessionLimits, __setRemoteCustomSettingIds,
} from "noderati-internal:http2";
""" + core + '\n'
out += """export {
  connect,
  constants,
  createServer,
  createSecureServer,
  getDefaultSettings,
  getPackedSettings,
  getUnpackedSettings,
  performServerHandshake,
  kSensitiveHeaders as sensitiveHeaders,
  Http2ServerRequest,
  Http2ServerResponse,
};
export default {
  connect,
  constants,
  createServer,
  createSecureServer,
  getDefaultSettings,
  getPackedSettings,
  getUnpackedSettings,
  performServerHandshake,
  sensitiveHeaders: kSensitiveHeaders,
  Http2ServerRequest,
  Http2ServerResponse,
};
"""
open(out_path, 'w').write(out)
print('wrote', len(out), len(internal))
