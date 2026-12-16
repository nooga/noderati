// http client and server-response argument validation; want.txt is this
// script's output under real Node (v26.3.0).
import http from 'node:http';
const out = [];
const t = (label, f) => { try { const r = f(); if (r instanceof http.ClientRequest) { r.on('error', () => {}); r.destroy(); } out.push(label + ' ok'); } catch (e) { out.push(label + ' ' + [e.name, e.code, e.message].join('|')); } };
const o = (x) => ({ host: '127.0.0.1', port: 1, createConnection: () => {}, ...x });
t('agent maxTotalSockets str', () => new http.Agent({ maxTotalSockets: 'test' }));
t('agent maxTotalSockets 0', () => new http.Agent({ maxTotalSockets: 0 }));
t('agent scheduling', () => new http.Agent({ scheduling: 'x' }));
t('insecureHTTPParser', () => http.request(o({ insecureHTTPParser: 'x' })));
t('httpValidation', () => http.request(o({ httpValidation: 'x' })));
t('httpValidation+insecure', () => http.request(o({ httpValidation: 'strict', insecureHTTPParser: true })));
t('joinDuplicateHeaders', () => http.request(o({ joinDuplicateHeaders: 1 })));
t('maxHeaderSize', () => http.request(o({ maxHeaderSize: -1 })));
t('timeout str', () => http.request(o({ timeout: '1' })));
t('timeout neg', () => http.request(o({ timeout: -1 })));
t('hostname obj', () => http.request({ hostname: {} }));
t('host arr', () => http.request({ host: [] }));
t('method num', () => http.request(o({ method: 1 })));
t('method token', () => http.request(o({ method: 'G T' })));
t('path bad', () => http.request(o({ path: '/a b' })));
t('path set', () => { const r = http.request(o({ path: '/ok' })); r.on('error', () => {}); try { r.path = '/x\r\ny'; } finally { out.push('path now ' + r.path); r.destroy(); } });
t('setTimeout str', () => { const r = http.request(o({})); r.on('error', () => {}); try { r.setTimeout('x'); } finally { r.destroy(); } });
let n = 0;
const srv = http.createServer((req, res) => {
  const i = n++;
  if (i === 0) {
    t('write array', () => res.write(['x']));
    t('write null', () => res.write(null));
    t('write num', () => res.write(1));
    t('setHeader bad name', () => res.setHeader('a b', 'x'));
    t('setHeader undefined', () => res.setHeader('foo', undefined));
    t('setHeader crlf', () => res.setHeader('Location', '/a\r\nSet-Cookie: x'));
    t('appendHeader crlf', () => res.appendHeader('foo', 'a\nb'));
    t('removeHeader num', () => res.removeHeader(1));
    t('writeHead code', () => res.writeHead(99));
    t('writeHead code big', () => res.writeHead(1000));
    t('writeHead name', () => res.writeHead(200, { 3840: 'x', 'a b': 1 }));
    t('writeHead undefined', () => res.writeHead(200, { foo: undefined }));
    t('writeHead odd array', () => res.writeHead(200, ['a']));
    t('writeHead reason', () => res.writeHead(200, 'O\nK'));
    t('writeHead ok', () => res.writeHead(201, 'Made', ['x-a', '1', 'x-a', '2', 'x-b', '3']));
    t('writeHead again', () => res.writeHead(200));
    t('setHeader sent', () => res.setHeader('a', 'b'));
    t('removeHeader sent', () => res.removeHeader('a'));
    t('appendHeader sent', () => res.appendHeader('a', 'b'));
    res.end('done');
  } else {
    res.end();
  }
});
await new Promise((resolve) => srv.listen(0, () => {
  http.get({ port: srv.address().port }, (r) => {
    out.push('status ' + r.statusCode + ' ' + JSON.stringify(r.headers['x-a']) + ' ' + r.headers['x-b']);
    let d = ''; r.on('data', (c) => d += c); r.on('end', () => { out.push('body ' + d); srv.close(resolve); });
  });
}));
const result = out.join('\n');
console.log(result);
result;
