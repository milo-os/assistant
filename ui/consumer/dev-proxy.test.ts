import { describe, expect, it } from 'vitest';
import { APIS_PREFIX, CHAT_PREFIX, DEFAULT_CHAT_URL, devProxy, rewriteChatPath } from './dev-proxy';

describe('rewriteChatPath', () => {
  it('maps the portal chat route onto the A2A server route', () => {
    expect(rewriteChatPath('/api/assistant-chat/conversations/c-1/sendmessage?projectId=p')).toBe(
      '/chat/conversations/c-1/sendmessage?projectId=p'
    );
  });

  it('leaves other paths alone', () => {
    expect(rewriteChatPath('/api/assistant-chatter/x')).toBe('/api/assistant-chatter/x');
    expect(rewriteChatPath('/apis/assistant.miloapis.com/v1alpha1')).toBe('/apis/assistant.miloapis.com/v1alpha1');
  });
});

describe('devProxy', () => {
  it('proxies chat to localhost:1986 by default and leaves reads unproxied', () => {
    const proxy = devProxy({});
    expect(proxy[CHAT_PREFIX]?.target).toBe(DEFAULT_CHAT_URL);
    expect(proxy[CHAT_PREFIX]?.headers).toBeUndefined();
    expect(proxy[APIS_PREFIX]).toBeUndefined();
  });

  it('sends the dev token to both backends', () => {
    const proxy = devProxy({
      ASSISTANT_CHAT_URL: 'http://chat.example',
      ASSISTANT_APISERVER_URL: 'https://127.0.0.1:6443',
      ASSISTANT_DEV_TOKEN: ' tok\n',
    });
    expect(proxy[CHAT_PREFIX]?.target).toBe('http://chat.example');
    expect(proxy[CHAT_PREFIX]?.headers).toEqual({ Authorization: 'Bearer tok' });
    expect(proxy[APIS_PREFIX]?.target).toBe('https://127.0.0.1:6443');
    expect(proxy[APIS_PREFIX]?.headers).toEqual({ Authorization: 'Bearer tok' });
  });

  it('verifies apiserver TLS unless told not to', () => {
    const url = 'https://127.0.0.1:6443';
    expect(devProxy({ ASSISTANT_APISERVER_URL: url })[APIS_PREFIX]?.secure).toBe(true);
    expect(
      devProxy({ ASSISTANT_APISERVER_URL: url, ASSISTANT_APISERVER_INSECURE: '1' })[APIS_PREFIX]?.secure
    ).toBe(false);
    expect(
      devProxy({ ASSISTANT_APISERVER_URL: url, ASSISTANT_APISERVER_INSECURE: 'TRUE' })[APIS_PREFIX]?.secure
    ).toBe(false);
  });
});
