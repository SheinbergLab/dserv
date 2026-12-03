/**
 * ConfigManagerModal.js — the wide config manager
 *
 * Opened from the ⚙ beside the config search (and from a config's Edit /
 * View Details). The sidebar stays the place to RUN configs; this is the
 * place to MANAGE them: every config of the active project on the left,
 * and for the selected one its details, variant settings and params.
 *
 * Each param shows three values side by side:
 *   config   what the config stores (editable; empty = not stored, so it
 *            loads at the variant default)
 *   current  what is running now, when this config's protocol is loaded
 *   default  what the variant gives it when a config stores nothing
 * Types, choices, live flags and defaults come from the param schema the
 * configs subprocess caches per variant each time ESS loads one, so they
 * are there for configs whose system is not loaded -- once that variant
 * has been loaded on this rig at least once.
 *
 * Edits are a DRAFT until Save, which sends one config_update.
 *
 * Bulk: tick configs in the list (or a whole system/protocol group) and
 * "Set param…" stores one param's value in all of them -- or unsets it --
 * after a per-config preview. Only the configs that would change are sent,
 * in one all-or-nothing call; a config whose protocol does not declare the
 * param is skipped.
 *
 * Backend (configs interp):
 *   config_detail_json name           — config + cached param schema
 *   config_get_variant_options s p v  — variant arg choices
 *   config_update name -opt val ...   — write changed fields
 *   config_bulk_json {names}          — several configs + their schemas
 *   config_set_param_bulk {names} p v ?-unset 1?
 */

class ConfigManagerModal {
    constructor(essControl) {
        this.ctl = essControl;
        this._overlay = null;
        this.selected = null;     // config name
        this.detail = null;       // config_detail_json, parsed
        this.variantOptions = {}; // loader_options for the selected config
        this.draft = null;        // {name, description, subject, tags, file_template, params, variant_args}
        this.listFilter = '';
        this.paramFilter = '';
        this._seq = 0;            // drops a slow fetch overtaken by a newer select
        this.checked = new Set(); // configs ticked for a bulk edit
        this.mode = 'detail';     // 'detail' | 'bulk' | 'compare' (the right pane)
        this.bulk = null;         // {data, param, op, value} while in bulk mode
        this.compare = null;      // {data, diffOnly} while comparing
        this.paramDiffOnly = false; // detail view: only params that differ from current
    }

    get isOpen() { return !!this._overlay; }

    // =====================================================================
    // open / close
    // =====================================================================

    open(name = null) {
        if (!this._overlay) this._build();
        const pick = name
            || this.ctl.state.currentConfig?.name
            || (this.ctl.state.configs || [])[0]?.name
            || null;
        this._renderList();
        if (pick) this.select(pick);
        else this._renderDetail();
    }

    close() {
        if (this._isDirty() && !confirm('Discard unsaved changes to this config?')) return;
        this._overlay?.remove();
        this._overlay = null;
        document.removeEventListener('keydown', this._onKey);
        this.selected = this.detail = this.draft = this.bulk = this.compare = null;
        this.mode = 'detail';
        this.checked.clear();
    }

    _build() {
        const ov = document.createElement('div');
        ov.className = 'ess-modal-overlay';
        ov.innerHTML = `
            <div class="ess-modal ess-config-manager">
                <div class="ess-modal-header">
                    <span class="ess-modal-title">Configs
                        <span class="ess-cm-project"></span></span>
                    <button class="ess-modal-close" type="button" title="Close">×</button>
                </div>
                <div class="ess-cm-body">
                    <div class="ess-cm-side">
                        <input type="text" class="ess-modal-input ess-cm-list-filter"
                               placeholder="Filter name, system, subject, tag" spellcheck="false">
                        <div class="ess-cm-list"></div>
                        <div class="ess-cm-bulkbar">
                            <div class="ess-cm-bulkbar-head">
                                <span class="ess-cm-bulkbar-count"></span>
                                <button class="ess-cm-icon" data-bulk="clear" type="button" title="Clear selection">×</button>
                            </div>
                            <div class="ess-cm-bulkbar-btns">
                                <button class="ess-modal-btn" data-bulk="compare" type="button">Compare</button>
                                <button class="ess-modal-btn" data-bulk="open" type="button">Set param…</button>
                            </div>
                        </div>
                    </div>
                    <div class="ess-cm-detail"></div>
                </div>
                <div class="ess-modal-footer ess-cm-footer">
                    <button class="ess-modal-btn" data-act="load" type="button">Load</button>
                    <button class="ess-modal-btn" data-act="clone" type="button">Clone</button>
                    <button class="ess-modal-btn delete" data-act="delete" type="button">Delete</button>
                    <span class="ess-modal-footer-spacer"></span>
                    <button class="ess-modal-btn" data-act="take-all" type="button"></button>
                    <button class="ess-modal-btn cancel" data-act="revert" type="button">Revert</button>
                    <button class="ess-modal-btn primary" data-act="save" type="button">Save</button>
                    <button class="ess-modal-btn cancel" data-act="close" type="button">Close</button>
                </div>
            </div>`;
        document.body.appendChild(ov);
        this._overlay = ov;
        this.$ = (sel) => ov.querySelector(sel);

        this.$('.ess-cm-bulkbar').addEventListener('click', (e) => {
            const act = e.target.closest('[data-bulk]')?.dataset.bulk;
            if (act === 'open') this.openBulk();
            else if (act === 'compare') this.openCompare();
            else if (act === 'clear') { this.checked.clear(); this._renderList(); }
        });

        this.$('.ess-modal-close').addEventListener('click', () => this.close());
        ov.addEventListener('mousedown', (e) => { if (e.target === ov) this.close(); });
        this._onKey = (e) => { if (e.key === 'Escape') this.close(); };
        document.addEventListener('keydown', this._onKey);

        const lf = this.$('.ess-cm-list-filter');
        lf.value = this.listFilter;
        lf.addEventListener('input', () => { this.listFilter = lf.value; this._renderList(); });

        this.$('.ess-cm-footer').addEventListener('click', (e) => {
            const act = e.target.closest('[data-act]')?.dataset.act;
            if (act) this._onAction(act);
        });
    }

    // =====================================================================
    // the list
    // =====================================================================

    _renderList() {
        if (!this._overlay) return;
        const s = this.ctl.state;
        this.$('.ess-cm-project').textContent = s.activeProject ? `· ${s.activeProject}` : '';

        const f = this.listFilter.trim().toLowerCase();
        const configs = (s.configs || []).filter(c => !f || [
            c.name, c.system, c.protocol, c.variant, c.subject, ...(c.tags || [])
        ].some(x => String(x || '').toLowerCase().includes(f)));

        // grouped by system/protocol (the unit that declares params); the
        // variant rides on each row
        const groups = new Map();
        for (const c of configs) {
            const key = `${c.system}/${c.protocol}`;
            if (!groups.has(key)) groups.set(key, []);
            groups.get(key).push(c);
        }
        const keys = [...groups.keys()].sort();
        const current = s.currentConfig?.name;
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));

        // a ticked config that has left the project (deleted, renamed) is
        // no longer tickable
        const known = new Set((s.configs || []).map(c => c.name));
        for (const n of [...this.checked]) if (!known.has(n)) this.checked.delete(n);

        const list = this.$('.ess-cm-list');
        list.innerHTML = keys.length === 0
            ? `<div class="ess-modal-empty">${(s.configs || []).length ? 'No match' : 'No configs in this project'}</div>`
            : keys.map(k => {
                const members = groups.get(k).sort((a, b) => a.name.localeCompare(b.name));
                const nChecked = members.filter(c => this.checked.has(c.name)).length;
                return `
                <div class="ess-cm-group" data-group="${attr(k)}">
                    <input type="checkbox" class="ess-cm-check" title="Tick every config shown in ${attr(k)}"
                           ${nChecked === members.length ? 'checked' : ''}
                           ${nChecked > 0 && nChecked < members.length ? 'data-partial="1"' : ''}>
                    <span>${esc(k)}</span>
                </div>
                ${members.map(c => `
                    <div class="ess-cm-item${c.name === this.selected && this.mode === 'detail' ? ' selected' : ''}"
                         data-name="${attr(c.name)}"
                         title="${attr(`${c.system}/${c.protocol}/${c.variant}${c.subject ? ` · ${c.subject}` : ''}`)}">
                        <input type="checkbox" class="ess-cm-check" ${this.checked.has(c.name) ? 'checked' : ''}
                               title="Tick to include in a bulk edit">
                        <span class="ess-cm-item-name">${esc(c.name)}</span>
                        ${c.name === current ? '<span class="ess-cm-dot" title="Loaded"></span>' : ''}
                        <span class="ess-cm-item-variant">${esc(c.variant)}</span>
                    </div>`).join('')}`;
            }).join('');

        list.querySelectorAll('.ess-cm-group').forEach(g => {
            const cb = g.querySelector('.ess-cm-check');
            if (cb.dataset.partial) cb.indeterminate = true;
            cb.addEventListener('change', () => {
                const names = groups.get(g.dataset.group).map(c => c.name);
                names.forEach(n => cb.checked ? this.checked.add(n) : this.checked.delete(n));
                this._onChecksChanged();
            });
        });
        list.querySelectorAll('.ess-cm-item').forEach(el => {
            const cb = el.querySelector('.ess-cm-check');
            cb.addEventListener('click', (e) => e.stopPropagation());
            cb.addEventListener('change', () => {
                if (cb.checked) this.checked.add(el.dataset.name);
                else this.checked.delete(el.dataset.name);
                this._onChecksChanged();
            });
            el.addEventListener('click', () => this.select(el.dataset.name));
        });
        this._renderBulkBar();
    }

    _onChecksChanged() {
        this._renderList();
        // the bulk and compare views follow the selection they were opened on
        if (this.mode === 'bulk') {
            if (this.checked.size === 0) this._leaveBulk();
            else this.openBulk();
        } else if (this.mode === 'compare') {
            if (this.checked.size < 2) this._leaveBulk();
            else this.openCompare();
        }
    }

    _renderBulkBar() {
        const bar = this.$('.ess-cm-bulkbar');
        const n = this.checked.size;
        bar.style.display = n ? '' : 'none';
        this.$('.ess-cm-bulkbar-count').textContent = `${n} selected`;
        const cmp = this.$('[data-bulk="compare"]');
        cmp.disabled = n < 2;
        cmp.title = n < 2 ? 'Tick at least two configs to compare' : 'Compare the ticked configs side by side';
    }

    // =====================================================================
    // selecting a config
    // =====================================================================

    async select(name) {
        if (name !== this.selected && this._isDirty() &&
            !confirm(`Discard unsaved changes to ${this.selected}?`)) {
            return;
        }
        const seq = ++this._seq;
        this.selected = name;
        this.mode = 'detail';
        this.bulk = null;
        this.compare = null;
        this._renderList();
        this.$('.ess-cm-detail').innerHTML = '<div class="ess-modal-loading">Loading…</div>';

        let detail;
        try {
            const r = await this.ctl.sendConfigCommandAsync(`config_detail_json ${this._tclWord(name)}`);
            detail = typeof r === 'string' ? JSON.parse(r) : r;
        } catch (e) {
            if (seq !== this._seq) return;
            this.detail = this.draft = null;
            this.$('.ess-cm-detail').innerHTML =
                `<div class="ess-modal-error">Could not read ${this.ctl.escapeHtml(name)}: ${this.ctl.escapeHtml(e.message)}</div>`;
            this._renderFooter();
            return;
        }

        let opts = {};
        try {
            const r = await this.ctl.sendConfigCommandAsync(
                `config_get_variant_options ${this._tclWord(detail.system)} ${this._tclWord(detail.protocol)} ${this._tclWord(detail.variant)}`);
            const o = typeof r === 'string' ? JSON.parse(r) : r;
            opts = o?.loader_options || {};
        } catch (e) { /* no options: plain text inputs */ }

        if (seq !== this._seq) return;
        this.detail = detail;
        this.variantOptions = opts;
        this._resetDraft();
        this._renderDetail();
    }

    _resetDraft() {
        const d = this.detail;
        this.draft = {
            name: d.name || '',
            description: d.description || '',
            subject: d.subject || '',
            tags: (d.tags || []).join(' '),
            file_template: d.file_template || '',
            params: { ...(d.params || {}) },
            variant_args: { ...(d.variant_args || {}) },
        };
    }

    // =====================================================================
    // the detail pane
    // =====================================================================

    _renderDetail() {
        const pane = this.$('.ess-cm-detail');
        const d = this.detail;
        if (!d || !this.draft) {
            pane.innerHTML = '<div class="ess-modal-empty">Select a config</div>';
            this._renderFooter();
            return;
        }
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));
        const dr = this.draft;
        const subjects = [...(this.ctl.state.subjects || [])];
        // a stored subject this rig does not list stays selectable
        if (dr.subject && !subjects.includes(dr.subject)) subjects.unshift(dr.subject);
        const subjOpts = ['', ...subjects]
            .map(s =>`<option value="${attr(s)}" ${s === dr.subject ? 'selected' : ''}>${s ? esc(s) : '— none —'}</option>`).join('');
        const used = d.use_count && Number(d.use_count) > 0
            ? `used ${d.use_count}×${d.last_used_at ? `, last ${new Date(d.last_used_at * 1000).toLocaleDateString()}` : ''}`
            : 'never used';

        pane.innerHTML = `
            <div class="ess-cm-title">
                <span class="ess-cm-title-name">${esc(d.name)}</span>
                <span class="ess-cm-title-path">${esc(`${d.system}/${d.protocol}/${d.variant}`)}</span>
                <span class="ess-cm-status"></span>
            </div>
            <div class="ess-cm-meta">${esc(used)}${d.created_by ? ` · created by ${esc(d.created_by)}` : ''}</div>

            <div class="ess-cm-section">
                <div class="ess-cm-fields">
                    <label>Name</label>
                    <input type="text" class="ess-modal-input" data-field="name" value="${attr(dr.name)}" spellcheck="false">
                    <label>Subject</label>
                    <select class="ess-modal-select" data-field="subject">${subjOpts}</select>
                    <label>Description</label>
                    <input type="text" class="ess-modal-input" data-field="description" value="${attr(dr.description)}">
                    <label>Tags</label>
                    <input type="text" class="ess-modal-input" data-field="tags" value="${attr(dr.tags)}"
                           placeholder="space separated" spellcheck="false">
                    <label>File name</label>
                    <input type="text" class="ess-modal-input" data-field="file_template" value="${attr(dr.file_template)}"
                           placeholder="{subject}_{system}_{protocol}_{date_short}{time}" spellcheck="false">
                </div>
            </div>

            <div class="ess-cm-section ess-cm-vargs-section">
                <div class="ess-cm-section-title">Variant settings</div>
                <div class="ess-cm-fields ess-cm-vargs"></div>
            </div>

            <div class="ess-cm-section">
                <div class="ess-cm-section-title">Parameters
                    <input type="text" class="ess-modal-input ess-cm-param-filter" placeholder="Filter"
                           value="${attr(this.paramFilter)}" spellcheck="false">
                    <label class="ess-cm-diffonly" title="Show only params whose current value differs from what this config loads">
                        <input type="checkbox" ${this.paramDiffOnly ? 'checked' : ''}> only changed</label>
                </div>
                <div class="ess-cm-schema-note"></div>
                <div class="ess-cm-prow ess-cm-phead">
                    <span>param</span><span>config</span><span>current</span><span>default</span><span></span>
                </div>
                <div class="ess-cm-params"></div>
            </div>`;

        pane.querySelectorAll('[data-field]').forEach(el => {
            el.addEventListener(el.tagName === 'SELECT' ? 'change' : 'input', () => {
                this.draft[el.dataset.field] = el.value;
                this._renderFooter();
            });
        });
        const pf = pane.querySelector('.ess-cm-param-filter');
        pf.addEventListener('input', () => { this.paramFilter = pf.value; this._renderParams(); });
        pane.querySelector('.ess-cm-diffonly input').addEventListener('change', (e) => {
            this.paramDiffOnly = e.target.checked;
            this._renderParams();
        });

        this._renderVariantArgs();
        this._renderParams();
        this._renderStatus();
        this._renderFooter();
    }

    _renderVariantArgs() {
        const box = this.$('.ess-cm-vargs');
        const section = this.$('.ess-cm-vargs-section');
        const vargs = this.draft.variant_args;
        const opts = this.variantOptions || {};
        const names = [...new Set([...Object.keys(opts), ...Object.keys(vargs)])];
        section.style.display = names.length ? '' : 'none';
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));

        box.innerHTML = names.map(n => {
            const choices = Array.isArray(opts[n]) ? opts[n] : null;
            const v = vargs[n] ?? '';
            if (choices && choices.length) {
                let found = false;
                const o = choices.map(c => {
                    const val = c?.value ?? c, label = c?.label ?? val;
                    const sel = this._eq(val, v) && !found;
                    if (sel) found = true;
                    return `<option value="${attr(val)}" ${sel ? 'selected' : ''}>${esc(label)}</option>`;
                }).join('');
                // a stored value the variant no longer offers stays visible
                const extra = (!found && v !== '') ? `<option value="${attr(v)}" selected>${esc(v)} (not an option)</option>` : '';
                return `<label>${esc(n)}</label><select class="ess-modal-select" data-varg="${attr(n)}">${extra}${o}</select>`;
            }
            return `<label>${esc(n)}</label><input type="text" class="ess-modal-input" data-varg="${attr(n)}" value="${attr(v)}">`;
        }).join('');

        box.querySelectorAll('[data-varg]').forEach(el => {
            el.addEventListener(el.tagName === 'SELECT' ? 'change' : 'input', () => {
                this.draft.variant_args[el.dataset.varg] = el.value;
                this._renderFooter();
            });
        });
    }

    // The loaded params, when they describe this config's protocol
    _currentParams() {
        const s = this.ctl.state, d = this.detail;
        if (!d || !s.currentSystem || s.currentSystem !== d.system ||
            s.currentProtocol !== d.protocol) return null;
        return s.params || null;
    }

    _schema() { return this.detail?.schema?.params || null; }

    // a param's row model: what it is and its three values
    _row(name) {
        const schema = this._schema();
        const info = schema?.[name] || null;
        const cur = this._currentParams();
        const stored = Object.prototype.hasOwnProperty.call(this.draft.params, name);
        const value = stored ? this.draft.params[name] : '';
        const def = info ? info.default : undefined;
        const effective = stored ? value : def;
        const current = cur && cur[name] ? cur[name].value : undefined;
        return {
            name, info, stored, value, def, effective, current,
            live: info ? info.live === '1' : !!(cur && cur[name]?.live),
            stale: !!schema && !info,
            differs: current !== undefined && effective !== undefined && !this._eq(current, effective),
        };
    }

    _paramNames() {
        const schema = this._schema() || {};
        const cur = this._currentParams() || {};
        // declaration order from the schema, then anything only the
        // running system or only the config knows about
        const names = [...Object.keys(schema)];
        for (const n of Object.keys(cur)) if (!names.includes(n)) names.push(n);
        for (const n of Object.keys(this.draft.params)) if (!names.includes(n)) names.push(n);
        return names;
    }

    _renderParams() {
        const box = this.$('.ess-cm-params');
        if (!box || !this.draft) return;
        const d = this.detail;
        const note = this.$('.ess-cm-schema-note');
        if (!d.schema) {
            note.textContent = `Types and defaults appear once ${d.system}/${d.protocol} has been loaded on this rig.`;
        } else if (!d.schema.exact) {
            note.textContent = `Defaults shown are another ${d.protocol} variant's: ${d.variant} has not been loaded here yet.`;
        } else {
            note.textContent = '';
        }
        note.style.display = note.textContent ? '' : 'none';

        const f = this.paramFilter.trim().toLowerCase();
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));
        // "only changed" means something only while this protocol is loaded
        const hasCurrent = !!this._currentParams();
        const diffOnly = hasCurrent && this.paramDiffOnly;
        this.$('.ess-cm-diffonly').style.display = hasCurrent ? '' : 'none';
        const rows = this._paramNames().map(n => this._row(n))
            .filter(r => !f || r.name.toLowerCase().includes(f))
            .filter(r => !diffOnly || r.differs);

        const empty = diffOnly ? 'Nothing differs from what is running' : 'No params';
        box.innerHTML = rows.length === 0 ? `<div class="ess-modal-empty">${empty}</div>` : rows.map(r => {
            const badges =
                (r.live ? '<span class="ess-cm-badge live" title="Live param: can be changed while recording">live</span>' : '') +
                (r.stale ? '<span class="ess-cm-badge stale" title="The protocol no longer declares this; ignored on load">unused</span>' : '');
            const kind = r.info?.kind && r.info.kind !== 'variable' ? ` title="${attr(r.info.kind)} param"` : '';
            return `
            <div class="ess-cm-prow${r.stored ? '' : ' unset'}" data-name="${attr(r.name)}">
                <span class="ess-cm-pname"${kind}>${esc(r.name)}${badges}</span>
                <span class="ess-cm-pconfig">${this._control(r)}</span>
                <span class="ess-cm-pcur"></span>
                <span class="ess-cm-pdef">${r.def === undefined ? '' : esc(r.def)}</span>
                <span class="ess-cm-pact">
                    <button type="button" class="ess-cm-icon" data-pact="take" title="Store the current value in this config">←</button>
                    <button type="button" class="ess-cm-icon" data-pact="unset" title="Stop storing this; load at the default">×</button>
                </span>
            </div>`;
        }).join('');

        box.querySelectorAll('.ess-cm-prow').forEach(row => {
            const name = row.dataset.name;
            const ctl = row.querySelector('[data-pval]');
            ctl?.addEventListener(ctl.tagName === 'SELECT' ? 'change' : 'input', () => {
                this._setParam(name, ctl.value);
                this._refreshRow(row);
            });
            row.querySelector('[data-pact="take"]').addEventListener('click', () => {
                const r = this._row(name);
                if (r.current === undefined) return;
                this._setParam(name, r.current);
                if (ctl) ctl.value = r.current;
                this._refreshRow(row);
            });
            row.querySelector('[data-pact="unset"]').addEventListener('click', () => {
                this._setParam(name, '');
                if (ctl) ctl.value = '';
                this._refreshRow(row);
            });
            this._refreshRow(row);
        });
    }

    // the editable "config" cell, typed by the schema
    _control(r) {
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        const type = r.info?.type || (this._currentParams()?.[r.name]?.dataType) || '';
        const defLabel = r.def === undefined ? 'not stored' : `default (${r.def})`;
        const choices = /\s/.test(type.trim()) ? type.trim().split(/\s+/)
            : (type === 'bool' || type === 'boolean') ? ['0', '1'] : null;
        if (choices) {
            let found = !r.stored;
            const o = choices.map(c => {
                const sel = r.stored && !found && this._eq(c, r.value);
                if (sel) found = true;
                return `<option value="${attr(c)}" ${sel ? 'selected' : ''}>${esc(c)}</option>`;
            }).join('');
            const extra = !found ? `<option value="${attr(r.value)}" selected>${esc(r.value)}</option>` : '';
            return `<select class="ess-modal-select" data-pval>
                        <option value="" ${r.stored ? '' : 'selected'}>${esc(defLabel)}</option>${extra}${o}</select>`;
        }
        return `<input type="text" class="ess-modal-input" data-pval value="${attr(r.stored ? r.value : '')}"
                       placeholder="${attr(defLabel)}" spellcheck="false">`;
    }

    _setParam(name, value) {
        if (value === '' || value === null || value === undefined) delete this.draft.params[name];
        else this.draft.params[name] = String(value);
        this._renderFooter();
    }

    // everything in a row that follows the draft or the running values,
    // without touching the control the operator may be typing in
    _refreshRow(row) {
        const r = this._row(row.dataset.name);
        row.classList.toggle('unset', !r.stored);
        const cur = row.querySelector('.ess-cm-pcur');
        cur.textContent = r.current === undefined ? '' : r.current;
        cur.classList.toggle('differs', r.differs);
        cur.title = r.differs ? 'Differs from what this config loads' : '';
        row.querySelector('[data-pact="take"]').style.visibility = r.differs ? '' : 'hidden';
        row.querySelector('[data-pact="unset"]').style.visibility = r.stored ? '' : 'hidden';
    }

    _renderStatus() {
        const el = this.$('.ess-cm-status');
        if (!el || !this.detail) return;
        const s = this.ctl.state, d = this.detail;
        const isCurrent = s.currentConfig?.name === d.name;
        const sameVariant = s.currentSystem === d.system && s.currentProtocol === d.protocol &&
                            s.currentVariant === d.variant;
        const n = this._paramNames().filter(name => this._row(name).differs).length;
        let text = '', cls = '';
        if (isCurrent) { text = n ? `loaded · ${n} changed` : 'loaded'; cls = n ? 'warn' : 'ok'; }
        else if (sameVariant) { text = n ? `variant loaded · ${n} differ` : 'variant loaded'; cls = n ? 'warn' : ''; }
        el.textContent = text;
        el.className = `ess-cm-status ${cls}`;
    }

    // =====================================================================
    // footer and actions
    // =====================================================================

    _renderFooter() {
        if (!this._overlay) return;
        const q = (a) => this.$(`[data-act="${a}"]`);
        // the bulk and compare views carry their own actions; the footer is just Close
        const bulk = this.mode !== 'detail';
        for (const a of ['load', 'clone', 'delete', 'take-all', 'revert', 'save']) {
            q(a).style.display = bulk ? 'none' : '';
        }
        if (bulk) return;
        const has = !!this.detail && !!this.draft;
        const dirty = this._isDirty();
        q('save').disabled = !dirty;
        q('revert').disabled = !dirty;
        // the same rule the config list and the server use
        const blocked = this.ctl._configLoadBlocker?.() || '';
        q('load').disabled = !has || dirty || !!blocked;
        q('load').title = dirty ? 'Save or revert first' : (blocked || 'Load this config into ESS');
        q('clone').disabled = !has;
        q('delete').disabled = !has;
        const n = has ? this._paramNames().filter(name => this._row(name).differs).length : 0;
        q('take-all').style.display = n ? '' : 'none';
        q('take-all').textContent = `Take ${n} current value${n === 1 ? '' : 's'}`;
        this._renderStatus();
    }

    async _onAction(act) {
        const name = this.detail?.name;
        switch (act) {
            case 'close':    return this.close();   // asks first if there are unsaved edits
            case 'save':     return this._save();
            case 'revert':   this._resetDraft(); return this._renderDetail();
            case 'take-all':
                for (const n of this._paramNames()) {
                    const r = this._row(n);
                    if (r.differs) this.draft.params[n] = String(r.current);
                }
                return this._renderDetail();
            case 'load':
                if (!name) return;
                await this.ctl.loadConfig(name);
                return;
            case 'clone': {
                if (!name) return;
                await this.ctl.cloneConfig(name);
                // the copy is selected once the list carries it
                this._pendingSelect = `${name}_copy`;
                return;
            }
            case 'delete':
                // archiveConfig asks (and names any queues that use it)
                if (!name || !(await this.ctl.archiveConfig(name))) return;
                this.detail = this.draft = null;
                this.selected = null;
                this._renderList();
                this._renderDetail();
                return;
        }
    }

    async _save() {
        const d = this.detail, dr = this.draft;
        if (!d || !dr) return;
        const newName = dr.name.trim();
        if (!/^[\w\-.]+$/.test(newName)) {
            this.ctl.emit('log', { message: 'Config name: letters, numbers, _ - . only', level: 'error' });
            return;
        }
        const w = (x) => this._tclWord(x);
        const args = [];
        if (newName !== d.name) args.push(`-name ${w(newName)}`);
        if (dr.description !== (d.description || '')) args.push(`-description ${w(dr.description)}`);
        if (dr.subject !== (d.subject || '')) args.push(`-subject ${w(dr.subject)}`);
        if (dr.file_template !== (d.file_template || '')) args.push(`-file_template ${w(dr.file_template)}`);
        const tags = dr.tags.split(/\s+/).filter(Boolean);
        if (tags.join(' ') !== (d.tags || []).join(' ')) args.push(`-tags ${w(tags.map(w).join(' '))}`);
        if (!this._sameDict(dr.variant_args, d.variant_args)) args.push(`-variant_args ${w(this._tclDict(dr.variant_args))}`);
        if (!this._sameDict(dr.params, d.params)) args.push(`-params ${w(this._tclDict(dr.params))}`);
        if (!args.length) return;

        try {
            await this.ctl.sendConfigCommandAsync(`config_update ${w(d.name)} ${args.join(' ')}`);
            this.ctl.emit('log', { message: `Saved config: ${newName}`, level: 'info' });
            this.ctl.refreshConfigList?.();
            this.detail = null;     // not dirty any more: re-read what was stored
            this.draft = null;
            await this.select(newName);
        } catch (e) {
            this.ctl.emit('log', { message: `Failed to save ${d.name}: ${e.message}`, level: 'error' });
        }
    }

    // =====================================================================
    // bulk: one param across the ticked configs
    // =====================================================================

    // Switch the right pane to a view of the ticked configs ('bulk' or
    // 'compare'). Leaving the detail view drops its draft, after asking.
    _enterMode(mode) {
        if (this.mode === 'detail') {
            if (this._isDirty() && !confirm(`Discard unsaved changes to ${this.selected}?`)) return false;
            this.detail = this.draft = null;   // re-read on the way back
        }
        this.mode = mode;
        this._renderList();
        this._renderFooter();
        return true;
    }

    // The ticked configs and their schemas (config_bulk_json), or null when
    // the read failed or was overtaken by another
    async _fetchChecked(showLoading) {
        const seq = ++this._seq;
        const mode = this.mode;
        const names = [...this.checked].sort();
        const pane = this.$('.ess-cm-detail');
        if (showLoading) pane.innerHTML = '<div class="ess-modal-loading">Loading…</div>';
        try {
            const w = (x) => this._tclWord(x);
            const r = await this.ctl.sendConfigCommandAsync(`config_bulk_json ${w(names.map(w).join(' '))}`);
            const data = typeof r === 'string' ? JSON.parse(r) : r;
            return (seq === this._seq && this.mode === mode) ? data : null;
        } catch (e) {
            if (seq === this._seq) {
                pane.innerHTML = `<div class="ess-modal-error">Could not read the selected configs: ${this.ctl.escapeHtml(e.message)}</div>`;
            }
            return null;
        }
    }

    async openBulk() {
        if (!this.checked.size) return;
        if (this.mode !== 'bulk' && !this._enterMode('bulk')) return;
        const data = await this._fetchChecked(!this.bulk);
        if (!data) return;

        // keep what was being set across a change of selection
        const prev = this.bulk || {};
        this.bulk = { data, param: prev.param || '', op: prev.op || 'set', value: prev.value ?? '' };
        const params = this._bulkParams();
        if (!params.has(this.bulk.param)) {
            this.bulk.param = '';
            this.bulk.value = '';
        }
        this._renderBulk();
    }

    _leaveBulk() {
        this.mode = 'detail';
        this.bulk = null;
        this.compare = null;
        if (this.selected) this.select(this.selected);
        else { this._renderList(); this._renderDetail(); }
    }

    _schemaKey(c) { return `${c.system}/${c.protocol}/${c.variant}`; }

    // every param the selected configs' protocols declare, or that one of
    // them stores: name -> {info (a declaring schema's entry), declaredBy}
    _bulkParams() {
        const { configs, schemas } = this.bulk.data;
        const out = new Map();
        for (const c of configs) {
            const sp = schemas[this._schemaKey(c)]?.params || {};
            for (const [n, info] of Object.entries(sp)) {
                const e = out.get(n) || { info: null, declaredBy: 0 };
                e.info = e.info || info;
                e.declaredBy++;
                out.set(n, e);
            }
            for (const n of Object.keys(c.params || {})) {
                if (!out.has(n)) out.set(n, { info: null, declaredBy: 0 });
            }
        }
        return out;
    }

    // what applying would do to each selected config
    _bulkRows() {
        const { configs, schemas } = this.bulk.data;
        const { param, op, value } = this.bulk;
        return configs.map(c => {
            const schema = schemas[this._schemaKey(c)];
            const info = schema?.params?.[param];
            const stored = Object.prototype.hasOwnProperty.call(c.params || {}, param);
            const def = info ? info.default : undefined;
            const skip = !!schema && !info;          // its protocol has no such param
            const change = !skip && (op === 'unset'
                ? stored
                : !(stored && this._eq(c.params[param], value)));
            return {
                name: c.name, variant: c.variant, stored, def, skip, change,
                now: stored ? c.params[param] : null,
                after: op === 'unset' ? null : value,
            };
        });
    }

    _renderBulk() {
        const pane = this.$('.ess-cm-detail');
        const b = this.bulk;
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));
        const params = this._bulkParams();
        const nConfigs = b.data.configs.length;
        const paramOpts = ['', ...[...params.keys()].sort()].map(n => {
            if (!n) return `<option value="" ${b.param ? '' : 'selected'}>— choose a param —</option>`;
            const e = params.get(n);
            const note = e.declaredBy < nConfigs ? ` (declared by ${e.declaredBy} of ${nConfigs})` : '';
            const live = e.info?.live === '1' ? ' · live' : '';
            return `<option value="${attr(n)}" ${n === b.param ? 'selected' : ''}>${esc(n)}${live}${esc(note)}</option>`;
        }).join('');

        pane.innerHTML = `
            <div class="ess-cm-title">
                <span class="ess-cm-title-name">Set a param on ${nConfigs} config${nConfigs === 1 ? '' : 's'}</span>
            </div>
            <div class="ess-cm-meta">Only the chosen param changes; everything else each config stores is kept.</div>
            <div class="ess-cm-section">
                <div class="ess-cm-fields ess-cm-bulk-fields">
                    <label>Param</label>
                    <select class="ess-modal-select" data-b="param">${paramOpts}</select>
                    <label>Action</label>
                    <select class="ess-modal-select" data-b="op">
                        <option value="set" ${b.op === 'set' ? 'selected' : ''}>Store a value</option>
                        <option value="unset" ${b.op === 'unset' ? 'selected' : ''}>Unset: load at default</option>
                    </select>
                    <label class="ess-cm-bulk-value-label">Value</label>
                    <span class="ess-cm-bulk-value"></span>
                </div>
            </div>
            <div class="ess-cm-section">
                <div class="ess-cm-section-title">Preview</div>
                <div class="ess-cm-brow ess-cm-phead">
                    <span>config</span><span>variant</span><span>stored now</span><span>after</span><span></span>
                </div>
                <div class="ess-cm-bulk-rows"></div>
            </div>
            <div class="ess-cm-bulk-actions">
                <button class="ess-modal-btn cancel" data-b="back" type="button">Back</button>
                <button class="ess-modal-btn primary" data-b="apply" type="button"></button>
            </div>`;

        pane.querySelector('[data-b="param"]').addEventListener('change', (e) => {
            b.param = e.target.value;
            // start from the default, so a choice param shows a real choice
            b.value = params.get(b.param)?.info?.default ?? '';
            this._renderBulk();
        });
        pane.querySelector('[data-b="op"]').addEventListener('change', (e) => {
            b.op = e.target.value;
            this._renderBulk();
        });
        pane.querySelector('[data-b="back"]').addEventListener('click', () => this._leaveBulk());
        pane.querySelector('[data-b="apply"]').addEventListener('click', () => this._applyBulk());

        // the value control, typed by a declaring protocol
        const showValue = b.param && b.op === 'set';
        pane.querySelector('.ess-cm-bulk-value-label').style.visibility = showValue ? '' : 'hidden';
        const vbox = pane.querySelector('.ess-cm-bulk-value');
        if (showValue) {
            vbox.innerHTML = this._valueControl(params.get(b.param)?.info?.type || '', b.value);
            const ctl = vbox.firstElementChild;
            ctl.addEventListener(ctl.tagName === 'SELECT' ? 'change' : 'input', () => {
                b.value = ctl.value;
                this._renderBulkRows();
            });
        }
        this._renderBulkRows();
    }

    _renderBulkRows() {
        const b = this.bulk;
        const box = this.$('.ess-cm-bulk-rows');
        const apply = this.$('[data-b="apply"]');
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        if (!b.param) {
            box.innerHTML = '<div class="ess-modal-empty">Choose a param to see what changes</div>';
            apply.textContent = 'Apply';
            apply.disabled = true;
            return;
        }
        const rows = this._bulkRows();
        const shown = (v, def) => v !== null
            ? esc(v)
            : `<span class="ess-cm-muted">${def === undefined ? 'not stored' : `default (${esc(def)})`}</span>`;
        box.innerHTML = rows.map(r => `
            <div class="ess-cm-brow${r.change ? '' : ' nochange'}">
                <span>${esc(r.name)}</span>
                <span class="ess-cm-muted">${esc(r.variant)}</span>
                <span>${shown(r.now, r.def)}</span>
                <span class="${r.change ? 'ess-cm-after' : ''}">${r.skip ? '' : shown(r.after, r.def)}</span>
                <span class="ess-cm-muted">${r.skip ? 'protocol has no such param: skipped' : (r.change ? '' : 'no change')}</span>
            </div>`).join('');

        const n = rows.filter(r => r.change).length;
        const empty = b.op === 'set' && String(b.value).trim() === '';
        apply.disabled = n === 0 || empty;
        apply.title = empty ? 'Enter a value (or choose Unset)' : '';
        apply.textContent = n === 0 ? 'Nothing to change' : `Apply to ${n} config${n === 1 ? '' : 's'}`;
    }

    // a value control by param type: a choice list, a bool, or text
    _valueControl(type, value) {
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        const t = String(type).trim();
        const choices = /\s/.test(t) ? t.split(/\s+/) : (t === 'bool' || t === 'boolean') ? ['0', '1'] : null;
        if (choices) {
            const have = choices.some(c => this._eq(c, value));
            const opts = (have || value === '' ? choices : [String(value), ...choices])
                .map(c => `<option value="${attr(c)}" ${this._eq(c, value) ? 'selected' : ''}>${esc(c)}</option>`).join('');
            return `<select class="ess-modal-select">${opts}</select>`;
        }
        return `<input type="text" class="ess-modal-input" value="${attr(value)}" spellcheck="false">`;
    }

    async _applyBulk() {
        const b = this.bulk;
        const names = this._bulkRows().filter(r => r.change).map(r => r.name);
        if (!b?.param || !names.length) return;
        const w = (x) => this._tclWord(x);
        const list = w(names.map(w).join(' '));
        const cmd = b.op === 'unset'
            ? `config_set_param_bulk ${list} ${w(b.param)} {} -unset 1`
            : `config_set_param_bulk ${list} ${w(b.param)} ${w(b.value)}`;
        const what = b.op === 'unset' ? `Unset ${b.param}` : `Set ${b.param} = ${b.value}`;
        try {
            const n = await this.ctl.sendConfigCommandAsync(cmd);
            this.ctl.emit('log', { message: `${what} in ${n} config${String(n) === '1' ? '' : 's'}`, level: 'info' });
            this.ctl.refreshConfigList?.();
            await this.openBulk();      // re-read: the preview now shows "no change"
        } catch (e) {
            this.ctl.emit('log', { message: `Bulk edit failed (nothing changed): ${e.message}`, level: 'error' });
        }
    }

    // =====================================================================
    // compare: the ticked configs side by side
    // =====================================================================

    async openCompare() {
        if (this.checked.size < 2) return;
        if (this.mode !== 'compare' && !this._enterMode('compare')) return;
        const data = await this._fetchChecked(!this.compare);
        if (!data) return;
        this.compare = { data, diffOnly: this.compare?.diffOnly ?? true };
        this._renderCompare();
    }

    // The loaded params, when every compared config is for the loaded protocol
    _compareCurrent() {
        const s = this.ctl.state;
        const { configs } = this.compare.data;
        if (!s.currentSystem || !s.params || !Object.keys(s.params).length) return null;
        const all = configs.every(c => c.system === s.currentSystem && c.protocol === s.currentProtocol);
        return all ? s.params : null;
    }

    // Rows of the comparison: {section, name, cells: [{text, how, eff}], current?, differs}
    //   how: 'stored' | 'default' (what loads when not stored) | 'missing'
    //        (the protocol has no such param) | 'unknown' (no schema cached)
    _compareRows() {
        const { configs, schemas } = this.compare.data;
        const cur = this._compareCurrent();
        const rows = [];
        const differs = (cells) => {
            const effs = cells.map(c => c.how === 'missing' ? '\u0000missing'
                                       : c.how === 'unknown' ? '\u0000unknown' : c.eff);
            return effs.some(e => !this._eq(e, effs[0]));
        };
        const plain = (v) => v === undefined ? { text: '—', how: 'missing' } : { text: v, how: 'stored', eff: v };

        // setup: what each config IS before any param
        const setup = [['variant', c => c.variant], ['subject', c => c.subject || '']];
        for (const [name, get] of setup) {
            const cells = configs.map(c => plain(get(c)));
            rows.push({ section: 'Setup', name, cells, differs: differs(cells) });
        }
        const vargNames = [...new Set(configs.flatMap(c => Object.keys(c.variant_args || {})))].sort();
        for (const n of vargNames) {
            const cells = configs.map(c => plain(c.variant_args?.[n]));
            rows.push({ section: 'Variant settings', name: n, cells, differs: differs(cells) });
        }

        // params, in declaration order, then any only a config stores
        const names = [];
        for (const c of configs) {
            for (const n of Object.keys(schemas[this._schemaKey(c)]?.params || {})) {
                if (!names.includes(n)) names.push(n);
            }
        }
        for (const c of configs) {
            for (const n of Object.keys(c.params || {})) if (!names.includes(n)) names.push(n);
        }
        for (const n of names) {
            let live = false;
            const cells = configs.map(c => {
                const schema = schemas[this._schemaKey(c)];
                const info = schema?.params?.[n];
                if (info?.live === '1') live = true;
                if (Object.prototype.hasOwnProperty.call(c.params || {}, n)) {
                    return { text: c.params[n], how: 'stored', eff: c.params[n] };
                }
                if (info) return { text: info.default, how: 'default', eff: info.default };
                if (schema) return { text: '—', how: 'missing' };
                return { text: '?', how: 'unknown' };
            });
            rows.push({
                section: 'Parameters', name: n, live, cells,
                current: cur && cur[n] ? cur[n].value : undefined,
                differs: differs(cells),
            });
        }
        return rows;
    }

    _renderCompare() {
        const pane = this.$('.ess-cm-detail');
        const cmp = this.compare;
        const { configs } = cmp.data;
        const esc = (x) => this.ctl.escapeHtml(String(x ?? ''));
        const attr = (x) => this.ctl.escapeAttr(String(x ?? ''));
        const cur = this._compareCurrent();
        const rows = this._compareRows();
        const nParamDiff = rows.filter(r => r.section === 'Parameters' && r.differs).length;
        const nParams = rows.filter(r => r.section === 'Parameters').length;
        const shown = rows.filter(r => !cmp.diffOnly || r.differs);
        const cols = `minmax(130px, 1.2fr) repeat(${configs.length}, minmax(90px, 1fr))${cur ? ' minmax(80px, 0.8fr)' : ''}`;

        const howTitle = {
            default: 'Not stored: loads at the variant default',
            missing: "This config's protocol has no such param",
            unknown: 'Not stored, and its variant has not been loaded here, so its default is unknown',
        };
        let lastSection = null;
        const body = shown.map(r => {
            let head = '';
            if (r.section !== lastSection) {
                lastSection = r.section;
                head = `<div class="ess-cm-crow ess-cm-csection" style="grid-template-columns:${cols}">
                            <span>${esc(r.section)}</span></div>`;
            }
            const first = r.cells[0];
            const cells = r.cells.map((c, i) => {
                const odd = r.differs && i > 0 && !(c.how === first.how && this._eq(c.eff, first.eff));
                const cls = [c.how !== 'stored' ? 'ess-cm-muted' : '', odd ? 'ess-cm-odd' : ''].join(' ');
                return `<span class="${cls}" title="${attr(howTitle[c.how] || '')}">${esc(c.text)}</span>`;
            }).join('');
            const curCell = cur ? `<span class="ess-cm-cur">${esc(r.current ?? '')}</span>` : '';
            const live = r.live ? '<span class="ess-cm-badge live">live</span>' : '';
            return `${head}<div class="ess-cm-crow${r.differs ? ' differs' : ''}" style="grid-template-columns:${cols}">
                        <span class="ess-cm-pname">${esc(r.name)}${live}</span>${cells}${curCell}</div>`;
        }).join('');

        pane.innerHTML = `
            <div class="ess-cm-title">
                <span class="ess-cm-title-name">Compare ${configs.length} configs</span>
                <span class="ess-cm-title-path">${nParamDiff} of ${nParams} params differ</span>
            </div>
            <div class="ess-cm-meta">Greyed values are not stored: they load at the variant default.
                Highlighted values differ from the first column.</div>
            <div class="ess-cm-compare-toolbar">
                <label><input type="checkbox" data-c="diff" ${cmp.diffOnly ? 'checked' : ''}> Only differences</label>
                <span class="ess-modal-footer-spacer"></span>
                <button class="ess-modal-btn cancel" data-c="back" type="button">Back</button>
            </div>
            <div class="ess-cm-compare">
                <div class="ess-cm-crow ess-cm-phead" style="grid-template-columns:${cols}">
                    <span></span>
                    ${configs.map(c => `<span><button type="button" class="ess-cm-colhead" data-open="${attr(c.name)}"
                        title="Open ${attr(c.name)}">${esc(c.name)}</button></span>`).join('')}
                    ${cur ? '<span title="What is running now">current</span>' : ''}
                </div>
                ${body || '<div class="ess-modal-empty">No differences</div>'}
            </div>`;

        pane.querySelector('[data-c="diff"]').addEventListener('change', (e) => {
            cmp.diffOnly = e.target.checked;
            this._renderCompare();
        });
        pane.querySelector('[data-c="back"]').addEventListener('click', () => this._leaveBulk());
        pane.querySelectorAll('[data-open]').forEach(b =>
            b.addEventListener('click', () => this.select(b.dataset.open)));
    }

    // =====================================================================
    // live updates from ESSControl
    // =====================================================================

    // ESS started or stopped, or a datafile opened or closed: only what may
    // be loaded changes, so only the footer needs redrawing
    refreshGating() {
        if (this._overlay && this.mode === 'detail') this._renderFooter();
    }

    // the config list, the loaded config, or a running param changed
    refresh() {
        if (!this._overlay) return;
        this._renderList();
        if (this._pendingSelect && (this.ctl.state.configs || []).some(c => c.name === this._pendingSelect)) {
            const n = this._pendingSelect;
            this._pendingSelect = null;
            this.select(n);
            return;
        }
        this.$('.ess-cm-params')?.querySelectorAll('.ess-cm-prow').forEach(row => this._refreshRow(row));
        if (this.mode === 'compare' && this.compare) this._renderCompare();   // its current column
        this._renderFooter();
    }

    // the loaded system changed: which params exist may have, too
    refreshStructure() {
        if (!this._overlay || !this.draft) return;
        this._renderParams();
        this._renderFooter();
    }

    // =====================================================================
    // helpers
    // =====================================================================

    _isDirty() {
        const d = this.detail, dr = this.draft;
        if (!d || !dr) return false;
        return dr.name.trim() !== (d.name || '') ||
            dr.description !== (d.description || '') ||
            dr.subject !== (d.subject || '') ||
            dr.file_template !== (d.file_template || '') ||
            dr.tags.split(/\s+/).filter(Boolean).join(' ') !== (d.tags || []).join(' ') ||
            !this._sameDict(dr.variant_args, d.variant_args) ||
            !this._sameDict(dr.params, d.params);
    }

    // 8 and 8.0 are one setting; so are lists whose elements agree
    _eq(a, b) {
        const x = String(a ?? '').trim(), y = String(b ?? '').trim();
        if (x === y) return true;
        if (x !== '' && y !== '' && !isNaN(x) && !isNaN(y)) return Number(x) === Number(y);
        const xs = x.split(/\s+/), ys = y.split(/\s+/);
        return xs.length > 1 && xs.length === ys.length && xs.every((v, i) => this._eq(v, ys[i]));
    }

    _sameDict(a, b) {
        a = a || {}; b = b || {};
        const ka = Object.keys(a), kb = Object.keys(b);
        return ka.length === kb.length && ka.every(k => k in b && this._eq(a[k], b[k]));
    }

    // one Tcl word: braced when that is safe, else backslash-quoted
    _tclWord(s) {
        s = String(s ?? '');
        if (s === '') return '{}';
        let depth = 0, ok = true;
        for (const ch of s) {
            if (ch === '{') depth++;
            else if (ch === '}' && --depth < 0) { ok = false; break; }
        }
        if (ok && depth === 0 && !s.endsWith('\\')) return `{${s}}`;
        return s.replace(/([\\{}\[\]$"; \t\n])/g, '\\$1');
    }

    _tclDict(obj) {
        return Object.entries(obj || {})
            .map(([k, v]) => `${this._tclWord(k)} ${this._tclWord(v)}`).join(' ');
    }
}
