'use strict';
const $ = (s) => document.querySelector(s);
const view = $('#view');
let me = { admin: false, models: [] };

// h builds DOM nodes; text is always set as text, never parsed as HTML.
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k.startsWith('on')) el[k] = v;
    else if (v !== false && v != null) el.setAttribute(k, v === true ? '' : v);
  }
  for (const c of kids.flat()) if (c != null && c !== false) el.append(c.nodeType ? c : String(c));
  return el;
}

async function api(path, method = 'GET', body) {
  const headers = { 'Content-Type': 'application/json' };
  const t = sessionStorage.getItem('token');
  if (t) headers.Authorization = 'Bearer ' + t;
  const res = await fetch(path, { method, headers, body: body && JSON.stringify(body) });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error?.message || res.statusText);
  return data;
}

const num = (v, d = 0) => v == null ? '–' : Number(v).toLocaleString('en-IN', { maximumFractionDigits: d });
const inr = (v) => v == null ? '–' : '₹' + Number(v).toLocaleString('en-IN', { maximumFractionDigits: v < 1 ? 5 : 2 });
const pctf = (v) => v == null ? '–' : (v * 100).toFixed(1) + '%';
const when = (t) => t ? new Date(t).toLocaleString('en-IN', { timeZone: 'Asia/Kolkata', hour12: false }) : '–';

function table(cols, rows, onclick) {
  if (!rows.length) return h('p', { class: 'muted' }, 'Nothing here yet.');
  return h('table', {},
    h('thead', {}, h('tr', {}, cols.map(([n, , num]) => h('th', { class: num ? 'n' : '' }, n)))),
    h('tbody', {}, rows.map((r) => h('tr', onclick ? { class: 'click', onclick: () => onclick(r) } : {},
      cols.map(([, f, num]) => h('td', { class: num ? 'n' : '' }, f(r)))))));
}
const section = (title, ...kids) => h('section', {}, h('h2', {}, title), ...kids);
const field = (name, el) => h('label', {}, name, el);
const input = (name, attrs = {}) => h('input', { name, ...attrs });
const select = (name, options, value) => h('select', { name }, options.map((o) => h('option', { value: o, selected: o === value }, o)));

async function act(fn) {
  try { await fn(); } catch (e) { alert(e.message); }
}

function latencyChart(series) {
  if (series.length < 2) return h('p', { class: 'muted' }, 'The chart appears once there are requests in two or more time buckets.');
  const NS = 'http://www.w3.org/2000/svg', W = 1100, H = 180, L = 56, B = 20;
  const s = (tag, attrs, text) => { const e = document.createElementNS(NS, tag); for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v); if (text) e.textContent = text; return e; };
  const xs = series.map((p) => new Date(p.t).getTime());
  const top = Math.max(1, ...series.map((p) => p.p95_ms));
  const x = (t) => L + (t - xs[0]) / (xs.at(-1) - xs[0]) * (W - L - 8);
  const y = (v) => 8 + (1 - v / top) * (H - B - 8);
  const svg = s('svg', { viewBox: `0 0 ${W} ${H}`, width: '100%', role: 'img', 'aria-label': 'p50 and p95 latency over time' });
  for (const f of [0, 0.5, 1]) {
    svg.append(s('line', { x1: L, x2: W, y1: y(top * f), y2: y(top * f), stroke: 'var(--line)' }));
    svg.append(s('text', { x: L - 6, y: y(top * f) + 4, 'text-anchor': 'end', fill: 'var(--ink2)', 'font-size': 11 }, num(top * f) + ' ms'));
  }
  for (const i of [0, series.length - 1]) svg.append(s('text', { x: x(xs[i]), y: H - 4, 'text-anchor': i ? 'end' : 'start', fill: 'var(--ink2)', 'font-size': 11 }, when(series[i].t)));
  for (const [k, color] of [['p50_ms', 'var(--s1)'], ['p95_ms', 'var(--s2)']]) {
    svg.append(s('polyline', { points: series.map((p, i) => `${x(xs[i])},${y(p[k])}`).join(' '), fill: 'none', stroke: color, 'stroke-width': 2 }));
    series.forEach((p, i) => {
      const dot = s('circle', { cx: x(xs[i]), cy: y(p[k]), r: 4, fill: color, stroke: 'var(--surface)', 'stroke-width': 2 });
      dot.append(s('title', {}, `${when(p.t)}\np50 ${num(p.p50_ms)} ms, p95 ${num(p.p95_ms)} ms, ${p.requests} requests`));
      svg.append(dot);
    });
  }
  return h('div', {}, h('div', { class: 'legend' }, h('span', {}, h('i', { style: 'background:var(--s1)' }), 'p50'), h('span', {}, h('i', { style: 'background:var(--s2)' }), 'p95')), svg);
}

const pages = {
  async Overview() {
    const hours = sessionStorage.getItem('hours') || '24';
    const [o, b] = await Promise.all([api('/api/overview?hours=' + hours), api('/api/breakers').catch(() => ({ breakers: [] }))]);
    const t = o.total;
    const tile = (v, k) => h('div', { class: 'tile' }, h('b', {}, v), h('span', {}, k));
    const range = select('hours', ['1', '24', '168', '720'], hours);
    range.onchange = () => { sessionStorage.setItem('hours', range.value); render(); };
    const maxSpend = Math.max(1e-9, ...o.teams.map((x) => x.spend_inr));
    return [
      h('div', { class: 'row' }, field('Last N hours', range)),
      h('div', { class: 'tiles' }, tile(num(t.requests), 'requests'), tile(num(t.p50_ms) + ' ms', 'p50 latency'), tile(num(t.p95_ms) + ' ms', 'p95 latency'),
        tile(pctf(t.error_rate), 'error rate (5xx)'), tile(inr(t.spend_inr), 'spend'), tile(t.cache_lookups ? pctf(t.cache_hits / t.cache_lookups) : '–', 'cache hit rate'),
        tile(inr(t.saved_inr), 'saved by cache'), tile(num(t.fallbacks), 'fallbacks'), tile(num(t.p95_overhead_ms, 1) + ' ms', 'p95 gateway overhead')),
      section('Latency', latencyChart(o.series)),
      section('Spend by team', table([['Team', (r) => r.team], ['', (r) => h('div', { class: 'bar', style: `width:${Math.round(r.spend_inr / maxSpend * 240)}px` })],
        ['Spend', (r) => inr(r.spend_inr), 1], ['Requests', (r) => num(r.requests), 1], ['p95 ms', (r) => num(r.p95_ms), 1], ['Errors', (r) => pctf(r.error_rate), 1], ['429s', (r) => num(r.rate_limited), 1], ['Blocked', (r) => num(r.blocked), 1]], o.teams)),
      section('By model', table([['Model', (r) => r.provider + '/' + r.model], ['Requests', (r) => num(r.requests), 1], ['p50 ms', (r) => num(r.p50_ms), 1], ['p95 ms', (r) => num(r.p95_ms), 1], ['Tokens', (r) => num(r.tokens), 1], ['Spend', (r) => inr(r.spend_inr), 1]], o.models)),
      section('Circuit breakers', table([['Target', (r) => r.target], ['State', (r) => h('span', { class: r.state === 'closed' ? '' : 'bad' }, (r.state === 'closed' ? '✓ ' : '⚠ ') + r.state)], ['Retry in', (r) => r.retry_in_s ? num(r.retry_in_s) + ' s' : '–'], ['Last error', (r) => r.last_error || '–']], b.breakers)),
    ];
  },

  async Traces() {
    const errors = sessionStorage.getItem('errorsOnly') === '1';
    const { traces } = await api('/api/traces?limit=100' + (errors ? '&errors=1' : ''));
    const detail = h('div', {});
    const open = (r) => act(async () => {
      const t = await api('/api/traces/' + r.id);
      detail.replaceChildren(section('Trace ' + t.id, h('pre', {}, JSON.stringify(t, null, 2))));
      detail.scrollIntoView();
    });
    const box = h('input', { type: 'checkbox', checked: errors, onchange: (e) => { sessionStorage.setItem('errorsOnly', e.target.checked ? '1' : ''); render(); } });
    return [section('Recent requests', h('div', { class: 'row' }, h('span', {}, box, ' errors only')),
      table([['Time', (r) => when(r.at)], ['Team', (r) => r.team], ['Kind', (r) => r.kind], ['Provider / model', (r) => r.model ? r.provider + '/' + r.model : '–'],
        ['Status', (r) => h('span', { class: r.status >= 400 ? 'bad' : '' }, r.status + (r.error_code ? ' ' + r.error_code : ''))], ['Tokens', (r) => num(r.prompt_tokens + r.completion_tokens), 1],
        ['Cost', (r) => inr(r.cost_inr), 1], ['ms', (r) => num(r.latency_ms), 1], ['Cache', (r) => r.cache], ['Fallback', (r) => r.fallback ? 'yes' : '']], traces, open)), detail];
  },

  async Teams() {
    const { teams, total } = await api('/api/teams');
    const out = h('pre', {}, 'Select a team to edit it.');
    const edit = h('div', {});
    const open = (t) => {
      const f = h('form', { class: 'row' }, field('Policy', select('policy', ['cheapest', 'fastest', 'best'], t.policy)),
        field('RPM (blank = none)', input('rpm', { type: 'number', min: 0, value: t.rpm ?? '' })), field('Budget ₹ / month', input('budget_inr', { type: 'number', min: 0, step: 'any', value: t.budget_inr ?? '' })),
        field('Token budget / month', input('token_budget', { type: 'number', min: 0, value: t.token_budget ?? '' })), field('Blocked topics (comma)', input('blocked_topics', { value: t.blocked_topics.join(', ') })),
        field('Cache threshold', input('cache_threshold', { type: 'number', min: 0.5, max: 1, step: 0.01, value: t.cache_threshold })), field('Cache TTL (s)', input('cache_ttl_s', { type: 'number', min: 1, value: t.cache_ttl_s })),
        field('Cache', select('cache_enabled', ['on', 'off'], t.cache_enabled ? 'on' : 'off')), h('button', { class: 'primary' }, 'Save team'));
      f.onsubmit = (e) => { e.preventDefault(); act(async () => {
        const v = Object.fromEntries(new FormData(f));
        const body = { policy: v.policy, blocked_topics: v.blocked_topics.split(',').map((s) => s.trim()).filter(Boolean), cache_threshold: +v.cache_threshold, cache_ttl_s: +v.cache_ttl_s, cache_enabled: v.cache_enabled === 'on', clear: [] };
        for (const k of ['rpm', 'budget_inr', 'token_budget']) if (v[k] === '') body.clear.push(k); else body[k] = +v[k];
        await api('/api/teams/' + t.id, 'PATCH', body); render();
      }); };
      const models = ['', ...me.models];
      const rf = h('form', { class: 'row' }, field('Route name', input('name', { value: 'default', required: true })), field('Policy', select('policy', ['cheapest', 'fastest', 'best'], t.policy)),
        field('Timeout ms', input('timeout_ms', { type: 'number', value: 20000 })), field('Shadow model', select('shadow_model', models, '')), field('Shadow %', input('shadow_pct', { type: 'number', min: 0, max: 100, value: 0 })),
        field('A/B model (arm B)', select('ab_model', models, '')), field('A/B prompt version', input('ab_prompt_version', { type: 'number', min: 0, value: 0 })), field('A/B %', input('ab_pct', { type: 'number', min: 0, max: 100, value: 0 })), h('button', {}, 'Save route'));
      rf.onsubmit = (e) => { e.preventDefault(); act(async () => {
        const v = Object.fromEntries(new FormData(rf));
        for (const k of ['timeout_ms', 'shadow_pct', 'ab_prompt_version', 'ab_pct']) v[k] = +v[k];
        await api(`/api/teams/${t.id}/routes/${encodeURIComponent(v.name)}`, 'PUT', v); render();
      }); };
      const keys = table([['Key', (k) => k.prefix], ['Name', (k) => k.name], ['RPM', (k) => k.rpm ?? 'team'], ['State', (k) => k.revoked_at ? 'revoked' : h('button', { onclick: () => act(async () => { if (confirm('Revoke this key?')) { await api('/api/keys/' + k.id, 'DELETE'); render(); } }) }, 'Revoke')]], t.keys || []);
      edit.replaceChildren(section('Edit ' + t.name, f, h('h2', {}, 'Routes'), h('pre', {}, JSON.stringify(t.routes || {}, null, 2)), rf, h('h2', {}, 'API keys'), keys,
        h('div', { class: 'row' }, h('button', { onclick: () => act(async () => { const k = await api(`/api/teams/${t.id}/keys`, 'POST', {}); out.textContent = 'New key (shown once): ' + k.api_key; }) }, 'New key'),
          h('button', { onclick: () => act(async () => { const r = await api(`/api/teams/${t.id}/cache/flush`, 'POST'); out.textContent = 'Cache entries removed: ' + r.removed; }) }, 'Flush cache')), out));
      edit.scrollIntoView();
    };
    const create = h('form', { class: 'row' }, field('New team name', input('name', { required: true })), h('button', { class: 'primary' }, 'Create team'));
    create.onsubmit = (e) => { e.preventDefault(); act(async () => { await api('/api/teams', 'POST', { name: create.name.value }); render(); }); };
    return [section(`Teams (${total})`, create, table([['Team', (t) => t.name], ['Policy', (t) => t.policy], ['RPM', (t) => t.rpm ?? '–', 1], ['Budget', (t) => inr(t.budget_inr), 1], ['Spent this month', (t) => inr(t.spent_inr), 1], ['Tokens', (t) => num(t.used_tokens), 1], ['Blocked topics', (t) => t.blocked_topics.join(', ')]], teams, open)), edit];
  },

  async 'Prompts & evals'() {
    const [{ prompts }, { datasets }, { runs }] = await Promise.all([api('/api/prompts'), api('/api/datasets'), api('/api/evals')]);
    const detail = h('div', {});
    const openRun = (r) => act(async () => {
      const d = await api('/api/evals/' + r.id);
      detail.replaceChildren(section(`Run ${r.id}: ${d.run.prompt} on ${d.run.dataset} (${d.run.status})`,
        table([['Version', (x) => 'v' + x.version], ['Model', (x) => x.model], ['Accuracy', (x) => pctf(x.accuracy), 1], ['p50 ms', (x) => num(x.p50_ms), 1], ['Cost', (x) => inr(x.cost_inr), 1], ['Scored', (x) => x.scored, 1], ['Errors', (x) => x.errors, 1],
          ['', (x) => h('button', { onclick: () => act(async () => { await api(`/api/prompts/${d.run.prompt}/promote`, 'POST', { version: x.version, eval_run: r.id }); render(); }) }, 'Promote v' + x.version)]], d.summary),
        h('h2', {}, 'Answers'), table([['Item', (x) => x.item + 1], ['Version', (x) => 'v' + x.version], ['Model', (x) => x.model], ['Result', (x) => x.error ? h('span', { class: 'bad' }, '⚠ ' + x.error) : x.correct ? '✓ correct' : '✗ wrong'], ['Answer', (x) => x.output]], d.results)));
      detail.scrollIntoView();
    });
    const run = h('form', { class: 'row' }, field('Prompt', select('prompt', prompts.map((p) => p.name))), field('Versions', input('versions', { value: '1,2' })), field('Model A', select('a', me.models, me.models[0])), field('Model B', select('b', me.models, me.models[me.models.length - 1])), field('Dataset', select('dataset', datasets.map((d) => d.name))), h('button', { class: 'primary' }, 'Run eval'));
    run.onsubmit = (e) => { e.preventDefault(); act(async () => {
      const v = Object.fromEntries(new FormData(run));
      await api('/api/evals', 'POST', { prompt: v.prompt, versions: v.versions.split(',').map(Number), models: [...new Set([v.a, v.b])], dataset: v.dataset }); render();
    }); };
    const add = h('form', {}, h('div', { class: 'row' }, field('Prompt name', input('name', { required: true })), field('Notes', input('notes'))), field('System message, {{variables}} allowed', h('textarea', { name: 'system' })), field('User message', h('textarea', { name: 'user' })), h('button', {}, 'Save as new version'));
    add.onsubmit = (e) => { e.preventDefault(); act(async () => {
      const v = Object.fromEntries(new FormData(add));
      await api(`/api/prompts/${encodeURIComponent(v.name)}/versions`, 'POST', { notes: v.notes, messages: [['system', v.system], ['user', v.user]].filter(([, c]) => c).map(([role, content]) => ({ role, content })) }); render();
    }); };
    return [section('Prompts', prompts.map((p) => h('details', {}, h('summary', {}, `${p.name}: v${p.active_version} is live`),
      table([['Version', (v) => 'v' + v.version + (v.version === p.active_version ? ' (live)' : '')], ['Notes', (v) => v.notes], ['Messages', (v) => h('pre', {}, v.messages.map((m) => m.role + ': ' + m.content).join('\n'))],
        ['', (v) => h('button', { onclick: () => act(async () => { await api(`/api/prompts/${p.name}/promote`, 'POST', { version: v.version }); render(); }) }, 'Make live')]], p.versions)))),
      section('New version', add), section('Run an eval', run), section('Runs', table([['Created', (r) => when(r.created_at)], ['Prompt', (r) => r.prompt], ['Models', (r) => r.models.join(', ')], ['Status', (r) => r.status + (r.error ? ': ' + r.error : '')], ['Done', (r) => `${r.completed}/${r.total}`, 1]], runs, openRun)), detail];
  },

  async 'Shadow & A/B'() {
    const [s, ab] = await Promise.all([api('/api/reports/shadow'), api('/api/reports/ab?hours=720')]);
    return [section('Shadow traffic: candidate compared with the model that answered', table([['Team', (r) => r.team], ['Route', (r) => r.route], ['Primary', (r) => r.primary_model], ['Candidate', (r) => r.candidate_model], ['Samples', (r) => r.samples, 1], ['Errors', (r) => r.candidate_errors, 1], ['Primary ms', (r) => num(r.primary_ms), 1], ['Candidate ms', (r) => num(r.candidate_ms), 1], ['Primary ₹', (r) => inr(r.primary_inr), 1], ['Candidate ₹', (r) => inr(r.candidate_inr), 1], ['Answer similarity', (r) => num(r.similarity, 2), 1]], s.summary)),
      section('Latest shadow samples', table([['Time', (r) => when(r.at)], ['Primary answer', (r) => r.primary_text], ['Candidate answer', (r) => r.error || r.candidate_text], ['Similarity', (r) => num(r.similarity, 2), 1]], s.samples)),
      section('A/B routes, online metrics', table([['Team', (r) => r.team], ['Route', (r) => r.route], ['Arm', (r) => r.variant], ['Model', (r) => r.model], ['Prompt', (r) => r.prompt_version ? 'v' + r.prompt_version : '–'], ['Requests', (r) => r.requests, 1], ['Errors', (r) => pctf(r.error_rate), 1], ['p50 ms', (r) => num(r.p50_ms), 1], ['Avg ₹', (r) => inr(r.avg_cost_inr), 1], ['Feedback', (r) => r.rated ? `${num(r.feedback, 2)} (${r.rated})` : '–', 1]], ab.arms))];
  },

  async 'Refund agent'() {
    const { orders } = await api('/api/agent/orders');
    let session = '';
    const log = h('div', { class: 'chat' });
    const f = h('form', { class: 'row' }, h('input', { name: 'm', style: 'flex:1', placeholder: 'e.g. My order TMT-1001 arrived very late', required: true }), h('button', { class: 'primary' }, 'Send'));
    f.onsubmit = (e) => { e.preventDefault(); act(async () => {
      const text = f.m.value; f.m.value = '';
      log.append(h('div', { class: 'msg me' }, text));
      f.querySelector('button').disabled = true;
      try {
        const r = await api('/api/agent/chat', 'POST', { session, message: text });
        session = r.session;
        for (const s of r.steps) log.append(h('div', { class: 'muted' }, `tool ${s.tool}(${s.args}) → ${JSON.stringify(s.result)}`));
        log.append(h('div', { class: 'msg bot' }, r.reply), h('div', { class: 'muted' }, 'traces: ' + r.trace_ids.join(', ')));
      } finally { f.querySelector('button').disabled = false; log.scrollTop = log.scrollHeight; }
    }); };
    return [section('Chat with the refund agent', h('p', { class: 'muted' }, 'Mock data. Every model call goes through the gateway; find them under Traces.'), log, f),
      section('Mock orders', table([['Order', (o) => o.order_id], ['Items', (o) => o.items.map((i) => i.name).join(', ')], ['Amount', (o) => inr(o.amount_inr), 1], ['Status', (o) => o.status], ['Placed', (o) => when(o.placed_at)], ['Delivered', (o) => when(o.delivered_at)], ['Refunded', (o) => o.refunded_inr ? inr(o.refunded_inr) : '–', 1]], orders),
        h('button', { onclick: () => act(async () => { await api('/api/agent/reset', 'POST'); render(); }) }, 'Reset demo orders'))];
  },
};

async function render() {
  const name = decodeURIComponent(location.hash.slice(1)) || 'Overview';
  $('#nav').replaceChildren(...Object.keys(pages).map((p) => h('a', { href: '#' + encodeURIComponent(p), class: p === name ? 'on' : '' }, p)));
  try {
    me = await api('/api/me').catch(() => ({ admin: false, models: [], providers: [] }));
    $('#who').textContent = (me.admin ? 'admin' : 'read only') + ' · ' + (me.providers || []).join(', ');
    view.replaceChildren(...await (pages[name] || pages.Overview)());
  } catch (e) {
    view.replaceChildren(section('Cannot show this page', h('p', {}, e.message)));
  }
}
$('#token').onclick = () => { const t = prompt('Admin token (kept for this tab only)'); if (t !== null) { sessionStorage.setItem('token', t.trim()); render(); } };
window.onhashchange = render;
render();
