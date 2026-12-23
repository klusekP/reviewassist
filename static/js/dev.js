/* Code Review AI - development of Jira tasks: list, approvals, live agent log.
 * Mixed into app() - `this` is the whole application state. */

const DEV_DOTS = {
  new: '', analyzing: 'purple pulse', needs_info: 'yellow', ready: 'blue', developing: 'purple pulse',
  review: 'yellow', publishing: 'purple pulse', mr: 'blue', checking: 'purple pulse', fixes: 'yellow', done: 'green', failed: 'red', dismissed: '',
};
const DEV_WORKING = ['analyzing', 'checking', 'developing', 'publishing'];
const DEV_ATTENTION = ['needs_info', 'ready', 'review', 'fixes', 'failed']; // the user has to do something
const DEV_REVIEWABLE = ['new', 'needs_info', 'ready', 'failed', 'mr', 'fixes']; // review comments can be checked
const DEV_CLOSED = ['done', 'dismissed'];
const DEV_STEPS = ['analysis', 'approval', 'code', 'review', 'mr', 'done'];
const DEV_STEP_OF = { new: 0, analyzing: 0, needs_info: 1, ready: 1, failed: 1, developing: 2, review: 3, publishing: 4, mr: 5, checking: 5, fixes: 5, done: 6, dismissed: -1 };

function devModule() {
  // request bookkeeping kept outside Alpine's reactive state
  let listTimer = null, taskTimer = null, loading = false, again = false;
  return {
    dev: { tasks: [], loaded: false, error: '', syncing: false, enabled: true, jiraEnabled: true, canRun: false, lastSync: '', syncError: '' },
    devFilter: 'open',
    devJiraStatus: readJSON('codereview_dev_status', null), // null: status from settings, '*': all
    devTask: null,
    devEvents: [],
    devFiles: [],
    devComments: null,    // Jira comments of the open task; null: not loaded
    devCommentsError: '',
    devForm: {},
    devBusy: false,       // an action of the user is being sent
    devTaskError: '',

    // ---------- data ----------
    applyDevList(data) {
      const before = Object.fromEntries(this.dev.tasks.map(t => [t.id, t.status]));
      const ciBefore = Object.fromEntries(this.dev.tasks.map(t => [t.id, t.ci_status]));
      const openBefore = Object.fromEntries(this.dev.tasks.map(t => [t.id, t.review_open]));
      const first = !this.dev.loaded;
      this.dev = {
        ...this.dev, tasks: data.tasks || [], loaded: true, error: '', enabled: data.enabled, jiraEnabled: data.jira_enabled,
        canRun: data.can_run_commands, baseBranch: data.base_branch, jiraStatus: data.jira_status, moveJira: data.move_jira, autoReview: data.auto_review, reviewStatus: data.review_status, lastSync: data.last_sync, syncError: data.sync_error,
      };
      if (first) return;
      for (const t of this.dev.tasks) {
        if (t.id in ciBefore && t.ci_status !== ciBefore[t.id] && ['passed', 'failed', 'manual'].includes(t.ci_status)) {
          this.toast(`${t.issue_key}: ${this.t('dev.ci.' + t.ci_status)}`, t.error || `Jira: ${t.jira_status}`, this.devCIDot(t), 9000);
        }
        if (t.status !== before[t.id] && [...DEV_ATTENTION, 'mr'].includes(t.status)) {
          this.toast(`${t.issue_key}: ${this.devStatus(t).label}`, t.error || t.summary, this.devStatus(t).dot, 9000);
        } else if (t.review_open > (openBefore[t.id] || 0) && DEV_REVIEWABLE.includes(t.status)) {
          this.toast(`${t.issue_key}: ${this.t('dev.reviewOpen', { n: t.review_open })}`, t.summary, 'yellow', 9000);
        }
      }
    },
    async loadDevList() {
      try { this.applyDevList(await this.api('/api/v1/dev/tasks')); } catch (e) { this.dev.error = e.message; }
    },
    async syncDev() {
      this.dev.syncing = true;
      try { this.applyDevList(await this.api('/api/v1/dev/sync', { method: 'POST' })); }
      catch (e) { this.toast(this.t('dev.syncFailed'), e.message, 'red', 9000); await this.loadDevList(); }
      finally { this.dev.syncing = false; }
    },
    openDevTask(id) {
      if (this.devTask?.id !== id) { this.devTask = null; this.devEvents = []; this.devFiles = []; this.devForm = {}; this.devTaskError = ''; this.devComments = null; this.devCommentsError = ''; }
      this.loadDevTask(id);
    },
    /** Fetch the task and the log lines added since the last call; calls never overlap. */
    async loadDevTask(id) {
      if (loading) { again = true; return; }
      loading = true;
      try {
        const data = await this.api(`/api/v1/dev/tasks/${id}?after=${this.devEvents.at(-1)?.id || 0}`);
        if (this.route.view !== 'dev' || this.route.id !== id) return;
        const changed = this.devTask?.status !== data.task.status || this.devTask?.id !== id;
        this.devTask = data.task;
        if (changed) {
          this.resetDevForm();
          this.loadDevDiff();
          this.loadDevComments();
          this.$nextTick(() => document.querySelector('.main .content')?.scrollTo({ top: 0 }));
        }
        this.appendDevEvents(data.events || []);
      } catch (e) {
        this.devTaskError = e.message;
      } finally {
        loading = false;
        if (again) { again = false; if (this.route.view === 'dev' && this.route.id) this.loadDevTask(this.route.id); }
      }
    },
    appendDevEvents(events) {
      if (!events.length) return;
      const el = document.getElementById('dev-log');
      const follow = !el || el.scrollHeight - el.scrollTop - el.clientHeight < 60;
      this.devEvents = [...this.devEvents, ...events];
      if (follow) this.$nextTick(() => { const log = document.getElementById('dev-log'); if (log) log.scrollTop = log.scrollHeight; });
    },
    async loadDevDiff() {
      const t = this.devTask;
      this.devFiles = [];
      if (t.status !== 'review') return;
      try {
        const data = await this.api(`/api/v1/dev/tasks/${t.id}/diff`);
        if (this.devTask?.id === t.id) this.devFiles = (data.diffs || []).map(d => ({ ...d, ...parseDiff(d.diff), open: true }));
      } catch (e) {
        this.toast(this.t('dev.diffFailed'), e.message, 'red', 9000);
      }
    },
    async loadDevComments() {
      const id = this.devTask.id;
      try {
        const data = await this.api(`/api/v1/dev/tasks/${id}/comments`);
        if (this.devTask?.id === id) { this.devComments = data.comments || []; this.devCommentsError = ''; }
      } catch (e) {
        if (this.devTask?.id === id) this.devCommentsError = e.message;
      }
    },
    onDevMessage(msg) {
      if (msg.status && !listTimer) listTimer = setTimeout(() => { listTimer = null; this.loadDevList(); }, 200);
      if (this.route.view === 'dev' && this.route.id === msg.task_id && !taskTimer) {
        taskTimer = setTimeout(() => { taskTimer = null; if (this.route.id === msg.task_id) this.loadDevTask(msg.task_id); }, 200);
      }
    },
    refreshDev() {
      this.loadDevList();
      if (this.route.view === 'dev' && this.route.id) this.loadDevTask(this.route.id);
    },

    // ---------- actions ----------
    resetDevForm() {
      const t = this.devTask;
      this.devForm = {
        project_id: t.project_id || 0, target_branch: t.target_branch || '', prompt: t.prompt || '', answers: {}, feedback: '',
        fresh: !!t.fresh, how_to_test: t.how_to_test || '',
        fixes: Object.fromEntries((t.fixes || []).map(f => [f.id, f.verdict === 'fix'])), fixNotes: {}, fixPrompt: '',
        branch: t.branch, commit_message: t.commit_message, mr_title: t.mr_title, mr_description: t.mr_description,
        draft: this.devForm.draft || false,
      };
    },
    setDevProject(id) {
      this.devForm.project_id = +id;
      this.devForm.target_branch = +id === this.devTask.project_id ? this.devTask.target_branch : this.dev.baseBranch;
    },
    async devAction(action, body = {}) {
      const id = this.devTask.id;
      this.devBusy = true;
      try {
        await this.api(`/api/v1/dev/tasks/${id}/${action}`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
        await Promise.all([this.loadDevTask(id), this.loadDevList()]);
        return true;
      } catch (e) {
        this.toast(this.t('dev.actionFailed'), e.message, 'red', 9000);
      } finally {
        this.devBusy = false;
      }
    },
    devInput() {
      const f = this.devForm;
      return { project_id: f.project_id, target_branch: f.target_branch, prompt: f.prompt, answers: { ...f.answers }, fresh: f.fresh };
    },
    devAnalyze() { this.devAction('analyze', this.devInput()); },
    devApprove() { this.devAction('approve', this.devInput()); },
    devRevise() { this.devAction('revise', { feedback: this.devForm.feedback }); },
    devFix() {
      const f = this.devForm;
      this.devAction('fix', { selected: Object.keys(f.fixes).filter(id => f.fixes[id]), notes: { ...f.fixNotes }, prompt: f.fixPrompt });
    },
    devPublish() {
      const { branch, commit_message, mr_title, mr_description, draft, how_to_test } = this.devForm;
      this.devAction('publish', { branch, commit_message, mr_title, mr_description, draft, how_to_test });
    },
    /** The task came back from tests: analyse it again with its branch and the new Jira comments. */
    async devRetest() {
      const id = this.devTask.id;
      if (await this.devAction('reopen') && this.devTask?.id === id && this.devTask.status === 'new') this.devAnalyze();
    },
    async devFinish() {
      const { id, issue_key: key } = this.devTask;
      const unsent = this.devTask.status === 'review';
      const ok = await this.ask({
        title: this.t('dev.confirmFinishTitle', { key }), text: this.t(unsent ? 'dev.confirmFinishUnsent' : 'dev.confirmFinish'),
        action: this.t('dev.finish'), danger: unsent,
      });
      if (ok && this.devTask?.id === id) this.devAction('finish');
    },
    async devDismiss() {
      const { id, issue_key: key, worktree_dir } = this.devTask;
      const ok = !worktree_dir || await this.ask({
        title: this.t('dev.confirmDismissTitle', { key }), text: this.t('dev.confirmDismiss'), action: this.t('dev.dismiss'), danger: true,
      });
      if (ok && this.devTask?.id === id) this.devAction('dismiss');
    },

    // ---------- derived ----------
    devStatus(t) { return { label: this.t(`dev.status.${t.status}`), dot: DEV_DOTS[t.status] || '' }; },
    /** The user has to do something: approve, answer or look at new review comments. */
    devWaits(t) { return DEV_ATTENTION.includes(t.status) || this.devHasReview(t) || (t.status === 'mr' && ['failed', 'manual'].includes(t.ci_status)); },
    devCIDot(t) { return { waiting: 'purple pulse', passed: 'green', failed: 'red', manual: 'yellow' }[t.ci_status] || ''; },
    devHasReview(t) { return t.review_open > 0 && DEV_REVIEWABLE.includes(t.status); },
    get devAttention() { return this.dev.tasks.filter(t => this.devWaits(t)).length; },
    get devWorkingCount() { return this.dev.tasks.filter(t => DEV_WORKING.includes(t.status)).length; },
    devGroup(name) {
      return this.dev.tasks.filter(t => name === 'open' ? !DEV_CLOSED.includes(t.status) && this.devMatches(t) : t.status === name);
    },
    get devStatusPick() { return this.devJiraStatus ?? this.dev.jiraStatus ?? '*'; },
    setDevJiraStatus(s) {
      this.devJiraStatus = s === this.dev.jiraStatus ? null : s;
      writeJSON('codereview_dev_status', this.devJiraStatus);
    },
    /** Tasks the agent already works on stay visible whatever their Jira status is. */
    devMatches(t) {
      if (t.status !== 'new' || t.review_open > 0) return true;
      return t.active && (this.devStatusPick === '*' || t.jira_status.toLowerCase() === this.devStatusPick.toLowerCase());
    },
    /** Jira statuses of the fetched tasks with counts; the configured one is always first. */
    get devJiraStatuses() {
      const main = this.dev.jiraStatus || '', counts = { [main]: 0 };
      for (const t of this.dev.tasks) {
        if (!t.active || DEV_CLOSED.includes(t.status)) continue;
        const name = t.jira_status.toLowerCase() === main.toLowerCase() ? main : t.jira_status;
        counts[name] = (counts[name] || 0) + 1;
      }
      return Object.entries(counts).filter(([name]) => name).map(([name, n]) => ({ name, n }))
        .sort((a, b) => (b.name === main) - (a.name === main) || b.n - a.n);
    },
    /** Tasks waiting for the user first, then working ones, then the rest; active sprint first in each group. */
    get devRows() {
      const rank = t => this.devWaits(t) ? 0 : DEV_WORKING.includes(t.status) ? 1 : 2;
      return this.devGroup(this.devFilter).sort((a, b) => rank(a) - rank(b) || (b.active && b.in_sprint) - (a.active && a.in_sprint));
    },
    /** The merge request the task works on, or the one found in GitLab. */
    get devMR() {
      const t = this.devTask, o = t.open_mr;
      if (t.mr_url && (!o || !t.review_open)) return { url: t.mr_url, iid: t.mr_iid, title: '' };
      return o ? { url: o.url, iid: o.iid, title: `${o.project_path}: ${o.source}` } : null;
    },
    /** State of the code review started by the app after the push. */
    devAI(t) {
      const v = t.ai_review === 'done' && this.verdict(t.ai_verdict);
      const dot = { pending: 'purple pulse', running: 'purple pulse', done: 'green', failed: 'red' }[t.ai_review] || '';
      // the result of the current run is already stored once it is done
      const again = (this.review(t.project_id, t.mr_iid)?.run || 0) > (t.ai_review === 'done' ? 1 : 0);
      const label = v ? `${this.t('dev.ai.done')}: ${v.label}` : t.ai_review ? this.t('dev.ai.' + t.ai_review) : '';
      return { dot: v?.dot || dot, label, chip: this.t(again ? 'dev.aiChipAgain' : 'dev.aiChip') };
    },
    get devCanCheckReview() { return DEV_REVIEWABLE.includes(this.devTask.status); },
    get devFixCount() { return Object.values(this.devForm.fixes || {}).filter(Boolean).length; },
    get devIsWorking() { return DEV_WORKING.includes(this.devTask?.status); },
    get devCanPrepare() { return ['new', 'needs_info', 'ready', 'failed'].includes(this.devTask?.status); },
    get devSteps() {
      const at = DEV_STEP_OF[this.devTask.status];
      return DEV_STEPS.map((id, i) => ({ id, label: this.t(`dev.step.${id}`), state: i < at ? 'done' : i === at ? 'now' : '' }));
    },
    /** The earlier analysis does not apply to another repository or branch. */
    get devRepoChanged() {
      const t = this.devTask, f = this.devForm;
      return !!t.plan && (f.project_id !== t.project_id || f.target_branch !== t.target_branch || f.fresh !== !!t.fresh);
    },
    get devUnread() { return (this.devComments || []).filter(c => c.unread).length; },
    get devUnanswered() { return (this.devTask.questions || []).filter(q => !(this.devForm.answers[q.id] || '').trim()).length; },
    get devStats() { return { add: this.devFiles.reduce((s, f) => s + f.add, 0), del: this.devFiles.reduce((s, f) => s + f.del, 0) }; },
  };
}
