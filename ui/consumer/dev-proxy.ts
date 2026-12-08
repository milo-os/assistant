import type { ProxyOptions } from 'vite';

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

export const CHAT_PREFIX = '/api/assistant-chat';
export const APIS_PREFIX = '/apis/assistant.miloapis.com';
export const DEFAULT_CHAT_URL = 'http://localhost:1986';

export type DevProxyEnv = Partial<
  Record<
    | 'ASSISTANT_CHAT_URL'
    | 'ASSISTANT_APISERVER_URL'
    | 'ASSISTANT_DEV_TOKEN'
    | 'ASSISTANT_APISERVER_INSECURE',
    string | undefined
  >
>;

/** Rewrites the portal's chat route onto the A2A server's /chat route. */
export function rewriteChatPath(path: string): string {
  if (!path.startsWith(CHAT_PREFIX)) return path;
  const rest = path.slice(CHAT_PREFIX.length);
  return rest === '' || rest.startsWith('/') || rest.startsWith('?') ? `/chat${rest}` : path;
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
