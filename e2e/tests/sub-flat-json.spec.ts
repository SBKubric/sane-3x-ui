import { randomUUID } from 'node:crypto';
import { expect, test } from '../fixtures/panel';

const SUB_URL = process.env.E2E_SUB_URL || 'http://127.0.0.1:2096';

test('opts into a flat client JSON list without enabling the dedicated JSON path', async ({ authedRequest, request }) => {
  const settings = await (await authedRequest.post('/panel/setting/all')).json();
  expect(settings.success).toBe(true);
  expect(settings.obj.subJsonEnable).toBe(false);

  const subId = randomUUID().replace(/-/g, '');
  const id = randomUUID();
  const port = 24319;
  const added = await (await authedRequest.post('/panel/api/inbounds/add', {
    data: {
      up: 0, down: 0, total: 0, remark: 'e2e-flat-json', enable: true, expiryTime: 0,
      listen: '', port, protocol: 'vless',
      settings: JSON.stringify({
        clients: [{ id, email: `e2e-flat-json-${subId}`, enable: true, subId }],
        decryption: 'none', fallbacks: [],
      }),
      streamSettings: JSON.stringify({ network: 'tcp', security: 'none', tcpSettings: { header: { type: 'none' } } }),
      sniffing: JSON.stringify({ enabled: false, destOverride: [] }),
    },
  })).json();
  expect(added.success).toBe(true);

  try {
    const listURL = `${SUB_URL}${settings.obj.subPath}${subId}?format=json`;
    const legacy = await request.get(listURL);
    expect(legacy.status()).toBe(200);
    const legacyText = await legacy.text();
    const defaults = JSON.parse(legacyText);
    expect(Array.isArray(defaults) && defaults.length === 1).toBe(true);
    const defaultProxy = defaults[0].outbounds.find((outbound: { tag: string }) => outbound.tag === 'proxy');
    expect(defaultProxy.settings.vnext?.[0]?.users?.[0]?.id === id).toBe(true);

    const flat = await request.get(`${listURL}&xray=flat`);
    expect(flat.status()).toBe(200);
    expect(flat.headers()['content-type']).toContain('application/json');
    const profiles = await flat.json();
    expect(Array.isArray(profiles) && profiles.length === 1).toBe(true);
    const proxy = profiles[0].outbounds.find((outbound: { tag: string }) => outbound.tag === 'proxy');
    expect(proxy.protocol).toBe('vless');
    expect(proxy.settings.vnext === undefined).toBe(true);
    expect(proxy.settings.id === id && proxy.settings.port === port).toBe(true);

    const after = await request.get(listURL);
    expect(after.status()).toBe(200);
    expect(await after.text() === legacyText).toBe(true);
    const disabled = await request.get(`${SUB_URL}${settings.obj.subJsonPath}${subId}?xray=flat`);
    expect(disabled.status()).toBe(404);
  } finally {
    const cleanup = await authedRequest.post(`/panel/api/inbounds/del/${added.obj.id}`).catch(() => null);
    expect(cleanup?.ok() === true, 'failed to delete the fixture (HTTP)').toBe(true);
    const result = await cleanup?.json().catch(() => null);
    expect(result?.success === true, 'failed to delete the fixture (API)').toBe(true);
  }
});
