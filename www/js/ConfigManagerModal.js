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
 * Backend (configs interp):
 *   config_detail_json name           — config + cached param schema
 *   config_get_variant_options s p v  — variant arg choices
 *   config_update name -opt val ...   — write changed fields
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
        this.selected = this.detail = this.draft = null;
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
        const list = this.$('.ess-cm-list');
        list.innerHTML = keys.length === 0
            ? `<div class="ess-modal-empty">${(s.configs || []).length ? 'No match' : 'No configs in this project'}</div>`
            : keys.map(k => `
                <div class="ess-cm-group">${esc(k)}</div>
                ${groups.get(k).sort((a, b) => a.name.localeCompare(b.name)).map(c => `
                    <div class="ess-cm-item${c.name === this.selected ? ' selected' : ''}"
                         data-name="${this.ctl.escapeAttr(c.name)}"
                         title="${this.ctl.escapeAttr(`${c.system}/${c.protocol}/${c.variant}${c.subject ? ` · ${c.subject}` : ''}`)}">
                        <span class="ess-cm-item-name">${esc(c.name)}</span>
                        ${c.name === current ? '<span class="ess-cm-dot" title="Loaded"></span>' : ''}
                        <span class="ess-cm-item-subject">${esc(c.variant)}</span>
                    </div>`).join('')}`).join('');

        list.querySelectorAll('.ess-cm-item').forEach(el =>
            el.addEventListener('click', () => this.select(el.dataset.name)));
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
        const rows = this._paramNames().map(n => this._row(n))
            .filter(r => !f || r.name.toLowerCase().includes(f));

        box.innerHTML = rows.length === 0 ? '<div class="ess-modal-empty">No params</div>' : rows.map(r => {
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
        const has = !!this.detail && !!this.draft;
        const dirty = this._isDirty();
        const q = (a) => this.$(`[data-act="${a}"]`);
        q('save').disabled = !dirty;
        q('revert').disabled = !dirty;
        q('load').disabled = !has || dirty;
        q('load').title = dirty ? 'Save or revert first' : 'Load this config into ESS';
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
                if (!name || !confirm(`Move "${name}" to the trash?`)) return;
                await this.ctl.archiveConfig(name);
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
    // live updates from ESSControl
    // =====================================================================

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
