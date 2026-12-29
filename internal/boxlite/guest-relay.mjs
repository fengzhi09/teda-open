import http from 'node:http';
import { createInterface } from 'node:readline';
import { gunzipSync, zstdDecompressSync } from 'node:zlib';

const maxBody = 1024 * 1024;
const maxModelStreamBytes = 4 * maxBody;
const pending = new Map();
let sequence = 0;

createInterface({ input: process.stdin }).on('line', line => {
  const { id, status, headers, body, gzip } = JSON.parse(line);
  const request = pending.get(id);
  if (!request) return;
  pending.delete(id);
  const { response, route } = request;
  try {
    let content = Buffer.from(body, 'base64');
    if (content.length > maxBody) return response.writeHead(502).end();
    if (gzip === true) {
      if (route === 'mcp' || status < 200 || status >= 300 || headers['content-type'] !== 'text/event-stream') {
        return response.writeHead(502).end();
      }
      content = gunzipSync(content, { maxOutputLength: maxModelStreamBytes });
    }
    response.writeHead(status, headers).end(content);
  } catch {
    response.destroy();
  }
}).on('close', () => process.exit(0));

const routes = new Map([
  ['/v1/responses', 'model-responses'],
  ['/v1/chat/completions', 'model-completions'],
  ['/mcp', 'mcp'],
]);
const allowed = ['accept', 'content-type', 'content-encoding', 'mcp-protocol-version', 'mcp-session-id', 'mcp-method', 'mcp-name'];

http.createServer(async (request, response) => {
  const route = routes.get(request.url);
  const validMethod = request.method === 'POST' || (route === 'mcp' && ['GET', 'DELETE'].includes(request.method));
  if (!route || !validMethod) return response.writeHead(403).end();
  if (route === 'mcp' && (request.headers.origin !== undefined || request.headers.host !== '127.0.0.1:9187')) {
    return response.writeHead(403).end();
  }
  if (pending.size >= 16) return response.writeHead(429).end();
  try {
    const chunks = [];
    let size = 0;
    for await (const chunk of request) {
      size += chunk.length;
      if (size > maxBody) return response.writeHead(413).end();
      chunks.push(chunk);
    }
    const id = ++sequence;
    const headers = Object.fromEntries(allowed.flatMap(key => typeof request.headers[key] === 'string' ? [[key, request.headers[key]]] : []));
    pending.set(id, { response, route });
    if (route === 'mcp') response.setTimeout(90_000, () => response.destroy());
    response.on('close', () => pending.delete(id));
    let body = Buffer.concat(chunks);
    if (headers['content-encoding'] === 'zstd') {
      body = zstdDecompressSync(body, { maxOutputLength: maxBody });
      delete headers['content-encoding'];
    }
    process.stdout.write(JSON.stringify({
      id, route, method: request.method, headers, body: body.toString('base64'),
    }) + '\n');
  } catch {
    response.destroy();
  }
}).listen(9187, '127.0.0.1', () => process.stdout.write('READY\n'));
