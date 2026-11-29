import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

function setup({ budget, layout, connection } = {}) {
  const app = {};
  if (budget !== undefined) app.connectionBudget = budget;
  const context = vm.createContext({
    navigator: connection ? { connection } : {}, Date, document: { addEventListener() {} },
    prefs: () => (layout ? { sportsMultiviewLayout: layout } : {}), savePrefs() {}, items: x => Array.isArray(x) ? x : [],
    state: { view: 'player', app, multiviewTiles: [] }, escapeHTML: String,
  });
  const source = fs.readFileSync(new URL('../internal/plugin/ui/multiview.js', import.meta.url), 'utf8');
  vm.runInContext(source, context);
  return { context, limit: () => vm.runInContext('multiviewConnectionLimit()', context), words: n => vm.runInContext(`multiviewLimitWords(${n})`, context) };
}

test('without a known provider budget multiview keeps its current limits', () => {
  assert.equal(setup().limit(), 4);
  assert.equal(setup({ layout: 2 }).limit(), 2);
  assert.equal(setup({ connection: { saveData: true } }).limit(), 1);
  assert.equal(setup({ connection: { effectiveType: '3g' } }).limit(), 2);
});

test('the provider budget caps the tile count below the default', () => {
  assert.equal(setup({ budget: 3 }).limit(), 3);
  assert.equal(setup({ budget: 2 }).limit(), 2);
  assert.equal(setup({ budget: 1 }).limit(), 1);
});

test('a budget at or above the tile maximum changes nothing', () => {
  assert.equal(setup({ budget: 4 }).limit(), 4);
  assert.equal(setup({ budget: 12 }).limit(), 4);
  assert.equal(setup({ budget: 12, layout: 2 }).limit(), 2);
});

test('the tightest of budget, layout and network wins', () => {
  assert.equal(setup({ budget: 3, layout: 2 }).limit(), 2);
  assert.equal(setup({ budget: 1, layout: 2 }).limit(), 1);
  assert.equal(setup({ budget: 3, connection: { effectiveType: '3g' } }).limit(), 2);
  assert.equal(setup({ budget: 3, connection: { saveData: true } }).limit(), 1);
  assert.equal(setup({ budget: 1, connection: { effectiveType: '3g' } }).limit(), 1);
});

test('an unusable budget is treated as unknown', () => {
  for (const budget of [0, -3, NaN, 'many', null, undefined, {}, [], Infinity]) {
    assert.equal(setup({ budget }).limit(), 4, `budget ${String(budget)}`);
  }
  assert.equal(setup({ budget: '3' }).limit(), 3);
  assert.equal(setup({ budget: 2.9 }).limit(), 2);
});

test('the tile count wording covers three channels', () => {
  const h = setup();
  assert.equal(h.words(1), 'one live channel');
  assert.equal(h.words(2), 'two live channels');
  assert.equal(h.words(3), 'three live channels');
  assert.equal(h.words(4), 'four live channels');
});
