import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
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
