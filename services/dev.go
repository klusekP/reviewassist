package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"codereviewAI/services/i18n"

	"github.com/sirupsen/logrus"
)

// DevService finds Jira tasks assigned to the user, checks that they can be implemented and,
// after approval, lets a Claude Code agent write the code. Commit, push and the merge request
// are made by this service, never by the agent, and only after a second approval.
type DevService struct {
	rt    *Runtime
	store *Store
	hub   *WSHub

	mu      sync.Mutex // guards task updates and running
	running map[int64]*devRun

	slotMu sync.Mutex
	slots  int // agents working now

	syncMu   sync.Mutex // one Jira sync at a time
	infoMu   sync.Mutex
	lastTry  time.Time
	lastSync string
	syncErr  string
}

type devRun struct {
	cancel  context.CancelFunc
	stopped bool // cancelled by the user
}

func NewDevService(rt *Runtime, store *Store, hub *WSHub) *DevService {
	return &DevService{rt: rt, store: store, hub: hub, running: map[int64]*devRun{}}
}

// Run recovers tasks interrupted by a restart and then keeps checking Jira.
func (d *DevService) Run() {
	d.recoverInterrupted()
	var lastCI time.Time
	for ; ; time.Sleep(10 * time.Second) {
		rs := d.rt.Review()
		d.infoMu.Lock()
		due := time.Since(d.lastTry) >= time.Duration(rs.config.DevPollMin)*time.Minute
		d.infoMu.Unlock()
		if rs.config.DevEnabled && rs.jira != nil && due {
			if err := d.Sync(); err != nil {
				logrus.Warnf("[Dev] Jira sync failed: %v", err)
			}
		}
		d.startPendingReviews()
		if time.Since(lastCI) >= ciPollEvery {
			lastCI = time.Now()
			d.watchCI()
		}
	}
}

func (d *DevService) recoverInterrupted() {
	tasks, err := d.store.DevTasks()
	if err != nil {
		logrus.Errorf("[Dev] Cannot load tasks: %v", err)
		return
	}
	for _, t := range tasks {
		if t.AIReview == aiRunning {
			d.setAIReview(t, aiPending, "", 0)
		}
		var finish func(*DevTask)
		switch t.Status {
		case DevAnalyzing:
			finish = func(t *DevTask) { t.Status = DevNew }
		case DevChecking:
			finish = func(t *DevTask) { t.Status = t.idleStatus() }
		case DevDeveloping:
			finish = d.unfinished(d.rt.Review().forProject(t.ProjectID), *t, i18n.Errorf("dev.err.interrupted"))
		case DevPublishing: // publishing is safe to repeat
			finish = func(t *DevTask) { t.Status, t.Error = DevReview, d.msg("dev.err.interrupted") }
		default:
			continue
		}
		if _, err := d.update(t.ID, func(t *DevTask) error { finish(t); return nil }); err != nil {
			logrus.Errorf("[Dev] %s: %v", t.IssueKey, err)
		}
	}
}

// ---------- state ----------

func (d *DevService) msg(key string, args ...any) string {
	return i18n.T(i18n.UILanguage(), key, args...)
}

func (d *DevService) event(id int64, kind, text string) {
	if err := d.store.AddDevEvent(id, kind, text); err != nil {
		logrus.Errorf("[Dev] Cannot save event: %v", err)
	}
	d.hub.BroadcastDevTask(id, "")
}

func (d *DevService) status(id int64, key string, args ...any) {
	d.event(id, "status", d.msg(key, args...))
}

// update changes a task atomically and notifies the panel.
func (d *DevService) update(id int64, f func(*DevTask) error) (*DevTask, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.updateLocked(id, f)
}

func (d *DevService) updateLocked(id int64, f func(*DevTask) error) (*DevTask, error) {
	t, err := d.store.DevTask(id)
	if err != nil {
		return nil, err
	}
	if err := f(t); err != nil {
		return nil, err
	}
	if err := d.store.SaveDevTask(t); err != nil {
		return nil, err
	}
	d.hub.BroadcastDevTask(id, t.Status)
	return t, nil
}

// idle changes a task on which no agent is working, if it is in one of the given statuses.
func (d *DevService) idle(id int64, from []string, f func(*DevTask) error) (*DevTask, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.idleLocked(id, from, f)
}

func (d *DevService) idleLocked(id int64, from []string, f func(*DevTask) error) (*DevTask, error) {
	if d.running[id] != nil {
		return nil, i18n.Errorf("dev.err.busy")
	}
	return d.updateLocked(id, func(t *DevTask) error {
		if !slices.Contains(from, t.Status) {
			return i18n.Errorf("dev.err.status")
		}
		return f(t)
	})
}

// start moves a task to a working status and runs work in the background. work returns the
// change that ends the run; it is applied together with releasing the task.
func (d *DevService) start(id int64, from []string, to string, prepare func(*DevTask) error, work func(context.Context, DevTask) func(*DevTask)) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, err := d.idleLocked(id, from, func(t *DevTask) error {
		if err := prepare(t); err != nil {
			return err
		}
		t.Status, t.Error, t.StartedAt = to, "", nowRFC3339()
		return nil
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.running[id] = &devRun{cancel: cancel}

	go func() {
		defer cancel()
		finish := func() (f func(*DevTask)) {
			defer func() {
				if rec := recover(); rec != nil {
					logrus.Errorf("[Dev] %s panic: %v", t.IssueKey, rec)
					f = failed(fmt.Errorf("internal error: %v", rec))
				}
			}()
			return work(ctx, *t)
		}()
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.running, id)
		if _, err := d.updateLocked(id, func(t *DevTask) error {
			finish(t)
			t.StartedAt = ""
			return nil
		}); err != nil {
			logrus.Errorf("[Dev] %s: %v", t.IssueKey, err)
		}
	}()
	return nil
}

func failed(err error) func(*DevTask) {
	return func(t *DevTask) {
		t.Status, t.Error = DevFailed, i18n.Message(i18n.UILanguage(), err)
		if t.MRIID != 0 { // the merge request is still there; only the last step failed
			t.Status = t.idleStatus()
		}
	}
}

// idleStatus is the status of a task whose code is not being changed now.
func (t *DevTask) idleStatus() string {
	switch {
	case len(t.Fixes) > 0:
		return DevFixes
	case t.MRIID != 0:
		return DevMR
	}
	return DevNew
}

// Stop cancels the agent working on a task.
func (d *DevService) Stop(id int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, err := d.store.DevTask(id)
	if err != nil {
		return err
	}
	r := d.running[id]
	if r == nil || t.Status == DevPublishing {
		return i18n.Errorf("dev.err.notRunning")
	}
	r.stopped = true
	r.cancel()
	return nil
}

// agentError explains why a run ended early.
func (d *DevService) agentError(id int64, err error, timeoutMin int) error {
	d.mu.Lock()
	r := d.running[id]
	stopped := r != nil && r.stopped
	d.mu.Unlock()
	switch {
	case stopped:
		return i18n.Errorf("dev.err.stopped")
	case errors.Is(err, context.DeadlineExceeded):
		return i18n.Errorf("dev.err.timeout", timeoutMin)
	}
	return err
}

// slot waits until fewer than DEV_CONCURRENCY agents are working.
func (d *DevService) slot(ctx context.Context, id int64) (release func(), err error) {
	for waiting := false; ; waiting = true {
		d.slotMu.Lock()
		if d.slots < d.rt.Review().config.DevConcurrency {
			d.slots++
			d.slotMu.Unlock()
			return func() { d.slotMu.Lock(); d.slots--; d.slotMu.Unlock() }, nil
		}
		d.slotMu.Unlock()
		if !waiting {
			d.status(id, "dev.ev.waiting")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// ---------- Jira ----------

// Sync adds new tasks from Jira and, when enabled, starts their (read-only) analysis.
func (d *DevService) Sync() (err error) {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	defer func() {
		d.infoMu.Lock()
		defer d.infoMu.Unlock()
		d.lastTry = time.Now()
		if err != nil {
			d.syncErr = i18n.Message(i18n.UILanguage(), err)
		} else {
			d.syncErr, d.lastSync = "", nowRFC3339()
		}
	}()
	rs := d.rt.Review()
	if rs.jira == nil {
		return i18n.Errorf("dev.err.noJira")
	}
	issues, complete, err := rs.jira.SearchIssues(rs.config.DevJQL)
	if err != nil {
		return err
	}
	sprint, err := rs.jira.InActiveSprint(issues)
	if err != nil { // e.g. Jira without boards: the label is informational only
		logrus.Warnf("[Dev] Cannot check active sprints: %v", err)
	}
	back, err := d.cameBack(rs, issues)
	if err != nil {
		return err
	}
	if err := d.merge(issues, complete, sprint); err != nil {
		return err
	}
	for _, id := range back {
		if err := d.reopen(id, []string{DevDone}, "dev.ev.cameBack"); err != nil {
			logrus.Warnf("[Dev] Cannot reopen task %d: %v", id, err)
		}
	}
	if err := d.syncReviews(rs); err != nil {
		logrus.Warnf("[Dev] Cannot check reviews: %v", err)
	}
	if !rs.config.DevAutoAnalyze {
		return nil
	}
	tasks, err := d.store.DevTasks()
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.ReviewOpen > 0 && t.Error == "" && (t.Status == DevNew || t.Status == DevMR) {
			if err := d.CheckReview(t.ID); err != nil {
				logrus.Warnf("[Dev] %s: %v", t.IssueKey, err)
			}
			continue
		}
		if t.Status == DevNew && t.OpenMR == nil && t.Active && strings.EqualFold(t.JiraStatus, rs.config.DevStatus) {
			if err := d.Analyze(t.ID, nil); err != nil {
				logrus.Warnf("[Dev] %s: %v", t.IssueKey, err)
			}
		}
	}
	return nil
}

// merge saves the tasks found in Jira. sprint is nil when active sprints are unknown.
func (d *DevService) merge(issues []JiraIssueStatus, complete bool, sprint map[string]bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	tasks, err := d.store.DevTasks()
	if err != nil {
		return err
	}
	known := map[string]*DevTask{}
	for _, t := range tasks {
		known[t.IssueKey] = t
	}
	found := map[string]bool{}
	for _, is := range issues {
		if !jiraKeyRe.MatchString(is.Key) {
			continue
		}
		found[is.Key] = true
		t := known[is.Key]
		if t == nil {
			t = &DevTask{IssueKey: is.Key, Status: DevNew}
		}
		inSprint := t.InSprint
		if sprint != nil {
			inSprint = sprint[is.Key]
		}
		if t.ID != 0 && t.Active && t.InSprint == inSprint && t.Summary == is.Summary && t.JiraStatus == is.Status {
			continue
		}
		isNew := t.ID == 0
		t.Active, t.InSprint, t.URL, t.Summary, t.Type, t.JiraStatus = true, inSprint, is.URL, is.Summary, is.Type, is.Status
		if err := d.store.SaveDevTask(t); err != nil {
			return err
		}
		if isNew {
			d.status(t.ID, "dev.ev.found")
		}
		d.hub.BroadcastDevTask(t.ID, t.Status)
	}
	for _, t := range tasks {
		if complete && t.Active && !found[t.IssueKey] {
			t.Active = false
			if err := d.store.SaveDevTask(t); err != nil {
				return err
			}
			d.hub.BroadcastDevTask(t.ID, t.Status)
		}
	}
	return nil
}

// ---------- user input ----------

// DevInput is what the user enters before the analysis or the approval.
type DevInput struct {
	ProjectID    int               `json:"project_id"`
	TargetBranch string            `json:"target_branch"`
	Prompt       string            `json:"prompt"`
	Answers      map[string]string `json:"answers"` // question ID -> answer
	Fresh        bool              `json:"fresh"`   // do not continue the earlier branch
}

func (d *DevService) project(rs *ReviewService, id int) (*Project, error) {
	projects, err := rs.gitlabService.GetProjects(false)
	if err != nil {
		return nil, err
	}
	for i := range projects {
		if projects[i].ID == id {
			return &projects[i], nil
		}
	}
	return nil, i18n.Errorf("dev.err.unknownProject", id)
}

func (t *DevTask) setProject(p *Project, target string) {
	if target == "" {
		target = LoadReviewConfig().DevBaseBranch
	}
	t.ProjectID, t.ProjectPath, t.TargetBranch = p.ID, p.PathWithNamespace, target
	t.NeedsProject, t.Candidates = false, nil
}

// apply stores the user's input in the task; changed tells that the repository or a branch
// is different, so an earlier analysis no longer applies.
func (in *DevInput) apply(t *DevTask, p *Project) (changed bool) {
	t.Prompt = strings.TrimSpace(in.Prompt)
	var open []DevQuestion
	for _, q := range t.Questions {
		if a := strings.TrimSpace(in.Answers[q.ID]); a != "" {
			t.Answers = append(t.Answers, DevAnswer{Question: q.Question, Answer: a})
		} else {
			open = append(open, q)
		}
	}
	t.Questions = open
	if in.Fresh != t.Fresh {
		t.Fresh, t.Branch, t.PushedSHA, changed = in.Fresh, "", "", true
	}
	if p != nil {
		oldID, oldTarget := t.ProjectID, t.TargetBranch
		t.setProject(p, strings.TrimSpace(in.TargetBranch))
		if t.ProjectID != oldID || t.TargetBranch != oldTarget {
			changed = true
			t.Branch, t.PushedSHA, t.MRIID, t.MRURL, t.Earlier = "", "", 0, "", nil
		}
	}
	return changed
}

func (d *DevService) inputProject(in *DevInput) (*Project, error) {
	if in == nil || in.ProjectID == 0 {
		return nil, nil
	}
	return d.project(d.rt.Review(), in.ProjectID)
}

// ---------- analysis ----------

var devWorking = []string{DevAnalyzing, DevChecking, DevDeveloping, DevPublishing}

var devWaiting = []string{DevNew, DevNeedsInfo, DevReady, DevFailed}

// Analyze checks (read only) whether the task can be implemented. in is nil for automatic runs.
func (d *DevService) Analyze(id int64, in *DevInput) error {
	p, err := d.inputProject(in)
	if err != nil {
		return err
	}
	return d.start(id, devWaiting, DevAnalyzing, func(t *DevTask) error {
		if in == nil {
			return nil
		}
		oldProject, oldDir := t.ProjectID, t.WorktreeDir
		if in.apply(t, p) && oldDir != "" { // changes made for another repository or branch are useless
			d.rt.Review().forProject(oldProject).repo.RemoveDevWorktree(t.IssueKey)
			t.WorktreeDir, t.BaseSHA, t.Feedback = "", "", nil
		}
		return nil
	}, d.analyze)
}

func (d *DevService) analyze(ctx context.Context, t DevTask) func(*DevTask) {
	rs := d.rt.Review()
	cfg := rs.config
	fail := func(err error) func(*DevTask) {
		err = d.agentError(t.ID, err, cfg.AgentTimeoutMin)
		d.event(t.ID, "error", i18n.Message(i18n.UILanguage(), err))
		return failed(err)
	}
	release, err := d.slot(ctx, t.ID)
	if err != nil {
		return fail(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.AgentTimeoutMin)*time.Minute)
	defer cancel()

	issue, err := d.readIssue(rs, &t)
	if err != nil {
		return fail(err)
	}
	var cost float64
	if t.ProjectID == 0 {
		pick, project, c, err := d.pickProject(ctx, rs, &t, rs.jira.Context(issue))
		cost = c
		if err != nil {
			return fail(err)
		}
		if project == nil {
			d.status(t.ID, "dev.ev.repoUnknown", pick.Reason)
			return func(t *DevTask) {
				t.Status, t.NeedsProject, t.Candidates = DevNeedsInfo, true, pick.Candidates
				t.Understanding = pick.Reason
				t.CostUSD += cost
			}
		}
		t.setProject(project, "")
		d.status(t.ID, "dev.ev.repo", project.PathWithNamespace, pick.Reason)
	}

	var res devAnalysis
	c, err := d.withWorktree(ctx, rs, &t, func(repo *RepoManager) (float64, error) {
		d.status(t.ID, "dev.ev.analyze")
		return runDevAgent(ctx, cfg, devAgentRun{
			dir: t.WorktreeDir, prompt: buildAnalysisPrompt(cfg.LanguageName(), t.taskContext(rs.jira, issue), &t), schema: devAnalysisSchema,
			tools: []string{"Read", "Grep", "Glob", "Bash"}, commands: devGitReadCommands, maxTurns: cfg.AgentMaxTurns,
		}, d.agentEvent(t.ID), &res)
	})
	cost += c
	if err != nil {
		fin := fail(err)
		return func(cur *DevTask) { t.copyWorkspace(cur); cur.CostUSD += cost; fin(cur) }
	}

	needsInfo := len(res.Questions) > 0 || !res.RepositoryOK
	if needsInfo {
		d.status(t.ID, "dev.ev.needsInfo")
	} else {
		d.status(t.ID, "dev.ev.ready")
	}
	return func(cur *DevTask) {
		t.copyWorkspace(cur)
		cur.markCommentsRead(issue)
		cur.Status = DevReady
		if needsInfo {
			cur.Status = DevNeedsInfo
		}
		cur.NeedsProject = !res.RepositoryOK
		cur.Understanding, cur.Plan, cur.Questions = res.Understanding, res.Plan, numberQuestions(res.Questions)
		cur.CostUSD += cost
	}
}

func numberQuestions(qs []DevQuestion) []DevQuestion {
	for i := range qs {
		qs[i].ID = fmt.Sprintf("q%d", i+1)
	}
	return qs
}

func (t *DevTask) copyWorkspace(to *DevTask) {
	to.ProjectID, to.ProjectPath, to.TargetBranch = t.ProjectID, t.ProjectPath, t.TargetBranch
	to.WorktreeDir, to.BaseSHA, to.PushedSHA, to.Branch = t.WorktreeDir, t.BaseSHA, t.PushedSHA, t.Branch
	to.Earlier = t.Earlier
}

func (d *DevService) agentEvent(id int64) func(kind, text string) {
	return func(kind, text string) {
		if kind == "denied" {
			kind, text = "error", d.msg("dev.ev.denied", text)
		}
		d.event(id, kind, text)
	}
}

func (d *DevService) readIssue(rs *ReviewService, t *DevTask) (*JiraIssue, error) {
	if rs.jira == nil {
		return nil, i18n.Errorf("dev.err.noJira")
	}
	d.status(t.ID, "dev.ev.readJira", t.IssueKey)
	return rs.jira.GetIssue(t.IssueKey)
}

// withWorktree prepares the local copy of the repository (stored in t) and runs f.
func (d *DevService) withWorktree(ctx context.Context, rs *ReviewService, t *DevTask, f func(*RepoManager) (float64, error)) (float64, error) {
	rs = rs.forProject(t.ProjectID)
	repo := rs.repo
	if err := d.resolveEarlier(ctx, rs, t); err != nil {
		return 0, err
	}
	if t.Branch == "" {
		t.Branch = rs.config.DevBranchPrefix + t.IssueKey
	}
	d.status(t.ID, "dev.ev.checkout", t.ProjectPath, t.Branch, t.TargetBranch)
	dir, base, err := repo.PrepareDevWorktree(ctx, t)
	if err != nil {
		return 0, err
	}
	t.WorktreeDir, t.BaseSHA = dir, base
	return f(repo)
}

// pickProject asks the model for the repository of a task; project is nil when it is not certain.
func (d *DevService) pickProject(ctx context.Context, rs *ReviewService, t *DevTask, issue string) (*devPick, *Project, float64, error) {
	projects, err := rs.gitlabService.GetProjects(false)
	if err != nil {
		return nil, nil, 0, err
	}
	d.status(t.ID, "dev.ev.pickRepo", len(projects))
	tasks, err := d.store.DevTasks()
	if err != nil {
		return nil, nil, 0, err
	}
	var history []*DevTask
	for _, h := range tasks { // only choices confirmed by the user's approval
		if h.ID != t.ID && h.ProjectID != 0 && slices.Contains([]string{DevDone, DevMR, DevFixes, DevReview, DevDeveloping}, h.Status) && len(history) < 30 {
			history = append(history, h)
		}
	}
	dir, err := os.MkdirTemp("", "codereviewAI-pick-")
	if err != nil {
		return nil, nil, 0, err
	}
	defer os.RemoveAll(dir)
	pick := &devPick{}
	cost, err := runDevAgent(ctx, rs.config, devAgentRun{
		dir: dir, prompt: buildPickPrompt(rs.config.LanguageName(), issue, projects, history, t.Prompt),
		schema: devPickSchema, maxTurns: 5,
	}, d.agentEvent(t.ID), pick)
	if err != nil {
		return nil, nil, cost, err
	}
	pick.Candidates = slices.DeleteFunc(pick.Candidates, func(id int) bool {
		return !slices.ContainsFunc(projects, func(p Project) bool { return p.ID == id })
	})
	if pick.Certain {
		for i := range projects {
			if projects[i].ID == pick.ProjectID {
				return pick, &projects[i], cost, nil
			}
		}
	}
	return pick, nil, cost, nil
}

// ---------- development ----------

// Approve starts writing code. It is only called from the user's click.
func (d *DevService) Approve(id int64, in *DevInput) error {
	p, err := d.inputProject(in)
	if err != nil {
		return err
	}
	return d.start(id, []string{DevReady, DevNeedsInfo, DevFailed}, DevDeveloping, func(t *DevTask) error {
		if in.apply(t, p) && t.Plan != "" {
			return i18n.Errorf("dev.err.reanalyze")
		}
		if t.ProjectID == 0 {
			return i18n.Errorf("dev.err.noProject")
		}
		d.status(id, "dev.ev.approved")
		return nil
	}, d.develop)
}

// Revise sends the user's corrections to the agent after the code was shown or the MR was opened.
func (d *DevService) Revise(id int64, feedback string) error {
	feedback = strings.TrimSpace(feedback)
	if feedback == "" {
		return i18n.Errorf("dev.err.noFeedback")
	}
	return d.start(id, []string{DevReview, DevMR}, DevDeveloping, func(t *DevTask) error {
		t.Feedback = append(t.Feedback, feedback)
		d.event(id, "user", d.msg("dev.ev.user", feedback))
		return nil
	}, d.develop)
}

func (d *DevService) develop(ctx context.Context, t DevTask) func(*DevTask) {
	rs := d.rt.Review()
	cfg := rs.config
	var cost float64
	fail := func(err error) func(*DevTask) {
		err = d.agentError(t.ID, err, cfg.DevTimeoutMin)
		d.event(t.ID, "error", i18n.Message(i18n.UILanguage(), err))
		fin := d.unfinished(rs.forProject(t.ProjectID), t, err)
		return func(cur *DevTask) { t.copyWorkspace(cur); cur.CostUSD += cost; fin(cur) }
	}
	release, err := d.slot(ctx, t.ID)
	if err != nil {
		return fail(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.DevTimeoutMin)*time.Minute)
	defer cancel()

	issue, err := d.readIssue(rs, &t)
	if err != nil {
		return fail(err)
	}
	var res devResult
	changed := false
	cost, err = d.withWorktree(ctx, rs, &t, func(repo *RepoManager) (float64, error) {
		d.status(t.ID, "dev.ev.develop")
		c, err := runDevAgent(ctx, cfg, devAgentRun{
			dir: t.WorktreeDir, prompt: buildDevPrompt(cfg.LanguageName(), t.taskContext(rs.jira, issue), &t, cfg.DevCommands), schema: devResultSchema,
			tools:    []string{"Read", "Grep", "Glob", "Bash", "Edit", "Write"},
			commands: append(slices.Clone(devGitReadCommands), cfg.DevCommands...), edit: true, maxTurns: cfg.DevMaxTurns,
		}, d.agentEvent(t.ID), &res)
		changed = err == nil && repo.hasDevChanges(ctx, t.WorktreeDir, t.BaseSHA)
		return c, err
	})
	if err != nil {
		return fail(err)
	}
	if !res.Completed && len(res.Questions) > 0 {
		d.status(t.ID, "dev.ev.needsInfo")
		return func(cur *DevTask) {
			t.copyWorkspace(cur)
			cur.markCommentsRead(issue)
			cur.Status, cur.Questions, cur.Result = DevNeedsInfo, numberQuestions(res.Questions), res.Summary
			cur.CostUSD += cost
		}
	}
	if !changed {
		fin := fail(i18n.Errorf("dev.err.noChanges"))
		return func(cur *DevTask) { cur.Result = res.Summary; fin(cur) }
	}
	t.adoptEarlierMR()
	template := d.mrTemplate(rs.forProject(t.ProjectID), &t)
	d.status(t.ID, "dev.ev.review")
	return func(cur *DevTask) {
		t.copyWorkspace(cur)
		cur.markCommentsRead(issue)
		cur.adoptEarlierMR()
		cur.HowToTest = strings.TrimSpace(res.HowToTest)
		cur.Status, cur.Questions = DevReview, nil
		cur.Result, cur.Tests = res.Summary, res.Tests
		cur.CommitMessage = res.CommitMessage
		if cur.MRIID == 0 {
			cur.MRTitle, cur.MRDescription = res.MRTitle, escapeQuickActions(res.MRDescription)
		}
		cur.fillPublishDefaults(cfg, template)
		cur.CostUSD += cost
	}
}

// unfinished keeps partial changes of an interrupted run available for review.
func (d *DevService) unfinished(rs *ReviewService, t DevTask, cause error) func(*DevTask) {
	if t.WorktreeDir == "" || t.BaseSHA == "" || !rs.repo.hasDevChanges(context.Background(), t.WorktreeDir, t.BaseSHA) {
		return failed(cause)
	}
	t.adoptEarlierMR()
	template := d.mrTemplate(rs, &t)
	return func(cur *DevTask) {
		cur.adoptEarlierMR()
		cur.Status, cur.Error = DevReview, d.msg("dev.err.partial", cause)
		cur.fillPublishDefaults(rs.config, template)
	}
}

func (t *DevTask) fillPublishDefaults(cfg *ReviewConfig, template string) {
	title := t.IssueKey + ": " + t.Summary
	if t.Branch == "" {
		t.Branch = cfg.DevBranchPrefix + t.IssueKey
	}
	if strings.TrimSpace(t.CommitMessage) == "" {
		t.CommitMessage = title
	}
	if strings.TrimSpace(t.MRTitle) == "" {
		t.MRTitle = title
	}
	if t.URL != "" && !strings.Contains(t.MRDescription, t.URL) {
		t.MRDescription = strings.TrimSpace(t.MRDescription + "\n\nJira: " + t.URL)
	}
	if !strings.Contains(t.MRDescription, template) {
		t.MRDescription = strings.TrimSpace(t.MRDescription + "\n\n" + template)
	}
}

// ---------- publishing ----------

type DevPublish struct {
	Branch        string `json:"branch"`
	CommitMessage string `json:"commit_message"`
	MRTitle       string `json:"mr_title"`
	MRDescription string `json:"mr_description"`
	Draft         bool   `json:"draft"`
	HowToTest     string `json:"how_to_test"` // Jira comment; empty: none
}

// Publish commits and pushes the changes and opens a merge request. It is only called from the
// user's click and can be repeated after a failure.
func (d *DevService) Publish(id int64, in DevPublish) error {
	return d.start(id, []string{DevReview}, DevPublishing, func(t *DevTask) error {
		t.CommitMessage = strings.TrimSpace(in.CommitMessage)
		t.HowToTest = strings.TrimSpace(in.HowToTest)
		if t.MRIID == 0 { // corrections go to the branch of the existing merge request
			t.Branch = strings.TrimSpace(in.Branch)
			t.MRTitle, t.MRDescription = strings.TrimSpace(in.MRTitle), strings.TrimSpace(in.MRDescription)
		}
		if t.CommitMessage == "" || t.MRTitle == "" {
			return i18n.Errorf("dev.err.required")
		}
		return nil
	}, func(ctx context.Context, t DevTask) func(*DevTask) {
		mr, err := d.publish(ctx, &t, in.Draft)
		if err != nil {
			text := i18n.Message(i18n.UILanguage(), err)
			d.event(t.ID, "error", text)
			return func(cur *DevTask) { cur.Status, cur.Error = DevReview, text }
		}
		d.status(t.ID, "dev.ev.done", mr.WebURL)
		d.postHowToTest(t.ID)
		return func(cur *DevTask) {
			cur.Status, cur.MRIID, cur.MRURL = DevMR, mr.IID, mr.WebURL
			cur.CIStatus, cur.CIURL, cur.CISince = ciWaiting, "", nowRFC3339()
			cfg := d.rt.Review().config
			cur.CIWatch = cfg.DevMoveJira
			cur.AIReview, cur.AIVerdict, cur.AIScore = "", "", 0
			if cfg.DevAutoReview {
				cur.AIReview = aiPending
			}
			cur.closeReview()
		}
	})
}

func (d *DevService) publish(ctx context.Context, t *DevTask, draft bool) (*MergeRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	rs := d.rt.Review().forProject(t.ProjectID)
	d.status(t.ID, "dev.ev.publish", t.Branch)
	me, err := rs.gitlabService.Me()
	if err != nil {
		return nil, err
	}
	lastPipeline := 0
	if t.MRIID != 0 {
		if lastPipeline, err = rs.gitlabService.lastPipeline(t.MRIID); err != nil {
			return nil, err
		}
	}
	sha, err := rs.repo.CommitAndPush(ctx, t, me)
	if err != nil {
		return nil, err
	}
	if _, err := d.update(t.ID, func(cur *DevTask) error {
		if cur.PushedSHA != sha { // a repeated attempt pushes nothing and starts no new pipeline
			cur.PushedSHA, cur.CIAfter = sha, lastPipeline
		}
		return nil
	}); err != nil {
		return nil, err
	}
	d.status(t.ID, "dev.ev.pushed", shortSha(sha))
	title := t.MRTitle
	if draft && !strings.HasPrefix(strings.ToLower(title), "draft:") {
		title = "Draft: " + title
	}
	description := strings.ReplaceAll(t.MRDescription, "\r\n", "\n")
	if draft {
		description = readyAction.ReplaceAllString(description, "") // the choice in the form wins
	}
	assignee := me.ID
	if assignAction.MatchString(description) {
		assignee = 0
	}
	removeMe := removeMeFromReviewer.MatchString(description)
	description = expandMRVariables(description, t, rs.repo.commitMessages(ctx, t))
	mr, err := rs.gitlabService.EnsureMergeRequest(NewMergeRequest{
		Title: title, Description: description, SourceBranch: t.Branch, TargetBranch: t.TargetBranch, AssigneeID: assignee,
	})
	if err != nil {
		return nil, err
	}
	if removeMe && t.MRIID == 0 {
		if err := rs.gitlabService.removeReviewer(mr, me.ID); err != nil {
			logrus.Warnf("[Dev] %s: cannot update the reviewers of !%d: %v", t.IssueKey, mr.IID, err)
		}
	}
	rs.gitlabService.expireProjects() // the number of open MRs has changed
	d.hub.BroadcastMRChanged(t.ProjectID, mr.IID)
	return mr, nil
}

// ---------- finishing ----------

// Finish marks a task with a merge request as done and deletes its working directory.
func (d *DevService) Finish(id int64) error {
	_, err := d.idle(id, []string{DevMR, DevFixes, DevReview}, func(t *DevTask) error {
		if t.MRURL == "" {
			return i18n.Errorf("dev.err.status")
		}
		d.rt.Review().forProject(t.ProjectID).repo.RemoveDevWorktree(t.IssueKey)
		t.Status, t.Error, t.WorktreeDir, t.BaseSHA = DevDone, "", "", ""
		t.Fixes, t.FixSummary, t.ReviewOpen = nil, "", 0
		return nil
	})
	if err == nil {
		d.status(id, "dev.ev.finished")
	}
	return err
}

// Dismiss hides a task and deletes its local changes.
func (d *DevService) Dismiss(id int64) error {
	_, err := d.idle(id, append([]string{DevReview}, devWaiting...), func(t *DevTask) error {
		if t.WorktreeDir != "" {
			d.rt.Review().forProject(t.ProjectID).repo.RemoveDevWorktree(t.IssueKey)
		}
		t.Status, t.Error, t.WorktreeDir, t.BaseSHA = DevDismissed, "", "", ""
		return nil
	})
	if err == nil {
		d.status(id, "dev.ev.dismissed")
	}
	return err
}

// Reopen starts a finished, skipped or returned task from the beginning, keeping the answers.
// The next analysis finds its branch and the comments added since.
func (d *DevService) Reopen(id int64) error {
	return d.reopen(id, []string{DevDone, DevDismissed, DevMR}, "dev.ev.reopened")
}

func (d *DevService) reopen(id int64, from []string, event string) error {
	_, err := d.idle(id, from, func(t *DevTask) error {
		if t.WorktreeDir != "" {
			repo := d.rt.Review().forProject(t.ProjectID).repo
			if repo.devChangesKept(context.Background(), t) {
				return i18n.Errorf("dev.err.unsent", t.WorktreeDir)
			}
			repo.RemoveDevWorktree(t.IssueKey)
		}
		*t = t.restart()
		return nil
	})
	if err == nil {
		d.status(id, event)
	}
	return err
}
