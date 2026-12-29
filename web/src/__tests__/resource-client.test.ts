import { describe, expect, it, vi } from 'vitest';
import { TedaWebClient } from '../api/client';
const session = { csrf: 'secret', instance_id: 'i', expires_at: '2099-01-01T00:00:00Z' };
const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });

describe('工程资源协议', () => {
  it('读取按工程发送同源 CSRF 与修订，保留字节', async () => {
    const fetchImpl = vi.fn(async (path: RequestInfo | URL) => String(path) === '/web/session' ? json(session) : new Response(new Uint8Array([0, 1, 255]), {
      headers: { 'Content-Type': 'application/octet-stream', 'X-TEDA-Instance-ID': 'i', 'X-TEDA-Workspace-ID': 'w' },
    }));
    const client = new TedaWebClient({ fetchImpl, projectBinding: { instance_id: 'i', workspace_id: 'w' } });
    await client.restoreSession();
    const file = await client.resource('w', 'read', '/中文 a.pdf');
    expect(file.name).toBe('中文 a.pdf'); expect(file.size).toBe(3);
    expect(fetchImpl.mock.calls[1][0]).toBe('/web/resource');
    const init = (fetchImpl.mock.calls[1] as unknown as [string, RequestInit])[1];
    expect(init).toMatchObject({ method: 'POST', credentials: 'same-origin', redirect: 'error', headers: { 'X-TEDA-CSRF': 'secret', 'Teda-UI-Revision': '2' } });
    expect(JSON.parse(String(init.body))).toEqual({ instance_id: 'i', workspace_id: 'w', action: 'read', target: '/中文 a.pdf' });
  });
  it('拒绝错工程响应，不把 JSON 错误当文件', async () => {
    for (const response of [new Response('bytes', { headers: { 'X-TEDA-Instance-ID': 'i', 'X-TEDA-Workspace-ID': 'other' } }), json({ error: { code: 'Forbidden', message: '工程外文件' } }, 403)]) {
      const client = new TedaWebClient({ fetchImpl: vi.fn(async path => String(path) === '/web/session' ? json(session) : response) });
      await client.restoreSession();
      await expect(client.resource('w', 'read', './a.pdf')).rejects.toThrow();
    }
  });
});
