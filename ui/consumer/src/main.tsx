import ChatDock from './widgets/chat-dock';
import type { PortalPluginHostBindings } from '@datum-cloud/portal-plugin-sdk/host';
import { PortalPluginHostProvider } from '@datum-cloud/portal-plugin-sdk/host';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { StrictMode, useCallback } from 'react';
import { createRoot } from 'react-dom/client';
import { MemoryRouter } from 'react-router';

// Standalone preview only. Wraps ChatDock in a MemoryRouter (matching
// compute's ui/consumer/src/main.tsx pattern, in case the widget ever needs
// routing context) and a QueryClientProvider, then provides a local
// `PortalPluginHostProvider` — the same wiring the real portal host supplies
// (see cloud-portal's `plugin-sdk-bindings.tsx`), but backed by a plain
// `fetch` against a directly reachable apiserver instead of the portal's
// Milo proxy.
//
// Reads default to this page's own origin, where the Vite dev server proxies
// /apis/assistant.miloapis.com to ASSISTANT_APISERVER_URL and the chat send
// route to the A2A server (see dev-proxy.ts). That mirrors the portal, where
// both are same-origin too. `task dev:ui` sets the proxy up against the kind
// dev cluster. VITE_ASSISTANT_APISERVER_URL still points reads straight at
// another origin, which then has to allow CORS and authenticate the browser.
const viteEnv = import.meta.env as unknown as Record<string, string | undefined>;
const apiBase = viteEnv.VITE_ASSISTANT_APISERVER_URL ?? '';

// The conversations namespace. The dev cluster's caller is authorized for
// demo-project; `task dev:ui PROJECT=<name>` passes another one through.
const projectName = viteEnv.VITE_ASSISTANT_PROJECT || 'demo-project';
const DEMO_PROJECT = { name: projectName, displayName: projectName };

function useStandalonePluginFetch() {
  return useCallback(
    (path: string, init?: RequestInit) => window.fetch(`${apiBase}${path}`, init),
    []
  );
}

const standaloneBindings: PortalPluginHostBindings = {
  useProjectContext: () => ({
    project: DEMO_PROJECT,
    org: undefined,
    isLoading: false,
    error: null,
  }),
  usePluginFetch: useStandalonePluginFetch,
  // Not exercised by ChatDock; a static empty result satisfies the contract.
  useResourceWatch: () => ({ lastEvent: null, isConnected: false, error: null }),
};

function StandaloneHostProvider({ children }: { children: React.ReactNode }) {
  return <PortalPluginHostProvider bindings={standaloneBindings}>{children}</PortalPluginHostProvider>;
}

const queryClient = new QueryClient();

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <StandaloneHostProvider>
        <div
          style={{
            maxWidth: 960,
            margin: '2rem auto',
            padding: '0 1rem',
            fontFamily: 'system-ui',
          }}
        >
          <p style={{ opacity: 0.6 }}>
            Standalone preview — the portal loads this plugin via
            <code> /plugin-manifest.json</code> and <code>/remoteEntry.js</code>, wrapping{' '}
            <code>ChatDock</code> in its own <code>PortalPluginHostProvider</code>, not this page.
            Run <code>task dev:ui</code> from the repo root to point this harness at the dev
            cluster; without its proxy, loading and sending fail. Project:{' '}
            <code>{projectName}</code>.
          </p>
          <MemoryRouter initialEntries={[`/project/${projectName}`]}>
            <ChatDock />
          </MemoryRouter>
        </div>
      </StandaloneHostProvider>
    </QueryClientProvider>
  </StrictMode>
);
