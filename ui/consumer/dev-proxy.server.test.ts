// @vitest-environment node
import http from 'node:http';
import type { AddressInfo } from 'node:net';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { createServer, type ViteDevServer } from 'vite';
import { credentialGuardPlugin, devServerOptions, type DevProxyEnv } from './dev-proxy';

// Boots a Vite dev server with the preview's own server options and guard
// plugin in front of a fake backend that records every request it receives,
// so "an untrusted origin never reaches a credentialed backend" is checked
// through Vite's real middleware order, not on the guard function alone. The
// federation plugin is left out, since its type worker keeps the server from
// closing under vitest; vite-config.test.ts checks that vite.config.ts wires
// in the same pieces.

const TOKEN = 'dev-token-under-test';
const TRUSTED = 'http://localhost:7779';
const EVIL = 'https://evil.example';

type Seen = { method?: string; url?: string; authorization?: string };

let backend: http.Server;
let vite: ViteDevServer;
let vitePort: number;
let seen: Seen[] = [];

function request(
  method: string,
  path: string,
  headers: Record<string, string> = {}
): Promise<{ status: number; headers: http.IncomingHttpHeaders; body: string }> {
  return new Promise((resolve, reject) => {
    const req = http.request(
      // agent: false, so no pooled keep-alive socket holds the dev server open
      // after the tests.
      { host: '127.0.0.1', port: vitePort, method, path, agent: false, headers: { host: `localhost:${vitePort}`, ...headers } },
      (res) => {
        let body = '';
        res.on('data', (c) => (body += c));
        res.on('end', () => resolve({ status: res.statusCode ?? 0, headers: res.headers, body }));
      }
    );
    req.on('error', reject);
    if (method !== 'GET' && method !== 'OPTIONS' && method !== 'DELETE') req.write('{"text":"hi"}');
    req.end();
  });
}

beforeAll(async () => {
  backend = http.createServer((req, res) => {
    seen.push({ method: req.method, url: req.url, authorization: req.headers.authorization });
    res.setHeader('Content-Type', 'application/json');
    res.end('{"kind":"ConversationList","items":[]}');
  });
  await new Promise<void>((r) => backend.listen(0, '127.0.0.1', r));
  const backendURL = `http://127.0.0.1:${(backend.address() as AddressInfo).port}`;

  const env: DevProxyEnv = {
    ASSISTANT_CHAT_URL: backendURL,
    ASSISTANT_APISERVER_URL: backendURL,
    ASSISTANT_DEV_TOKEN: TOKEN,
  };
  vite = await createServer({
    configFile: false,
    root: new URL('.', import.meta.url).pathname,
    logLevel: 'silent',
    server: { ...devServerOptions(0, env), strictPort: false, host: '127.0.0.1' },
    // Trust is computed for 7779, the real port, as vite.config.ts does.
    plugins: [credentialGuardPlugin(7779, env)],
  });
  await vite.listen();
  vitePort = (vite.httpServer!.address() as AddressInfo).port;
}, 60_000);

afterAll(async () => {
  await vite?.close();
  // The proxy keeps connections to the backend alive; close them so the
  // server can stop.
  backend?.closeAllConnections();
  await new Promise((r) => backend?.close(r));
});

beforeEach(() => {
  seen = [];
});

const SEND = '/api/assistant-chat/conversations/c-1/sendmessage?projectId=demo-project';
const LIST = '/apis/assistant.miloapis.com/v1alpha1/namespaces/demo-project/conversations';

describe('untrusted browser requests never reach a credentialed backend', () => {
  const untrusted: Array<[string, string, string, Record<string, string>]> = [
    ['cross-origin send', 'POST', SEND, { origin: EVIL, 'content-type': 'text/plain' }],
    ['cross-origin list', 'GET', LIST, { origin: EVIL }],
    ['cross-origin archive', 'PATCH', `${LIST}/c-1`, { origin: EVIL }],
    ['cross-origin delete', 'DELETE', `${LIST}/c-1`, { origin: EVIL }],
    ['preflight', 'OPTIONS', SEND, { origin: EVIL, 'access-control-request-method': 'POST' }],
    ['opaque origin', 'POST', SEND, { origin: 'null' }],
    ['another localhost port', 'POST', SEND, { origin: 'http://localhost:3000' }],
    ['cross-site GET with no origin', 'GET', LIST, { 'sec-fetch-site': 'cross-site' }],
    ['same-site GET with no origin', 'GET', LIST, { 'sec-fetch-site': 'same-site' }],
  ];

  it.each(untrusted)('%s is refused', async (_name, method, path, headers) => {
    const res = await request(method, path, headers);
    expect(res.status).toBe(403);
    expect(res.headers['access-control-allow-origin']).toBeUndefined();
    expect(seen).toEqual([]);
  });
});

describe('the preview itself still works', () => {
  it('forwards a send from the trusted origin with the token', async () => {
    const res = await request('POST', SEND, { origin: TRUSTED, 'content-type': 'application/json' });
    expect(res.status).toBe(200);
    expect(seen).toEqual([
      {
        method: 'POST',
        url: '/chat/conversations/c-1/sendmessage?projectId=demo-project',
        authorization: `Bearer ${TOKEN}`,
      },
    ]);
  });

  it('forwards a same-origin read with no origin header', async () => {
    const res = await request('GET', LIST, { 'sec-fetch-site': 'same-origin' });
    expect(res.status).toBe(200);
    expect(seen).toHaveLength(1);
  });

  it('keeps cross-origin CORS on the federation assets', async () => {
    const res = await request('GET', '/index.html', { origin: EVIL });
    expect(res.status).toBe(200);
    expect(res.headers['access-control-allow-origin']).toBe('*');
    const preflight = await request('OPTIONS', '/remoteEntry.js', {
      origin: EVIL,
      'access-control-request-method': 'GET',
      'access-control-request-headers': 'x-custom',
    });
    expect(preflight.status).toBe(204);
    expect(preflight.headers['access-control-allow-origin']).toBe('*');
    expect(preflight.headers['access-control-allow-headers']).toBe('x-custom');
    expect(seen).toEqual([]);
  });
});
