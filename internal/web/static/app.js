/* Vyom dashboard: a small, dependency-free client for the Vyom REST API.
 *
 * Security notes:
 * - Every value from the API (URLs, keys, names) is inserted with textContent
 *   through el(); nothing is parsed as HTML. CDN URLs are attacker-controlled
 *   input as far as this page is concerned.
 * - The API token lives in sessionStorage for this tab only and is sent as a
 *   Bearer header; there are no cookies, so there is nothing to forge.
 * - The page is served with a CSP allowing only same-origin scripts and styles.
 */
(function (global) {
  'use strict';

  var V = {};

  // ---------------------------------------------------------------- format

  var UNITS = ['kB', 'MB', 'GB', 'TB', 'PB', 'EB'];

  /** Decimal bytes, matching the CLI: 1,000 B = 1.00 kB. */
  V.bytes = function (n) {
    n = Number(n) || 0;
    if (n < 0) return '-' + V.bytes(-n);
    if (n < 1000) return Math.round(n) + ' B';
    var i = -1;
    do { n /= 1000; i++; } while (n >= 1000 && i < UNITS.length - 1);
    var digits = n >= 100 ? 0 : n >= 10 ? 1 : 2;
    return n.toFixed(digits) + ' ' + UNITS[i];
  };

  /** Counts: full under 10,000, compact above (12.9K, 4.2M). */
  V.count = function (n) {
    n = Number(n) || 0;
    var a = Math.abs(n);
    if (a < 10000) return Math.round(n).toLocaleString('en-US');
    var steps = [[1e12, 'T'], [1e9, 'B'], [1e6, 'M'], [1e3, 'K']];
    for (var i = 0; i < steps.length; i++) {
      if (a >= steps[i][0]) {
        var v = n / steps[i][0];
        return (Math.abs(v) >= 100 ? v.toFixed(0) : v.toFixed(1)).replace(/\.0$/, '') + steps[i][1];
      }
    }
    return String(n);
  };

  V.pct = function (v, digits) {
    if (!isFinite(v)) return '-';
    return Number(v).toFixed(digits === undefined ? 1 : digits) + '%';
  };

  V.share = function (part, whole) {
    return whole > 0 ? Math.max(0, Math.min(1, part / whole)) : 0;
  };

  /** "2026-11-30 14:05" in UTC, or "-". */
  V.datetime = function (iso) {
    if (!iso) return '-';
    var d = new Date(iso);
    if (isNaN(d.getTime())) return '-';
    return d.toISOString().slice(0, 16).replace('T', ' ');
  };

  V.date = function (iso) {
    return iso ? V.datetime(iso).slice(0, 10) : '-';
  };

  /** Splits a whole into drawable parts: zero parts are dropped, shares sum to 1. */
  V.segments = function (parts) {
    var total = 0;
    parts.forEach(function (p) { total += Math.max(0, Number(p.value) || 0); });
    return parts
      .filter(function (p) { return (Number(p.value) || 0) > 0; })
      .map(function (p) {
        var share = V.share(p.value, total);
        return { key: p.key, label: p.label, value: p.value, cls: p.cls, share: share,
                 // print the share inside the block only when it has room
                 inline: share >= 0.12 };
      });
  };

  /** "#/jobs/opt_1" -> {view: "jobs", id: "opt_1"}; unknown -> overview. */
  V.parseRoute = function (hash) {
    var parts = String(hash || '').replace(/^#\/?/, '').split('/');
    var known = ['overview', 'assets', 'scans', 'jobs', 'calibration', 'settings'];
    var view = known.indexOf(parts[0]) >= 0 ? parts[0] : 'overview';
    var id = parts[1] ? decodeURIComponent(parts[1]) : '';
    return { view: view, id: id };
  };

  /** Default scan window: the last n full UTC days, as YYYY-MM-DD. */
  V.lastDays = function (now, n) {
    var end = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()));
    var start = new Date(end.getTime() - n * 86400000);
    return { from: start.toISOString().slice(0, 10), to: end.toISOString().slice(0, 10) };
  };

  var TERMINAL = { completed: 1, partial: 1, failed: 1, cancelled: 1, rolled_back: 1 };
  V.isTerminal = function (status) { return !!TERMINAL[status]; };

  V.statusClass = function (status) {
    if (status === 'completed' || status === 'rolled_back') return 'good';
    if (status === 'failed' || status === 'cancelled') return 'bad';
    if (status === 'partial') return 'high';
    return 'run';
  };

  /** Short label for a manifest entry, matching `vyom optimize show`. */
  V.entryLabel = function (e) {
    if (e.operation === 'delete-copy' && e.status === 'rolled_back') return 'deleted';
    if (e.status === 'failed') return 'failed';
    if (e.status === 'skipped' && String(e.reason || '').indexOf('quality gate') === 0) return 'rejected';
    if (e.status === 'skipped') return 'skipped';
    return e.dry_run ? 'would write' : 'written';
  };

  global.Vyom = V;
  if (typeof document === 'undefined') return; // loaded for unit tests

  // ------------------------------------------------------------------- DOM

  /** el(tag, {class, text, attrs, on}, ...children). Text only, never HTML. */
  function el(tag, opts) {
    var node = document.createElement(tag);
    opts = opts || {};
    if (opts['class']) node.className = opts['class'];
    if (opts.text !== undefined && opts.text !== null) node.textContent = String(opts.text);
    var attrs = opts.attrs || {};
    Object.keys(attrs).forEach(function (k) {
      if (/^on/i.test(k) || k.toLowerCase() === 'style') throw new Error('el: refusing attribute ' + k);
      if (attrs[k] !== undefined && attrs[k] !== null && attrs[k] !== false) node.setAttribute(k, attrs[k] === true ? '' : String(attrs[k]));
    });
    var on = opts.on || {};
    Object.keys(on).forEach(function (ev) { node.addEventListener(ev, on[ev]); });
    for (var i = 2; i < arguments.length; i++) append(node, arguments[i]);
    return node;
  }

  function append(node, child) {
    if (child === null || child === undefined || child === false) return;
    if (Array.isArray(child)) { child.forEach(function (c) { append(node, c); }); return; }
    node.appendChild(typeof child === 'object' ? child : document.createTextNode(String(child)));
  }

  function clear(node) { while (node.firstChild) node.removeChild(node.firstChild); }

  // ------------------------------------------------------------- state & API

  var TOKEN_KEY = 'vyom.token';
  var THEME_KEY = 'vyom.theme';
  var state = { me: null, generation: 0 };

  function store(kind) {
    try { return kind === 'session' ? global.sessionStorage : global.localStorage; } catch (e) { return null; }
  }
  function getToken() { var s = store('session'); try { return s ? s.getItem(TOKEN_KEY) || '' : ''; } catch (e) { return ''; } }
  function setToken(t) {
    var s = store('session');
    try { if (s) { if (t) s.setItem(TOKEN_KEY, t); else s.removeItem(TOKEN_KEY); } } catch (e) { /* private mode */ }
  }

  function api(path, opts) {
    opts = opts || {};
    var headers = { 'Accept': 'application/json' };
    var token = getToken();
    if (token) headers['Authorization'] = 'Bearer ' + token;
    var init = { method: opts.method || 'GET', headers: headers, credentials: 'omit', cache: 'no-store' };
    if (opts.body !== undefined) {
      headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(opts.body);
    }
    return fetch('/api/v1' + path, init).then(function (res) {
      if (res.status === 204) return null;
      var ct = res.headers.get('Content-Type') || '';
      var body = ct.indexOf('json') >= 0 ? res.json() : res.text();
      return body.then(function (data) {
        if (!res.ok) {
          var err = new Error((data && data.error && data.error.message) || res.statusText);
          err.status = res.status;
          err.kind = data && data.error && data.error.kind;
          throw err;
        }
        return data;
      });
    });
  }

  function loadMe() {
    return api('/me').then(function (me) { state.me = me; return me; }, function (err) {
      state.me = null;
      if (err.status !== 401) throw err;
      return null;
    }).then(function (me) { renderWho(); return me; });
  }

  function can(scope) { return !!(state.me && state.me.can && state.me.can[scope]); }

  function renderWho() {
    var who = document.getElementById('who');
    clear(who);
    if (!state.me) { append(who, el('a', { text: 'Sign in', attrs: { href: '#/settings' } })); return; }
    if (state.me.anonymous) { append(who, 'Read-only (no token)'); return; }
    append(who, state.me.name + ' · ' + state.me.scopes.join(', '));
  }

  // ------------------------------------------------------- tooltip & toast

  var tip;
  function attachTip(node, describe) {
    function show(x, y) {
      clear(tip);
      describe().forEach(function (line, i) { append(tip, el(i === 0 ? 'strong' : 'div', { text: line, 'class': i === 0 ? '' : 'tk' })); });
      tip.hidden = false;
      var w = tip.offsetWidth, h = tip.offsetHeight;
      var left = Math.min(x + 14, global.innerWidth - w - 8);
      var top = y + 16 + h > global.innerHeight ? y - h - 12 : y + 16;
      tip.style.left = Math.max(8, left) + 'px';
      tip.style.top = Math.max(8, top) + 'px';
    }
    function hide() { tip.hidden = true; }
    node.addEventListener('pointermove', function (e) { show(e.clientX, e.clientY); });
    node.addEventListener('pointerleave', hide);
    node.addEventListener('focus', function () { var r = node.getBoundingClientRect(); show(r.left, r.bottom); });
    node.addEventListener('blur', hide);
  }

  var toastTimer;
  function toast(msg) {
    var t = document.getElementById('toast');
    t.textContent = msg;
    t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { t.hidden = true; }, 5000);
  }

  // ---------------------------------------------------------------- charts

  /** Tall segmented bar: one whole split into parts, with legend and table. */
  function segmentedBar(title, parts, total) {
    var segs = V.segments(parts);
    var bar = el('div', { 'class': 'segbar', attrs: { role: 'img', 'aria-label': title + ': ' +
      segs.map(function (s) { return s.label + ' ' + V.bytes(s.value) + ' (' + V.pct(s.share * 100) + ')'; }).join(', ') } });
    segs.forEach(function (s) {
      var seg = el('div', { 'class': 'seg ' + s.cls, text: s.inline ? V.pct(s.share * 100, 0) : '', attrs: { tabindex: 0, 'aria-label': s.label } });
      seg.style.flexBasis = (s.share * 100) + '%';
      seg.style.flexGrow = '0';
      attachTip(seg, function () { return [V.bytes(s.value), s.label + ' · ' + V.pct(s.share * 100) + ' of ' + V.bytes(total)]; });
      append(bar, seg);
    });
    var legend = el('div', { 'class': 'legend' }, segs.map(function (s) {
      return el('span', null, el('span', { 'class': 'key ' + s.cls }), s.label);
    }));
    return [bar, legend, tableView(['Part', 'Bytes', 'Share'], segs.map(function (s) {
      return [s.label, V.bytes(s.value), V.pct(s.share * 100)];
    }))];
  }

  /** Ranked horizontal bars on one baseline, one hue. */
  function rankedBars(rows, valueFmt, describe) {
    var max = 0;
    rows.forEach(function (r) { max = Math.max(max, r.value); });
    var grid = el('div', { 'class': 'bars' });
    rows.forEach(function (r) {
      var bar = el('div', { 'class': 'bar' + (r.value > 0 ? '' : ' zero'), attrs: { tabindex: 0, 'aria-label': r.label + ': ' + valueFmt(r.value) } });
      bar.style.width = (max > 0 ? 100 * r.value / max : 0) + '%';
      attachTip(bar, function () { return describe(r); });
      append(grid, [el('div', { 'class': 'name', text: r.label }), el('div', { 'class': 'track' }, bar), el('div', { 'class': 'val', text: valueFmt(r.value) })]);
    });
    return grid;
  }

  function meter(share, label) {
    var m = el('div', { 'class': 'meter', attrs: { role: 'img', 'aria-label': label } });
    var fill = el('span');
    fill.style.width = (V.share(share, 1) * 100) + '%';
    append(m, fill);
    return m;
  }

  function tableView(head, rows) {
    return el('details', null, el('summary', { text: 'Show as table' }),
      el('div', { 'class': 'table-wrap' }, el('table', null,
        el('thead', null, el('tr', null, head.map(function (h, i) { return el('th', { text: h, 'class': i ? 'num' : '' }); }))),
        el('tbody', null, rows.map(function (r) { return el('tr', null, r.map(function (c, i) { return el('td', { text: c, 'class': i ? 'num' : '' }); })); })))));
  }

  function badge(cls, text) {
    return el('span', { 'class': 'badge ' + cls }, el('span', { 'class': 'dot', attrs: { 'aria-hidden': 'true' } }), text);
  }

  function tile(label, value, note, hero) {
    return el('figure', { 'class': 'tile card' + (hero ? ' hero' : '') },
      el('div', { 'class': 'label', text: label }), el('div', { 'class': 'value', text: value }),
      note ? el('div', { 'class': 'note', text: note }) : null);
  }

  // ----------------------------------------------------------------- views

  var main;

  function render(content) {
    clear(main);
    main.classList.remove('refreshing');
    append(main, content);
  }

  function failure(err) {
    if (err && err.status === 401) {
      return el('div', { 'class': 'notice error' }, 'This view needs an API token. ', el('a', { text: 'Sign in', attrs: { href: '#/settings' } }), '.');
    }
    if (err && err.status === 403) return el('div', { 'class': 'notice error', text: err.message });
    return el('div', { 'class': 'notice error', text: (err && err.message) || 'Request failed' });
  }

  function emptyScanState() {
    return [el('h1', { text: 'No completed scan yet' }),
      el('p', { 'class': 'sub', text: 'Run a scan to see which media assets carry your CDN traffic.' }),
      can('scan') ? el('a', { 'class': 'btn', text: 'Start a scan', attrs: { href: '#/scans' } })
                  : el('p', { 'class': 'muted', text: 'Starting a scan needs a token with the scan scope; or run `vyom scan` on the server.' })];
  }

  var CLASS_ORDER = ['critical', 'high', 'medium', 'low'];
  var CLASS_LABEL = { critical: 'Critical', high: 'High', medium: 'Medium', low: 'Low' };

  function viewOverview() {
    return api('/report?limit=10').then(function (r) {
      var s = r.scan, c = s.counts;
      var matchedShare = V.share(c.matched_traffic, c.media_bytes_delivered);
      var savingsShare = V.share(c.potential_savings, c.matched_traffic);
      var byClass = {};
      (r.classes || []).forEach(function (cl) { byClass[cl['class']] = cl; });
      var opp = CLASS_ORDER.filter(function (k) { return k !== 'low' && byClass[k]; })
        .map(function (k) { return CLASS_LABEL[k] + ' ' + byClass[k].assets; }).join(' · ');
      var costNote = r.cost ? 'about ' + r.cost.currency + ' ' + r.cost.per_30_days.toFixed(2) + ' per 30 days' : '';

      var out = [
        el('div', { 'class': 'row' }, el('h1', { text: 'Overview' }), el('span', { 'class': 'spacer' }), badge(V.statusClass(s.status), s.status)),
        el('p', { 'class': 'sub' }, 'Scan ', el('code', { text: s.id }), ' · ', V.date(s.window.start) + ' to ' + V.date(s.window.end) + ' (UTC)', ' · policy ' + (s.policy_name || 'default')),
        el('div', { 'class': 'grid kpis' },
          tile('Projected savings', V.bytes(c.potential_savings), V.pct(savingsShare * 100) + ' of matched media traffic' + (costNote ? '; ' + costNote : ''), true),
          tile('Media traffic', V.bytes(c.media_bytes_delivered), 'of ' + V.bytes(c.bytes_delivered) + ' CDN traffic'),
          tile('Matched to storage', V.pct(matchedShare * 100), V.count(c.assets) + ' assets'),
          tile('Opportunities', V.count(c.opportunities), opp || 'none above low'))
      ];

      var kept = Math.max(0, c.matched_traffic - c.potential_savings);
      var unmatched = Math.max(0, c.media_bytes_delivered - c.matched_traffic);
      var split = el('section', { 'class': 'card' }, el('h2', { text: 'Where the media traffic goes' }),
        segmentedBar('Media traffic', [
          { key: 'savings', label: 'Projected savings', value: c.potential_savings, cls: 'emph' },
          { key: 'kept', label: 'Remaining after optimization', value: kept, cls: 'ctx' },
          { key: 'unmatched', label: 'Not matched to storage', value: unmatched, cls: 'ctx2' }
        ], c.media_bytes_delivered));

      var classRows = CLASS_ORDER.map(function (k) {
        var cl = byClass[k] || { assets: 0, potential_savings: 0, current_bytes: 0 };
        return { label: CLASS_LABEL[k], value: cl.potential_savings, cl: cl };
      });
      var classes = el('section', { 'class': 'card' }, el('h2', { text: 'Projected savings by impact class' }),
        rankedBars(classRows, V.bytes, function (row) {
          return [V.bytes(row.value), row.label + ' · ' + V.count(row.cl.assets) + ' assets · ' + V.bytes(row.cl.current_bytes) + ' delivered'];
        }),
        tableView(['Class', 'Assets', 'Delivered', 'Projected savings'], classRows.map(function (row) {
          return [row.label, V.count(row.cl.assets), V.bytes(row.cl.current_bytes), V.bytes(row.value)];
        })));
      out.push(el('div', { 'class': 'grid two' }, split, classes));

      out.push(el('section', { 'class': 'card' },
        el('div', { 'class': 'row' }, el('h2', { text: 'Top assets by priority' }), el('span', { 'class': 'spacer' }),
          el('a', { text: 'All assets', attrs: { href: '#/assets' } })),
        topTable(r.top || [])));

      var basis = basisText(c);
      var notes = [basis].concat(r.notes || []);
      if (s.warnings && s.warnings.length) {
        out.push(el('section', { 'class': 'card' }, el('h2', { text: 'Warnings' }),
          el('ul', { 'class': 'warnings' }, s.warnings.map(function (w) { return el('li', { text: w }); }))));
      }
      out.push(el('section', { 'class': 'card' }, el('h2', { text: 'About these numbers' }),
        el('ul', { 'class': 'warnings' }, notes.map(function (n) { return el('li', { 'class': 'muted', text: n }); }))));
      return out;
    }, function (err) {
      if (err.status === 404) return emptyScanState();
      throw err;
    });
  }

  function basisText(c) {
    var parts = [];
    if (c.measured_assets) parts.push(c.measured_assets + ' asset(s) use sizes measured by optimize jobs');
    if (c.calibrated_pairs) parts.push('ratios calibrated from ' + c.calibration_samples + ' measured encodes for ' + c.calibrated_pairs + ' format conversion(s)');
    return parts.length ? 'Projection basis: ' + parts.join('; ') + '; built-in ratios elsewhere.'
                        : 'Projection basis: built-in format ratios. Run an optimize dry run to measure and calibrate.';
  }

  function topTable(rows) {
    if (!rows.length) return el('p', { 'class': 'muted', text: 'No assets in this scan.' });
    return el('div', { 'class': 'table-wrap' }, el('table', null,
      el('thead', null, el('tr', null, ['#', 'Class', 'URL', 'Delivered', 'Share', 'Requests', 'Object', 'Dimensions', 'Projected savings']
        .map(function (h, i) { return el('th', { text: h, 'class': [0, 3, 5, 6, 8].indexOf(i) >= 0 ? 'num' : '' }); }))),
      el('tbody', null, rows.map(function (row) {
        var imp = row.impact, a = row.asset || {};
        return el('tr', null,
          el('td', { 'class': 'num', text: row.rank }),
          el('td', null, badge(imp['class'], CLASS_LABEL[imp['class']] || imp['class'])),
          el('td', { 'class': 'url', text: imp.url, attrs: { title: (imp.reasons || []).join('\n') } }),
          el('td', { 'class': 'num', text: V.bytes(imp.current_bytes) }),
          el('td', null, meter(imp.delivered_share, V.pct(imp.delivered_share * 100) + ' of media traffic')),
          el('td', { 'class': 'num', text: V.count(imp.requests) }),
          el('td', { 'class': 'num', text: a.size_bytes ? V.bytes(a.size_bytes) : '-' }),
          el('td', { text: a.width ? a.width + '×' + a.height : '-' }),
          el('td', { 'class': 'num', text: imp.potential_savings > 0 ? V.bytes(imp.potential_savings) + ' (' + V.pct(imp.savings_percent, 0) + ')' : '-' }));
      }))));
  }

  var assetQuery = { scan: '', sort: 'priority_score', order: 'desc', offset: 0, limit: 50 };

  function viewAssets() {
    return api('/scans?limit=50').then(function (scans) {
      var usable = (scans.items || []).filter(function (s) { return s.status === 'completed' || s.status === 'partial'; });
      if (!usable.length) return emptyScanState();
      if (!assetQuery.scan || !usable.some(function (s) { return s.id === assetQuery.scan; })) assetQuery.scan = usable[0].id;
      var q = '/impacts?scan_id=' + encodeURIComponent(assetQuery.scan) + '&limit=' + assetQuery.limit + '&offset=' + assetQuery.offset +
              '&sort=' + assetQuery.sort + '&order=' + assetQuery.order;
      return api(q).then(function (page) {
        var select = el('select', { attrs: { 'aria-label': 'Scan' }, on: { change: function (e) { assetQuery.scan = e.target.value; assetQuery.offset = 0; route(); } } },
          usable.map(function (s) {
            return el('option', { text: V.date(s.window.start) + ' to ' + V.date(s.window.end) + ' · ' + s.id, attrs: { value: s.id, selected: s.id === assetQuery.scan } });
          }));
        function sortHead(label, col) {
          var active = assetQuery.sort === col;
          return el('th', { 'class': 'num', attrs: { 'aria-sort': active ? (assetQuery.order === 'desc' ? 'descending' : 'ascending') : 'none' } },
            el('button', { 'class': 'sort', text: label + (active ? (assetQuery.order === 'desc' ? ' ↓' : ' ↑') : ''), on: { click: function () {
              assetQuery.order = active && assetQuery.order === 'desc' ? 'asc' : 'desc';
              assetQuery.sort = col; assetQuery.offset = 0; route();
            } } }));
        }
        var total = page.page.total;
        var table = el('div', { 'class': 'table-wrap' }, el('table', null,
          el('thead', null, el('tr', null, el('th', { text: 'Class' }), el('th', { text: 'URL' }), sortHead('Priority', 'priority_score'),
            sortHead('Delivered', 'current_bytes'), sortHead('Requests', 'requests'), sortHead('Projected savings', 'potential_savings'), el('th', { text: 'Why' }))),
          el('tbody', null, page.items.map(function (imp) {
            return el('tr', null, el('td', null, badge(imp['class'], CLASS_LABEL[imp['class']] || imp['class'])),
              el('td', { 'class': 'url', text: imp.url }), el('td', { 'class': 'num', text: imp.priority_score.toFixed(1) }),
              el('td', { 'class': 'num', text: V.bytes(imp.current_bytes) }), el('td', { 'class': 'num', text: V.count(imp.requests) }),
              el('td', { 'class': 'num', text: imp.potential_savings > 0 ? V.bytes(imp.potential_savings) + ' (' + V.pct(imp.savings_percent, 0) + ')' : '-' }),
              el('td', { 'class': 'muted', text: (imp.reasons || [])[0] || '' }));
          }))));
        var pager = el('div', { 'class': 'pager' },
          el('span', { 'class': 'muted', text: total ? (assetQuery.offset + 1) + '–' + Math.min(total, assetQuery.offset + page.items.length) + ' of ' + V.count(total) : '0' }),
          el('button', { text: 'Previous', attrs: { disabled: assetQuery.offset === 0 }, on: { click: function () { assetQuery.offset = Math.max(0, assetQuery.offset - assetQuery.limit); route(); } } }),
          el('button', { text: 'Next', attrs: { disabled: assetQuery.offset + page.items.length >= total }, on: { click: function () { assetQuery.offset += assetQuery.limit; route(); } } }));
        return [el('h1', { text: 'Assets' }), el('p', { 'class': 'sub', text: 'Every matched asset of a scan, ranked by priority.' }),
          el('div', { 'class': 'card' }, el('div', { 'class': 'row' }, select), el('br'), table, pager)];
      });
    });
  }

  function viewScans() {
    return api('/scans?limit=50').then(function (page) {
      var out = [el('h1', { text: 'Scans' }), el('p', { 'class': 'sub', text: 'Each scan fetches CDN traffic, lists storage, matches the two and scores every asset.' })];
      if (can('scan')) {
        var w = V.lastDays(new Date(), 7);
        var from = el('input', { attrs: { type: 'date', value: w.from, required: true } });
        var to = el('input', { attrs: { type: 'date', value: w.to, required: true } });
        var btn = el('button', { 'class': 'primary', text: 'Start scan' });
        var form = el('form', { 'class': 'card row', on: { submit: function (e) {
          e.preventDefault();
          btn.disabled = true;
          api('/scans', { method: 'POST', body: { from: from.value, to: to.value } }).then(function (job) {
            toast('Scan ' + job.id + ' started');
            route(); // the list now shows it running, which starts polling
          }, function (err) { toast(err.message); btn.disabled = false; });
        } } }, el('label', { 'class': 'field' }, 'From', from), el('label', { 'class': 'field' }, 'To (exclusive)', to), el('span', { 'class': 'spacer' }), btn);
        out.push(form);
      }
      var rows = page.items || [];
      var running = rows.filter(function (s) { return !V.isTerminal(s.status); })[0];
      if (running) follow('/scans/' + encodeURIComponent(running.id), route);
      out.push(el('div', { 'class': 'card' }, rows.length ? el('div', { 'class': 'table-wrap' }, el('table', null,
        el('thead', null, el('tr', null, ['Scan', 'Started', 'Window', 'Status', 'Assets', 'Projected savings', 'Source'].map(function (h, i) {
          return el('th', { text: h, 'class': i === 4 || i === 5 ? 'num' : '' }); }))),
        el('tbody', null, rows.map(function (s) {
          var status = V.isTerminal(s.status) ? s.status : s.status + ' · ' + (s.current_stage || '') + ' ' + Math.round(s.progress_pct || 0) + '%';
          return el('tr', null, el('td', null, el('code', { text: s.id })), el('td', { text: V.datetime(s.started_at) }),
            el('td', { text: V.date(s.window.start) + ' to ' + V.date(s.window.end) }),
            el('td', { attrs: { title: s.error || '' } }, badge(V.statusClass(s.status), status)),
            el('td', { 'class': 'num', text: V.count(s.counts.assets) }), el('td', { 'class': 'num', text: V.bytes(s.counts.potential_savings) }),
            el('td', { text: s.source || '-' }));
        })))) : el('p', { 'class': 'muted', text: 'No scans yet.' })));
      return out;
    });
  }

  function viewJobs() {
    return api('/optimizations?limit=50').then(function (page) {
      var out = [el('h1', { text: 'Optimize' }),
        el('p', { 'class': 'sub', text: 'Dry runs encode and measure without writing. Applying writes new copies next to the originals; originals are never modified.' })];
      if (can('scan')) {
        var limit = el('input', { attrs: { type: 'number', min: 1, max: 1000, value: 20, 'aria-label': 'Number of assets' } });
        var dry = el('button', { text: 'Dry run', 'class': 'primary', on: { click: function () { startJob(false); } } });
        var apply = can('apply') ? el('button', { text: 'Apply', 'class': 'danger', on: { click: function () { startJob(true); } } }) : null;
        var startJob = function (doApply) {
          var n = parseInt(limit.value, 10) || 20;
          if (doApply && !global.confirm('Write optimized copies of up to ' + n + ' assets to storage?\n\nOriginals are not modified, and the job can be rolled back.')) return;
          dry.disabled = true; if (apply) apply.disabled = true;
          api('/optimizations', { method: 'POST', body: { limit: n, apply: doApply } }).then(function (job) {
            toast((doApply ? 'Apply' : 'Dry run') + ' ' + job.id + ' started');
            location.hash = '#/jobs/' + encodeURIComponent(job.id);
          }, function (err) { toast(err.message); dry.disabled = false; if (apply) apply.disabled = false; });
        };
        out.push(el('div', { 'class': 'card row' }, el('label', { 'class': 'field' }, 'Top opportunities from the latest scan', limit),
          el('span', { 'class': 'spacer' }), dry, apply));
      }
      var rows = page.items || [];
      out.push(el('div', { 'class': 'card' }, rows.length ? el('div', { 'class': 'table-wrap' }, el('table', null,
        el('thead', null, el('tr', null, ['Job', 'Started', 'Mode', 'Status', 'Accepted', 'Written', 'Skipped', 'Failed', 'Saved'].map(function (h, i) {
          return el('th', { text: h, 'class': i >= 4 ? 'num' : '' }); }))),
        el('tbody', null, rows.map(function (j) {
          var c = j.counts;
          return el('tr', null, el('td', null, el('a', { text: j.id, attrs: { href: '#/jobs/' + encodeURIComponent(j.id) } })),
            el('td', { text: V.datetime(j.started_at) }), el('td', { text: j.dry_run ? 'dry run' : 'apply' }),
            el('td', null, badge(V.statusClass(j.status), j.status)), el('td', { 'class': 'num', text: c.candidates }),
            el('td', { 'class': 'num', text: c.written }), el('td', { 'class': 'num', text: c.skipped }), el('td', { 'class': 'num', text: c.failed }),
            el('td', { 'class': 'num', text: c.bytes_before ? V.pct(100 * c.bytes_saved / c.bytes_before, 0) : '-' }));
        })))) : el('p', { 'class': 'muted', text: 'No optimize jobs yet.' })));
      return out;
    });
  }

  function viewJob(id) {
    return Promise.all([api('/optimizations/' + encodeURIComponent(id)), api('/optimizations/' + encodeURIComponent(id) + '/manifest')]).then(function (res) {
      var j = res[0], m = res[1] || [], c = j.counts;
      if (!V.isTerminal(j.status)) follow('/optimizations/' + encodeURIComponent(id), route);
      var out = [el('p', null, el('a', { text: '← All jobs', attrs: { href: '#/jobs' } })),
        el('div', { 'class': 'row' }, el('h1', { text: (j.dry_run ? 'Dry run ' : 'Applied job ') }), el('code', { text: j.id }),
          el('span', { 'class': 'spacer' }), badge(V.statusClass(j.status), j.status))];
      if (j.error) out.push(el('div', { 'class': 'notice error', text: j.error }));
      out.push(el('div', { 'class': 'grid kpis' },
        tile('Objects', c.bytes_before ? V.bytes(c.bytes_before) + ' → ' + V.bytes(c.bytes_after) : '-', c.bytes_before ? V.pct(100 * c.bytes_saved / c.bytes_before) + ' smaller (measured)' : '', true),
        tile('Accepted', V.count(c.candidates), V.count(c.rejected) + ' rejected by the quality gate'),
        tile(j.dry_run ? 'Would write' : 'Written', V.count(j.dry_run ? c.candidates : c.written), V.count(c.skipped - c.rejected) + ' skipped'),
        tile('Failed', V.count(c.failed), 'of ' + V.count(c.considered) + ' considered')));
      if (can('apply') && !j.dry_run && j.status !== 'rolled_back' && V.isTerminal(j.status) && c.written > 0) {
        out.push(el('div', { 'class': 'card row' }, el('span', { 'class': 'muted', text: 'Rollback deletes the copies this job wrote, each only if unchanged since.' }),
          el('span', { 'class': 'spacer' }), el('button', { 'class': 'danger', text: 'Roll back', on: { click: function (e) {
            if (!global.confirm('Delete the ' + c.written + ' copies written by ' + j.id + '? Originals are not touched.')) return;
            e.target.disabled = true;
            api('/optimizations/' + encodeURIComponent(j.id) + '/rollback', { method: 'POST' }).then(function (r) {
              toast('Deleted ' + r.rollback.deleted + ', kept ' + r.rollback.kept_modified + ' changed, ' + r.rollback.failed + ' failed');
              route();
            }, function (err) { toast(err.message); e.target.disabled = false; });
          } } })));
      }
      out.push(el('div', { 'class': 'card' }, el('h2', { text: 'Manifest' }), m.length ? el('div', { 'class': 'table-wrap' }, el('table', null,
        el('thead', null, el('tr', null, ['Result', 'Asset', 'Original', 'Optimized', 'Saved', 'SSIM', 'PSNR', 'Output', 'Detail'].map(function (h, i) {
          return el('th', { text: h, 'class': [2, 3, 4, 5, 6].indexOf(i) >= 0 ? 'num' : '' }); }))),
        el('tbody', null, m.map(function (e) {
          var measured = e.original_size > 0 && e.optimized_size > 0;
          var lbl = V.entryLabel(e);
          var cls = lbl === 'failed' ? 'bad' : lbl === 'rejected' ? 'high' : lbl === 'skipped' ? '' : 'good';
          return el('tr', null, el('td', null, badge(cls, lbl)), el('td', { 'class': 'url', text: e.asset }),
            el('td', { 'class': 'num', text: measured ? V.bytes(e.original_size) : '-' }), el('td', { 'class': 'num', text: measured ? V.bytes(e.optimized_size) : '-' }),
            el('td', { 'class': 'num', text: measured ? V.pct(100 * (e.original_size - e.optimized_size) / e.original_size, 0) : '-' }),
            el('td', { 'class': 'num', text: measured ? e.ssim.toFixed(4) : '-' }), el('td', { 'class': 'num', text: measured ? e.psnr.toFixed(1) : '-' }),
            el('td', { text: e.encoded_width ? e.encoded_width + '×' + e.encoded_height : '-' }),
            el('td', { 'class': 'url muted', text: e.reason || (e.optimized_key ? '→ ' + e.optimized_key : '') }));
        })))) : el('p', { 'class': 'muted', text: 'No entries yet.' })));
      return out;
    });
  }

  function viewCalibration() {
    return api('/calibration').then(function (c) {
      var out = [el('h1', { text: 'Calibration' }),
        el('p', { 'class': 'sub', text: 'Size ratios (encoded / original at quality 80, no resizing) learned from measured encodes. Scans use the measured median once a conversion has ' + c.min_samples + ' samples.' })];
      var pairs = c.pairs || [];
      if (!pairs.length) {
        out.push(el('div', { 'class': 'card muted', text: 'No measurements yet. An optimize dry run measures real encodes.' }));
        return out;
      }
      out.push(el('div', { 'class': 'card' }, el('div', { 'class': 'table-wrap' }, el('table', null,
        el('thead', null, el('tr', null, ['Conversion', 'Samples', 'Built-in', 'Measured median', 'Middle 50%', 'In use'].map(function (h, i) {
          return el('th', { text: h, 'class': i >= 1 && i <= 4 ? 'num' : '' }); }))),
        el('tbody', null, pairs.map(function (p) {
          return el('tr', null, el('td', { text: p.from + ' → ' + p.to }), el('td', { 'class': 'num', text: p.samples }),
            el('td', { 'class': 'num', text: p.has_default ? p['default'].toFixed(3) : '-' }), el('td', { 'class': 'num', text: p.median.toFixed(3) }),
            el('td', { 'class': 'num', text: p.p25.toFixed(3) + ' – ' + p.p75.toFixed(3) }),
            el('td', null, p.used ? badge('good', 'measured') : el('span', { 'class': 'muted', text: 'built-in (needs ' + c.min_samples + ')' })));
        })))), el('p', { 'class': 'muted', text: c.samples + ' measured encodes. Assets optimized at the current format and quality use their own measured size.' })));
      return out;
    });
  }

  function viewSettings() {
    var input = el('input', { attrs: { type: 'password', autocomplete: 'off', spellcheck: 'false', placeholder: 'vyom_...', 'aria-label': 'API token', size: 48 } });
    var status = el('p', { 'class': 'muted', attrs: { 'aria-live': 'polite' } });
    var form = el('form', { on: { submit: function (e) {
      e.preventDefault();
      setToken(input.value.trim());
      input.value = '';
      loadMe().then(function (me) {
        status.textContent = me && !me.anonymous ? 'Signed in as ' + me.name + ' (' + me.scopes.join(', ') + ').' : 'That token was not accepted.';
        if (!me || me.anonymous) setToken('');
        renderWho();
      }, function (err) { status.textContent = err.message; });
    } } }, el('div', { 'class': 'row' }, input, el('button', { 'class': 'primary', text: 'Sign in', attrs: { type: 'submit' } }),
      el('button', { text: 'Sign out', attrs: { type: 'button' }, on: { click: function () { setToken(''); state.me = null; loadMe().then(function () { status.textContent = 'Signed out.'; }); } } })));

    var theme = el('select', { attrs: { 'aria-label': 'Theme' }, on: { change: function (e) { applyTheme(e.target.value, true); } } },
      ['auto', 'light', 'dark'].map(function (t) { return el('option', { text: t, attrs: { value: t, selected: currentTheme() === t } }); }));

    return Promise.resolve([el('h1', { text: 'Settings' }),
      el('section', { 'class': 'card' }, el('h2', { text: 'API token' }),
        el('p', { 'class': 'muted' }, 'Create one on the server with ', el('code', { text: 'vyom token create --name dashboard --scope read' }),
          '. The token is kept in this browser tab only and is cleared when the tab closes.'),
        form, status),
      el('section', { 'class': 'card' }, el('h2', { text: 'Appearance' }), el('label', { 'class': 'field' }, 'Theme', theme))]);
  }

  // ------------------------------------------------------------- routing

  var pollTimer;
  /** Polls a job URL until it finishes, re-rendering the current view. */
  function follow(path, onTick) {
    var gen = state.generation;
    clearTimeout(pollTimer);
    (function tick() {
      pollTimer = setTimeout(function () {
        if (gen !== state.generation) return;
        api(path).then(function (job) {
          if (gen !== state.generation) return;
          onTick();
          if (V.isTerminal(job.status)) toast(job.id + ' ' + job.status);
        }, function () { /* keep the last render */ });
      }, 1500);
    })();
  }

  function route() {
    var r = V.parseRoute(location.hash);
    state.generation++;
    clearTimeout(pollTimer);
    var links = document.querySelectorAll('nav a');
    for (var i = 0; i < links.length; i++) {
      if (links[i].getAttribute('data-route') === r.view) links[i].setAttribute('aria-current', 'page');
      else links[i].removeAttribute('aria-current');
    }
    if (main.firstChild) main.classList.add('refreshing');
    var gen = state.generation;
    var view = { overview: viewOverview, assets: viewAssets, scans: viewScans, calibration: viewCalibration, settings: viewSettings }[r.view];
    if (r.view === 'jobs') view = r.id ? function () { return viewJob(r.id); } : viewJobs;
    Promise.resolve().then(view).then(function (content) {
      if (gen === state.generation) render(content);
    }, function (err) {
      if (gen === state.generation) render(failure(err));
    });
  }

  function currentTheme() {
    var s = store('local');
    try { return (s && s.getItem(THEME_KEY)) || 'auto'; } catch (e) { return 'auto'; }
  }
  function applyTheme(t, save) {
    if (t === 'light' || t === 'dark') document.documentElement.setAttribute('data-theme', t);
    else document.documentElement.removeAttribute('data-theme');
    if (save) { var s = store('local'); try { if (s) s.setItem(THEME_KEY, t); } catch (e) { /* ignore */ } }
  }

  function init() {
    main = document.getElementById('main');
    tip = document.getElementById('tooltip');
    applyTheme(currentTheme(), false);
    global.addEventListener('hashchange', route);
    loadMe().then(route, function (err) { render(failure(err)); });
    global.addEventListener('keydown', function (e) { if (e.key === 'Escape') tip.hidden = true; });
  }

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})(typeof window !== 'undefined' ? window : this);
