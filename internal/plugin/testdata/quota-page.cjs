// Offline browser boundary for the HTML returned by ManagementHandle.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

class Element {
  children = [];
  attributes = new Map();
  style = {};
  dataset = {};
  #text = '';
  constructor(tag) { this.tag = tag; }
  append(...children) { this.children.push(...children); }
  appendChild(child) { this.append(child); }
  addEventListener() {}
  contains(child) { return child === this || this.children.some(node => node.contains(child)); }
  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  get textContent() { return this.#text + this.children.map(child => child.textContent).join(''); }
  set textContent(value) { this.#text = String(value); this.children = []; }
  set innerHTML(_) { assert.fail('quota values must be rendered as text, not innerHTML'); }
  set outerHTML(_) { assert.fail('quota values must be rendered as text, not outerHTML'); }
  insertAdjacentHTML() { assert.fail('quota values must be rendered as text, not inserted as HTML'); }
  find(predicate) { return [this, ...this.children.flatMap(child => child.find(() => true))].filter(predicate); }
}

async function main() {
  const html = fs.readFileSync(0, 'utf8');
  const scripts = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)];
  assert.ok(scripts.length > 0, 'missing inline quota page script');
  const ids = new Map([...html.matchAll(/<(\w+)\b[^<>]*\bid="([^"]+)"/g)]
    .map(([, tag, id]) => [id, new Element(tag)]));
  const markup = '<img src=x onerror="unexpectedDOMWrite()">';
  const cards = [{
    auth_index: 'synthetic-key', label: markup, error: null,
    plan: 'Coding Plan Pro', planStatus: 'VALID', planStart: '2030-01-01T00:00:00Z', daysLeft: 0,
    windows: [
      {window: '5h', usedPercent: 0, remainingPercent: 100, resetTime: '2030-01-01T05:00:00Z', resetsInDays: 0},
      {window: '1week', usedPercent: 12.345, remainingPercent: 87.655},
      {window: '1month', usedPercent: 100, remainingPercent: 0},
      {window: 'billing_month', usedPercent: 101, remainingPercent: -1, resetTime: 'bad-date'},
      {window: markup, usedPercent: '50'},
    ],
    metrics: [{label: markup, value: 0}],
  }, {
    auth_index: 'real-zero', label: 'Expiring plan', error: null, planEnd: '2030-01-01T12:00:00Z', daysLeft: 0,
    metrics: [{label: 'Other value'}],
  }, {auth_index: 'failed-key', label: 'Error card', error: markup}];
  const requests = [];
  const browser = vm.createContext({
    document: {getElementById: id => ids.get(id), createElement: tag => new Element(tag), activeElement: null},
    localStorage: {getItem: () => null},
    fetch: async (url, request) => {
      requests.push([url, request.method, request.body]);
      return {ok: true, json: async () => ({cards})};
    },
    AbortSignal,
  });
  for (const [, script] of scripts) vm.runInContext(script, browser, {timeout: 1000});
  // Drain the async initial fetch and render without a real network or clock delay.
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(requests, [['/v0/management/plugins/cpa-credential-qwen/quota-usage', 'POST', '{}']]);
  const app = ids.get('app');
  const find = (root, className) => root.find(node => node.className === className);
  const texts = (root, className) => find(root, className).map(node => node.textContent);
  const [available, expiring, failed] = find(app, 'card');
  assert.ok(available && expiring && failed, 'missing quota cards');
  assert.deepEqual(texts(available, 'plan'), ['Coding Plan Pro']);
  assert.deepEqual(texts(available, 'plan-status'), ['状态：VALID']);
  assert.deepEqual(texts(available, 'detail'), ['生效日2030-01-01 00:00:00Z', '到期日未提供', '剩余天数未提供']);
  assert.deepEqual(texts(expiring, 'detail'), ['到期日2030-01-01 12:00:00Z', '剩余天数0 天']);
  assert.deepEqual(texts(available, 'window-name'), ['5 小时窗口', '每周窗口', '每月窗口', 'billing_month', markup]);
  const windows = find(available, 'window');
  assert.deepEqual(windows.map(row => find(row, 'percentages')[0].children.map(node => node.textContent)), [
    ['已用 0%', '剩余 100%'], ['已用 12.35%', '剩余 87.66%'], ['已用 100%', '剩余 0%'],
    ['已用 未提供', '剩余 未提供'], ['已用 未提供', '剩余 未提供'],
  ]);
  assert.deepEqual(texts(windows[0], 'window-meta'), ['重置时间：2030-01-01 05:00:00Z距重置：0 天']);
  assert.deepEqual(texts(windows[3], 'window-meta'), ['重置时间：未提供（时间无效）距重置：未提供']);
  const meters = app.find(node => node.attributes.get('role') === 'progressbar');
  assert.deepEqual(meters.map(node => node.attributes.get('aria-valuenow')), ['0', '12.345', '100']);
  assert.deepEqual(find(available, 'fill').map(node => node.style.width), ['0%', '12.345%', '100%']);
  assert.deepEqual(available.find(node => node.tag === 'h2').map(node => node.textContent), [markup]);
  assert.deepEqual(available.find(node => node.tag === 'th').map(node => node.textContent), [markup]);
  assert.deepEqual(texts(failed, 'error'), ['读不到额度：' + markup]);
  assert.equal(app.find(node => node.tag === 'img' || node.attributes.has('onerror')).length, 0);
}

main().catch(error => { console.error(error); process.exitCode = 1; });
