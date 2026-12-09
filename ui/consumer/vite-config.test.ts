// @vitest-environment node
import { expect, it } from 'vitest';
import { resolveConfig } from 'vite';
import { CHAT_PREFIX } from './dev-proxy';

// dev-proxy.server.test.ts boots a server from devServerOptions and
// credentialGuardPlugin; this checks the real config still uses both. It is
// its own file because resolving the config starts the federation plugin's
// type worker, which kept that test's server from closing.
//
// `vite preview` inherits server.proxy unless told otherwise, and the guard
// plugin only runs under `vite` (serve), so the preview must not proxy at all.
it('guards the dev proxy and gives vite preview none', async () => {
  const config = await resolveConfig(
    { configFile: new URL('./vite.config.ts', import.meta.url).pathname, logLevel: 'silent' },
    'serve'
  );
  expect(config.plugins.map((p) => p.name)).toContain('assistant-preview-credential-guard');
  expect(config.server.cors).toBe(false);
  expect(Object.keys(config.server.proxy ?? {})).toContain(CHAT_PREFIX);
  expect(config.preview.proxy).toEqual({});
});
