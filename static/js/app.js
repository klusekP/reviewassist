/* Code Review AI - UI logic (Alpine.js) */

const LS_REVIEWS = 'codereview_results_v2';
const LS_REVIEWS_LEGACY = 'codereview_results';
const LS_THEME = 'codereview_theme';
const LS_EXPANDED = 'codereview_expanded';
const LS_LANG = 'codereview_lang';

const REFRESH_MS = 2 * 60 * 1000; // background refresh of the project and MR lists

const SEVERITY_RANK = { critical: 4, high: 3, medium: 2, low: 1 };

// labels: i18n keys verdict.<id>.label / verdict.<id>.short
const VERDICTS = {
  approve: { dot: 'green', icon: '✅' },
  approve_with_comments: { dot: 'yellow', icon: '💬' },
  request_changes: { dot: 'red', icon: '⛔' },
};

const LANG_BY_EXT = {
  js: 'javascript', mjs: 'javascript', cjs: 'javascript', jsx: 'javascript', ts: 'typescript', tsx: 'typescript',
  go: 'go', php: 'php', py: 'python', rb: 'ruby', java: 'java', kt: 'kotlin', cs: 'csharp', rs: 'rust',
  sql: 'sql', json: 'json', yml: 'yaml', yaml: 'yaml', xml: 'xml', html: 'xml', twig: 'xml', vue: 'xml',
  css: 'css', scss: 'scss', md: 'markdown', sh: 'bash', bash: 'bash', dockerfile: 'dockerfile',
};

function escapeHtml(s) {
  return String(s ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

function readJSON(key, fallback) {
  try { const v = localStorage.getItem(key); return v ? JSON.parse(v) : fallback; } catch { return fallback; }
}
function writeJSON(key, value) {
  try { localStorage.setItem(key, JSON.stringify(value)); } catch { /* storage unavailable */ }
}

/** Parse a GitLab unified diff into rows with old/new line numbers. */
function parseDiff(text) {
  const rows = [];
  let o = 0, n = 0, add = 0, del = 0;
  for (const line of (text || '').split('\n')) {
    const m = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)/);
    if (m) { o = +m[1]; n = +m[2]; rows.push({ t: 'hunk', code: line }); continue; }
    if (line === '' || line.startsWith('\\ No newline')) continue;
    const c = line[0];
    if (c === '+') { rows.push({ t: 'add', n, code: line.slice(1) }); n++; add++; }
    else if (c === '-') { rows.push({ t: 'del', o, code: line.slice(1) }); o++; del++; }
    else { rows.push({ t: 'ctx', o, n, code: line.startsWith(' ') ? line.slice(1) : line }); o++; n++; }
  }
  return { rows, add, del };
}

function app() {
  // Jira keys waiting to be fetched (batched; kept outside Alpine's reactive state)
  const jiraPending = new Set();
  let jiraTimer = null;
  // descriptors keep the getters of the module lazy
  return Object.defineProperties({
    // ---------- state ----------
    config: {},
    lang: 'pl',
    theme: 'dark',
    projects: [],
    projectsLoading: true,
    projectsError: '',
    expanded: {},          // pid -> bool
    lists: {},             // "pid:state" -> { items, loading, error }
    running: {},           // "pid/iid" -> { done, total, started_at, engine, title }
    reviews: {},           // "pid/iid" -> latest review + meta (from SQLite)
    history: [],           // stored reviews of the open MR, newest first
    historyPick: null,     // id of an older review being viewed
    pendingPick: null,     // review id to select once the MR history is loaded (from the history page)
    allHistory: { items: [], loading: false, error: '', loaded: false, jiraEnabled: false, jiraUrl: '' },
    historyFilter: { project: '', verdict: '', jira: '', query: '' },
    jira: {},              // issue key -> current status from Jira
    settings: { groups: [], items: [], loading: false, saving: false, error: '', dbPath: '' },
    form: {},              // edited setting values (key -> value)
    resets: {},            // keys to reset to .env/default
    tests: {},             // connection test results per target
    errors: {},            // "pid/iid" -> last review error
    route: { view: 'dashboard', pid: null, iid: null, tab: 'review' },
    listState: 'opened',
    listQuery: '',
    detail: null,
    detailLoading: false,
    detailError: '',
    issueFilter: 'all',
    collapsed: {},
    search: '',
    showAllProjects: false,
    toasts: [],
    confirmBox: { title: '', text: '', action: '', danger: false },
    now: Date.now(),
    refreshedAt: 0,        // last refresh of the lists; 0 until the first load is finished
    ws: null,
    wsConnected: false,

    // ---------- lifecycle ----------
    async init() {
      this.theme = readJSON(LS_THEME, null) || (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark');
      this.applyTheme();
      this.lang = normalizeLang(readJSON(LS_LANG, null)) || normalizeLang(navigator.language) || 'pl';
      this.applyLang();
      this.expanded = readJSON(LS_EXPANDED, {});
      window.addEventListener('beforeunload', e => { if (this.dirtyCount) { e.preventDefault(); e.returnValue = ''; } });
      setInterval(() => { this.now = Date.now(); }, 1000);
      window.addEventListener('hashchange', () => this.applyRoute());
      window.addEventListener('keydown', e => {
        if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') { e.preventDefault(); this.$refs.search?.focus(); }
        if (e.key === 'Escape' && document.activeElement === this.$refs.search) { this.search = ''; this.$refs.search.blur(); }
      });
      this.connectWS();
      try { this.config = await this.api('/api/v1/config'); } catch (e) { this.toast(this.t('toast.noConfig'), e.message, 'red'); }
      if (!readJSON(LS_LANG, null)) { this.lang = normalizeLang(this.config.ui_language) || this.lang; this.applyLang(); }
      this.loadDevList();
      await this.loadReviews();
      await this.migrateLocalReviews();
      await this.loadProjects();
      this.applyRoute();
      for (const pid of Object.keys(this.expanded)) if (this.expanded[pid]) this.ensureList(+pid, 'opened');
      // changes made outside the app, e.g. MRs of other people
      this.refreshedAt = Date.now();
      const poll = () => { if (!document.hidden && Date.now() - this.refreshedAt >= REFRESH_MS) this.refreshLists(); };
      setInterval(poll, 10000);
      document.addEventListener('visibilitychange', poll);
    },

    async api(url, opts = {}) {
      const res = await fetch(url, { ...opts, headers: { 'Accept-Language': this.lang, ...(opts.headers || {}) } });
      let body = null;
      try { body = await res.json(); } catch { /* empty body */ }
      if (!res.ok) {
        const err = new Error(body?.error || `HTTP ${res.status}`);
        err.status = res.status;
        err.code = body?.code;
        throw err;
      }
      return body;
    },

    // ---------- language ----------
    t(key, params) { return translate(this.lang, key, params); },
    /** Plural-aware translation: tn('common.files', 3) -> "3 pliki" / "3 files". */
    tn(key, n, params = {}) { return translate(this.lang, key, { ...params, n }); },
    get uiLanguages() { return (this.config.ui_languages || UI_LANGUAGES).filter(l => MESSAGES[l]); },
    applyLang() { document.documentElement.lang = this.lang; },
    setLang(lang, remember = true) {
      lang = normalizeLang(lang);
      if (!lang) return;
      this.lang = lang;
      this.applyLang();
      if (remember) writeJSON(LS_LANG, lang);
      else try { localStorage.removeItem(LS_LANG); } catch { /* ignore */ }
      if (this.settings.items.length) this.loadSettings(true); // labels come from the server
    },
    cycleLang() {
      const langs = this.uiLanguages;
      this.setLang(langs[(langs.indexOf(this.lang) + 1) % langs.length]);
    },
    get locale() { return DATE_LOCALES[this.lang] || this.lang; },

    // ---------- theme ----------
    applyTheme() { document.documentElement.dataset.theme = this.theme; },
    toggleTheme() { this.theme = this.theme === 'dark' ? 'light' : 'dark'; this.applyTheme(); writeJSON(LS_THEME, this.theme); },

    // ---------- websocket ----------
    connectWS() {
      const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
      try {
        this.ws = new WebSocket(`${proto}//${location.host}/api/v1/ws`);
        this.ws.onopen = () => { this.wsConnected = true; if (this.refreshedAt) { this.refreshDev(); this.loadReviews(); this.refreshLists(); } };
        this.ws.onmessage = e => this.onWS(e);
        this.ws.onclose = () => { this.wsConnected = false; setTimeout(() => this.connectWS(), 4000); };
      } catch { setTimeout(() => this.connectWS(), 4000); }
    },

    onWS(e) {
      let msg;
      try { msg = JSON.parse(e.data); } catch { return; }
      if (msg.type === 'dev_task') { this.onDevMessage(msg); return; }
      const pid = msg.project_id || this.config.default_project_id;
      const key = `${pid}/${msg.mr_id}`;
      if (msg.type === 'mr_changed') {
        this.expanded[pid] = true;
        writeJSON(LS_EXPANDED, this.expanded);
        this.refreshMR(pid, msg.mr_id);
      } else if (msg.type === 'review_started') {
        this.running[key] = { ...this.running[key], ...msg.progress, local: false };
        delete this.errors[key];
        if (this.findMR(pid, msg.mr_id)?.sha !== msg.progress.sha) this.refreshMR(pid, msg.mr_id);
      } else if (msg.type === 'review_part') {
        const r = this.running[key] || (this.running[key] = { done: 0, total: msg.total_files, started_at: new Date().toISOString() });
        r.done = Math.min((r.done || 0) + 1, msg.total_files || r.total || 1);
        r.total = msg.total_files || r.total;
      } else if (msg.type === 'review' && msg.review) {
        const meta = this.running[key] || {};
        delete this.running[key];
        delete this.errors[key];
        this.rememberReview(pid, msg.mr_id, msg.review, meta);
        if (this.allHistory.loaded) this.loadAllHistory();
        if (this.detail?.pid === +pid && this.detail?.iid === +msg.mr_id) { this.historyPick = null; this.loadHistory(pid, msg.mr_id); }
        const v = this.verdict(msg.review.verdict);
        this.toast(this.t('toast.reviewDone', { iid: msg.mr_id }), v ? `${v.icon} ${v.label}` : this.tn('toast.issues', (msg.review.issues || []).length), v?.dot || 'green');
      } else if (msg.type === 'review_error') {
        delete this.running[key];
        this.errors[key] = msg.error || msg.message || this.t('toast.reviewError');
        this.toast(this.t('toast.reviewFailed', { iid: msg.mr_id }), this.errors[key], 'red', 8000);
      }
    },

    // ---------- data ----------
    async loadProjects(refresh = false) {
      this.projectsLoading = true;
      this.projectsError = '';
      try {
        const data = await this.api('/api/v1/projects' + (refresh ? '?refresh=1' : ''));
        this.projects = data.projects || [];
      } catch (e) {
        this.projectsError = e.message;
      } finally {
        this.projectsLoading = false;
      }
    },

    project(pid) { return this.projects.find(p => p.id === +pid); },

    async refreshLists() {
      this.refreshedAt = Date.now();
      await this.loadProjects();
      for (const pid of Object.keys(this.expanded)) if (this.expanded[pid]) this.ensureList(+pid, 'opened', true, false);
    },
    refreshMR(pid, iid) {
      this.ensureList(+pid, 'opened', true);
      if (this.detail?.pid === +pid && this.detail?.iid === +iid) this.loadDetail(+pid, +iid);
    },

    listKey(pid, state) { return `${pid}:${state}`; },
    list(pid, state = 'opened') { return this.lists[this.listKey(pid, state)] || { items: [], loading: false, error: '' }; },

    async ensureList(pid, state = 'opened', force = false, withJira = force) {
      const key = this.listKey(pid, state);
      const cur = this.lists[key];
      if (cur?.loading) { cur.again ||= force; return; } // the response on its way may be older than the change
      if (cur?.loaded && !force) return;
      this.lists[key] = { items: cur?.items || [], loading: true, error: '', loaded: cur?.loaded, again: false };
      let again = false;
      try {
        const data = await this.api(`/api/v1/projects/${pid}/merge-requests?state=${state}`);
        again = this.lists[key]?.again;
        this.lists[key] = { items: data.merge_requests || [], loading: false, error: '', loaded: true };
        if (withJira && this.config.jira_enabled) this.loadJiraStatuses(this.lists[key].items.flatMap(m => this.mrJiraKeys(pid, m, true)), true);
        // server is the source of truth for running reviews
        for (const k of Object.keys(this.running)) if (k.startsWith(`${pid}/`) && !this.running[k].local && !(data.running || {})[k.split('/')[1]]) delete this.running[k];
        for (const [iid, p] of Object.entries(data.running || {})) this.running[`${pid}/${iid}`] = { ...this.running[`${pid}/${iid}`], ...p };
        if (state === 'opened') {
          const proj = this.project(pid);
          if (proj) proj.open_mrs = data.count;
        }
      } catch (e) {
        again = this.lists[key]?.again;
        this.lists[key] = { items: cur?.items || [], loading: false, error: e.message, loaded: false };
      }
      if (again) await this.ensureList(pid, state, true);
    },

    async loadDetail(pid, iid) {
      const same = this.detail && this.detail.pid === pid && this.detail.iid === iid;
      if (!same) { this.detail = null; this.issueFilter = 'all'; this.collapsed = {}; this.history = []; this.historyPick = null; this.loadHistory(pid, iid); }
      this.detailLoading = !same;
      this.detailError = '';
      try {
        const data = await this.api(`/api/v1/projects/${pid}/merge-requests/${iid}`);
        const files = (data.diffs || []).map(d => ({ ...d, ...parseDiff(d.diff) }));
        this.detail = {
          pid, iid, mr: data.merge_request, files,
          add: files.reduce((s, f) => s + f.add, 0),
          del: files.reduce((s, f) => s + f.del, 0),
        };
        if (this.config.jira_enabled) this.loadJiraStatuses(this.mrJiraKeys(pid, data.merge_request, true), true);
        const key = `${pid}/${iid}`;
        if (data.running) this.running[key] = { ...this.running[key], ...data.running, title: data.merge_request.title };
        else if (this.running[key] && !this.running[key].local) delete this.running[key];
      } catch (e) {
        this.detailError = e.message;
      } finally {
        this.detailLoading = false;
      }
    },

    async startReview(pid, iid, force = false) {
      const key = `${pid}/${iid}`;
      if (this.running[key]) return;
      const mr = this.detail?.mr?.iid === iid ? this.detail.mr : this.list(pid).items.find(m => m.iid === iid);
      this.running[key] = { done: 0, total: 0, started_at: new Date().toISOString(), engine: this.config.engine, title: mr?.title, sha: mr?.sha, local: true };
      delete this.errors[key];
      try {
        const data = await this.api(`/api/v1/projects/${pid}/merge-requests/${iid}/review${force ? '?force=1' : ''}`, { method: 'POST' });
        Object.assign(this.running[key] || {}, { total: data.total_files, engine: data.engine, local: false });
        this.toast(this.t('toast.reviewStarted', { iid }), this.t('toast.reviewStartedText', { engine: data.engine === 'claude-code' ? this.t('toast.agent') : 'LLM', files: this.tn('common.files', data.total_files) }), 'purple');
      } catch (e) {
        if (e.code === 'unchanged') {
          delete this.running[key];
          if (await this.ask({ title: this.t('confirm.sameCommitTitle', { iid }), text: this.t('confirm.sameCommit'), action: this.t('confirm.sameCommitAction') })) return this.startReview(pid, iid, true);
          return;
        }
        if (e.status === 409) { if (this.running[key]) this.running[key].local = false; this.toast(this.t('toast.alreadyRunning'), this.t('toast.alreadyRunningText', { iid }), 'yellow'); return; }
        delete this.running[key];
        this.toast(this.t('toast.startFailed'), e.message, 'red', 8000);
      }
    },

    // ---------- reviews (SQLite on the server) ----------
    fromRecord(rec) {
      return { ...(rec.review || {}), id: rec.id, timestamp: rec.created_at, sha: rec.sha, title: rec.title, engine: rec.engine, pid: rec.project_id, iid: rec.iid, run: rec.run, jira_keys: rec.jira_keys || [] };
    },
    async loadReviews() {
      try {
        const data = await this.api('/api/v1/reviews?limit=1000');
        const map = {};
        for (const rec of data.reviews || []) map[`${rec.project_id}/${rec.iid}`] = this.fromRecord(rec);
        this.reviews = map;
        const running = Object.fromEntries((data.running || []).map(p => [`${p.project_id}/${p.iid}`, p]));
        for (const [k, r] of Object.entries(this.running)) if (r.local && !running[k]) running[k] = r; // being started now
        this.running = running;
      } catch (e) {
        this.toast(this.t('toast.loadReviewsFailed'), e.message, 'red');
      }
    },
    async loadHistory(pid, iid) {
      try {
        const data = await this.api(`/api/v1/projects/${pid}/merge-requests/${iid}/reviews`);
        if (this.detail && (this.detail.pid !== +pid || this.detail.iid !== +iid) && this.route.iid !== +iid) return;
        this.history = (data.reviews || []).map(r => this.fromRecord(r));
        if (this.pendingPick) {
          const id = this.pendingPick;
          this.pendingPick = null;
          if (this.history[0]?.id !== id && this.history.some(h => h.id === id)) this.historyPick = id;
        }
      } catch { this.history = []; }
    },

    // ---------- review history page ----------
    async loadAllHistory() {
      this.allHistory.loading = true;
      this.allHistory.error = '';
      try {
        const data = await this.api('/api/v1/reviews/history?limit=500');
        this.allHistory = {
          items: (data.reviews || []).map(r => ({ ...this.fromRecord(r), jira_keys: r.jira_keys || [], jira_guessed: !!r.jira_guessed })),
          loading: false, error: '', loaded: true,
          jiraEnabled: !!data.jira_enabled, jiraUrl: data.jira_url || '',
        };
        if (this.allHistory.jiraEnabled) this.loadJiraStatuses(this.allHistory.items.flatMap(r => r.jira_keys));
      } catch (e) {
        this.allHistory.loading = false;
        this.allHistory.error = e.message;
      }
    },
    async loadJiraStatuses(keys, force = false) {
      const todo = [...new Set(keys)].filter(k => force || !this.jira[k]);
      for (const k of todo) this.jira[k] = { ...(this.jira[k] || {}), key: k, loading: true };
      for (let i = 0; i < todo.length; i += 50) {
        const chunk = todo.slice(i, i + 50);
        try {
          const data = await this.api('/api/v1/jira/issues?keys=' + encodeURIComponent(chunk.join(',')));
          for (const k of chunk) this.jira[k] = data.issues?.[k] || { key: k, error: 'no data' };
        } catch (e) {
          for (const k of chunk) this.jira[k] = { key: k, error: e.message };
        }
      }
    },
    refreshHistory() {
      this.loadAllHistory().then(() => this.loadJiraStatuses(this.allHistory.items.flatMap(r => r.jira_keys), true));
    },
    jiraLink(key) {
      const base = this.allHistory.jiraUrl || this.config.jira_url;
      return this.jira[key]?.url || (base ? `${base}/browse/${key}` : '#');
    },
    /**
     * Jira keys of an MR: found in its title/branch/description plus those stored with its latest review.
     * Statuses are fetched lazily; keys Jira does not know are hidden unless `all` is set.
     */
    mrJiraKeys(pid, m, all = false) {
      if (!m || !this.config.jira_enabled) return [];
      const keys = [...new Set([...(m.jira_keys || []), ...(this.review(pid, m.iid)?.jira_keys || [])])];
      if (all) return keys;
      this.requestJira(keys);
      return keys.filter(k => !this.jira[k]?.not_found);
    },
    /** Queue status fetches for keys not seen yet; one batched request per render pass. */
    requestJira(keys) {
      for (const k of keys) if (!this.jira[k]) jiraPending.add(k);
      if (!jiraPending.size || jiraTimer) return;
      jiraTimer = setTimeout(() => {
        const todo = [...jiraPending];
        jiraPending.clear();
        jiraTimer = null;
        this.loadJiraStatuses(todo);
      }, 50);
    },
    /** Jira status pill: label + dot colour from the status category. */
    jiraState(key) {
      const j = this.jira[key];
      if (!j || j.loading) return { label: '…', dot: '', loading: true };
      if (j.not_found) return { label: this.t('history.jiraNotFound'), dot: '', missing: true };
      if (j.error) return { label: this.t('history.jiraError'), dot: 'red', title: j.error };
      const dot = { done: 'green', indeterminate: 'blue', new: '' }[j.status_category] ?? 'yellow';
      return { label: j.status, dot, title: [j.type, j.summary, j.assignee && this.t('history.assignee', { name: j.assignee })].filter(Boolean).join(' · ') };
    },
    /** Keys worth showing for a row: guessed keys that Jira does not know are hidden. */
    rowJiraKeys(r) { return r.jira_guessed ? r.jira_keys.filter(k => !this.jira[k]?.not_found) : r.jira_keys; },
    get historyProjects() {
      const ids = [...new Set(this.allHistory.items.map(r => r.pid))];
      return ids.map(id => ({ id, name: this.project(id)?.name || `#${id}` })).sort((a, b) => a.name.localeCompare(b.name));
    },
    get filteredHistory() {
      const f = this.historyFilter;
      const q = f.query.trim().toLowerCase();
      return this.allHistory.items.filter(r => {
        if (f.project && r.pid !== +f.project) return false;
        if (f.verdict && (r.verdict || '') !== f.verdict) return false;
        const keys = this.rowJiraKeys(r);
        if (f.jira === 'none' && keys.length) return false;
        if (f.jira && f.jira !== 'none' && !keys.some(k => this.jira[k]?.status_category === f.jira)) return false;
        if (q && !(`${r.title} !${r.iid} ${keys.join(' ')} ${this.project(r.pid)?.name || ''}`.toLowerCase().includes(q))) return false;
        return true;
      });
    },
    openHistoryReview(r) {
      const latest = this.reviews[`${r.pid}/${r.iid}`];
      this.pendingPick = latest && latest.id === r.id ? null : r.id;
      if (this.detail?.pid === r.pid && this.detail?.iid === r.iid) {
        this.historyPick = this.pendingPick;
        this.pendingPick = null;
      }
      this.openMR(r.pid, r.iid);
    },
    /** Tokens and estimated cost of a review, e.g. "152k tokens · ~$0.45". */
    usageText(u) {
      if (!u) return '';
      const total = u.input_tokens + u.cache_write_tokens + u.cache_read_tokens + u.output_tokens;
      return this.t('mr.usage', { tokens: Math.round(total / 1000) + 'k', cost: u.cost_usd.toFixed(2) });
    },
    usageDetails(u) {
      const k = n => (n / 1000).toFixed(1) + 'k';
      return u ? this.t('mr.usageDetails', { input: k(u.input_tokens), write: k(u.cache_write_tokens), read: k(u.cache_read_tokens), output: k(u.output_tokens), turns: u.turns }) : '';
    },
    /** Keep a just-finished review in memory (the server has already stored it). */
    rememberReview(pid, iid, review, meta = {}) {
      const mr = this.findMR(pid, iid);
      const prev = this.review(pid, iid);
      this.reviews[`${pid}/${iid}`] = {
        ...review,
        run: (prev?.run || 0) + 1,
        jira_keys: prev?.jira_keys || [],
        timestamp: new Date().toISOString(),
        sha: meta.sha || mr?.sha || '',
        title: mr?.title || meta.title || `!${iid}`,
        engine: meta.engine || this.config.engine,
        pid: +pid, iid: +iid,
      };
    },
    async clearReview(pid, iid) {
      if (!await this.ask({ title: this.t('confirm.clearReviewTitle', { iid }), text: this.t('confirm.clearReview'), action: this.t('confirm.clearReviewAction'), danger: true })) return;
      try {
        await this.api(`/api/v1/projects/${pid}/merge-requests/${iid}/reviews`, { method: 'DELETE' });
        delete this.reviews[`${pid}/${iid}`];
        delete this.errors[`${pid}/${iid}`];
        this.history = [];
        this.historyPick = null;
        this.toast(this.t('toast.cleared'), this.t('toast.clearedText', { iid }), 'gray');
      } catch (e) {
        this.toast(this.t('toast.clearFailed'), e.message, 'red');
      }
    },
    /** One-time move of results kept in the browser by older versions into SQLite. */
    async migrateLocalReviews() {
      const items = [];
      const v2 = readJSON(LS_REVIEWS, null) || {};
      for (const [key, r] of Object.entries(v2)) {
        const [pid, iid] = key.split('/').map(Number);
        items.push({ project_id: pid, iid, sha: r.sha || '', title: r.title || '', timestamp: r.timestamp, review: r });
      }
      const legacy = readJSON(LS_REVIEWS_LEGACY, null) || {};
      const dpid = this.config.default_project_id;
      if (dpid) for (const [iid, r] of Object.entries(legacy)) items.push({ project_id: dpid, iid: +iid, sha: '', title: r.title || '', timestamp: r.timestamp, review: r });
      if (!items.length) return;
      try {
        const res = await this.api('/api/v1/reviews/import', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(items) });
        try { localStorage.removeItem(LS_REVIEWS); localStorage.removeItem(LS_REVIEWS_LEGACY); } catch { /* ignore */ }
        if (res.imported) { this.toast(this.t('toast.imported'), this.t('toast.importedText', { n: res.imported }), 'green'); await this.loadReviews(); }
      } catch (e) {
        console.warn('Review import failed', e);
      }
    },
    review(pid, iid) { return this.reviews[`${pid}/${iid}`] || null; },
    findMR(pid, iid) {
      if (this.detail?.pid === +pid && this.detail?.iid === +iid) return this.detail.mr;
      for (const st of ['opened', 'merged', 'closed']) {
        const m = this.list(pid, st).items.find(x => x.iid === +iid);
        if (m) return m;
      }
      return null;
    },

    /** AI review status of an MR, shown as a pill/dot. */
    status(pid, mr) {
      const key = `${pid}/${mr.iid}`;
      if (this.running[key]) return { label: this.t(this.reviews[key] ? 'status.rerunning' : 'status.running'), dot: 'purple pulse' };
      if (this.errors[key]) return { label: this.t('status.error'), dot: 'red' };
      const r = this.reviews[key];
      if (!r) return { label: this.t('status.none'), dot: '' };
      const v = this.verdict(r.verdict);
      const label = v ? v.short : this.t('status.reviewed');
      const outdated = r.sha && mr.sha && r.sha !== mr.sha;
      return { label: outdated ? this.t('status.outdated', { label }) : label, dot: v ? v.dot : 'blue', outdated };
    },

    severityCounts(review) {
      const c = { critical: 0, high: 0, medium: 0, low: 0 };
      for (const i of review?.issues || []) if (c[i.severity] !== undefined) c[i.severity]++;
      return c;
    },

    // ---------- routing ----------
    go(hash) { if (location.hash !== hash) location.hash = hash; else this.applyRoute(); },
    applyRoute() {
      const parts = location.hash.replace(/^#\/?/, '').split('/').filter(Boolean);
      if (parts[0] === 'p' && parts[1]) {
        const pid = +parts[1];
        this.expanded[pid] = true;
        writeJSON(LS_EXPANDED, this.expanded);
        this.ensureList(pid, 'opened');
        if (parts[2] === 'mr' && parts[3]) {
          const iid = +parts[3];
          this.route = { view: 'mr', pid, iid, tab: parts[4] || 'review' };
          this.loadDetail(pid, iid);
        } else {
          this.route = { view: 'project', pid, iid: null, tab: 'review' };
          this.listQuery = '';
          this.ensureList(pid, this.listState);
        }
      } else if (parts[0] === 'history') {
        this.route = { view: 'history', pid: null, iid: null, tab: '' };
        if (!this.allHistory.loaded && !this.allHistory.loading) this.loadAllHistory();
      } else if (parts[0] === 'dev') {
        this.route = { view: 'dev', id: parts[1] ? +parts[1] : null, pid: null, iid: null, tab: '' };
        if (this.route.id) this.openDevTask(this.route.id);
        else this.loadDevList();
      } else if (parts[0] === 'settings') {
        this.route = { view: 'settings', pid: null, iid: null, tab: parts[1] || '' };
        if (!this.settings.items.length) this.loadSettings();
      } else {
        this.route = { view: 'dashboard', pid: null, iid: null, tab: 'review' };
      }
    },
    openProject(pid) { this.go(`#/p/${pid}`); },
    openMR(pid, iid, tab) { this.go(`#/p/${pid}/mr/${iid}` + (tab && tab !== 'review' ? `/${tab}` : '')); },
    setTab(tab) { this.openMR(this.route.pid, this.route.iid, tab); },
    toggleExpand(pid) {
      this.expanded[pid] = !this.expanded[pid];
      writeJSON(LS_EXPANDED, this.expanded);
      if (this.expanded[pid]) this.ensureList(pid, 'opened');
    },
    setListState(state) { this.listState = state; this.ensureList(this.route.pid, state); },
    refreshCurrent() {
      if (this.route.view === 'project') { this.ensureList(this.route.pid, this.listState, true); this.ensureList(this.route.pid, 'opened', true); }
      else if (this.route.view === 'mr') this.loadDetail(this.route.pid, this.route.iid);
      else if (this.route.view === 'history') this.refreshHistory();
      else this.loadProjects(true);
    },

    // ---------- derived ----------
    get treeProjects() {
      const q = this.search.trim().toLowerCase();
      if (!q) return this.projects;
      return this.projects.filter(p =>
        p.name_with_namespace.toLowerCase().includes(q) ||
        this.list(p.id).items.some(m => this.mrMatches(m, q)));
    },
    /** Tree shows projects with open MRs (plus the selected one) unless "show all" or a search is active. */
    get visibleTreeProjects() {
      if (this.search.trim() || this.showAllProjects) return this.treeProjects;
      return this.treeProjects.filter(p => p.open_mrs > 0 || p.id === this.route.pid);
    },
    get hiddenProjectsCount() {
      if (this.search.trim() || this.showAllProjects) return 0;
      return this.treeProjects.length - this.visibleTreeProjects.length;
    },
    treeMRs(pid) {
      const q = this.search.trim().toLowerCase();
      const items = this.list(pid).items;
      if (!q) return items;
      const proj = this.project(pid);
      if (proj && proj.name_with_namespace.toLowerCase().includes(q)) return items;
      return items.filter(m => this.mrMatches(m, q));
    },
    mrMatches(m, q) {
      return m.title.toLowerCase().includes(q) || `!${m.iid}`.includes(q) || m.source_branch.toLowerCase().includes(q) || (m.author?.name || '').toLowerCase().includes(q);
    },
    get currentProject() { return this.project(this.route.pid); },
    get currentList() {
      const items = this.list(this.route.pid, this.listState).items;
      const q = this.listQuery.trim().toLowerCase();
      return q ? items.filter(m => this.mrMatches(m, q)) : items;
    },
    get runningList() {
      return Object.entries(this.running).map(([k, r]) => {
        const [pid, iid] = k.split('/').map(Number);
        return { key: k, pid, iid, title: r.title || this.findMR(pid, iid)?.title || `!${iid}`, ...r };
      });
    },
    get recentReviews() {
      return Object.entries(this.reviews)
        .map(([k, r]) => ({ key: k, ...r, pid: r.pid || +k.split('/')[0], iid: r.iid || +k.split('/')[1] }))
        .sort((a, b) => (b.timestamp || '').localeCompare(a.timestamp || ''));
    },
    get totalOpen() { return this.projects.reduce((s, p) => s + (p.open_mrs || 0), 0); },
    get currentReview() {
      if (!this.detail) return null;
      if (this.historyPick) return this.history.find(h => h.id === this.historyPick) || null;
      return this.review(this.detail.pid, this.detail.iid);
    },
    get viewingOldReview() { return !!this.historyPick && this.history[0]?.id !== this.historyPick; },
    get currentRunning() { return this.detail ? this.running[`${this.detail.pid}/${this.detail.iid}`] : null; },
    get currentError() { return this.detail ? this.errors[`${this.detail.pid}/${this.detail.iid}`] : null; },
    get filteredIssues() {
      const issues = [...(this.currentReview?.issues || [])].sort((a, b) => (SEVERITY_RANK[b.severity] || 0) - (SEVERITY_RANK[a.severity] || 0));
      return this.issueFilter === 'all' ? issues : issues.filter(i => i.severity === this.issueFilter);
    },
    get issueGroups() {
      const groups = {};
      for (const i of this.filteredIssues) (groups[i.file || ''] ||= []).push(i);
      return Object.entries(groups)
        .sort(([a], [b]) => (a === '') - (b === '') || a.localeCompare(b))
        .map(([file, issues]) => ({ file, issues }));
    },
    fileIssues(path) { return (this.currentReview?.issues || []).filter(i => i.file === path); },

    // ---------- rendering helpers ----------
    md(text) {
      if (!text) return '';
      try { return DOMPurify.sanitize(marked.parse(String(text), { breaks: true, gfm: true })); }
      catch { return escapeHtml(text).replace(/\n/g, '<br>'); }
    },
    esc: escapeHtml,
    verdict(v) {
      const base = VERDICTS[v];
      return base ? { ...base, label: this.t(`verdict.${v}.label`), short: this.t(`verdict.${v}.short`) } : null;
    },
    mergeStatus(s) { return s && hasMessage(this.lang, `merge.${s}`) ? this.t(`merge.${s}`) : (s || '—'); },
    followupIcon(s) { return { fixed: '✅', open: '⏳', accepted: '👍' }[s] || '•'; },
    followupLabel(s) { return hasMessage(this.lang, `followup.${s}`) ? this.t(`followup.${s}`) : s; },
    followupSummary(f) { return this.t('followup.summary', f); },
    reqIcon(s) { return { done: '✅', partial: '⚠️', missing: '❌', unclear: '❓' }[s] || '•'; },
    reqSummary(reqs) {
      if (!reqs?.length) return '';
      const done = reqs.filter(r => r.status === 'done').length;
      return this.t('req.summary', { done, total: reqs.length });
    },
    relTime(iso) {
      if (!iso) return '—';
      const s = Math.max(0, (this.now - new Date(iso).getTime()) / 1000);
      if (s < 60) return this.t('time.now');
      if (s < 3600) return `${Math.floor(s / 60)}m`;
      if (s < 86400) return `${Math.floor(s / 3600)}h`;
      if (s < 86400 * 30) return `${Math.floor(s / 86400)}d`;
      return new Date(iso).toLocaleDateString(this.locale);
    },
    fullDate(iso) { return iso ? new Date(iso).toLocaleString(this.locale) : '—'; },
    elapsed(iso) {
      if (!iso) return '';
      const s = Math.max(0, Math.floor((this.now - new Date(iso).getTime()) / 1000));
      return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
    },
    initials(name) { return (name || '?').split(/[\s/_-]+/).filter(Boolean).slice(0, 2).map(w => w[0].toUpperCase()).join(''); },

    highlight(code, path) {
      const ext = (path.split('.').pop() || '').toLowerCase();
      const lang = LANG_BY_EXT[ext] || (path.toLowerCase().endsWith('dockerfile') ? 'dockerfile' : null);
      if (window.hljs && lang && hljs.getLanguage(lang)) {
        try { return hljs.highlight(code, { language: lang, ignoreIllegals: true }).value; } catch { /* fall through */ }
      }
      return escapeHtml(code);
    },

    issueCardHTML(i, withLoc) {
      const loc = withLoc && i.file ? `<span class="issue-loc">${escapeHtml(i.file)}${i.line ? ':' + escapeHtml(i.line) : ''}</span>` : '';
      return `<div class="issue-card ${escapeHtml(i.severity)}">
        <div class="issue-top"><span class="sev ${escapeHtml(i.severity)}">${escapeHtml(i.severity)}</span><span class="issue-type">${escapeHtml(i.type)}</span>${loc}</div>
        <div class="md">${this.md(i.description)}</div>
        ${i.code ? `<div class="issue-code">${escapeHtml(i.code)}</div>` : ''}
        ${i.fix ? `<div class="issue-fix"><div class="issue-fix-label">${escapeHtml(this.t('mr.suggestedFix'))}</div><div class="md">${this.md(i.fix)}</div></div>` : ''}
      </div>`;
    },

    /** Unified diff of one file with AI comments inline under the commented lines. */
    diffHTML(fi) {
      const f = this.detail?.files[fi];
      return f ? this.renderDiff(f, fi, this.fileIssues(f.new_path)) : '';
    },
    renderDiff(f, fi, issues = []) {
      if (!f.rows.length) return `<div class="diff-empty">${escapeHtml(this.t(f.deleted_file ? 'mr.fileDeleted' : 'mr.noTextChanges'))}</div>`;
      const byLine = {};
      const shown = new Set();
      for (const i of issues) {
        const n = parseInt(i.line, 10);
        if (n > 0) (byLine[n] ||= []).push(i);
      }
      let html = '<table class="diff-table"><tbody>';
      for (const r of f.rows) {
        if (r.t === 'hunk') { html += `<tr class="hunk"><td colspan="4">${escapeHtml(r.code)}</td></tr>`; continue; }
        const cls = r.t === 'add' ? 'add' : r.t === 'del' ? 'del' : '';
        const id = r.n ? ` id="d-${fi}-${r.n}"` : '';
        html += `<tr class="${cls}"${id}><td class="ln">${r.o ?? ''}</td><td class="ln">${r.t === 'del' ? '' : r.n}</td><td class="sign">${r.t === 'add' ? '+' : r.t === 'del' ? '−' : ''}</td><td class="code">${this.highlight(r.code, f.new_path)}</td></tr>`;
        if (r.t !== 'del' && byLine[r.n] && !shown.has(r.n)) {
          shown.add(r.n);
          for (const i of byLine[r.n]) html += `<tr class="comment"><td colspan="4">${this.issueCardHTML(i, false)}</td></tr>`;
        }
      }
      const rest = Object.entries(byLine).filter(([n]) => !shown.has(+n)).flatMap(([, list]) => list);
      for (const i of rest) html += `<tr class="comment"><td colspan="4">${this.issueCardHTML(i, true)}</td></tr>`;
      return html + '</tbody></table>';
    },

    gotoIssue(i) {
      if (!i.file || !this.detail) return;
      const fi = this.detail.files.findIndex(f => f.new_path === i.file);
      if (fi < 0) return;
      this.collapsed[fi] = false;
      this.setTab('changes');
      setTimeout(() => {
        const el = document.getElementById(`d-${fi}-${parseInt(i.line, 10)}`) || document.getElementById(`f-${fi}`);
        if (!el) return;
        el.scrollIntoView({ block: 'center', behavior: 'smooth' });
        el.classList.remove('flash'); void el.offsetWidth; el.classList.add('flash');
      }, 120);
    },
    gotoFile(fi) {
      this.collapsed[fi] = false;
      document.getElementById(`f-${fi}`)?.scrollIntoView({ block: 'start', behavior: 'smooth' });
    },

    // ---------- settings ----------
    /** keepForm: only refresh texts (e.g. after a language change) without dropping unsaved edits. */
    async loadSettings(keepForm = false) {
      this.settings.loading = true;
      this.settings.error = '';
      try {
        const data = await this.api('/api/v1/settings');
        if (keepForm) { this.settings.groups = data.groups || []; this.settings.items = data.settings || []; }
        else this.applySettingsData(data);
      } catch (e) {
        this.settings.error = e.message;
      } finally {
        this.settings.loading = false;
      }
    },
    applySettingsData(data) {
      this.settings.groups = data.groups || [];
      this.settings.items = data.settings || [];
      this.settings.dbPath = data.db_path || '';
      this.form = {};
      this.resets = {};
    },
    groupItems(gid) { return this.settings.items.filter(s => s.group === gid); },
    fieldValue(s) {
      if (s.key in this.form) return this.form[s.key];
      if (this.resets[s.key]) return s.type === 'secret' ? '' : (s.env_set ? s.env_value : s.default);
      return s.type === 'secret' ? '' : s.value;
    },
    setField(s, v) {
      if (s.type === 'secret' && v === '') { delete this.form[s.key]; return; }
      if (s.type !== 'secret' && v === s.value) delete this.form[s.key];
      else this.form[s.key] = v;
      delete this.resets[s.key];
    },
    toggleField(s) { this.setField(s, (this.fieldValue(s) === 'true') ? 'false' : 'true'); },
    resetField(s) { delete this.form[s.key]; this.resets[s.key] = true; },
    undoField(s) { delete this.form[s.key]; delete this.resets[s.key]; },
    isDirty(s) { return s.key in this.form || !!this.resets[s.key]; },
    get dirtyCount() { return Object.keys(this.form).length + Object.keys(this.resets).length; },
    sourceLabel(s) {
      if (this.resets[s.key]) return this.t(s.env_set ? 'settings.backToEnv' : 'settings.backToDefault');
      return hasMessage(this.lang, `settings.source.${s.source}`) ? this.t(`settings.source.${s.source}`) : s.source;
    },
    secretPlaceholder(s) { return s.is_set ? this.t('settings.secretSet', { value: s.value }) : this.t('settings.secretUnset'); },
    discardSettings() { this.form = {}; this.resets = {}; },
    async saveSettings() {
      if (!this.dirtyCount) return;
      const changed = [...Object.keys(this.form), ...Object.keys(this.resets)];
      this.settings.saving = true;
      try {
        const data = await this.api('/api/v1/settings', {
          method: 'PUT', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ values: this.form, reset: Object.keys(this.resets) }),
        });
        this.applySettingsData(data);
        this.tests = {};
        this.config = await this.api('/api/v1/config');
        if (changed.includes('UI_LANGUAGE')) this.setLang(this.config.ui_language, false); // new default replaces the browser choice
        if (data.restart_required?.length) this.toast(this.t('toast.savedRestart'), this.t('toast.savedRestartText', { keys: data.restart_required.join(', ') }), 'yellow', 9000);
        else this.toast(this.t('toast.saved'), this.t('toast.savedText', { n: changed.length }), 'green');
        if (changed.some(k => /^(DEV|JIRA)_/.test(k))) this.loadDevList();
        if (changed.some(k => k.startsWith('GITLAB_'))) { this.lists = {}; await this.loadProjects(true); }
      } catch (e) {
        this.toast(this.t('toast.saveFailed'), e.message, 'red', 9000);
      } finally {
        this.settings.saving = false;
      }
    },
    async testConnection(target) {
      if (this.dirtyCount) { this.toast(this.t('toast.saveFirst'), this.t('toast.saveFirstText'), 'yellow'); return; }
      this.tests[target] = { loading: true };
      try {
        const res = await this.api(`/api/v1/settings/test/${target}`, { method: 'POST' });
        this.tests[target] = { ok: res.ok, message: res.message };
      } catch (e) {
        this.tests[target] = { ok: false, message: e.message };
      }
    },
    scrollToGroup(gid) { document.getElementById('sg-' + gid)?.scrollIntoView({ block: 'start', behavior: 'smooth' }); },

    // ---------- toasts ----------
    /** In-app replacement of confirm(): resolves to true only when the user presses the action button. */
    async ask(box) {
      this.confirmBox = { danger: false, ...box };
      await this.$nextTick(); // the texts and the focused button have to be in place first
      const el = this.$refs.confirm;
      if (el.open) return false;
      el.returnValue = ''; // Esc keeps the previous value
      el.showModal();
      return new Promise(resolve => { this._confirmDone = resolve; });
    },
    answerConfirm(ok) { this._confirmDone?.(ok); this._confirmDone = null; },
    toast(title, text, dot = 'green', ms = 5000) {
      const id = Math.random().toString(36).slice(2);
      this.toasts.push({ id, title, text, dot });
      setTimeout(() => { this.toasts = this.toasts.filter(t => t.id !== id); }, ms);
    },
  }, Object.getOwnPropertyDescriptors(devModule()));
}
