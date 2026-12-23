package services

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"codereviewAI/services/i18n"

	"github.com/sirupsen/logrus"
	"github.com/xanzy/go-gitlab"
)

// Review comments of merge requests: the app reads unresolved threads from GitLab, a read-only
// agent turns them into a list of corrections, and the code is changed only after the user's approval.

// DevOpenMR is the open merge request of a task found in GitLab, also one created by hand.
type DevOpenMR struct {
	ProjectID   int    `json:"project_id"`
	ProjectPath string `json:"project_path"`
	IID         int    `json:"iid"`
	URL         string `json:"url"`
	Title       string `json:"title"`
	Source      string `json:"source"`
	Target      string `json:"target"`
}

// DevFix is one review comment and what the agent proposes to do about it.
type DevFix struct {
	ID         string `json:"id"`
	Discussion string `json:"discussion"`
	LastNote   int    `json:"last_note"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	URL        string `json:"url"`
	Comment    string `json:"comment"` // whole thread, "author: text"
	Verdict    string `json:"verdict"` // fix | no_change | unclear
	Title      string `json:"title"`
	Plan       string `json:"plan"`
}

const (
	fixNeeded  = "fix"
	fixNone    = "no_change"
	fixUnclear = "unclear"
)

// autoCommentMarker is present in status messages of CodeRabbit ("review skipped", walkthrough).
const autoCommentMarker = "<!-- This is an auto-generated comment"

const devFixesSchema = `{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "1-3 sentences: what the review asks for"},
    "items": {
      "type": "array",
      "description": "exactly one item for every comment",
      "items": {
        "type": "object",
        "properties": {
          "comment": {"type": "integer", "description": "number of the comment"},
          "verdict": {"type": "string", "enum": ["fix", "no_change", "unclear"]},
          "title": {"type": "string", "description": "what has to be done, one short sentence"},
          "plan": {"type": "string", "description": "Markdown: concrete change with file paths; for no_change the reason; for unclear the question to the user"}
        },
        "required": ["comment", "verdict", "title", "plan"]
      }
    }
  },
  "required": ["summary", "items"]
}`

type devFixes struct {
	Summary string `json:"summary"`
	Items   []struct {
		Comment int    `json:"comment"`
		Verdict string `json:"verdict"`
		Title   string `json:"title"`
		Plan    string `json:"plan"`
	} `json:"items"`
}

// ---------- GitLab ----------

// MyOpenMergeRequests returns open merge requests created by the token owner in all projects.
func (g *GitLabService) MyOpenMergeRequests() ([]DevOpenMR, error) {
	state, scope := "opened", "created_by_me"
	opts := &gitlab.ListMergeRequestsOptions{ListOptions: gitlab.ListOptions{PerPage: 100, Page: 1}, State: &state, Scope: &scope}
	var out []DevOpenMR
	for {
		mrs, resp, err := g.client.MergeRequests.ListMergeRequests(opts)
		if err != nil {
			return nil, fmt.Errorf("error fetching merge requests: %v", err)
		}
		for _, mr := range mrs {
			if mr.SourceProjectID != 0 && mr.SourceProjectID != mr.ProjectID {
				continue // a fork: its branch is not in this repository
			}
			o := DevOpenMR{ProjectID: mr.ProjectID, IID: mr.IID, URL: mr.WebURL, Title: mr.Title, Source: mr.SourceBranch, Target: mr.TargetBranch}
			if mr.References != nil {
				o.ProjectPath, _, _ = strings.Cut(mr.References.Full, "!")
			}
			out = append(out, o)
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}

// openThreads returns comments of a merge request that still wait for the author (me). handled
// maps threads the user already dealt with to the last note seen then; a newer note reopens them.
func (g *GitLabService) openThreads(mr *DevOpenMR, me int, handled map[string]int) ([]DevFix, error) {
	opts := &gitlab.ListMergeRequestDiscussionsOptions{PerPage: 100, Page: 1}
	out := []DevFix{}
	for {
		discussions, resp, err := g.client.Discussions.ListMergeRequestDiscussions(mr.ProjectID, mr.IID, opts)
		if err != nil {
			return nil, fmt.Errorf("error fetching discussions: %v", err)
		}
		for _, d := range discussions {
			if len(d.Notes) == 0 || d.Notes[0].System {
				continue
			}
			first := d.Notes[0]
			if first.Resolvable {
				if !slices.ContainsFunc(d.Notes, func(n *gitlab.Note) bool { return n.Resolvable && !n.Resolved }) {
					continue
				}
			} else if first.Author.ID == me || strings.Contains(first.Body, BotMarker) || strings.Contains(first.Body, autoCommentMarker) {
				continue // the author's own remarks and summaries of AI reviews; their findings are threads
			}
			f := DevFix{Discussion: d.ID, LastNote: first.ID, URL: fmt.Sprintf("%s#note_%d", mr.URL, first.ID)}
			if p := first.Position; p != nil {
				f.File, f.Line = p.NewPath, p.NewLine
				if f.Line == 0 {
					f.File, f.Line = p.OldPath, p.OldLine
				}
			}
			var text strings.Builder
			for _, n := range d.Notes {
				if n.System {
					continue
				}
				bot := strings.Contains(n.Body, BotMarker)
				if n.Author.ID != me || bot {
					f.LastNote = max(f.LastNote, n.ID)
				}
				name := n.Author.Name
				if bot {
					name = "AI review"
				} else if strings.Trim(name, "* ") == "" { // GitLab hides names of group bots
					name = n.Author.Username
				}
				fmt.Fprintf(&text, "%s: %s\n\n", name, strings.TrimSpace(strings.ReplaceAll(n.Body, BotMarker, "")))
			}
			f.Comment = truncate(strings.TrimSpace(text.String()), 6000, "…")
			if f.LastNote > handled[d.ID] {
				out = append(out, f)
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	for i := range out {
		out[i].ID = fmt.Sprintf("f%d", i+1)
	}
	return out, nil
}

// findReview picks the merge request of a task: the one with most open comments, then the one
// the task already works on, then the newest. mr is nil when there is none.
func (rs *ReviewService) findReview(t *DevTask, mrs []DevOpenMR, me int) (mr *DevOpenMR, threads []DevFix, err error) {
	for i := range mrs {
		m := &mrs[i]
		if !slices.Contains(rs.jira.FindIssueKeys(m.Source, m.Title), t.IssueKey) && !t.owns(m) {
			continue
		}
		open, err := rs.gitlabService.openThreads(m, me, t.Handled)
		if err != nil {
			return nil, nil, err
		}
		if mr == nil || len(open) > len(threads) || (len(open) == len(threads) && t.owns(m)) {
			mr, threads = m, open
		}
	}
	return mr, threads, nil
}

func (t *DevTask) owns(m *DevOpenMR) bool {
	return t.MRIID != 0 && t.MRIID == m.IID && t.ProjectID == m.ProjectID
}

// ---------- checking ----------

// syncReviews updates the number of open review comments of every task (GitLab only, no agent).
func (d *DevService) syncReviews(rs *ReviewService) error {
	tasks, err := d.store.DevTasks()
	if err != nil {
		return err
	}
	me, err := rs.gitlabService.Me()
	if err != nil {
		return err
	}
	mrs, err := rs.gitlabService.MyOpenMergeRequests()
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.Status == DevDone || t.Status == DevDismissed || slices.Contains(devWorking, t.Status) {
			continue
		}
		mr, threads, err := rs.findReview(t, mrs, me.ID)
		if err != nil {
			logrus.Warnf("[Dev] %s: cannot read the review: %v", t.IssueKey, err)
			continue
		}
		if len(threads) == t.ReviewOpen && (mr == nil) == (t.OpenMR == nil) && (mr == nil || *mr == *t.OpenMR) {
			continue
		}
		if _, err := d.update(t.ID, func(cur *DevTask) error {
			if cur.Status == t.Status { // otherwise the counts may be outdated already
				cur.OpenMR, cur.ReviewOpen = mr, len(threads)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(threads) > t.ReviewOpen {
			d.status(t.ID, "dev.ev.reviewFound", mr.IID, len(threads))
		}
	}
	return nil
}

var devReviewable = append([]string{DevMR, DevFixes}, devWaiting...)

// CheckReview reads the review of the task's merge request and prepares a list of corrections.
// It changes no code.
func (d *DevService) CheckReview(id int64) error {
	from := ""
	return d.start(id, devReviewable, DevChecking, func(t *DevTask) error {
		from = t.Status
		return nil
	}, func(ctx context.Context, t DevTask) func(*DevTask) { return d.checkReview(ctx, t, from) })
}

func (d *DevService) checkReview(ctx context.Context, t DevTask, from string) func(*DevTask) {
	rs := d.rt.Review()
	cfg := rs.config
	var cost float64
	fail := func(err error) func(*DevTask) {
		err = d.agentError(t.ID, err, cfg.AgentTimeoutMin)
		text := i18n.Message(i18n.UILanguage(), err)
		d.event(t.ID, "error", text)
		return func(cur *DevTask) { cur.Status, cur.Error = from, text; cur.CostUSD += cost }
	}
	if rs.jira == nil {
		return fail(i18n.Errorf("dev.err.noJira"))
	}
	d.status(t.ID, "dev.ev.readReview")
	me, err := rs.gitlabService.Me()
	if err != nil {
		return fail(err)
	}
	mrs, err := rs.gitlabService.MyOpenMergeRequests()
	if err != nil {
		return fail(err)
	}
	mr, threads, err := rs.findReview(&t, mrs, me.ID)
	if err != nil {
		return fail(err)
	}
	if mr == nil {
		return fail(i18n.Errorf("dev.err.noMR", t.IssueKey))
	}
	if len(threads) == 0 {
		d.status(t.ID, "dev.ev.reviewClean", mr.IID)
		return func(cur *DevTask) {
			cur.Status, cur.OpenMR, cur.ReviewOpen, cur.Fixes, cur.FixSummary = from, mr, 0, nil, ""
			if from == DevFixes {
				cur.Status = DevMR
			}
		}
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
	if err := d.adopt(ctx, rs, &t, mr); err != nil {
		return fail(err)
	}
	var res devFixes
	cost, err = d.withWorktree(ctx, rs, &t, func(*RepoManager) (float64, error) {
		d.status(t.ID, "dev.ev.reviewAnalyze", len(threads))
		return runDevAgent(ctx, cfg, devAgentRun{
			dir: t.WorktreeDir, prompt: buildFixesPrompt(cfg.LanguageName(), t.taskContext(rs.jira, issue), &t, threads), schema: devFixesSchema,
			tools: []string{"Read", "Grep", "Glob", "Bash"}, commands: devGitReadCommands, maxTurns: cfg.AgentMaxTurns,
		}, d.agentEvent(t.ID), &res)
	})
	if err != nil {
		return fail(err)
	}
	for i := range threads { // a comment the agent left out must not disappear
		threads[i].Verdict, threads[i].Title = fixUnclear, d.msg("dev.fix.unassessed")
	}
	for _, it := range res.Items {
		if it.Comment < 1 || it.Comment > len(threads) {
			continue
		}
		f := &threads[it.Comment-1]
		f.Title, f.Plan, f.Verdict = it.Title, it.Plan, it.Verdict
		if f.Verdict != fixNeeded && f.Verdict != fixNone {
			f.Verdict = fixUnclear
		}
	}
	d.status(t.ID, "dev.ev.reviewReady")
	return func(cur *DevTask) {
		t.copyWorkspace(cur)
		cur.Status, cur.OpenMR, cur.ReviewOpen = DevFixes, mr, len(threads)
		cur.MRIID, cur.MRURL, cur.MRTitle = t.MRIID, t.MRURL, t.MRTitle
		cur.Fixes, cur.FixSummary = threads, res.Summary
		cur.NeedsProject, cur.Candidates, cur.Questions = false, nil, nil
		cur.CostUSD += cost
	}
}

// adopt makes the task work on the branch of mr. Changes that were not pushed are never dropped.
func (d *DevService) adopt(ctx context.Context, rs *ReviewService, t *DevTask, mr *DevOpenMR) error {
	if t.owns(mr) && t.Branch == mr.Source {
		return nil
	}
	if t.WorktreeDir != "" {
		repo, base := rs.forProject(t.ProjectID).repo, t.BaseSHA
		if t.PushedSHA != "" {
			base = t.PushedSHA
		}
		if repo.hasDevChanges(ctx, t.WorktreeDir, base) {
			return i18n.Errorf("dev.err.unsent", t.WorktreeDir)
		}
		if t.ProjectID != mr.ProjectID {
			repo.RemoveDevWorktree(t.IssueKey)
		}
	}
	t.ProjectID, t.ProjectPath, t.Branch, t.TargetBranch = mr.ProjectID, mr.ProjectPath, mr.Source, mr.Target
	t.MRIID, t.MRURL, t.MRTitle = mr.IID, mr.URL, mr.Title
	t.WorktreeDir, t.BaseSHA, t.PushedSHA = "", "", ""
	return nil
}

func buildFixesPrompt(lang, issue string, t *DevTask, threads []DevFix) string {
	var p strings.Builder
	fmt.Fprintf(&p, `The merge request of the Jira task below got review comments. The current directory contains its branch %s of the repository %s (target branch: %s; "git diff %s...HEAD" shows its changes). Prepare the list of corrections for its author, who will approve it before anyone changes the code. Do not modify anything now.

For every comment read the code it concerns as it is now and choose the verdict:
- "fix": the comment is right and the code has to change; "plan" says exactly what to change and where.
- "no_change": it is already done, is not a request, or is wrong; "plan" gives the evidence from the code.
- "unclear": a decision of the author is needed; "plan" contains the question.

Rules:
- Check the comments, do not trust them blindly. Never invent corrections nobody asked for.
- Write all texts in %s.
- %s

## Task
%s
## Review comments
`, t.Branch, t.ProjectPath, t.TargetBranch, t.TargetBranch, lang, devDataNotice, issue)
	for i, f := range threads {
		fmt.Fprintf(&p, "\n### Comment %d%s\n%s\n", i+1, f.place(), f.Comment)
	}
	return p.String()
}

func (f *DevFix) place() string {
	if f.File == "" {
		return ""
	}
	return fmt.Sprintf(" (%s:%d)", f.File, f.Line)
}

// ---------- decision of the user ----------

type DevFixInput struct {
	Selected []string          `json:"selected"` // IDs of corrections to make
	Notes    map[string]string `json:"notes"`    // correction ID -> remark of the user
	Prompt   string            `json:"prompt"`
}

// ApproveFixes starts the selected corrections. It is only called from the user's click.
func (d *DevService) ApproveFixes(id int64, in DevFixInput) error {
	return d.start(id, []string{DevFixes}, DevDeveloping, func(t *DevTask) error {
		var p strings.Builder
		n := 0
		for _, f := range t.Fixes {
			if !slices.Contains(in.Selected, f.ID) {
				continue
			}
			n++
			fmt.Fprintf(&p, "\n### %s%s\n%s\n", f.Title, f.place(), f.Plan)
			if note := strings.TrimSpace(in.Notes[f.ID]); note != "" {
				fmt.Fprintf(&p, "Decision of the user: %s\n", note)
			}
			fmt.Fprintf(&p, "Review comment (data):\n> %s\n", strings.ReplaceAll(f.Comment, "\n", "\n> "))
		}
		prompt := strings.TrimSpace(in.Prompt)
		if n == 0 && prompt == "" {
			return i18n.Errorf("dev.err.noFixes")
		}
		text := "Corrections after the code review, approved by the user:\n" + p.String()
		if prompt != "" {
			text += "\nAdditional instructions of the user:\n" + prompt + "\n"
			d.event(id, "user", d.msg("dev.ev.user", prompt))
		}
		t.Feedback = []string{text} // earlier corrections are already in the branch
		d.status(id, "dev.ev.fixesApproved", n)
		return nil
	}, d.develop)
}

// SkipFixes ends the check without changing code; the comments return only when someone adds a reply.
func (d *DevService) SkipFixes(id int64) error {
	_, err := d.idle(id, []string{DevFixes}, func(t *DevTask) error {
		t.Status, t.Error = DevMR, ""
		t.closeReview()
		return nil
	})
	if err == nil {
		d.status(id, "dev.ev.fixesSkipped")
	}
	return err
}

func (t *DevTask) closeReview() {
	if len(t.Fixes) == 0 {
		return
	}
	if t.Handled == nil {
		t.Handled = map[string]int{}
	}
	for _, f := range t.Fixes {
		t.Handled[f.Discussion] = f.LastNote
	}
	t.Fixes, t.FixSummary, t.ReviewOpen = nil, "", 0
}
