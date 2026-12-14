// input_view.js -- the declared inputs in dg_viewer.
//
// df::add_recorded_streams writes, for every input ess/inputs/recorded
// names (lib/ess_inputs-1.0.tm, docs/datafiles.md "Declared inputs"):
//
//   input_NAME              its descriptor, JSON, one string per row: kind
//                           (xy axis pointer dir8 buttons), frame (screen
//                           device), units, fields, side {role: column},
//                           events [roles], config {datapoint: value}, meta
//   input_NAME_t            sample times, ms from the obs onset
//   input_NAME_<field>      one column per field
//   input_NAME_<role>[_t]   each side stream that has records
//
// Two views, both driven by the descriptor alone -- nothing here knows a
// system:
//
//   lanes  one lane per input on the trial's time axis, under the eye
//          trace (or the event strip): 2-D and 1-D values as traces, a
//          d-pad as direction segments, buttons as bars; event side
//          streams (a commit, a release) as ticks, 0/1 states as shading,
//          other states as labels where they change.
//   map    the 2-D inputs (xy, pointer) in their own plane, in the world
//          panel when there is no plugin and no stim2 clip: each one's
//          path over the trial, where it is at the playhead, and its
//          events where they happened. Screen inputs in degrees share one
//          screen; touch pixels join it when the descriptor carries the
//          screen geometry. Anything else (the stick, in device units; a
//          sling's pull, from its anchor) gets a plane of its own.
//
// Times here are seconds on the viewer's axis, which counts from the obs
// onset as the inputs do.

const InputView = {
  app: null,
  inputs: [],          // {name, base, d, kind, frame, units, fields:[{name,col}], side:[{role,col,event}]}
  _range: {},          // name -> file-wide extent, cached
  enabled: true,

  COLORS: ['#60a5fa', '#c084fc', '#f472b6', '#34d399', '#fbbf24', '#f87171', '#22d3ee', '#a3e635'],
  ARROWS: ['↑', '↗', '→', '↘', '↓', '↙', '←', '↖'],
  LANE: { cont: 40, dir8: 18, buttons: 12, gap: 4 },

  init(app) {
    this.app = app; this.inputs = []; this._range = {};
    const dg = app.dg;
    for (const l of dg.lists) {
      const m = /^input_([A-Za-z0-9_]+)$/.exec(l.name || '');
      if (!m || l.dataType !== DF_STRING || !Array.isArray(l.data)) continue;
      const d = this._firstDescriptor(l.data);
      if (!d || !Array.isArray(d.fields)) continue;
      const base = l.name;
      const fields = d.fields.map(f => ({ name: f, col: `${base}_${String(f).replace(/[^A-Za-z0-9_]/g, '_')}` }))
        .filter(f => dg.getList(f.col));
      if (!fields.length || !dg.getList(base + '_t')) continue;
      const events = Array.isArray(d.events) ? d.events : [];
      const side = Object.entries(d.side || {})
        .filter(([, col]) => dg.getList(col) && dg.getList(col + '_t'))
        .map(([role, col]) => ({ role, col, event: events.includes(role) }));
      this.inputs.push({
        name: m[1], base, d, kind: d.kind, frame: d.frame || '', units: d.units || '',
        meta: d.meta || {}, fields, side,
        // what the device is, in words (meta device: ::ess::input_label or
        // the rig's `inputs labels` setting), else the input's name
        label: (d.meta && typeof d.meta.device === 'string' && d.meta.device.trim()) || m[1],
        color: this.COLORS[this.inputs.length % this.COLORS.length]
      });
    }
    // a stable order: the 2-D ones first, then 1-D, then discrete
    const rank = k => ({ pointer: 0, xy: 1, axis: 2, dir8: 3, buttons: 4 }[k] ?? 5);
    this.inputs.sort((a, b) => rank(a.kind) - rank(b.kind) || a.name.localeCompare(b.name));
    this.inputs.forEach((inp, k) => { inp.color = this.COLORS[k % this.COLORS.length]; });
  },

  _firstDescriptor(rows) {
    for (const s of rows) {
      if (typeof s !== 'string' || s[0] !== '{') continue;
      try { return JSON.parse(s); } catch (e) { /* next row */ }
    }
    return null;
  },

  // s cut to fit w pixels in ctx's font, with an ellipsis when cut
  _fit(ctx, s, w) {
    if (w <= 0 || ctx.measureText(s).width <= w) return s;
    let t = s;
    while (t.length > 1 && ctx.measureText(t + '…').width > w) t = t.slice(0, -1);
    return t + '…';
  },

  has() { return this.inputs.length > 0; },
  has2D() { return this.inputs.some(i => this._is2D(i)); },
  _is2D(inp) { return (inp.kind === 'xy' || inp.kind === 'pointer') && this._xyFields(inp).length === 2; },

  // the two fields a 2-D input moves in: x/y by name, else its first two
  // that are not a flag or a time (show, band, type, t ...)
  _xyFields(inp) {
    const f = inp.fields.map(x => x.name);
    if (f.includes('x') && f.includes('y')) return ['x', 'y'];
    const skip = new Set(['show', 'band', 'type', 't', 'frac', 'pressed']);
    return f.filter(n => !skip.has(n)).slice(0, 2);
  },

  // ── one trial ────────────────────────────────────────────────────────
  // {inp, t (s), v {field: array}, cfg, sides [{role, event, t, v}]}
  trial(i) {
    const dg = this.app.dg, out = [];
    for (const inp of this.inputs) {
      const t0 = getSublistData(dg, inp.base + '_t', i);
      const t = t0 ? Float64Array.from(t0, x => x / 1000) : new Float64Array(0);
      const v = {};
      for (const f of inp.fields) v[f.name] = getSublistData(dg, f.col, i) || [];
      const sides = inp.side.map(s => {
        const st = getSublistData(dg, s.col + '_t', i);
        return { role: s.role, event: s.event,
                 t: st ? Float64Array.from(st, x => x / 1000) : new Float64Array(0),
                 v: getSublistData(dg, s.col, i) || [] };
      });
      out.push({ inp, t, v, cfg: this._cfg(inp, i), sides });
    }
    return out;
  },

  _cfg(inp, i) {
    const s = getScalar(this.app.dg, inp.base, i);
    if (typeof s === 'string' && s[0] === '{') {
      try { return JSON.parse(s).config || {}; } catch (e) { /* fall through */ }
    }
    return inp.d.config || {};
  },

  // the last sample time of a trial's inputs (s), for a trial with nothing
  // else to time it by
  lastT(tri) {
    let m = 0;
    for (const r of tri || []) {
      if (r.t.length) m = Math.max(m, r.t[r.t.length - 1]);
      for (const s of r.sides) if (s.t.length) m = Math.max(m, s.t[s.t.length - 1]);
    }
    return m;
  },

  // ── config helpers ───────────────────────────────────────────────────
  _cfgNum(cfg, suffix) {
    for (const [k, v] of Object.entries(cfg || {})) {
      if (k.endsWith(suffix)) { const n = Number(v); if (Number.isFinite(n)) return n; }
    }
    return null;
  },
  // pixels -> screen degrees, when the descriptor carries the geometry
  _pxToDeg(cfg) {
    const w = this._cfgNum(cfg, 'screen_w'), h = this._cfgNum(cfg, 'screen_h');
    const hx = this._cfgNum(cfg, 'screen_halfx'), hy = this._cfgNum(cfg, 'screen_halfy');
    if (!(w > 0 && h > 0 && hx > 0 && hy > 0)) return null;
    return (x, y) => [(x - w / 2) / (w / 2) * hx, -(y - h / 2) / (h / 2) * hy];
  },
  // the screen's half extent in degrees, from any input that knows it
  _screenHalf(tri) {
    for (const r of tri || []) {
      const hx = this._cfgNum(r.cfg, 'screen_halfx'), hy = this._cfgNum(r.cfg, 'screen_halfy');
      if (hx > 0 && hy > 0) return [hx, hy];
    }
    return null;
  },

  // a 2-D input's samples in the plane it is drawn in:
  // {xs, ys, vis (show/gesture), plane: 'screen' | name, unit label}
  _plane(r) {
    const inp = r.inp, [fx, fy] = this._xyFields(inp);
    let xs = r.v[fx] || [], ys = r.v[fy] || [];
    const n = Math.min(xs.length, ys.length, r.t.length);
    const show = r.v.show, type = r.v.type;
    const vis = new Uint8Array(n);
    let down = true;
    for (let k = 0; k < n; k++) {
      if (type) {                        // a gesture: press 0, drag 1, release 2
        if (type[k] === 0) down = true;
        vis[k] = down ? 1 : 0;
        if (type[k] === 2) down = false;
      } else vis[k] = show ? (show[k] ? 1 : 0) : 1;
    }
    let plane = inp.name, unit = inp.units || '';
    const origin = inp.meta && inp.meta.origin;
    if (inp.frame === 'screen' && inp.units === 'deg' && (!origin || origin === 'screen_center')) {
      plane = 'screen'; unit = 'deg';
    } else if (inp.frame === 'screen' && inp.units === 'px') {
      const conv = this._pxToDeg(r.cfg);
      if (conv) {
        const X = new Float64Array(n), Y = new Float64Array(n);
        for (let k = 0; k < n; k++) [X[k], Y[k]] = conv(xs[k], ys[k]);
        xs = X; ys = Y; plane = 'screen'; unit = 'deg';
      }
    }
    if (plane !== 'screen' && origin && origin !== 'screen_center') unit += ` from ${origin}`;
    return { xs, ys, n, vis, plane, unit };
  },

  // the index of the last sample at or before t (-1 before the first)
  _at(ts, t) {
    let lo = 0, hi = ts.length - 1, k = -1;
    while (lo <= hi) { const mid = (lo + hi) >> 1; if (ts[mid] <= t) { k = mid; lo = mid + 1; } else hi = mid - 1; }
    return k;
  },

  // a 1-D/2-D input's value extent over the whole file (cached), for a
  // lane scale that does not jump from trial to trial
  _extent(inp, fieldsToPlot) {
    const key = inp.name + ':' + fieldsToPlot.join(',');
    if (this._range[key] != null) return this._range[key];
    let m = 0;
    const fs = this._cfgNum(inp.d.config, 'full_scale');
    if (fs > 0) m = fs;
    else {
      const dg = this.app.dg;
      for (const f of inp.fields) {
        if (!fieldsToPlot.includes(f.name)) continue;
        const l = dg.getList(f.col);
        if (!l || !Array.isArray(l.data)) continue;
        for (const sub of l.data) for (const v of sub.data || []) if (Number.isFinite(v)) m = Math.max(m, Math.abs(v));
      }
    }
    if (!(m > 0)) m = 1;
    this._range[key] = m;
    return m;
  },

  // ── lanes ────────────────────────────────────────────────────────────
  _laneH(inp) {
    if (inp.kind === 'dir8') return this.LANE.dir8;
    if (inp.kind === 'buttons') return this.LANE.buttons;
    return this.LANE.cont;
  },
  lanesHeight() {
    if (!this.enabled || !this.inputs.length) return 0;
    return this.inputs.reduce((s, i) => s + this._laneH(i) + this.LANE.gap, 0) + 2;
  },

  // draw every lane into [x, x+w] x [y, y+h], time [tMin, tMax], playhead now
  drawLanes(ctx, x, y, w, h, tMin, tMax, now, tri) {
    if (!this.enabled || !tri || !tri.length) return;
    const toX = t => x + ((t - tMin) / (tMax - tMin)) * w;
    ctx.save();
    let ly = y + 2;
    for (const r of tri) {
      const lh = this._laneH(r.inp);
      if (ly + lh > y + h + 0.5) break;
      ctx.fillStyle = '#121826'; ctx.fillRect(x, ly, w, lh);
      ctx.save();
      ctx.beginPath(); ctx.rect(x, ly, w, lh); ctx.clip();
      this._drawStates(ctx, r, ly, lh, toX, tMin, tMax);
      if (r.inp.kind === 'dir8') this._laneDir8(ctx, r, ly, lh, toX, tMin, tMax);
      else if (r.inp.kind === 'buttons') this._laneButtons(ctx, r, ly, lh, toX, tMin, tMax);
      else this._laneCont(ctx, r, ly, lh, toX, tMin, tMax);
      this._drawEvents(ctx, r, ly, lh, toX, tMin, tMax);
      ctx.restore();
      ctx.strokeStyle = '#2a3654'; ctx.lineWidth = 1; ctx.strokeRect(x, ly, w, lh);
      // the device's label, in the left margin; a tall lane also gives
      // the input's name under it when the two differ
      ctx.fillStyle = r.inp.color; ctx.font = '9px "JetBrains Mono"';
      ctx.textAlign = 'right'; ctx.textBaseline = 'middle';
      const two = r.inp.label !== r.inp.name && lh >= 30;
      ctx.fillText(this._fit(ctx, r.inp.label, x - 8), x - 5, ly + lh / 2 - (two ? 5 : 0));
      if (two) {
        ctx.fillStyle = '#6b7280';
        ctx.fillText(this._fit(ctx, r.inp.name, x - 8), x - 5, ly + lh / 2 + 6);
      }
      ly += lh + this.LANE.gap;
    }
    // the playhead through all of them
    if (now >= tMin && now <= tMax) {
      ctx.strokeStyle = '#f472b6'; ctx.lineWidth = 1; ctx.setLineDash([4, 3]);
      ctx.beginPath(); ctx.moveTo(toX(now), y); ctx.lineTo(toX(now), ly - this.LANE.gap); ctx.stroke();
      ctx.setLineDash([]);
    }
    ctx.restore();
  },

  // the samples on a step (sample-and-hold) line; pen up where hidden
  _laneCont(ctx, r, ly, lh, toX, tMin, tMax) {
    const inp = r.inp, is2 = this._is2D(inp);
    const plot = is2 ? this._xyFields(inp) : [inp.fields[0].name];
    // a 2-D input in the plane the map draws it in (touch pixels as screen
    // degrees, when the geometry is known), on the screen's scale there
    const p = is2 ? this._plane(r) : null;
    const vals = is2 ? { [plot[0]]: p.xs, [plot[1]]: p.ys } : r.v;
    const sh = p && p.plane === 'screen' ? this._screenHalf([r]) : null;
    const half = sh ? Math.max(sh[0], sh[1]) : this._extent(inp, plot);
    const unit = p ? p.unit : inp.units;
    const mid = ly + lh / 2, toY = v => mid - (v / half) * (lh / 2 - 2);
    ctx.strokeStyle = '#1f2a40'; ctx.lineWidth = 1;
    ctx.beginPath(); ctx.moveTo(toX(tMin), mid); ctx.lineTo(toX(tMax), mid); ctx.stroke();
    const vis = p ? p.vis : null;
    const n = r.t.length;
    const sparse = n > 0 && n < 40;
    plot.forEach((fname, j) => {
      const vs = vals[fname]; if (!vs || !vs.length) return;
      ctx.strokeStyle = j === 0 ? inp.color : this._shade(inp.color);
      ctx.lineWidth = 1.2; ctx.beginPath();
      let pen = false;
      for (let k = 0; k < n; k++) {
        if (vis && !vis[k]) { pen = false; continue; }
        const xa = toX(Math.max(r.t[k], tMin)), ya = toY(vs[k]);
        const tb = k + 1 < n ? r.t[k + 1] : tMax;     // the last value holds
        if (!pen) { ctx.moveTo(xa, ya); pen = true; } else ctx.lineTo(xa, ya);
        ctx.lineTo(toX(Math.min(tb, tMax)), ya);
      }
      ctx.stroke();
      if (sparse) {
        ctx.fillStyle = ctx.strokeStyle;
        for (let k = 0; k < n; k++) {
          if (vis && !vis[k]) continue;
          ctx.beginPath(); ctx.arc(toX(r.t[k]), toY(vs[k]), 1.8, 0, Math.PI * 2); ctx.fill();
        }
      }
    });
    // which line is which, and the scale
    ctx.font = '8px "JetBrains Mono"'; ctx.textBaseline = 'top'; ctx.textAlign = 'left';
    const xl = toX(tMin) + 3;
    plot.forEach((fname, j) => {
      ctx.fillStyle = j === 0 ? inp.color : this._shade(inp.color);
      ctx.fillText(fname, xl + j * 22, ly + 1);
    });
    ctx.fillStyle = '#5a6b85'; ctx.textAlign = 'right';
    ctx.fillText(`±${this._fmt(half)}${unit && unit !== 'slider' ? ' ' + unit : ''}`, toX(tMax) - 3, ly + 1);
  },

  _laneDir8(ctx, r, ly, lh, toX, tMin, tMax) {
    const ds = r.v[r.inp.fields[0].name] || [], n = Math.min(ds.length, r.t.length);
    ctx.font = '10px "JetBrains Mono"'; ctx.textBaseline = 'middle'; ctx.textAlign = 'left';
    for (let k = 0; k < n; k++) {
      const d = Number(ds[k]);
      if (!(d >= 0 && d <= 7)) continue;            // -1: centered
      const a = toX(Math.max(r.t[k], tMin)), b = toX(Math.min(k + 1 < n ? r.t[k + 1] : tMax, tMax));
      if (b <= a) continue;
      ctx.fillStyle = `hsla(${d * 45}, 70%, 55%, 0.45)`;
      ctx.fillRect(a, ly + 2, Math.max(1, b - a), lh - 4);
      if (b - a > 10) { ctx.fillStyle = '#e5e7eb'; ctx.fillText(this.ARROWS[d], a + 2, ly + lh / 2); }
    }
  },

  _laneButtons(ctx, r, ly, lh, toX, tMin, tMax) {
    const ps = r.v[r.inp.fields[0].name] || [], n = Math.min(ps.length, r.t.length);
    ctx.fillStyle = r.inp.color;
    for (let k = 0; k < n; k++) {
      if (!Number(ps[k])) continue;
      const a = toX(Math.max(r.t[k], tMin)), b = toX(Math.min(k + 1 < n ? r.t[k + 1] : tMax, tMax));
      if (b > a) ctx.fillRect(a, ly + 2, Math.max(1.5, b - a), lh - 4);
    }
  },

  // non-event side streams: a 0/1 state shades the lane; anything else is
  // labelled where it changes
  _drawStates(ctx, r, ly, lh, toX, tMin, tMax) {
    for (const s of r.sides) {
      if (s.event || !s.t.length) continue;
      const n = Math.min(s.t.length, s.v.length);
      const binary = Array.from(s.v).every(v => v === 0 || v === 1);
      if (binary) {
        ctx.fillStyle = 'rgba(148,163,184,0.10)';
        for (let k = 0; k < n; k++) {
          if (s.v[k] !== 1) continue;
          const a = toX(Math.max(s.t[k], tMin)), b = toX(Math.min(k + 1 < n ? s.t[k + 1] : tMax, tMax));
          if (b > a) ctx.fillRect(a, ly, b - a, lh);
        }
      } else {
        ctx.font = '8px "JetBrains Mono"'; ctx.textBaseline = 'bottom'; ctx.textAlign = 'left';
        ctx.fillStyle = 'rgba(148,163,184,0.75)';
        let last = '';
        for (let k = 0; k < n; k++) {
          const lbl = String(s.v[k]);
          if (lbl === last) continue;
          last = lbl;
          const x = toX(Math.max(s.t[k], tMin));
          ctx.fillRect(x, ly + lh - 5, 1, 5);
          ctx.fillText(lbl.length > 14 ? lbl.slice(0, 14) : lbl, x + 2, ly + lh - 1);
        }
      }
    }
  },

  _drawEvents(ctx, r, ly, lh, toX, tMin, tMax) {
    ctx.font = '8px "JetBrains Mono"'; ctx.textBaseline = 'top'; ctx.textAlign = 'left';
    for (const s of r.sides) {
      if (!s.event) continue;
      for (let k = 0; k < s.t.length; k++) {
        if (s.t[k] < tMin || s.t[k] > tMax) continue;
        const x = toX(s.t[k]);
        ctx.strokeStyle = '#fde68a'; ctx.lineWidth = 1.5;
        ctx.beginPath(); ctx.moveTo(x, ly); ctx.lineTo(x, ly + lh); ctx.stroke();
        ctx.fillStyle = '#fde68a'; ctx.fillText(s.role, x + 2, ly + 1);
      }
    }
  },

  // ── the map ──────────────────────────────────────────────────────────
  drawMap(ctx, W, H, now, tri) {
    if (!(W > 40 && H > 40)) return;          // not laid out yet
    ctx.clearRect(0, 0, W, H);
    ctx.fillStyle = '#0b0f17'; ctx.fillRect(0, 0, W, H);
    // an input with nothing this trial (declared, not used) gets no plane;
    // its lane still says it was declared
    const rows = (tri || []).filter(r => this._is2D(r.inp) && r.t.length);
    if (!rows.length) return;
    // planes: the shared screen first, then one per other input
    const planes = new Map();
    for (const r of rows) {
      const p = this._plane(r);
      if (!planes.has(p.plane)) planes.set(p.plane, { key: p.plane, unit: p.unit, items: [] });
      planes.get(p.plane).items.push({ r, p });
    }
    const list = [...planes.values()].sort((a, b) => (a.key === 'screen' ? -1 : b.key === 'screen' ? 1 : 0));
    const pad = 10, n = list.length;
    // the screen plane gets twice the width of the others
    const weights = list.map(pl => pl.key === 'screen' ? 2 : 1), wsum = weights.reduce((a, b) => a + b, 0);
    let x0 = pad;
    list.forEach((pl, k) => {
      const cw = (W - pad * (n + 1)) * weights[k] / wsum;
      this._drawPlane(ctx, pl, x0, pad + 14, cw, H - 2 * pad - 28, now, tri);
      x0 += cw + pad;
    });
  },

  _drawPlane(ctx, pl, cx, cy, cw, ch, now, tri) {
    if (!(cw > 10 && ch > 10)) return;
    // the extent: the screen's, when known; else the data's
    let hx = 0, hy = 0, circle = 0;
    if (pl.key === 'screen') {
      const sh = this._screenHalf(tri);
      if (sh) [hx, hy] = sh;
    } else if (pl.items.length === 1) {
      const fs = this._cfgNum(pl.items[0].r.cfg, 'full_scale');
      if (fs > 0) { hx = hy = fs * 1.05; circle = fs; }
    }
    if (!(hx > 0 && hy > 0)) {
      let m = 0;   // the data's extent
      for (const { r } of pl.items) {
        const inp = r.inp; m = Math.max(m, this._extent(inp, this._xyFields(inp)));
      }
      for (const { p } of pl.items) for (let k = 0; k < p.n; k++) {
        if (Number.isFinite(p.xs[k])) m = Math.max(m, Math.abs(p.xs[k]));
        if (Number.isFinite(p.ys[k])) m = Math.max(m, Math.abs(p.ys[k]));
      }
      hx = hy = (m > 0 ? m : 1) * 1.1;
    }
    // fit the plane's aspect in the cell
    const s = Math.min(cw / (2 * hx), ch / (2 * hy));
    const pw = 2 * hx * s, ph = 2 * hy * s;
    const px = cx + (cw - pw) / 2, py = cy + (ch - ph) / 2;
    const toX = x => px + (x + hx) * s, toY = y => py + (hy - y) * s;

    ctx.save();
    ctx.fillStyle = '#121826'; ctx.fillRect(px, py, pw, ph);
    ctx.strokeStyle = '#1f2a40'; ctx.lineWidth = 1;
    ctx.beginPath(); ctx.moveTo(toX(-hx), toY(0)); ctx.lineTo(toX(hx), toY(0));
    ctx.moveTo(toX(0), toY(-hy)); ctx.lineTo(toX(0), toY(hy)); ctx.stroke();
    if (circle) {
      ctx.strokeStyle = '#2a3654'; ctx.setLineDash([3, 3]);
      ctx.beginPath(); ctx.arc(toX(0), toY(0), circle * s, 0, Math.PI * 2); ctx.stroke(); ctx.setLineDash([]);
    }
    ctx.strokeStyle = '#2a3654'; ctx.strokeRect(px, py, pw, ph);
    // title: the inputs in it, and the scale
    ctx.font = '10px "JetBrains Mono"'; ctx.textBaseline = 'bottom'; ctx.textAlign = 'left';
    let tx = px;
    for (const { r } of pl.items) {
      ctx.fillStyle = r.inp.color; ctx.fillText(r.inp.label, tx, py - 3);
      tx += ctx.measureText(r.inp.label).width + 10;
    }
    // the scale, under it
    ctx.fillStyle = '#5a6b85'; ctx.textAlign = 'left'; ctx.textBaseline = 'top';
    const unit = pl.unit === 'slider' ? (circle ? 'full scale' : '') : pl.unit;
    ctx.fillText(circle ? `±${this._fmt(circle)} ${unit}`.trim()
                 : `${pl.key === 'screen' ? 'screen ' : ''}±${this._fmt(hx)}×±${this._fmt(hy)} ${unit}`.trim(),
                 px, py + ph + 3);

    ctx.beginPath(); ctx.rect(px, py, pw, ph); ctx.clip();
    for (const { r, p } of pl.items) this._drawPath(ctx, r, p, toX, toY, now, s);
    ctx.restore();
  },

  _drawPath(ctx, r, p, toX, toY, now, s) {
    const col = r.inp.color, n = p.n, TRAIL = 0.5;
    // the whole trial, faint
    ctx.strokeStyle = this._alpha(col, 0.22); ctx.lineWidth = 1;
    ctx.beginPath();
    let pen = false;
    for (let k = 0; k < n; k++) {
      if (!p.vis[k] || !Number.isFinite(p.xs[k])) { pen = false; continue; }
      const x = toX(p.xs[k]), y = toY(p.ys[k]);
      if (!pen) { ctx.moveTo(x, y); pen = true; } else ctx.lineTo(x, y);
    }
    ctx.stroke();
    // the last TRAIL s up to the playhead, bright
    const at = this._at(r.t, now);
    if (at >= 0) {
      ctx.strokeStyle = this._alpha(col, 0.9); ctx.lineWidth = 2;
      ctx.beginPath(); pen = false;
      for (let k = at; k >= 0 && now - r.t[k] <= TRAIL; k--) {
        if (!p.vis[k]) { pen = false; continue; }
        const x = toX(p.xs[k]), y = toY(p.ys[k]);
        if (!pen) { ctx.moveTo(x, y); pen = true; } else ctx.lineTo(x, y);
      }
      ctx.stroke();
      // where it is now: the last sample, while shown (a released gesture
      // lingers 250 ms)
      const fresh = !r.v.type || p.vis[at] || now - r.t[at] < 0.25;
      if (fresh && (p.vis[at] || r.v.type)) {
        ctx.fillStyle = col;
        ctx.beginPath(); ctx.arc(toX(p.xs[at]), toY(p.ys[at]), 4.5, 0, Math.PI * 2); ctx.fill();
        ctx.strokeStyle = '#0b0f17'; ctx.lineWidth = 1; ctx.stroke();
      }
    }
    // its events, where the input was when each happened
    ctx.font = '9px "JetBrains Mono"'; ctx.textBaseline = 'bottom'; ctx.textAlign = 'left';
    for (const sd of r.sides) {
      if (!sd.event) continue;
      for (let k = 0; k < sd.t.length; k++) {
        // where it last was in view: a cursor is often hidden in the same
        // instant it commits, and host stamps of the two can land a
        // fraction of a ms either way, so look 50 ms ahead when nothing
        // shown comes before
        let j = this._at(r.t, sd.t[k]);
        while (j >= 0 && !p.vis[j]) j--;
        if (j < 0) {
          for (let q = 0; q < p.n && r.t[q] <= sd.t[k] + 0.05; q++) if (p.vis[q] && r.t[q] >= sd.t[k]) { j = q; break; }
        }
        if (j < 0) continue;
        const x = toX(p.xs[j]), y = toY(p.ys[j]);
        const past = sd.t[k] <= now;
        ctx.strokeStyle = past ? '#fde68a' : 'rgba(253,230,138,0.3)'; ctx.lineWidth = 2;
        ctx.beginPath(); ctx.moveTo(x - 5, y - 5); ctx.lineTo(x + 5, y + 5);
        ctx.moveTo(x + 5, y - 5); ctx.lineTo(x - 5, y + 5); ctx.stroke();
        if (past) { ctx.fillStyle = '#fde68a'; ctx.fillText(sd.role, x + 7, y - 3); }
      }
    }
  },

  // ── small things ─────────────────────────────────────────────────────
  _fmt(v) { return Math.abs(v) >= 10 ? v.toFixed(0) : Math.abs(v) >= 1 ? v.toFixed(1) : v.toPrecision(2); },
  _alpha(hex, a) {
    const n = parseInt(hex.slice(1), 16);
    return `rgba(${(n >> 16) & 255},${(n >> 8) & 255},${n & 255},${a})`;
  },
  _shade(hex) { return this._alpha(hex, 0.55); },
};
