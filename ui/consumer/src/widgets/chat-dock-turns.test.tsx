import type { PortalPluginHostBindings } from '@datum-cloud/portal-plugin-sdk/host';
import { PortalPluginHostProvider } from '@datum-cloud/portal-plugin-sdk/host';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { StrictMode, type ComponentProps } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import ChatDock from './chat-dock';

// Runs the dock on the real chat kit and the real datum-ui, against an
// assistant that sends no `turn` frame (one without milo-os/assistant#224).
// Such a server names no turn, so it can be neither reconnected to nor
// canceled: a Stop has to drop the stream, and nothing may call the portal's
// `/turns/` routes.

/** One `sendmessage` request, with a hand-driven SSE stream. */
interface Turn {
  text: string;
  signal: AbortSignal;
  send: (...frames: object[]) => void;
  close: () => void;
}

interface StoredMessage {
  seq: number;
  role: 'user' | 'assistant';
  content: string;
  status?: 'completed' | 'interrupted' | 'failed';
}

let turns: Turn[];
/** Every same-origin request the kit made, as `METHOD path`. */
let requests: string[];
let transcript: StoredMessage[];
/** Whether the server has the conversation yet; its transcript is a 404 until then. */
let saved: boolean;

function fakeFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const { pathname } = new URL(String(input), 'http://portal.test');
  requests.push(`${init?.method ?? 'GET'} ${pathname}`);
  if (!pathname.endsWith('/sendmessage')) return Promise.resolve(new Response(null, { status: 404 }));

  const encoder = new TextEncoder();
  let controller!: ReadableStreamDefaultController<Uint8Array>;
  const body = new ReadableStream<Uint8Array>({
    start(c) {
      controller = c;
    },
  });
  const signal = init!.signal!;
  signal.addEventListener('abort', () => controller.error(new DOMException('aborted', 'AbortError')));
  turns.push({
    text: (JSON.parse(String(init?.body)) as { text: string }).text,
    signal,
    send: (...frames) => {
      for (const frame of frames) controller.enqueue(encoder.encode(`data: ${JSON.stringify(frame)}\n\n`));
    },
    close: () => controller.close(),
  });
  return Promise.resolve(new Response(body, { status: 200 }));
}

const pluginFetch = vi.fn(async (input: RequestInfo | URL) => {
  if (!String(input).includes('/messages')) return Response.json({ items: [] });
  return saved ? Response.json({ items: transcript }) : new Response(null, { status: 404 });
});

const bindings: PortalPluginHostBindings = {
  useProjectContext: () => ({ project: { name: 'demo-project' }, org: undefined, isLoading: false, error: null }),
  usePluginFetch: () => pluginFetch,
  useResourceWatch: () => ({ lastEvent: null, isConnected: false, error: null }),
};

function renderDock(props: ComponentProps<typeof ChatDock>) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <StrictMode>
      <QueryClientProvider client={queryClient}>
        <PortalPluginHostProvider bindings={bindings}>
          <ChatDock {...props} />
        </PortalPluginHostProvider>
      </QueryClientProvider>
    </StrictMode>
  );
}

const turnRequests = () => requests.filter((r) => r.includes('/turns/'));
/** The page's text; a streaming reply splits its words across elements. */
const shownText = () => document.body.textContent;
const stop = () => fireEvent.click(screen.getByRole('button', { name: 'Stop generating' }));

beforeEach(() => {
  turns = [];
  requests = [];
  transcript = [];
  saved = true;
  vi.stubGlobal('fetch', vi.fn(fakeFetch));
  // jsdom has no layout, so it lacks what the chat scrolls with.
  Element.prototype.scrollTo ??= () => {};
  Element.prototype.scrollIntoView ??= () => {};
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe.each(['dock', 'inline'] as const)('ChatDock turns without a turn frame (%s)', (placement) => {
  const prompt = { id: 'p1', text: 'How do I set up a network?' };

  it('sends a message and shows the whole reply, unmarked', async () => {
    renderDock({ placement, prompt });
    await waitFor(() => expect(turns).toHaveLength(1));
    expect(turns[0]!.text).toBe(prompt.text);

    await act(async () => {
      turns[0]!.send(
        { type: 'text_delta', text: 'Create a ' },
        { type: 'text_delta', text: 'network first.' },
        { type: 'done', state: 'completed', text: 'Create a network first.' }
      );
      turns[0]!.close();
    });

    await screen.findByText('Create a network first.');
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Stop generating' })).toBeNull());
    expect(screen.queryByText('Stopped')).toBeNull();
    expect(screen.queryByText('Didn’t finish')).toBeNull();
    expect(turnRequests()).toEqual([]);
  });

  it('keeps the partial reply on Stop, marks it Stopped and drops the stream', async () => {
    renderDock({ placement, prompt });
    await waitFor(() => expect(turns).toHaveLength(1));
    await act(async () => turns[0]!.send({ type: 'text_delta', text: 'Create a network' }));
    await waitFor(() => expect(shownText()).toContain('Create a network'));

    stop();

    await screen.findByText('Stopped');
    expect(shownText()).toContain('Create a network');
    // Dropping the stream is what stops the turn on this server.
    expect(turns[0]!.signal.aborted).toBe(true);
    expect(turnRequests()).toEqual([]);
  });

  it('drops the stream a moment after a Stop that came before any reply', async () => {
    renderDock({ placement, prompt });
    await waitFor(() => expect(turns).toHaveLength(1));
    vi.useFakeTimers();

    stop();

    // The kit waits a few seconds for a frame naming the turn, then gives up.
    expect(screen.getByText('Stopped')).toBeTruthy();
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(turns[0]!.signal.aborted).toBe(true);
    expect(turnRequests()).toEqual([]);
  });

  it.each([
    ['in seconds', 3500, 1500],
    ['after a minute', 60_000, 30_000],
  ])('reports a chat stopped before any reply only once it is saved (%s)', async (_, unsavedMs, thenMs) => {
    saved = false;
    const onChatChange = vi.fn();
    renderDock({ placement, prompt, onChatChange });
    await waitFor(() => expect(turns).toHaveLength(1));
    vi.useFakeTimers();

    stop();

    await act(() => vi.advanceTimersByTimeAsync(unsavedMs));
    expect(screen.getByText('Stopped')).toBeTruthy();
    expect(onChatChange).not.toHaveBeenCalled();

    saved = true;
    transcript = [{ seq: 1, role: 'user', content: prompt.text, status: 'interrupted' }];
    await act(() => vi.advanceTimersByTimeAsync(thenMs));
    expect(onChatChange).toHaveBeenCalledTimes(1);
    expect(onChatChange.mock.calls[0]![0]).toEqual(expect.any(String));
  });

  it('reopens a stopped chat from the transcript with its text and marker', async () => {
    transcript = [
      { seq: 1, role: 'user', content: prompt.text, status: 'interrupted' },
      { seq: 2, role: 'assistant', content: 'Create a network', status: 'interrupted' },
    ];
    renderDock({ placement, chatId: 'chat-a' });

    await screen.findByText('Create a network');
    expect(screen.getAllByText('Stopped')).toHaveLength(1);
    expect(requests).toEqual([]);
  });

  it('reopens a completed chat without a marker', async () => {
    transcript = [
      { seq: 1, role: 'user', content: prompt.text, status: 'completed' },
      { seq: 2, role: 'assistant', content: 'Create a network first.', status: 'completed' },
    ];
    renderDock({ placement, chatId: 'chat-a' });

    await screen.findByText('Create a network first.');
    expect(screen.queryByText('Stopped')).toBeNull();
    expect(screen.queryByText('Didn’t finish')).toBeNull();
    expect(requests).toEqual([]);
  });

  it('marks a failed reply and shows why', async () => {
    renderDock({ placement, prompt });
    await waitFor(() => expect(turns).toHaveLength(1));
    await act(async () => {
      turns[0]!.send({ type: 'text_delta', text: 'Create a' }, { type: 'done', state: 'failed', error: 'model timed out' });
      turns[0]!.close();
    });

    await screen.findByText('Didn’t finish');
    expect(shownText()).toContain('Create a');
    expect(shownText()).toContain('model timed out');
  });
});
