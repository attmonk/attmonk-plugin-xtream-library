import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createRequire } from 'node:module';

const { appSource, topLevelFunction } = createRequire(import.meta.url)('./app-source.cjs');

const NOW = Date.UTC(2026, 10, 29, 12, 0, 0);
const DAY = 24 * 60 * 60;
const nowSeconds = Math.floor(NOW / 1000);

function adminContext(sources) {
  const FixedDate = class extends Date {
    constructor(...args) { super(...(args.length ? args : [NOW])); }
    static now() { return NOW; }
  };
  const state = { adminSources: sources, adminSourceEditor: null, adminSourceEditorStep: 'accounts', app: {} };
  const context = vm.createContext({
    state, Date: FixedDate, items: x => Array.isArray(x) ? x : [], isAdminRoute: true,
    escapeHTML: x => String(x ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;').replaceAll("'", '&#39;'),
    icon: () => '<svg></svg>', adminSettings: () => ({}), defaultAdminCategorySettings: () => ({}),
    markAdminSettingsDraft() {}, renderAdminSportsSettings() {}, renderAdminPage() {},
  });
  vm.runInContext(fs.readFileSync(new URL('../internal/plugin/ui/admin.js', import.meta.url), 'utf8'), context);
  // Lives in app.js, which cannot be loaded whole outside a browser.
  for (const name of ['ensureSourceCatalogAccount', 'boundedHLSBufferSeconds']) vm.runInContext(topLevelFunction(appSource(), name), context);
  return context;
}

const account = (extra) => Object.assign({ id: 'backup', name: 'Backup', username: 'backup-user', enabled: true, compatible: true, passwordConfigured: true, connectionLimit: 0, activeConnections: 0 }, extra);
const source = (accounts, extra) => Object.assign({ id: 'frost', name: 'Frost', baseUrl: 'https://frost.example', enabled: true, liveFormat: 'm3u8', channelCount: 3, catalogAccountId: 'catalog', accounts }, extra);

test('expiry text warns inside seven days, marks expired accounts and stays quiet otherwise', () => {
  const ctx = adminContext([]);
  const far = ctx.accountExpiryInfo({ expiresUnix: nowSeconds + 90 * DAY, expiryStatus: 'ok' });
  assert.equal(far.status, 'ok');
  assert.match(far.label, /^Expires /);
  assert.doesNotMatch(far.label, /\bin \d+ day/);

  const soon = ctx.accountExpiryInfo({ expiresUnix: nowSeconds + 3 * DAY, expiryStatus: 'expiring' });
  assert.equal(soon.status, 'expiring');
  assert.match(soon.label, /^Expires .*in 3 days/);

  const tomorrow = ctx.accountExpiryInfo({ expiresUnix: nowSeconds + 3600, expiryStatus: 'expiring' });
  assert.match(tomorrow.label, /within a day/);

  const lapsed = ctx.accountExpiryInfo({ expiresUnix: nowSeconds - 2 * DAY, expiryStatus: 'expired' });
  assert.equal(lapsed.status, 'expired');
  assert.match(lapsed.label, /^Expired /);

  assert.equal(ctx.accountExpiryInfo({}), null);
  assert.equal(ctx.accountExpiryInfo({ expiresUnix: 0, expiryStatus: '' }), null);
  assert.equal(ctx.accountExpiryInfo({ expiresUnix: 'soon', expiryStatus: 'expiring' }), null);
  assert.equal(ctx.accountExpiryInfo({ expiresUnix: nowSeconds + DAY, expiryStatus: '<b>' }), null);
});

test('the limit line says which value applies and where it came from', () => {
  const ctx = adminContext([]);
  assert.deepEqual(JSON.parse(JSON.stringify(ctx.accountEffectiveLimit({ connectionLimit: 0, providerMaxConnections: 3 }))), { limit: 3, source: 'provider' });
  assert.deepEqual(JSON.parse(JSON.stringify(ctx.accountEffectiveLimit({ connectionLimit: 1, providerMaxConnections: 5 }))), { limit: 1, source: 'admin' });
  assert.deepEqual(JSON.parse(JSON.stringify(ctx.accountEffectiveLimit({ connectionLimit: 0, providerMaxConnections: 0 }))), { limit: 0, source: 'none' });
  assert.deepEqual(JSON.parse(JSON.stringify(ctx.accountEffectiveLimit({ connectionLimit: -2, providerMaxConnections: 'x' }))), { limit: 0, source: 'none' });

  assert.match(ctx.accountLimitText({ connectionLimit: 0, providerMaxConnections: 3 }), /3 · from provider/);
  assert.match(ctx.accountLimitText({ connectionLimit: 1, providerMaxConnections: 5 }), /1 · set by you.*provider allows 5/);
  assert.match(ctx.accountLimitText({ connectionLimit: 2, providerMaxConnections: 2 }), /2 · set by you$/);
  assert.match(ctx.accountLimitText({ connectionLimit: 0, providerMaxConnections: 0 }), /no limit/i);
});

test('account rows show expiry, connections and the applied limit with everything escaped', () => {
  const evil = '<img src=x onerror=alert(1)>';
  const ctx = adminContext([]);
  ctx.state.adminSourceEditor = source([
    account({ id: 'catalog', name: evil, catalog: true, expiresUnix: nowSeconds + 3 * DAY, expiryStatus: 'expiring', providerMaxConnections: 3, providerActiveConnections: 1, connectionLimit: 0 }),
    account({ id: 'backup', name: 'Backup', expiresUnix: nowSeconds - DAY, expiryStatus: 'expired', providerMaxConnections: 5, connectionLimit: 2, activeConnections: 1 }),
    account({ id: 'fresh', name: 'Fresh' }),
  ]);
  const html = ctx.renderSourceAccountsStep(ctx.state.adminSourceEditor);
  assert.ok(!html.includes(evil), 'account names must be escaped');
  assert.ok(html.includes('&lt;img src=x onerror=alert(1)&gt;'));
  assert.match(html, /is-expiring[^>]*>[^<]*Expires [^<]*in 3 days/);
  assert.match(html, /is-expired[^>]*>[^<]*Expired /);
  assert.match(html, /1 of 3 connections in use/);
  assert.match(html, /Limit applied: 3 · from provider/);
  assert.match(html, /Limit applied: 2 · set by you/);
  assert.match(html, /0 = provider&#39;s 3/);
  assert.match(html, /0 = unlimited/);
  // The never-checked account reports nothing instead of a misleading zero.
  const fresh = html.split('data-account-row="2"')[1];
  assert.doesNotMatch(fresh, /connections in use/);
  assert.doesNotMatch(fresh, /Expire/);
});

test('rendered account info never adds a password or username outside the existing fields', () => {
  const ctx = adminContext([]);
  const info = ctx.accountInfoHTML(account({ username: 'backup-user', password: 'backup-secret', expiresUnix: nowSeconds + DAY, expiryStatus: 'expiring', providerMaxConnections: 2, providerActiveConnections: 1 }));
  assert.ok(info.length > 0);
  assert.ok(!info.includes('backup-user'));
  assert.ok(!info.includes('backup-secret'));
  assert.ok(!/password/i.test(info));
});

test('saving keeps the admin limit as typed: a provider value is shown, never written back', () => {
  const ctx = adminContext([]);
  ctx.state.adminSourceEditor = source([
    account({ id: 'catalog', catalog: true, connectionLimit: 0, providerMaxConnections: 3, effectiveConnectionLimit: 3, connectionLimitSource: 'provider' }),
    account({ id: 'backup', connectionLimit: 1, providerMaxConnections: 5, effectiveConnectionLimit: 1, connectionLimitSource: 'admin' }),
  ], { username: 'catalog-user', catalogAccountId: 'catalog' });
  const payload = ctx.sourceEditorPayload('save');
  const limits = Object.fromEntries(Array.from(payload.accounts, a => [a.id, a.connectionLimit]));
  assert.deepEqual(limits, { catalog: 0, backup: 1 });
});

test('the Sources tab row flags expiring and expired accounts and counts the applied limits', () => {
  const ctx = adminContext([
    source([
      account({ id: 'catalog', catalog: true, expiresUnix: nowSeconds + 3 * DAY, expiryStatus: 'expiring', providerMaxConnections: 3, connectionLimit: 0 }),
      account({ id: 'backup', expiresUnix: nowSeconds - DAY, expiryStatus: 'expired', connectionLimit: 2 }),
    ]),
    source([account({ id: 'one', catalog: true, expiresUnix: nowSeconds + 60 * DAY, expiryStatus: 'ok' })], { id: 'calm', name: 'Calm' }),
  ]);
  const html = ctx.renderAdminSourcesTab();
  assert.match(html, /source-account-alert is-expired[^>]*>[^<]*1 account expired[^<]*1 account expires within 7 days/);
  // 3 (provider) + 2 (admin) allowed on the first source.
  assert.match(html, /5 pooled/);
  const calm = html.split('Calm')[1];
  assert.doesNotMatch(calm, /source-account-alert/);
});

test('a test result summarises what the provider reported', () => {
  const ctx = adminContext([]);
  assert.equal(ctx.accountInfoSentence({}), '');
  const sentence = ctx.accountInfoSentence({ expiresUnix: nowSeconds + 3 * DAY, expiryStatus: 'expiring', providerMaxConnections: 4, providerActiveConnections: 1 });
  assert.match(sentence, /Expires .*in 3 days/);
  assert.match(sentence, /1 of 4 connections in use/);
});

test('the expiry label is escaped even though it comes from the browser locale', () => {
  const ctx = adminContext([]);
  vm.runInContext('Date.prototype.toLocaleDateString = function () { return "<img src=x onerror=alert(1)>"; };', ctx);
  ctx.state.adminSourceEditor = source([account({ id: 'catalog', name: 'Catalog', catalog: true, expiresUnix: nowSeconds + 3 * DAY, expiryStatus: 'expiring', providerMaxConnections: 3, connectionLimit: 0 })]);
  const html = ctx.renderSourceAccountsStep(ctx.state.adminSourceEditor);
  assert.ok(!html.includes('<img src=x'), 'the expiry label must be escaped');
});
