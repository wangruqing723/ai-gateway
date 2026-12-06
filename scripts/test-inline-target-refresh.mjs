import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';
import test from 'node:test';

const src = new URL('../cmd/gateway/web/src/', import.meta.url);
const template = readFileSync(new URL('index.template.html', src), 'utf8');
const routes = readFileSync(new URL('app/12-routes.js.part', src), 'utf8');

// 从实际模板取点击绑定，避免只测加载函数而漏掉仍绑定旧行为的按钮。
test('列表候选放大镜在下拉展开或关闭时均刷新已保存的提供商', async () => {
    const buttons = [...template.matchAll(/<input id="inline-model-input"[^>]*placeholder="上游模型名"[^>]*>\s*<button[^>]*?@click="([^"]+)"/g)];
    assert.equal(buttons.length, 2);
    for (const [, click] of buttons) {
        const app = Function(`return ({${routes}})`)();
        const calls = [];
        Object.assign(app, {
            inlineModel: { routeIndex: 0, targetIndex: 0, open: true, models: ['旧模型'], value: '手填值', token: 1 },
            inlineModelProvider: () => 'p', positionInlineList() {},
            async fetchModelsFor(provider, refresh, signal, savedOnly) {
                calls.push([provider, refresh, savedOnly]);
                return { models: ['新模型'], message: '' };
            }
        });
        for (const open of [true, false]) {
            app.inlineModel.open = open;
            await Function(`with (this) { return ${click}; }`).call(app);
            assert.deepEqual(calls.pop(), ['p', true, true]);
            assert.equal(app.inlineModel.open, true);
            assert.deepEqual(app.inlineModel.models, ['新模型']);
            assert.equal(app.inlineModel.value, '手填值');
        }
    }
});

function createApp() {
    const dir = new URL('app/', src);
    const parts = readdirSync(dir).filter(name => name.endsWith('.js.part')).sort()
        .map(name => readFileSync(new URL(name, dir), 'utf8')).join('\n');
    const app = Function(`return ({${parts}})`)();
    Object.assign(app, { openRouteDrawer() {}, showStatus(message) { this.lastStatus = message; },
        snapshotConfig() {}, async persistConfig() { return true; }, scrollOptionIntoView() {} });
    return app;
}

test('候选协议加载、复制、保存、载荷与预览保留单元素覆盖，清空后继承', async () => {
    const app = createApp();
    for (const format of ['anthropic', 'openai', 'openai-responses', 'gemini']) {
        app.config = app.normalizeConfig({ providers: { p: { format: 'anthropic' } }, routes: [{
            match: '*', maxTokens: 9000, targets: [{ provider: 'p', model: 'm', format, maxTokens: 8000 }]
        }] });
        app.editRoute(0);
        assert.equal(app.routeForm.targets[0].format, format);
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets[0].format, format);
        assert.equal(app.config.routes[0].maxTokens, 9000);
        assert.equal(app.config.routes[0].targets[0].maxTokens, 8000);
        assert.equal(app.configPayload().routes[0].targets[0].format, format);
        assert.match(app.routesYaml(), new RegExp(`format: ${format}`));
        app.duplicateRoute(0);
        app.routeForm.match = 'copy';
        await app.saveRoute();
        assert.equal(app.config.routes[1].targets[0].format, format);
        app.editRoute(0);
        app.routeForm.targets[0].format = '';
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets, undefined);
        assert.equal(app.config.routes[0].format, undefined);
    }
});

test('OAuth 候选拒绝非 Responses 协议，不静默清除覆盖', async () => {
    const app = createApp();
    app.config = app.normalizeConfig({ providers: { p: { format: 'openai-responses', authType: 'chatgptOAuth' } },
        routes: [{ match: '*', targets: [{ provider: 'p', model: 'm', format: 'gemini' }] }] });
    app.editRoute(0);
    await app.saveRoute();
    assert.match(app.lastStatus, /OAuth/);
    assert.equal(app.routeForm.targets[0].format, 'gemini');
});

test('候选目录 GET 使用草稿协议及保存连接，协议缓存隔离，Provider 默认刷新保持 POST', async () => {
    const app = createApp();
    const saved = { format: 'anthropic', baseUrl: 'https://saved.invalid' };
    app._debugConfigSnapshot = { providers: { p: saved } };
    app.config = { providers: { p: { ...saved, baseUrl: 'https://draft.invalid' } } };
    app.isDirty = () => true;
    const cache = new Map();
    app.readModelCache = key => cache.get(key);
    app.writeModelCache = (key, value) => cache.set(key, value);
    const originalFetch = globalThis.fetch;
    const calls = [];
    globalThis.fetch = async (url, options) => {
        calls.push([url, options]);
        return { ok: true, json: async () => ({ models: [url] }) };
    };
    try {
        await app.fetchModelsFor('p', true, undefined, true, 'gemini');
        await app.fetchModelsFor('p', false, undefined, true, 'openai');
        assert.equal(calls.length, 2);
        assert.match(calls[0][0], /provider=p&format=gemini&inheritProviderHeaders=false$/);
        assert.equal(calls[0][1].method, undefined);
        assert.equal(cache.size, 2);
        assert.ok([...cache.keys()].every(key => key.includes('https://saved.invalid')));
        app.isDirty = () => false;
        await app.fetchModelsFor('p', true);
        assert.equal(calls[2][0], '/api/providers/models/refresh');
        assert.equal(calls[2][1].method, 'POST');
    } finally { globalThis.fetch = originalFetch; }
});

test('切换候选协议隔离在途结果、加载与错误状态', async () => {
    const app = createApp();
    app.config = { providers: { p: { format: 'anthropic' } } };
    app._debugConfigSnapshot = structuredClone(app.config);
    app.routeForm = { targets: [{ _id: 1, provider: 'p', model: '手填', format: 'gemini' }] };
    const pending = [];
    app.fetchModelsFor = (...args) => new Promise(resolve => pending.push({ args, resolve }));
    const old = app.openModelPicker('t:1', 'p', '手填');
    app.routeForm.targets[0].format = 'openai';
    app.onRouteTargetFormatChange(0);
    const current = app.openModelPicker('t:1', 'p', '手填');
    assert.equal(pending[0].args[4], 'gemini');
    assert.equal(pending[1].args[4], 'openai');
    pending[1].resolve({ models: ['新模型'], message: '新协议' });
    await current;
    pending[0].resolve({ models: ['旧模型'], message: '旧错误' });
    await old;
    assert.deepEqual(app.modelPicker.models, ['新模型']);
    assert.equal(app.modelPicker.message, '新协议');
    assert.equal(app.modelPicker.loading, false);
    assert.equal(app.routeForm.targets[0].model, '手填');
});

 test('继承开关往返保留且不会折叠单候选', async () => {
    const app = createApp();
    app.config = app.normalizeConfig({ providers: { p: { format: 'anthropic' } }, routes: [{match: '*', targets: [{provider: 'p', model: 'm', format: 'gemini', inheritProviderHeaders: true, inheritProviderBody: true}]}] });
    app.editRoute(0);
    assert.equal(app.routeForm.targets[0].inheritProviderHeaders, true);
    app.routeForm.targets[0].format = '';
    await app.saveRoute();
    assert.equal(app.configPayload().routes[0].targets[0].inheritProviderBody, true);
    assert.match(app.routesYaml(), /inheritProviderHeaders: true/);
    app.duplicateRoute(0);
    assert.equal(app.routeForm.targets[0].inheritProviderHeaders, true);
 });
 test('头继承开关隔离缓存与迟到响应', async () => {
    const app = createApp();
    app.config = {providers: {p: {format: 'anthropic'}}};
    app._debugConfigSnapshot = structuredClone(app.config);
    app.routeForm = {targets: [{_id: 1, provider: 'p', format: 'gemini'}]};
    const pending = [];
    app.fetchModelsFor = (...args) => new Promise(resolve => pending.push({args, resolve}));
    const old = app.openModelPicker('t:1', 'p', 'm');
    app.routeForm.targets[0].inheritProviderHeaders = true;
    app.onRouteTargetFormatChange(0);
    const current = app.openModelPicker('t:1', 'p', 'm');
    assert.equal(pending[0].args[5], false);
    assert.equal(pending[1].args[5], true);
    pending[1].resolve({models: ['new'], message: ''}); await current;
    pending[0].resolve({models: ['old'], message: '旧错误'}); await old;
    assert.deepEqual(app.modelPicker.models, ['new']);
 });
