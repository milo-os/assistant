import type { IncomingMessage, ServerResponse } from 'node:http';
import type { Plugin, ProxyOptions, ServerOptions } from 'vite';

// Dev-server proxy for the standalone preview (`npm run dev`, or
// `task dev:ui` from the repo root, which sets every variable below).
//
// Inside the portal the plugin talks to two backends, both same-origin:
//
//   - reads (list, transcript, archive, delete) go through the host's
//     usePluginFetch() to the aggregated apiserver, under
//     /apis/assistant.miloapis.com/...;
//   - sending a message goes through chat-kit's sendMessage(), which always
//     POSTs to the portal's own /api/assistant-chat/conversations/{id}/sendmessage
//     route. That route is a bearer-token-forwarding byte proxy onto the A2A
//     server's POST /chat/conversations/{id}/sendmessage.
//
// The preview has no portal behind it, so without this proxy every send hits
// the Vite dev server itself and fails. This proxy stands in for the portal:
// it rewrites the chat path onto the A2A server and adds the caller's bearer
// token to both backends, the way the portal adds the session's token.
//
// Environment (read by vite.config.ts from the process environment):
//
//   ASSISTANT_CHAT_URL          A2A server base URL. Default http://localhost:1986
//                               (what `task dev:forward` forwards).
//   ASSISTANT_APISERVER_URL     Base URL that serves /apis/assistant.miloapis.com.
//                               Any path in it is kept as a prefix, so a Milo
//                               project control-plane URL works as well as a
//                               kube-apiserver. Unset: reads are not proxied.
//   ASSISTANT_DEV_TOKEN         Bearer token sent to both backends.
//   ASSISTANT_APISERVER_INSECURE
//                               "1" or "true" skips TLS verification for the
//                               apiserver. Only for a local kind cluster, whose
//                               CA the dev server does not trust.
//   ASSISTANT_TRUSTED_ORIGINS   Comma-separated extra browser origins allowed to
//                               use the proxied routes, e.g. when the preview is
//                               opened on a LAN address. The dev server's own
//                               localhost origins are always trusted.
//
// Because the proxy adds a real token, the proxied routes are a credential:
// any page open in the developer's browser could otherwise send to
// localhost:7779 and act as that identity, by a no-preflight POST even where
// CORS would hide the reply. So those routes sit behind their own trust
// boundary (see credentialGuard), separate from the open CORS that stays for
// the federation assets the portal loads cross-origin (see assetCors).

export const CHAT_PREFIX = '/api/assistant-chat';
export const APIS_PREFIX = '/apis/assistant.miloapis.com';
export const DEFAULT_CHAT_URL = 'http://localhost:1986';

export type DevProxyEnv = Partial<
  Record<
    | 'ASSISTANT_CHAT_URL'
    | 'ASSISTANT_APISERVER_URL'
    | 'ASSISTANT_DEV_TOKEN'
    | 'ASSISTANT_APISERVER_INSECURE'
    | 'ASSISTANT_TRUSTED_ORIGINS',
    string | undefined
  >
>;

/** Whether path is prefix itself or a path or query beneath it. */
function under(path: string, prefix: string): boolean {
  if (!path.startsWith(prefix)) return false;
  const rest = path.slice(prefix.length);
  return rest === '' || rest.startsWith('/') || rest.startsWith('?');
}

/** Rewrites the portal's chat route onto the A2A server's /chat route. */
export function rewriteChatPath(path: string): string {
  return under(path, CHAT_PREFIX) ? `/chat${path.slice(CHAT_PREFIX.length)}` : path;
}

/**
 * Whether a request is for a route the proxy adds the token to. This is a
 * superset of what the proxy matches (Vite matches by bare prefix), so
 * nothing the proxy forwards can skip the guard.
 */
export function isCredentialedPath(path: string): boolean {
  return path.startsWith(CHAT_PREFIX) || path.startsWith(APIS_PREFIX);
}

/** The origins the preview itself is served from on this port. */
export function trustedOrigins(port: number, env: DevProxyEnv): Set<string> {
  const origins = new Set([
    `http://localhost:${port}`,
    `http://127.0.0.1:${port}`,
    `http://[::1]:${port}`,
  ]);
  for (const o of (env.ASSISTANT_TRUSTED_ORIGINS ?? '').split(',')) {
    if (o.trim()) origins.add(o.trim().replace(/\/+$/, ''));
  }
  return origins;
}

type Headers = IncomingMessage['headers'];

function header(headers: Headers, name: string): string | undefined {
  const v = headers[name];
  return Array.isArray(v) ? v[0] : v;
}

/**
 * Decides whether a browser request may use the token. Returns why not, or
 * undefined when it may.
 *
 * Browsers send Origin on every cross-origin fetch, every CORS preflight and
 * every non-GET request, so an Origin must be one of the trusted ones,
 * exactly; "null" (sandboxed frames, file pages) never is. A request with no
 * Origin is a same-origin GET or something a browser did not make. The
 * browser still marks a cross-site GET, such as an <img> or a link, with
 * Sec-Fetch-Site, so anything other than same-origin or a typed-in URL
 * ("none") is refused. Clients that send neither header, like curl, are
 * local processes that could read the token from the environment anyway.
 */
export function untrustedReason(headers: Headers, trusted: Set<string>): string | undefined {
  const origin = header(headers, 'origin');
  if (origin !== undefined) {
    return trusted.has(origin) ? undefined : `origin ${origin} is not trusted`;
  }
  const site = header(headers, 'sec-fetch-site');
  if (site !== undefined && site !== 'same-origin' && site !== 'none') {
    return `${site} request without an origin`;
  }
  return undefined;
}

/**
 * Connect middleware that refuses untrusted browser requests to the
 * credentialed routes with a 403 before the proxy, or the dev server's CORS
 * handling, sees them. A refused preflight gets no CORS headers, so the
 * browser never sends the real request either.
 */
export function credentialGuard(trusted: Set<string>) {
  return (req: IncomingMessage, res: ServerResponse, next: (err?: unknown) => void) => {
    if (!isCredentialedPath(req.url ?? '')) return next();
    const reason = untrustedReason(req.headers, trusted);
    if (reason === undefined) return next();
    res.statusCode = 403;
    res.setHeader('Content-Type', 'text/plain; charset=utf-8');
    res.end(
      `Refused by the preview's dev proxy: ${reason}. Set ASSISTANT_TRUSTED_ORIGINS to allow another origin.\n`
    );
  };
}

/**
 * Connect middleware giving every route except the credentialed ones the
 * open CORS that Vite's `cors: true` gave the whole server: any origin may
 * load the manifest, remoteEntry.js and the federated chunks. It answers a
 * preflight itself the way that default does. The credentialed routes get
 * no CORS headers at all.
 */
export function assetCors(req: IncomingMessage, res: ServerResponse, next: (err?: unknown) => void) {
  if (isCredentialedPath(req.url ?? '')) return next();
  res.setHeader('Access-Control-Allow-Origin', '*');
  if (req.method === 'OPTIONS' && header(req.headers, 'access-control-request-method')) {
    res.setHeader('Access-Control-Allow-Methods', 'GET,HEAD,PUT,PATCH,POST,DELETE');
    const requested = header(req.headers, 'access-control-request-headers');
    if (requested) {
      res.setHeader('Access-Control-Allow-Headers', requested);
      res.setHeader('Vary', 'Access-Control-Request-Headers');
    }
    res.statusCode = 204;
    res.setHeader('Content-Length', '0');
    res.end();
    return;
  }
  next();
}

/**
 * The Vite plugin that puts the credentialed routes behind their own trust
 * boundary. Vite installs its own CORS middleware before any plugin's, so
 * with `server.cors` on, every proxied response would already carry
 * `Access-Control-Allow-Origin: *` and every preflight would be answered
 * before the guard ran. vite.config.ts therefore turns `server.cors` off and
 * this plugin supplies it instead: the guard first, then CORS for everything
 * else. Both run after Vite's host check and before the proxy.
 */
export function credentialGuardPlugin(port: number, env: DevProxyEnv): Plugin {
  const trusted = trustedOrigins(port, env);
  return {
    name: 'assistant-preview-credential-guard',
    apply: 'serve',
    configureServer(server) {
      server.middlewares.use(credentialGuard(trusted));
      server.middlewares.use(assetCors);
    },
  };
}

function isTruthy(v: string | undefined): boolean {
  return v === '1' || v?.toLowerCase() === 'true';
}

export function devProxy(env: DevProxyEnv): Record<string, ProxyOptions> {
  const token = env.ASSISTANT_DEV_TOKEN?.trim();
  const headers = token ? { Authorization: `Bearer ${token}` } : undefined;

  const proxy: Record<string, ProxyOptions> = {
    [CHAT_PREFIX]: {
      target: env.ASSISTANT_CHAT_URL || DEFAULT_CHAT_URL,
      changeOrigin: true,
      rewrite: rewriteChatPath,
      headers,
    },
  };

  if (env.ASSISTANT_APISERVER_URL) {
    proxy[APIS_PREFIX] = {
      target: env.ASSISTANT_APISERVER_URL,
      changeOrigin: true,
      secure: !isTruthy(env.ASSISTANT_APISERVER_INSECURE),
      headers,
    };
  }

  return proxy;
}

/**
 * The dev server options the preview runs with: the token-adding proxy, and
 * Vite's own CORS off so credentialGuardPlugin can keep it off the proxied
 * routes. vite.config.ts uses this, together with credentialGuardPlugin, and
 * the server test boots the same pair.
 */
export function devServerOptions(port: number, env: DevProxyEnv): ServerOptions {
  return {
    port,
    strictPort: true,
    cors: false,
    proxy: devProxy(env),
  };
}
