'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const assets = path.join(__dirname, '../web/assets/js');
const page = vm.createContext({ TextEncoder, URL, URLSearchParams, window: { btoa } });
for (const filename of ['util/index.js', 'model/inbound.js', 'model/dbinbound.js']) {
    vm.runInContext(fs.readFileSync(path.join(assets, filename), 'utf8'), page, { filename });
}
const DBInbound = vm.runInContext('DBInbound', page);

function panelInboundFromStream(protocol, streamSettings) {
    return new DBInbound({
        protocol, port: 443, listen: 'feed.invalid',
        settings: JSON.stringify({ clients: [], encryption: 'none' }),
        streamSettings,
    }).toInbound();
}

function panelInbound(protocol, xhttpSettings) {
    return panelInboundFromStream(protocol, JSON.stringify({
        network: 'xhttp', security: 'none', xhttpSettings,
        realitySettings: { target: 'unused.invalid:443', shortIds: [] },
    }));
}

function inboundLink(inbound) {
    const links = inbound.genAllLinks('fixture', '-i', {
        id: 'fixture-id', email: 'fixture', password: 'fixture-password', security: 'auto',
    });
    assert.equal(links.length, 1);
    return links[0].link;
}

function panelLink(protocol, xhttpSettings) {
    return inboundLink(panelInbound(protocol, xhttpSettings));
}

function linkFields(protocol, link) {
    if (protocol === 'vmess') {
        assert.ok(link.startsWith('vmess://'), 'expected VMess scheme');
        const fields = JSON.parse(Buffer.from(link.slice('vmess://'.length), 'base64').toString('utf8'));
        return { fields, extra: fields.extra };
    }
    const url = new URL(link);
    assert.equal(url.protocol, `${protocol}:`);
    assert.ok(url.searchParams.getAll('extra').length <= 1, 'repeated extra parameter');
    const fields = Object.fromEntries(url.searchParams);
    return { fields, extra: fields.extra === undefined ? undefined : JSON.parse(fields.extra) };
}

const client = {
    uplinkHTTPMethod: 'GET', uplinkDataPlacement: 'header', uplinkDataKey: 'X-Data',
    uplinkChunkSize: 512, sessionPlacement: 'header', sessionKey: 'X-Session',
    seqPlacement: 'query', seqKey: 'seq', scMaxEachPostBytes: '124000-156000',
    scMinPostsIntervalMs: '0-40', xmux: { maxConcurrency: '4-8', cMaxReuseTimes: 0 },
    noGRPCHeader: true, headers: { 'X-Fixture': 'value & more' },
};
const padding = {
    xPaddingObfsMode: true, xPaddingKey: 'p', xPaddingHeader: 'X-Pad',
    xPaddingPlacement: 'header', xPaddingMethod: 'repeat-x',
};
const excluded = {
    noSSEHeader: true, scMaxBufferedPosts: 42, scStreamUpServerSecs: '10-20',
    serverMaxHeaderBytes: 9000, unrelated: 'not-for-export',
};

function assertFields(actual, expected) {
    for (const [key, value] of Object.entries(expected)) {
        const field = actual?.[key];
        assert.ok(field !== undefined, `missing exported field ${key}`);
        assert.deepEqual(field, value, `incorrect exported field ${key}`);
    }
    assert.deepEqual(Object.keys(actual).sort(), Object.keys(expected).sort());
}

const routing = { path: '/fixture', host: 'fixture.invalid', mode: 'packet-up' };
const nestedCases = [
    {
        name: 'nested',
        input: { xPaddingBytes: '', uplinkHTTPMethod: 'POST', extra: {
            uplinkHTTPMethod: 'GET', uplinkDataPlacement: 'header', uplinkDataKey: 'X-Test', noSSEHeader: true,
        } },
        expected: { uplinkHTTPMethod: 'GET', uplinkDataPlacement: 'header', uplinkDataKey: 'X-Test' },
    },
    {
        name: 'overrides',
        input: {
            xPaddingBytes: '80-500', xPaddingObfsMode: true, xPaddingKey: 'outer', xPaddingHeader: 'X-Outer',
            headers: { 'X-Top': 'outer' }, noGRPCHeader: true, uplinkChunkSize: 512,
            extra: {
                headers: { 'X-Inner': 'ok' }, xPaddingBytes: '90-600', xPaddingObfsMode: true, xPaddingKey: 'inner',
                scMaxBufferedPosts: 16, extra: { seqKey: 'not-recursive' }, unrelated: 'skip',
                path: '/ignored', host: 'ignored.invalid', mode: 'auto',
            },
        },
        expected: { headers: { 'X-Inner': 'ok' } },
        expectedPadding: { xPaddingBytes: '90-600', xPaddingObfsMode: true, xPaddingKey: 'inner' },
    },
    {
        name: 'nested only',
        input: { extra: { sessionPlacement: 'header', sessionKey: 'X-Session' } },
        expected: { sessionPlacement: 'header', sessionIDPlacement: 'header', sessionKey: 'X-Session', sessionIDKey: 'X-Session' },
    },
    { name: 'empty extra', input: { xPaddingBytes: '', uplinkHTTPMethod: 'POST', extra: {} } },
    { name: 'null extra', input: { xPaddingBytes: '80-500', uplinkHTTPMethod: 'POST', extra: null } },
    { name: 'inactive host header', input: { host: '', headers: { Host: 'inactive.invalid' }, extra: {} } },
];

const stockTail = '&path=%2Ffixture&host=fixture.invalid&mode=packet-up&security=none#fixture';
const stockLinks = {
    vless: `vless://fixture-id@feed.invalid:443?type=xhttp&encryption=none${stockTail}`,
    trojan: `trojan://fixture-password@feed.invalid:443?type=xhttp${stockTail}`,
    vmess: 'vmess://' + Buffer.from(JSON.stringify({
        v: '2', ps: 'fixture', add: 'feed.invalid', port: 443, id: 'fixture-id', scy: 'auto',
        net: 'xhttp', tls: 'none', path: '/fixture', host: 'fixture.invalid', type: 'packet-up',
    }, null, 2)).toString('base64'),
};

const pairedSession = {
    sessionPlacement: 'header', sessionIDPlacement: 'header', sessionKey: 'X-Fixture', sessionIDKey: 'X-Fixture',
};
const xhttpClientCases = [
    ['absent', '', {}],
    ['empty', ',"sessionPlacement":"","sessionIDKey":""', {}],
    ['old only', ',"sessionPlacement":"header","sessionKey":"X-Fixture"', pairedSession],
    ['current only', ',"sessionIDPlacement":"header","sessionIDKey":"X-Fixture"', pairedSession],
    ['empty old', ',"sessionPlacement":"","sessionKey":"","sessionIDPlacement":"header","sessionIDKey":"X-Fixture"', pairedSession],
    ['empty current', ',"sessionIDPlacement":"","sessionIDKey":"","sessionPlacement":"header","sessionKey":"X-Fixture"', pairedSession],
    ['equal', ',' + JSON.stringify(pairedSession).slice(1, -1), pairedSession],
    ['mixed', ',"sessionPlacement":"header","sessionIDKey":"X-Fixture"', pairedSession],
    ['path without key', ',"sessionPlacement":"path"', { sessionPlacement: 'path', sessionIDPlacement: 'path' }],
    ['literal string', ',"sessionIDKey":" X-Fixture "', { sessionKey: ' X-Fixture ', sessionIDKey: ' X-Fixture ' }],
    ['placement conflict', ',"sessionPlacement":"path","sessionIDPlacement":"header","sessionKey":"X-Fixture"', {
        sessionPlacement: 'path', sessionIDPlacement: 'header', sessionKey: 'X-Fixture',
    }],
    ['key conflict', ',"sessionIDPlacement":"header","sessionKey":"left","sessionIDKey":"right"', {
        sessionIDPlacement: 'header', sessionKey: 'left', sessionIDKey: 'right',
    }],
    ['null member', ',"sessionPlacement":"header","sessionKey":null', { sessionPlacement: 'header' }],
    ['number member', ',"sessionIDPlacement":9007199254740993,"sessionKey":"X-Fixture"', { sessionKey: 'X-Fixture' }],
    ['empty extra', ',"sessionPlacement":"header","extra":{}', {}],
    ['null extra', ',"sessionPlacement":"header","extra":null', {}],
    ['unsupported extra', ',"sessionPlacement":"header","extra":7', {}],
    ['inner only', ',"sessionPlacement":"path","sessionIDPlacement":"cookie","extra":{"sessionPlacement":"header","sessionKey":"X-Fixture","noSSEHeader":true}', pairedSession],
    ['inactive duplicate', String.raw`,"sessionPlacement":"path","\u0073essionPlacement":"cookie","extra":{"sessionIDPlacement":"header","sessionIDKey":"X-Fixture"}`, pairedSession],
    ['duplicate member', String.raw`,"sessionPlacement":"path","\u0073essionPlacement":"header","sessionKey":"X-Fixture"`, {
        sessionPlacement: 'header', sessionKey: 'X-Fixture',
    }],
    ['duplicate extra', String.raw`,"extra":{"sessionPlacement":"path"},"\u0065xtra":{"sessionPlacement":"header","sessionKey":"X-Fixture"}`, {
        sessionPlacement: 'header', sessionKey: 'X-Fixture',
    }],
];

for (const protocol of ['vless', 'trojan', 'vmess']) {
    test(`${protocol}: exports configured XHTTP client fields`, () => {
        const { fields, extra } = linkFields(protocol, panelLink(protocol, {
            path: '/fixture', host: 'origin.invalid', mode: 'packet-up',
            xPaddingBytes: '80-600', ...padding, ...client, ...excluded,
        }));
        assert.equal(fields.x_padding_bytes, '80-600');
        assert.equal(fields.path, '/fixture');
        assert.equal(fields.host, 'origin.invalid');
        for (const key of Object.keys(excluded)) {
            assert.ok(!Object.hasOwn(fields, key), `unexpected flat field ${key}`);
        }
        const expected = { ...client, sessionIDPlacement: 'header', sessionIDKey: 'X-Session' };
        if (protocol === 'vmess') {
            for (const [key, value] of Object.entries(padding)) {
                assert.equal(fields[key], value, `legacy VMess field ${key} changed`);
            }
            assertFields(extra, expected);
        } else {
            assertFields(extra, { ...expected, xPaddingBytes: '80-600', ...padding });
        }
    });

    test(`${protocol}: preserves the default XHTTP link`, () => {
        const legacy = panelLink(protocol, {});
        const stock = panelLink(protocol, {
            xPaddingObfsMode: false, xPaddingKey: 'inactive', noGRPCHeader: false,
            uplinkChunkSize: 0, scMaxEachPostBytes: '1000000', scMinPostsIntervalMs: 0,
            headers: {}, xmux: {}, ...excluded,
        });
        assert.ok(stock === legacy, 'stock fields changed the default link');
        const { fields, extra } = linkFields(protocol, stock);
        assert.equal(fields.x_padding_bytes, '100-1000');
        if (protocol === 'vmess') {
            assert.equal(extra, undefined);
        } else {
            assertFields(extra, { xPaddingBytes: '100-1000' });
        }
        const unset = linkFields(protocol, panelLink(protocol, { xPaddingBytes: '' }));
        assert.ok(!Object.hasOwn(unset.fields, 'extra'), 'unexpected extra without set fields');
    });

    for (const { name, input, expected, expectedPadding } of nestedCases) {
        test(`${protocol}: imported XHTTP ${name}`, () => {
            const settings = { ...routing, ...input };
            const inbound = panelInbound(protocol, settings);
            const { fields, extra } = linkFields(protocol, inboundLink(inbound));
            const outerOnly = { ...settings };
            delete outerOnly.extra;
            const oldForm = panelInbound(protocol, outerOnly).toJson();
            assert.ok(JSON.stringify(inbound.toJson()) === JSON.stringify(oldForm), 'form serialization changed');
            assert.equal(fields.path, routing.path);
            assert.equal(fields.host, settings.host);
            assert.equal(fields[protocol === 'vmess' ? 'type' : 'mode'], routing.mode);
            if (protocol === 'vmess') assert.ok(!Object.hasOwn(fields, 'mode'), 'VMess mode key changed');

            if (expectedPadding) {
                assert.equal(fields.x_padding_bytes, expectedPadding.xPaddingBytes);
                if (protocol === 'vmess') {
                    assert.equal(fields.xPaddingObfsMode, true);
                    assert.equal(fields.xPaddingKey, expectedPadding.xPaddingKey);
                }
            } else {
                assert.ok(!Object.hasOwn(fields, 'x_padding_bytes'), 'exported padding absent from nested extra');
            }
            for (const key of ['xPaddingHeader', 'scMaxBufferedPosts', 'noSSEHeader', 'unrelated']) {
                assert.ok(!Object.hasOwn(fields, key), `unexpected top-level field ${key}`);
            }
            if (expected) {
                assertFields(extra, protocol === 'vmess' ? expected : { ...expectedPadding, ...expected });
            } else {
                assert.ok(!Object.hasOwn(fields, 'extra'), 'outer options leaked into extra');
            }
        });
    }

    test(`${protocol}: exports XHTTP NoPadding options`, () => {
        const configured = { scMinPostsIntervalMs: '5-15', headers: { 'X-Box': 'sample' } };
        const { fields, extra } = linkFields(protocol, panelLink(protocol, {
            ...routing, xPaddingBytes: '', xPaddingObfsMode: false, ...configured,
        }));
        assert.ok(!Object.hasOwn(fields, 'x_padding_bytes'), 'no padding should be needed to export client fields');
        assertFields(extra, configured);
    });

    test(`${protocol}: preserves the encoded XHTTP Stock link`, () => {
        for (const defaults of [
            { scMaxEachPostBytes: 1000000, scMinPostsIntervalMs: '0', uplinkChunkSize: '0' },
            { scMaxEachPostBytes: '1000000', scMinPostsIntervalMs: 0, uplinkChunkSize: 0 },
        ]) {
            const link = panelLink(protocol, { ...routing, xPaddingBytes: '', ...defaults });
            assert.ok(link === stockLinks[protocol], 'stock XHTTP values changed the V1 encoded link');
        }
    });

    test(`${protocol}: preserves a named empty XHTTP header`, () => {
        const headers = { 'X-Flag': '', 'X-Test': 'ok' };
        const settings = { ...routing, xPaddingBytes: '' };
        const inbound = panelInbound(protocol, { ...settings, headers });
        const formBefore = JSON.stringify(inbound.toJson());
        assertFields(JSON.parse(formBefore).streamSettings.xhttpSettings.headers, { 'X-Test': 'ok' });
        assertFields(linkFields(protocol, inboundLink(inbound)).extra, { headers });
        assert.ok(JSON.stringify(inbound.toJson()) === formBefore, 'link export changed form serialization');

        const nested = panelLink(protocol, { ...settings, headers: { 'X-Top': 'outer' }, extra: { headers } });
        assertFields(linkFields(protocol, nested).extra, { headers });

        const xhttp = inbound.stream.xhttp;
        xhttp.removeHeader(0);
        xhttp.headers[0].value = '';
        xhttp.addHeader('X-Later', 'updated');
        xhttp.addHeader('', 'ignored');
        xhttp.uplinkHTTPMethod = 'PUT';
        assertFields(linkFields(protocol, inboundLink(inbound)).extra, {
            headers: { 'X-Test': '', 'X-Later': 'updated' }, uplinkHTTPMethod: 'PUT',
        });
        assertFields(JSON.parse(JSON.stringify(inbound.toJson())).streamSettings.xhttpSettings.headers,
            { 'X-Later': 'updated' });
    });

    test(`${protocol}: XHTTP client aliases decision table`, async (t) => {
        for (const [name, entries, expected] of xhttpClientCases) {
            await t.test(name, () => {
                const literal = `{"path":"/fixture","host":"fixture.invalid","mode":"packet-up","xPaddingBytes":""${entries}}`;
                const inbound = panelInboundFromStream(protocol, '{"network":"xhttp","security":"none",' +
                    '"realitySettings":{"target":"unused.invalid:443","shortIds":[]},"xhttpSettings":' + literal + '}');
                const formBefore = JSON.stringify(inbound.toJson());
                const { fields, extra } = linkFields(protocol, inboundLink(inbound));
                assert.equal(fields.path, routing.path);
                assert.equal(fields.host, routing.host);
                assert.equal(fields[protocol === 'vmess' ? 'type' : 'mode'], routing.mode);
                assert.ok(JSON.stringify(inbound.toJson()) === formBefore, 'link export changed form data');
                const saved = JSON.parse(formBefore).streamSettings.xhttpSettings;
                const original = JSON.parse(literal);
                for (const key of ['sessionPlacement', 'sessionKey']) {
                    assert.equal(saved[key], Object.hasOwn(original, key) ? original[key] : '');
                }
                for (const key of ['sessionIDPlacement', 'sessionIDKey', 'extra']) {
                    assert.ok(!Object.hasOwn(saved, key), 'link-only fields leaked into the form');
                }
                if (Object.keys(expected).length > 0) {
                    assertFields(extra, expected);
                } else {
                    assert.ok(!Object.hasOwn(fields, 'extra'), 'unexpected extra without set options');
                }
            });
        }
    });

    test(`${protocol}: XHTTP client aliases follow later model edits`, () => {
        const inbound = panelInbound(protocol, { ...routing, xPaddingBytes: '' });
        inbound.stream.xhttp.sessionPlacement = 'header';
        inbound.stream.xhttp.sessionKey = 'X-Fixture';
        assertFields(linkFields(protocol, inboundLink(inbound)).extra, pairedSession);
        inbound.stream.xhttp.sessionKey = '';
        assertFields(linkFields(protocol, inboundLink(inbound)).extra, {
            sessionPlacement: 'header', sessionIDPlacement: 'header',
        });
    });
}

function followupInbound(protocol, options, nested) {
    const active = nested ? `"sessionPlacement":"query","extra":{${options}}` : options;
    return panelInboundFromStream(protocol, '{"network":"xhttp","security":"none",' +
        '"realitySettings":{"target":"unused.invalid:443","shortIds":[]},' +
        `"xhttpSettings":{"path":"/fixture","host":"fixture.invalid","mode":"packet-up","xPaddingBytes":"",${active}}}`);
}

for (const protocol of ['vless', 'trojan', 'vmess']) {
    for (const nested of [false, true]) {
        for (const placement of ['sessionPlacement', 'sessionIDPlacement']) {
            for (const key of ['', 'sessionKey', 'sessionIDKey']) {
                test(`followup placement ${protocol}/${nested}/${placement}/${key || 'no-key'}`, () => {
                    const expected = { [placement]: 'HEADER' };
                    if (key) expected[key] = 'X-Fixture';
                    const input = JSON.stringify(expected).slice(1, -1);
                    const inbound = followupInbound(protocol, input, nested);
                    const before = JSON.stringify(inbound.toJson());
                    assertFields(linkFields(protocol, inboundLink(inbound)).extra, expected);
                    assert.equal(JSON.stringify(inbound.toJson()), before);
                });
            }
            test(`followup numeric token ${protocol}/${nested}/${placement}`, () => {
                const inbound = followupInbound(protocol, `"${placement}":"header",` +
                    '"xmux":{"hKeepAlivePeriod":9007199254740993},' +
                    '"headers":{"X-Text":"9007199254740993","X-Marker":"$xhttp-int:0"}', nested);
                const snapshot = JSON.stringify(inbound.toJson());
                const rawLinkJSON = () => {
                    const link = inboundLink(inbound);
                    return protocol === 'vmess' ? Buffer.from(link.slice('vmess://'.length), 'base64').toString('utf8') :
                        new URL(link).searchParams.get('extra');
                };
                const raw = rawLinkJSON();
                assert.equal(/"hKeepAlivePeriod"\s*:\s*([0-9]+)/.exec(raw)?.[1], '9007199254740993', 'rounded integer token');
                assert.match(raw, /"X-Text"\s*:\s*"9007199254740993"/);
                const aliases = linkFields(protocol, inboundLink(inbound)).extra;
                assert.equal(aliases.headers['X-Marker'], '$xhttp-int:0');
                assert.equal(aliases.sessionPlacement, 'header');
                assert.equal(aliases.sessionIDPlacement, 'header');
                assert.equal(JSON.stringify(inbound.toJson()), snapshot);
                inbound.stream.xhttp.linkOptions.xmux.hKeepAlivePeriod = 17;
                assert.equal(/"hKeepAlivePeriod"\s*:\s*([0-9]+)/.exec(rawLinkJSON())?.[1], '17', 'later edit shadowed');
            });
        }
    }
    test(`followup numeric defaults ${protocol}`, () => {
        const inbound = followupInbound(protocol, '"sessionPlacement":"header","uplinkChunkSize":0.0,' +
            '"scMaxEachPostBytes":1e6,"scMinPostsIntervalMs":-0.00', false);
        assertFields(linkFields(protocol, inboundLink(inbound)).extra, {
            sessionPlacement: 'header', sessionIDPlacement: 'header',
        });
    });
}

test('XHTTP client aliases are not exported on a WS link', () => {
    const inbound = panelInboundFromStream('vless', JSON.stringify({
        network: 'ws', security: 'none', wsSettings: { path: '/fixture' },
        realitySettings: { target: 'unused.invalid:443', shortIds: [] },
        xhttpSettings: { ...routing, sessionPlacement: 'header', sessionKey: 'X-Fixture' },
    }));
    const { fields } = linkFields('vless', inboundLink(inbound));
    assert.equal(fields.type, 'ws');
    assert.ok(!Object.hasOwn(fields, 'extra'), 'inactive XHTTP settings changed a WS link');
});
