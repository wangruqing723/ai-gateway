import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';
import test from 'node:test';

const src = new URL('../cmd/gateway/web/src/', import.meta.url);
const template = readFileSync(new URL('index.template.html', src), 'utf8');
const routes = readFileSync(new URL('app/12-routes.js.part', src), 'utf8');

// 从实际模板取点击绑定，避免只测加载函数而漏掉仍绑定旧行为的按钮。
test('列表候选放大镜在下拉展开或关闭时均刷新已保存的提供商', async () => {
    const buttons = [...template.matchAll(/<input id="inline-model-input"[^>]*placeholder="上游模型名"[^>]*>\s*<button[^>]*?@click="([^"]+)"/g)];
    // 候选列表已统一为一处输入框；旧的双入口数量断言与现有模板不符。
    assert.equal(buttons.length, 1);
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
        async persistConfig() { return true; }, scrollOptionIntoView() {} });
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

test('强制非流式仅规范化布尔 true，默认关闭且不物化 false', () => {
    const app = createApp();
    assert.equal(app.candidatePopover.disableStream, false);
    assert.equal(app.routeForm.targets[0].disableStream, false);
    for (const value of [undefined, false, true, 'true', 1]) {
        for (const field of ['disableStream', 'DisableStream']) {
            app.config = app.normalizeConfig({ providers: { p: {} }, routes: [{ match: '*', targets: [{ provider: 'p', model: 'm', [field]: value }] }] });
            const target = app.config.routes[0].targets[0];
            assert.equal(target.disableStream, value === true ? true : undefined);
            assert.equal(app.configPayload().routes[0].targets[0].disableStream, value === true ? true : undefined);
            assert.equal(app.routesYaml().includes('disableStream: true'), value === true);
            assert.doesNotMatch(app.routesYaml(), /disableStream: false/);
        }
    }
    app.addRoute();
    assert.equal(app.routeForm.targets[0].disableStream, false);
    app.addRouteTarget();
    assert.equal(app.routeForm.targets[1].disableStream, false);
});

test('新建路由可启用强制非流式且不影响其他候选默认值', async () => {
    const app = createApp();
    app.config = app.normalizeConfig({ providers: { p: {} }, routes: [] });
    app.addRoute();
    app.routeForm.match = 'new-*';
    app.routeForm.targets[0].model = 'm';
    app.routeForm.targets[0].disableStream = true;
    app.addRouteTarget();
    app.routeForm.targets[1].model = 'other';
    await app.saveRoute();
    assert.equal(app.config.routes[0].targets[0].disableStream, true);
    assert.equal(app.config.routes[0].targets[1].disableStream, undefined);
    assert.equal(app.configPayload().routes[0].targets[0].disableStream, true);
});

test('强制非流式完整编辑、复制、保存、载荷及预览保留单候选与多候选配置', async () => {
    const app = createApp();
    for (const count of [1, 2]) {
        app.config = app.normalizeConfig({ providers: { p: {} }, routes: [{
            match: '*', maxTokens: 9000, contextWindow: 120000, timeoutMode: 'client',
            localRetry: { mode: 'untilDisconnect', intervalMs: 1000 }, extraBody: { route: true },
            targets: Array.from({ length: count }, (_, index) => ({
                provider: 'p', model: 'm' + index, disableStream: index === 0,
                maxTokens: 8000, contextWindow: 100000, timeoutMode: 'global',
                localRetry: { mode: 'limited', maxRetries: 0 }, extraBody: { target: index }
            }))
        }] });
        app.editRoute(0);
        assert.equal(app.routeForm.targets[0].disableStream, true);
        assert.equal(app.targetLimitCount(0), 6);
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets.length, count, '非流式候选不能被扁平化而丢失字段');
        assert.equal(app.config.routes[0].targets[0].disableStream, true);
        assert.equal(app.config.routes[0].maxTokens, 9000);
        assert.equal(app.config.routes[0].targets[0].maxTokens, 8000);
        assert.deepEqual(app.configPayload().routes, app.config.routes);
        assert.match(app.fullConfigPreview(), /disableStream: true/);
        assert.equal(app.routeListTargetOverrideCount(app.config.routes[0], 0), 6);
        assert.match(app.routeListTargetOverrideTitle(app.config.routes[0], 0), /强制非流式/);
        if (count === 2) assert.equal(app.config.routes[0].targets[1].disableStream, undefined);

        app.duplicateRoute(0);
        assert.equal(app.routeForm.targets[0].disableStream, true);
        app.routeForm.match = 'copy';
        await app.saveRoute();
        assert.equal(app.config.routes[1].targets[0].disableStream, true);

        app.editRoute(0);
        app.routeForm.targets[0].disableStream = false;
        await app.saveRoute();
        if (count === 1) {
            assert.equal(app.config.routes[0].targets, undefined, '关闭后可恢复扁平形态');
            assert.equal(app.config.routes[0].maxTokens, 8000, '既有单候选覆盖折叠语义保持不变');
        } else {
            assert.equal(app.config.routes[0].targets[0].disableStream, undefined);
        }
    }
});

async function withCandidatePopover(callback) {
    const previous = { document: globalThis.document, window: globalThis.window };
    globalThis.document = { activeElement: null, querySelector: () => null, getElementById: () => null };
    globalThis.window = { addEventListener() {}, removeEventListener() {} };
    try {
        const app = createApp();
        app.$nextTick = (fn) => fn?.();
        app.config = app.normalizeConfig({ providers: { p: {}, oauth: { format: 'openai-responses', authType: 'chatgptOAuth' } },
            routes: [{ match: '*', provider: 'p', model: 'm', maxTokens: 9000, localRetry: { maxRetries: 3 } }] });
        await callback(app);
    } finally {
        if (previous.document === undefined) delete globalThis.document;
        else globalThis.document = previous.document;
        if (previous.window === undefined) delete globalThis.window;
        else globalThis.window = previous.window;
    }
}

test('故障转移次数和各候选添加入口均允许超过 6', async () => {
    const input = template.match(/<input[^>]*x-model\.number="config\.failover\.maxAttempts"[^>]*>/)?.[0];
    assert.match(input, /min="1"/);
    assert.doesNotMatch(input, /\bmax=/);
    assert.doesNotMatch(template + routes, /maxRouteTargets/);
    await withCandidatePopover(async (app) => {
        app.config.failover = app.normalizeFailover({ enabled: true, maxAttempts: 100 });
        assert.equal(app.configPayload().failover.maxAttempts, 100);
        assert.match(app.failoverYaml(), /maxAttempts: 100/);
        app.editRoute(0);
        for (let i = 1; i < 8; i++) {
            app.addRouteTarget();
            assert.equal(app.routeForm.targets[i].enabled, true);
            app.routeForm.targets[i].model = 'm' + i;
        }
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets.length, 8);
        app.startInlineCandidateAdd(0);
        assert.equal(app.candidatePopover.enabled, true);
        app.candidatePopover.model = 'm8';
        app.candidatePopover.enabled = false;
        await app.commitCandidatePopover();
        Object.assign(app.inlineModel, { routeIndex: 0, targetIndex: 'new', provider: 'p', value: 'm9' });
        await app.commitInlineModel();
        const targets = app.configPayload().routes[0].targets;
        assert.equal(targets.length, 10);
        assert.equal(targets[8].enabled, false);
        assert.equal(targets[9].enabled, undefined);
    });
});

test('候选仅保留布尔 false，禁用单候选在编辑、复制和预览时保留 targets', async () => {
    const app = createApp();
    for (const field of ['enabled', 'Enabled']) {
        for (const value of [true, 'false', undefined, false]) {
            app.config = app.normalizeConfig({ providers: { p: {} }, routes: [{
                match: '*', targets: [{ provider: 'p', model: 'm', [field]: value }]
            }] });
            const target = app.config.routes[0].targets[0];
            assert.equal(Object.hasOwn(target, 'enabled'), value === false);
            assert.equal(app.routeTargetEnabled(target), value !== false);
            assert.equal(app.routesYaml().includes('        enabled: false'), value === false);
            assert.doesNotMatch(app.routesYaml(), /enabled: true/);
        }
    }
    app.editRoute(0);
    assert.equal(app.routeForm.targets[0].enabled, false);
    await app.saveRoute();
    assert.equal(app.configPayload().routes[0].targets[0].enabled, false);
    assert.equal(app.config.routes[0].provider, undefined);
    assert.equal(app.config.routes[0].enabled, undefined);
    app.duplicateRoute(0);
    app.routeForm.match = 'copy';
    await app.saveRoute();
    assert.equal(app.config.routes[1].targets[0].enabled, false);
    app.editRoute(0);
    app.routeForm.targets[0].enabled = true;
    await app.saveRoute();
    assert.equal(app.config.routes[0].provider, 'p');
    assert.equal(app.config.routes[0].targets, undefined);
});

test('候选列表一键启停保留覆盖，保存失败回滚，扁平路由不触发保存', async () => {
    const app = createApp();
    app.config = app.normalizeConfig({ providers: { p: {} }, routes: [
        { match: 'x', targets: [{ provider: 'p', model: 'm', timeoutMode: 'client', extraBody: { custom: true } }] },
        { match: '*', provider: 'p', model: 'm' }
    ] });
    const saved = [];
    app.persistConfig = async () => {
        saved.push(structuredClone(app.configPayload().routes[0].targets[0]));
        return saved.length < 3;
    };
    await app.toggleRouteTargetEnabled(1, 0);
    assert.equal(saved.length, 0);
    await app.toggleRouteTargetEnabled(0, 0);
    assert.equal(saved[0].enabled, false);
    assert.equal(saved[0].timeoutMode, 'client');
    await app.toggleRouteTargetEnabled(0, 0);
    assert.equal(Object.hasOwn(saved[1], 'enabled'), false);
    await app.toggleRouteTargetEnabled(0, 0);
    assert.equal(saved[2].enabled, false);
    assert.equal(app.config.routes[0].targets[0].enabled, undefined);
    assert.deepEqual(app.config.routes[0].targets[0].extraBody, { custom: true });
});

test('快捷编辑的候选启停独立于路由启停，停用单目标时升格并保留重试设置', async () => {
    await withCandidatePopover(async (app) => {
        const route = app.config.routes[0];
        route.enabled = false;
        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.enabled, true);
        assert.equal(app.candidatePopoverDirty(), false);
        app.candidatePopover.enabled = false;
        assert.equal(app.candidatePopoverDirty(), true);
        await app.commitCandidatePopover();
        assert.equal(route.enabled, false);
        assert.equal(route.provider, undefined);
        assert.equal(route.targets[0].enabled, false);
        assert.equal(route.targets[0].localRetry.maxRetries, 3);
        assert.equal(app.candidatePopover.enabled, true);
        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.enabled, false);
        app.candidatePopover.enabled = true;
        await app.commitCandidatePopover();
        assert.equal(Object.hasOwn(route.targets[0], 'enabled'), false);
        assert.equal(route.enabled, false);
    });
});

test('匹配摘要和调试下拉分别按草稿和保存快照判断候选、Provider 禁用', () => {
    const app = createApp();
    app.config = app.normalizeConfig({ providers: { p: {}, off: { enabled: false } }, routes: [{
        match: '*', targets: [
            { provider: 'p', model: 'm1', enabled: false },
            { provider: 'off', model: 'm2' },
            { provider: 'p', model: 'm3' }
        ]
    }] });
    app.routeTesterQuery = 'test';
    const route = app.config.routes[0];
    assert.equal(app.matchedTargetInfo().model, 'm3');
    assert.equal(app.matchedTargetInfo().activeTargetCount, 1);
    assert.match(app.routeTargetClass(route, 0, 0), /opacity-55/);
    assert.match(app.routeTargetClass(route, 0, 2), /border-good/);
    app._debugConfigSnapshot = structuredClone(app.config);
    app.debugRouteIndex = 0;
    route.targets[2].enabled = false;
    assert.match(app.routeStrategySummary(), /均已禁用/);
    app.config.providers.off.enabled = true;
    assert.deepEqual(app.debugSelectedTargets().map((t, i) => app.debugTargetLabel(t, i)),
        ['#1 · p / m1（已禁用）', '#2 · off / m2（已禁用）', '#3 · p / m3']);
    assert.match(template, /x-text="debugTargetLabel\(target, index\)"/);
    assert.match(template, /x-model="candidatePopover.enabled"/);
    assert.match(template, /x-model="target.enabled"/);
    assert.match(template, /@click.stop="toggleRouteTargetEnabled\(index, ti\)"/);
});

test('非流式快捷编辑可升格扁平候选、识别脏状态、重新打开并清除覆盖', async () => {
    await withCandidatePopover(async (app) => {
        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.disableStream, false);
        assert.equal(app.candidatePopoverDirty(), false);
        app.candidatePopover.disableStream = true;
        assert.equal(app.candidatePopoverDirty(), true);
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].provider, undefined);
        assert.equal(app.config.routes[0].targets[0].disableStream, true);
        assert.equal(app.config.routes[0].targets[0].format, undefined, '只启用非流式不物化空协议');
        assert.equal(app.config.routes[0].targets[0].localRetry.maxRetries, 3);
        assert.equal(app.config.routes[0].maxTokens, 9000);
        assert.equal(app.candidatePopover.routeIndex, -1);
        assert.equal(app.candidatePopover.disableStream, false, '关闭时重置开关');
        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.disableStream, true);
        app.candidatePopover.disableStream = false;
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[0].disableStream, undefined);
        assert.doesNotMatch(app.routesYaml(), /disableStream:/);
    });
});

test('快捷新增与编辑候选保留各自的非流式值及未展示覆盖', async () => {
    await withCandidatePopover(async (app) => {
        app.openCandidatePopover(0, 'new');
        assert.equal(app.candidatePopover.disableStream, false);
        app.candidatePopover.model = 'second';
        app.candidatePopover.disableStream = true;
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[0].disableStream, undefined);
        assert.equal(app.config.routes[0].targets[1].disableStream, true);
        app.config.routes[0].targets[1].extraBody = { preserved: true };
        app.config.routes[0].targets[1].contextWindow = 100000;
        app.openCandidatePopover(0, 1);
        app.candidatePopover.model = 'renamed';
        await app.commitCandidatePopover();
        assert.equal(app.configPayload().routes[0].targets[1].disableStream, true);
        assert.deepEqual(app.config.routes[0].targets[1].extraBody, { preserved: true });
        assert.equal(app.config.routes[0].targets[1].contextWindow, 100000);
        app.openCandidatePopover(0, 'new');
        app.candidatePopover.model = 'third';
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[1].disableStream, true, '新增不能抹掉已有候选开关');
        assert.equal(app.config.routes[0].targets[2].disableStream, undefined);
    });
});

test('切换 OAuth 清除强制非流式，完整与快捷保存均兜底省略不兼容值', async () => {
    await withCandidatePopover(async (app) => {
        app.editRoute(0);
        const target = app.routeForm.targets[0];
        target.disableStream = true;
        target.provider = 'oauth';
        app.onRouteTargetProviderChange(0);
        assert.equal(target.disableStream, false);
        target.disableStream = true;
        await app.saveRoute();
        assert.equal(app.config.routes[0].provider, 'oauth');
        assert.equal(app.config.routes[0].targets, undefined);

        app.openCandidatePopover(0, 0);
        app.candidatePopover.provider = 'p';
        app.candidatePopover.disableStream = true;
        app.candidatePopover.provider = 'oauth';
        app.onCandidatePopoverProviderChange();
        assert.equal(app.candidatePopover.disableStream, false);
        app.candidatePopover.disableStream = true;
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets, undefined);
        assert.doesNotMatch(app.routesYaml(), /disableStream:/);
    });
});

test('非流式界面绑定双入口开关与 OAuth 禁用状态，并提供候选摘要', () => {
    for (const model of ['target', 'candidatePopover']) {
        const index = template.indexOf(`x-model="${model}.disableStream"`);
        assert.ok(index >= 0, `${model} 开关存在`);
        const input = template.slice(template.lastIndexOf('<input', index), template.indexOf('>', index) + 1);
        assert.ok(input.includes('type="checkbox"'));
        const info = model === 'target' ? 'targetFormatInfo(target)' : 'candidatePopoverFormatInfo()';
        assert.ok(input.includes(`:disabled="loading || ${info}.oauth"`));
        assert.ok(input.includes('aria-describedby='));
    }
    assert.ok(template.includes('x-show="target.disableStream === true"'));
    assert.ok(template.includes('>非流式</span>'));
    assert.match(template, /ChatGPT OAuth 上游只支持流式，不能启用此项/);
    assert.match(template, /客户端请求流式时仍合成为 SSE 回写/);
});

test('合并工具增量仅规范化布尔 true，默认关闭且不物化 false', () => {
    const app = createApp();
    assert.equal(app.candidatePopover.mergeToolAdditions, false);
    assert.equal(app.routeForm.targets[0].mergeToolAdditions, false);
    for (const value of [undefined, false, true, 'true', 1]) {
        for (const field of ['mergeToolAdditions', 'MergeToolAdditions']) {
            app.config = app.normalizeConfig({ providers: { p: {} }, routes: [{ match: '*', targets: [{ provider: 'p', model: 'm', [field]: value }] }] });
            const target = app.config.routes[0].targets[0];
            assert.equal(target.mergeToolAdditions, value === true ? true : undefined);
            assert.equal(app.configPayload().routes[0].targets[0].mergeToolAdditions, value === true ? true : undefined);
            assert.equal(app.routesYaml().includes('mergeToolAdditions: true'), value === true);
            assert.doesNotMatch(app.routesYaml(), /mergeToolAdditions: false/);
        }
    }
    app.addRoute();
    assert.equal(app.routeForm.targets[0].mergeToolAdditions, false);
    app.addRouteTarget();
    assert.equal(app.routeForm.targets[1].mergeToolAdditions, false);
});

test('新建路由可启用合并工具增量且不影响其他候选默认值', async () => {
    const app = createApp();
    app.config = app.normalizeConfig({ providers: { p: {} }, routes: [] });
    app.addRoute();
    app.routeForm.match = 'new-*';
    app.routeForm.targets[0].model = 'm';
    app.routeForm.targets[0].mergeToolAdditions = true;
    app.addRouteTarget();
    app.routeForm.targets[1].model = 'other';
    await app.saveRoute();
    assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, true);
    assert.equal(app.config.routes[0].targets[1].mergeToolAdditions, undefined);
    assert.equal(app.configPayload().routes[0].targets[0].mergeToolAdditions, true);
});

test('合并工具增量完整编辑、复制、保存、载荷及预览保留单候选与多候选配置', async () => {
    const app = createApp();
    for (const count of [1, 2]) {
        app.config = app.normalizeConfig({ providers: { p: {} }, routes: [{
            match: '*', maxTokens: 9000, contextWindow: 120000, timeoutMode: 'client',
            localRetry: { mode: 'untilDisconnect', intervalMs: 1000 }, extraBody: { route: true },
            targets: Array.from({ length: count }, (_, index) => ({
                provider: 'p', model: 'm' + index, mergeToolAdditions: index === 0,
                disableStream: index === 0,
                maxTokens: 8000, contextWindow: 100000, timeoutMode: 'global',
                localRetry: { mode: 'limited', maxRetries: 0 }, extraBody: { target: index }
            }))
        }] });
        app.editRoute(0);
        assert.equal(app.routeForm.targets[0].mergeToolAdditions, true);
        assert.equal(app.targetLimitCount(0), 7);
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets.length, count, '合并工具增量候选不能被扁平化而丢失字段');
        assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, true);
        assert.equal(app.config.routes[0].maxTokens, 9000);
        assert.equal(app.config.routes[0].targets[0].maxTokens, 8000);
        assert.deepEqual(app.configPayload().routes, app.config.routes);
        assert.match(app.fullConfigPreview(), /mergeToolAdditions: true/);
        assert.equal(app.routeListTargetOverrideCount(app.config.routes[0], 0), 7);
        assert.match(app.routeListTargetOverrideTitle(app.config.routes[0], 0), /合并工具增量/);
        if (count === 2) assert.equal(app.config.routes[0].targets[1].mergeToolAdditions, undefined);

        app.duplicateRoute(0);
        assert.equal(app.routeForm.targets[0].mergeToolAdditions, true);
        app.routeForm.match = 'copy';
        await app.saveRoute();
        assert.equal(app.config.routes[1].targets[0].mergeToolAdditions, true);

        app.editRoute(0);
        app.routeForm.targets[0].mergeToolAdditions = false;
        await app.saveRoute();
        if (count === 1) {
            assert.equal(app.config.routes[0].targets[0]?.mergeToolAdditions, undefined, '关闭后不保留合并工具字段');
        } else {
            assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, undefined);
        }
    }
    // 单独验证单候选启用合并工具增量时不会被扁平化，关闭后可恢复扁平形态。
    app.config = app.normalizeConfig({ providers: { p: {} }, routes: [{
        match: 'single-merge', targets: [{ provider: 'p', model: 'm', mergeToolAdditions: true }]
    }] });
    app.editRoute(0);
    await app.saveRoute();
    assert.equal(app.config.routes[0].targets.length, 1, '单候选启用合并工具增量必须保留 targets 形态');
    assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, true);
    app.editRoute(0);
    app.routeForm.targets[0].mergeToolAdditions = false;
    await app.saveRoute();
    assert.equal(app.config.routes[0].targets, undefined, '关闭合并工具增量后恢复扁平单候选');
    assert.equal(app.config.routes[0].provider, 'p');
});

test('合并工具增量快捷编辑可升格扁平候选、识别脏状态、重新打开并清除覆盖', async () => {
    await withCandidatePopover(async (app) => {
        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.mergeToolAdditions, false);
        assert.equal(app.candidatePopoverDirty(), false);
        app.candidatePopover.mergeToolAdditions = true;
        assert.equal(app.candidatePopoverDirty(), true);
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].provider, undefined);
        assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, true);
        assert.equal(app.config.routes[0].targets[0].format, undefined, '只启用合并工具增量不物化空协议');
        assert.equal(app.config.routes[0].targets[0].localRetry.maxRetries, 3);
        assert.equal(app.config.routes[0].maxTokens, 9000);
        assert.equal(app.candidatePopover.routeIndex, -1);
        assert.equal(app.candidatePopover.mergeToolAdditions, false, '关闭时重置开关');
        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.mergeToolAdditions, true);
        app.candidatePopover.mergeToolAdditions = false;
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, undefined);
        assert.doesNotMatch(app.routesYaml(), /mergeToolAdditions:/);
    });
});

test('快捷新增与编辑候选保留各自的合并工具增量值及未展示覆盖', async () => {
    await withCandidatePopover(async (app) => {
        app.openCandidatePopover(0, 'new');
        assert.equal(app.candidatePopover.mergeToolAdditions, false);
        app.candidatePopover.model = 'second';
        app.candidatePopover.mergeToolAdditions = true;
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, undefined);
        assert.equal(app.config.routes[0].targets[1].mergeToolAdditions, true);
        app.config.routes[0].targets[1].extraBody = { preserved: true };
        app.config.routes[0].targets[1].contextWindow = 100000;
        app.openCandidatePopover(0, 1);
        app.candidatePopover.model = 'renamed';
        await app.commitCandidatePopover();
        assert.equal(app.configPayload().routes[0].targets[1].mergeToolAdditions, true);
        assert.deepEqual(app.config.routes[0].targets[1].extraBody, { preserved: true });
        assert.equal(app.config.routes[0].targets[1].contextWindow, 100000);
        app.openCandidatePopover(0, 'new');
        app.candidatePopover.model = 'third';
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[1].mergeToolAdditions, true, '新增不能抹掉已有候选开关');
        assert.equal(app.config.routes[0].targets[2].mergeToolAdditions, undefined);
    });
});

test('切到非 anthropic 提供商或覆盖格式清除合并工具增量，保存时兜底省略', async () => {
    await withCandidatePopover(async (app) => {
        app.config = app.normalizeConfig({ providers: { p: {}, o: { format: 'openai' } },
            routes: [{ match: '*', provider: 'p', model: 'm' }] });
        app.editRoute(0);
        const target = app.routeForm.targets[0];
        target.mergeToolAdditions = true;
        target.format = 'openai';
        app.onRouteTargetFormatChange(0);
        assert.equal(target.mergeToolAdditions, false);
        target.mergeToolAdditions = true;
        target.format = '';
        target.provider = 'o';
        app.onRouteTargetProviderChange(0);
        assert.equal(target.mergeToolAdditions, false, '切换非 anthropic 提供商自动清零');
        target.mergeToolAdditions = true;
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets?.[0]?.mergeToolAdditions, undefined);

        app.editRoute(0);
        app.routeForm.targets[0].provider = 'p';
        app.routeForm.targets[0].mergeToolAdditions = true;
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, true);

        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.mergeToolAdditions, true);
        app.candidatePopover.format = 'openai';
        app.onCandidatePopoverFormatChange();
        assert.equal(app.candidatePopover.mergeToolAdditions, false, '覆盖格式为非 anthropic 自动清零');
        app.candidatePopover.mergeToolAdditions = true;
        app.candidatePopover.provider = 'o';
        app.candidatePopover.format = '';
        app.onCandidatePopoverProviderChange();
        assert.equal(app.candidatePopover.mergeToolAdditions, false, '切换非 anthropic 提供商自动清零');
        app.candidatePopover.mergeToolAdditions = true;
        app.candidatePopover.provider = 'p';
        app.candidatePopover.format = 'openai';
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[0].mergeToolAdditions, undefined, '快捷保存兜底省略非 anthropic 的勾选值');
    });
});

test('合并工具增量界面绑定双入口开关、anthropic 限定禁用状态并提供摘要与徽章', () => {
    for (const model of ['target', 'candidatePopover']) {
        const index = template.indexOf(`x-model="${model}.mergeToolAdditions"`);
        assert.ok(index >= 0, `${model} 开关存在`);
        const input = template.slice(template.lastIndexOf('<input', index), template.indexOf('>', index) + 1);
        assert.ok(input.includes('type="checkbox"'));
        const info = model === 'target' ? 'targetFormatInfo(target)' : 'candidatePopoverFormatInfo()';
        assert.ok(input.includes(`:disabled="loading || ${info}.effective !== 'anthropic'"`));
        assert.ok(input.includes('aria-describedby='));
    }
    assert.ok(template.includes('x-show="target.mergeToolAdditions === true && !isInlineModel(index, ti)"'));
    assert.ok(template.includes('x-show="target.mergeToolAdditions === true"'));
    assert.ok(template.includes('>合并工具</span>'));
    assert.match(template, /仅有效上游协议为 anthropic 时可启用此项/);
    assert.match(template, /tool_addition 合并激活到顶层 tools 并移除对应块/);
    assert.ok(template.includes("id=\"'route-target-merge-tool-additions-' + ti\""));
    assert.ok(template.includes('id="candidate-popover-merge-tool-additions"'));
});

test('历史推理密文：提供商默认保留，三档编辑、复制、保存及预览一致', async () => {
    const app = createApp();
    app.openProviderDrawer = () => {};
    app.config = app.normalizeConfig({ providers: { p: { baseUrl: 'https://example.invalid', format: 'anthropic' } } });
    app.addProvider();
    assert.equal(app.providerForm.encryptedContentPolicy, 'preserve');
    assert.equal(app.configPayload().providers.p.encryptedContentPolicy, undefined);
    await app.editProvider('p');
    const before = app.providerAdvancedCount();
    for (const policy of ['smart', 'strip', 'preserve']) {
        app.providerForm.encryptedContentPolicy = policy;
        assert.equal(app.providerAdvancedCount(), before + Number(policy !== 'preserve'));
        await app.saveProvider();
        const saved = app.configPayload().providers.p;
        assert.equal(saved.stripEncryptedContent, undefined);
        assert.equal(saved.encryptedContentPolicy, policy === 'preserve' ? undefined : policy);
        if (policy === 'preserve') assert.doesNotMatch(app.providersYaml(), /encryptedContentPolicy/);
        else assert.match(app.providersYaml(), new RegExp(`encryptedContentPolicy: ${policy}`));
        app.duplicateProvider('p');
        assert.equal(app.providerForm.encryptedContentPolicy, policy);
        await app.editProvider('p');
        assert.equal(app.providerForm.encryptedContentPolicy, policy);
    }
    assert.ok(template.includes('x-model="providerForm.encryptedContentPolicy"'));
});

test('历史推理密文：旧开关兼容，候选显式保留不等同继承，快捷编辑能恢复继承', async () => {
    await withCandidatePopover(async (app) => {
        app.config = app.normalizeConfig({
            providers: { p: { format: 'openai-responses', stripEncryptedContent: true } },
            routes: [{ match: '*', targets: [{ provider: 'p', model: 'm', stripEncryptedContent: false }] }]
        });
        app.editRoute(0);
        const target = app.routeForm.targets[0];
        assert.equal(target.encryptedContentPolicy, 'preserve');
        assert.equal(app.encryptedContentInheritedLabel(target), '继承提供商（始终移除）');
        assert.equal(app.targetLimitCount(0), 1);
        await app.saveRoute();
        assert.equal(app.configPayload().routes[0].targets[0].encryptedContentPolicy, 'preserve');
        assert.match(app.routesYaml(), /encryptedContentPolicy: preserve/);
        assert.doesNotMatch(JSON.stringify(app.configPayload()), /stripEncryptedContent/);
        app.editRoute(0);
        app.routeForm.targets[0].encryptedContentPolicy = '';
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets, undefined);
        assert.doesNotMatch(app.routesYaml(), /encryptedContentPolicy/);
        for (const [policy, label] of [['smart', '智能移除'], ['preserve', '始终保留'], ['strip', '始终移除'], ['', '']]) {
            app.openCandidatePopover(0, 0);
            assert.equal(app.candidatePopover.encryptedContentPolicy, app.config.routes[0].targets?.[0].encryptedContentPolicy || '');
            app.candidatePopover.encryptedContentPolicy = policy;
            assert.equal(app.candidatePopoverDirty(), true);
            await app.commitCandidatePopover();
            const route = app.config.routes[0];
            assert.equal(route.targets[0].encryptedContentPolicy, policy || undefined);
            assert.equal(app.routeListTargetOverrideCount(route, 0), Number(!!policy));
            if (policy) assert.ok(app.routeListTargetOverrideTitle(route, 0).includes(`历史推理密文: ${label}`));
        }
    });
    for (const model of ['target', 'candidatePopover']) {
        assert.ok(template.includes(`x-model="${model}.encryptedContentPolicy"`));
    }
    assert.doesNotMatch(template, />移除推理密文<|>移除历史推理密文</);
});

test('历史推理密文：策略优先于同层布尔值，单候选复制和预览保留 smart', async () => {
    const app = createApp();
    app.config = app.normalizeConfig({
        providers: { p: { format: 'openai-responses', encryptedContentPolicy: 'smart', stripEncryptedContent: true } },
        routes: [{ match: 'first', targets: [{ provider: 'p', model: 'm', encryptedContentPolicy: 'smart', stripEncryptedContent: false }] }]
    });
    app.duplicateRoute(0);
    app.routeForm.match = 'copy';
    assert.equal(app.encryptedContentInheritedLabel(app.routeForm.targets[0]), '继承提供商（智能移除）');
    await app.saveRoute();
    const saved = app.configPayload();
    assert.equal(saved.providers.p.encryptedContentPolicy, 'smart');
    assert.equal(saved.routes[1].targets[0].encryptedContentPolicy, 'smart');
    assert.match(app.routesYaml(), /encryptedContentPolicy: smart/);
});

test('思考强度上限在 Provider 与 Target 上规范化、预览、保存与快捷编辑均生效', async () => {
    await withCandidatePopover(async (app) => {
        app.config = app.normalizeConfig({
            providers: { p: { baseUrl: 'https://example.invalid', format: 'openai-responses', maxReasoningEffort: 'high' } },
            routes: [{ match: '*', targets: [{ provider: 'p', model: 'm', maxReasoningEffort: 'medium' }] }]
        });
        assert.equal(app.config.providers.p.maxReasoningEffort, 'high');
        assert.equal(app.config.routes[0].targets[0].maxReasoningEffort, 'medium');
        assert.equal(app.configPayload().providers.p.maxReasoningEffort, 'high');
        assert.equal(app.configPayload().routes[0].targets[0].maxReasoningEffort, 'medium');
        assert.match(app.providersYaml(), /maxReasoningEffort: high/);
        assert.match(app.routesYaml(), /maxReasoningEffort: medium/);

        app.editRoute(0);
        assert.equal(app.routeForm.targets[0].maxReasoningEffort, 'medium');
        assert.equal(app.targetLimitCount(0), 1);
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets.length, 1, '设置思考强度上限的单候选不应被扁平化');
        assert.equal(app.config.routes[0].targets[0].maxReasoningEffort, 'medium');

        app.editRoute(0);
        app.routeForm.targets[0].maxReasoningEffort = '';
        await app.saveRoute();
        assert.equal(app.config.routes[0].targets, undefined, '清空后恢复扁平单候选');
        assert.doesNotMatch(app.routesYaml(), /maxReasoningEffort:/);

        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.maxReasoningEffort, '');
        app.candidatePopover.maxReasoningEffort = 'high';
        assert.equal(app.candidatePopoverDirty(), true);
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[0].maxReasoningEffort, 'high');
        assert.match(app.routeListTargetOverrideTitle(app.config.routes[0], 0), /思考上限: high/);

        app.openCandidatePopover(0, 0);
        assert.equal(app.candidatePopover.maxReasoningEffort, 'high');
        app.candidatePopover.maxReasoningEffort = '';
        await app.commitCandidatePopover();
        assert.equal(app.config.routes[0].targets[0].maxReasoningEffort, undefined);
    });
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

test('窗口计数：三层覆盖、停用候选、单目标折叠和 YAML 往返', async () => {
    const app = createApp();
    app.openProviderDrawer = () => {};
    app.config = app.normalizeConfig({
        providers: { p: { baseUrl: 'https://example.invalid', format: 'openai-responses', tokenEstimator: 'heuristic' } },
        routes: [{ match: 'm*', tokenEstimator: 'heuristic', targets: [
            { provider: 'p', model: 'm', enabled: false, contextWindow: 256000, tokenEstimator: 'o200k_base' },
            { provider: 'p', model: 'other' }
        ] }]
    });
    await app.editProvider('p');
    assert.equal(app.providerForm.tokenEstimator, 'heuristic');
    app.providerForm.tokenEstimator = 'o200k_base';
    await app.saveProvider();
    assert.equal(app.configPayload().providers.p.tokenEstimator, 'o200k_base');
    assert.match(app.providersYaml(), /tokenEstimator: o200k_base/);
    app.editRoute(0);
    assert.equal(app.routeForm.tokenEstimator, 'heuristic');
    assert.equal(app.routeForm.targets[0].tokenEstimator, 'o200k_base');
    assert.equal(app.routeForm.targets[1].tokenEstimator, '');
    await app.saveRoute();
    const saved = app.configPayload().routes[0];
    assert.equal(saved.tokenEstimator, 'heuristic');
    assert.equal(saved.targets[0].enabled, false);
    assert.equal(saved.targets[0].contextWindow, 256000);
    assert.equal(saved.targets[0].tokenEstimator, 'o200k_base');
    assert.equal(saved.targets[1].tokenEstimator, undefined);
    assert.match(app.routesYaml(), /tokenEstimator: o200k_base/);
    app.editRoute(0);
    app.routeForm.targets[0].enabled = true;
    app.routeForm.targets.pop();
    await app.saveRoute();
    assert.equal(app.config.routes[0].targets[0].tokenEstimator, 'o200k_base');
    assert.equal(app.config.routes[0].tokenEstimator, 'heuristic');
    app.editRoute(0);
    app.routeForm.targets[0].tokenEstimator = '';
    await app.saveRoute();
    assert.equal(app.config.routes[0].targets, undefined);
    for (const field of ['providerForm', 'routeForm', 'target']) {
        assert.ok(template.includes(`x-model="${field}.tokenEstimator"`));
    }
});
