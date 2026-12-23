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

// A task may have been worked on before: finished here and reopened after tests, or started by
// hand. The app looks for its branch and merge request before the analysis, so that the agent
// continues that work instead of repeating it.

// DevEarlier is the earlier work on a task found in GitLab. The zero value means there is none.
type DevEarlier struct {
	Branch   string    `json:"branch"`
	SHA      string    `json:"sha"`
	MRIID    int       `json:"mr_iid"`
	MRURL    string    `json:"mr_url"`
	MRState  string    `json:"mr_state"` // opened | merged | closed | "" (no merge request)
	Continue bool      `json:"continue"` // new commits go to Branch; otherwise to a new branch
	Since    time.Time `json:"since"`    // last commit; later Jira comments are about the result
}

func (e *DevEarlier) found() bool { return e != nil && e.Branch != "" }

func (e *DevEarlier) sameAs(o *DevEarlier) bool {
	if !e.found() || !o.found() {
		return e.found() == o.found()
	}
	return e.Branch == o.Branch && e.MRIID == o.MRIID && e.MRState == o.MRState && e.Continue == o.Continue
}

// continues tells that the task adds commits to a branch that existed before.
func (t *DevTask) continues() bool {
	return t.Earlier.found() && t.Earlier.Continue && t.Branch == t.Earlier.Branch
}

// adoptEarlierMR makes corrections go to the merge request that is still open for the branch.
func (t *DevTask) adoptEarlierMR() {
	if t.MRIID == 0 && t.continues() && t.Earlier.MRState == "opened" {
		t.MRIID, t.MRURL = t.Earlier.MRIID, t.Earlier.MRURL
	}
}

// remoteBranches returns the branches of the repository in GitLab with their commits.
func (m *RepoManager) remoteBranches(ctx context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ensureClone(ctx); err != nil {
		return nil, err
	}
	out, err := m.git(ctx, true, "ls-remote", "--heads", m.cloneURL)
	if err != nil {
		return nil, err
	}
	branches := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
			branches[strings.TrimPrefix(ref, "refs/heads/")] = sha
		}
	}
	return branches, nil
}

// taskMergeRequests returns merge requests (in any state) to target whose title contains key or
// which come from one of the given branches, newest first.
func (g *GitLabService) taskMergeRequests(target string, branches []string, matches func(source, title string) bool, key string) ([]*gitlab.MergeRequest, error) {
	state := "all"
	queries := []*gitlab.ListProjectMergeRequestsOptions{{Search: &key}}
	for _, b := range branches {
		queries = append(queries, &gitlab.ListProjectMergeRequestsOptions{SourceBranch: gitlab.String(b)})
	}
	var out []*gitlab.MergeRequest
	for _, q := range queries {
		q.State, q.TargetBranch, q.ListOptions = &state, &target, gitlab.ListOptions{PerPage: 100, Page: 1}
		mrs, _, err := g.client.MergeRequests.ListProjectMergeRequests(g.projectID, q)
		if err != nil {
			return nil, fmt.Errorf("error fetching merge requests: %v", err)
		}
		for _, mr := range mrs {
			fork := mr.SourceProjectID != 0 && mr.SourceProjectID != mr.ProjectID
			known := slices.ContainsFunc(out, func(o *gitlab.MergeRequest) bool { return o.IID == mr.IID })
			if !fork && !known && matches(mr.SourceBranch, mr.Title) {
				out = append(out, mr)
			}
		}
	}
	slices.SortFunc(out, func(a, b *gitlab.MergeRequest) int { return b.IID - a.IID })
	return out, nil
}

func (g *GitLabService) commitTime(sha string) (time.Time, error) {
	c, _, err := g.client.Commits.GetCommit(g.projectID, sha)
	if err != nil {
		return time.Time{}, err
	}
	if c.CommittedDate == nil {
		return time.Time{}, nil
	}
	return *c.CommittedDate, nil
}

// pickEarlier chooses what to continue: an open merge request, then the newest merge request
// (merged ones only tell what was done), then a branch without any. mrs are sorted newest first.
func pickEarlier(branches map[string]string, mrs []*gitlab.MergeRequest, preferred string) DevEarlier {
	from := func(mr *gitlab.MergeRequest) DevEarlier {
		return DevEarlier{Branch: mr.SourceBranch, SHA: mr.SHA, MRIID: mr.IID, MRURL: mr.WebURL, MRState: mr.State}
	}
	for _, mr := range mrs {
		if head := branches[mr.SourceBranch]; mr.State == "opened" && head != "" {
			e := from(mr)
			e.SHA, e.Continue = head, true
			return e
		}
	}
	for _, mr := range mrs {
		e, head := from(mr), branches[mr.SourceBranch]
		switch {
		case mr.State == "merged" && (head == "" || head == mr.SHA):
			return e
		case head != "": // closed, or new commits were pushed after merging
			e.SHA, e.Continue = head, true
			return e
		}
	}
	names := []string{}
	for b := range branches {
		names = append(names, b)
	}
	slices.Sort(names)
	if slices.Contains(names, preferred) {
		names = []string{preferred}
	}
	if len(names) == 0 {
		return DevEarlier{}
	}
	return DevEarlier{Branch: names[0], SHA: branches[names[0]], Continue: true}
}

// findEarlier looks for earlier work on t in its repository. free is a branch name for a new start.
func (rs *ReviewService) findEarlier(ctx context.Context, t *DevTask) (e *DevEarlier, free string, err error) {
	all, err := rs.repo.remoteBranches(ctx)
	if err != nil {
		return nil, "", err
	}
	free = rs.config.DevBranchPrefix + t.IssueKey
	for n := 2; all[free] != ""; n++ {
		free = fmt.Sprintf("%s%s-%d", rs.config.DevBranchPrefix, t.IssueKey, n)
	}
	matches := func(texts ...string) bool { return slices.Contains(rs.jira.FindIssueKeys(texts...), t.IssueKey) }
	own := map[string]string{}
	var names []string
	for b, sha := range all {
		if b != t.TargetBranch && matches(b) {
			own[b] = sha
			names = append(names, b)
		}
	}
	slices.Sort(names)
	mrs, err := rs.gitlabService.taskMergeRequests(t.TargetBranch, names[:min(len(names), 10)],
		func(source, title string) bool { return matches(source, title) }, t.IssueKey)
	if err != nil {
		return nil, "", err
	}
	for _, mr := range mrs { // the branch name itself does not have to contain the key
		if sha := all[mr.SourceBranch]; sha != "" && mr.SourceBranch != t.TargetBranch {
			own[mr.SourceBranch] = sha
		}
	}
	picked := pickEarlier(own, mrs, rs.config.DevBranchPrefix+t.IssueKey)
	if !picked.found() {
		return &picked, free, nil
	}
	if picked.Since, err = rs.gitlabService.commitTime(picked.SHA); err != nil {
		logrus.Warnf("[Dev] %s: cannot read the date of %s: %v", t.IssueKey, picked.SHA, err)
	}
	if t.Fresh {
		picked.Continue = false
	}
	return &picked, free, nil
}

// resolveEarlier decides on which branch the task works. Before code is written it only confirms
// what the user has approved. Tasks with a merge request or unsent changes keep their branch.
func (d *DevService) resolveEarlier(ctx context.Context, rs *ReviewService, t *DevTask) error {
	if t.MRIID != 0 || rs.repo.devChangesKept(ctx, t) {
		return nil
	}
	before := t.Earlier
	e, free, err := rs.findEarlier(ctx, t)
	if err != nil {
		return err
	}
	t.Earlier, t.PushedSHA, t.Branch = e, "", free
	if e.Continue {
		t.Branch = e.Branch
	}
	if t.Status == DevDeveloping {
		if !before.sameAs(e) {
			return i18n.Errorf("dev.err.earlierChanged")
		}
		return nil
	}
	mr := "–"
	if e.MRIID != 0 {
		mr = fmt.Sprintf("!%d %s", e.MRIID, e.MRState)
	}
	switch {
	case !e.found():
		d.status(t.ID, "dev.ev.earlierNone")
	case e.Continue:
		d.status(t.ID, "dev.ev.earlierContinue", e.Branch, mr)
	default:
		d.status(t.ID, "dev.ev.earlierNew", e.Branch, mr, t.Branch)
	}
	return nil
}

// ---------- Jira comments ----------

// commentNotes marks the comments the agent has to look at first.
func (t *DevTask) commentNotes(c *JiraComment) (unread, afterWork bool) {
	if slices.Contains(t.OwnComments, c.ID) || c.Updated.IsZero() {
		return false, false
	}
	since := time.Time{}
	if t.Earlier.found() {
		since = t.Earlier.Since
	}
	return t.CommentsRead && c.Updated.After(t.CommentsUntil), !since.IsZero() && c.Updated.After(since)
}

// taskContext formats the Jira issue for the agent.
func (t *DevTask) taskContext(jira *JiraService, issue *JiraIssue) string {
	marked := *issue
	marked.Comments = slices.Clone(issue.Comments)
	for i := range marked.Comments {
		c := &marked.Comments[i]
		var notes []string
		unread, after := t.commentNotes(c)
		if after {
			notes = append(notes, "AFTER THE EARLIER WORK")
		}
		if unread {
			notes = append(notes, "NEW SINCE THE LAST RUN")
		}
		if slices.Contains(t.OwnComments, c.ID) {
			notes = append(notes, "test instructions written by this app")
		}
		c.Note = strings.Join(notes, ", ")
	}
	return jira.Context(&marked)
}

// markCommentsRead remembers which comments the agent has seen.
func (t *DevTask) markCommentsRead(issue *JiraIssue) {
	t.CommentsRead = true
	for _, c := range issue.Comments {
		if c.Updated.After(t.CommentsUntil) {
			t.CommentsUntil = c.Updated
		}
	}
}

const devCommentRule = `Read all Jira comments, not only the description. Where they disagree, the newest decision wins.`

// writeEarlier tells the agent about the earlier work.
func writeEarlier(p *strings.Builder, t *DevTask) {
	e := t.Earlier
	if !e.found() {
		return
	}
	p.WriteString("\n## Earlier work on this task\nThe task was already worked on and has come back. ")
	if e.MRIID != 0 {
		fmt.Fprintf(p, "Its merge request is !%d (%s), from branch %s. ", e.MRIID, e.MRState, e.Branch)
	} else {
		fmt.Fprintf(p, "Its branch is %s, without a merge request. ", e.Branch)
	}
	switch {
	case e.Continue:
		fmt.Fprintf(p, "The current directory contains that branch; new commits will be added to it. See \"git log %s..HEAD\" and \"git diff %s...HEAD\".\n", t.TargetBranch, t.TargetBranch)
	case e.MRState == "merged":
		fmt.Fprintf(p, "It is merged, so branch %s should already contain that code (try \"git log --grep=%s\"). New commits go to a new branch.\n", t.TargetBranch, t.IssueKey)
	default:
		p.WriteString("The user chose to start again from the target branch, so that code is not here.\n")
	}
	p.WriteString(`Comments marked "AFTER THE EARLIER WORK" were written after its last commit and usually contain test results. Go through every one of them, check in the code what is still wrong or missing, and do only that; do not redo what already works. If neither the comments nor the user say why the task came back, ask.
`)
}

// ---------- API ----------

type DevComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Created   string `json:"created"`
	Body      string `json:"body"`
	Unread    bool   `json:"unread"`
	AfterWork bool   `json:"after_work"`
	Own       bool   `json:"own"` // test instructions added by the app
}

// Comments returns the current Jira comments of a task, oldest first.
func (d *DevService) Comments(id int64) ([]DevComment, error) {
	t, err := d.store.DevTask(id)
	if err != nil {
		return nil, err
	}
	rs := d.rt.Review()
	if rs.jira == nil {
		return nil, i18n.Errorf("dev.err.noJira")
	}
	issue, err := rs.jira.GetIssue(t.IssueKey)
	if err != nil {
		return nil, err
	}
	out := []DevComment{}
	for _, c := range issue.Comments {
		unread, after := t.commentNotes(&c)
		out = append(out, DevComment{ID: c.ID, Author: c.Author, Created: c.CreatedAt, Body: c.Body, Unread: unread, AfterWork: after, Own: slices.Contains(t.OwnComments, c.ID)})
	}
	return out, nil
}

// ---------- tasks that came back ----------

// restart returns the task as it was found, keeping what the user entered.
func (t *DevTask) restart() DevTask {
	return DevTask{
		ID: t.ID, IssueKey: t.IssueKey, Status: DevNew, URL: t.URL, Summary: t.Summary, Type: t.Type,
		JiraStatus: t.JiraStatus, Active: t.Active, InSprint: t.InSprint, ProjectID: t.ProjectID, ProjectPath: t.ProjectPath,
		TargetBranch: t.TargetBranch, Answers: t.Answers, Prompt: t.Prompt, CostUSD: t.CostUSD, CreatedAt: t.CreatedAt,
		Handled: t.Handled, OwnComments: t.OwnComments, Reopened: t.Status != DevDismissed,
	}
}

// cameBack finds finished tasks which Jira shows as in progress again. It has to be called before
// merge, which overwrites the previous Jira status.
func (d *DevService) cameBack(rs *ReviewService, issues []JiraIssueStatus) ([]int64, error) {
	tasks, err := d.store.DevTasks()
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, t := range tasks {
		if t.Status != DevDone || (t.Active && sameStatus(t.JiraStatus, rs.config.DevStatus)) {
			continue
		}
		listed := slices.ContainsFunc(issues, func(is JiraIssueStatus) bool {
			return is.Key == t.IssueKey && sameStatus(is.Status, rs.config.DevStatus)
		})
		// the search index of Jira may be a moment behind a change of the status
		if listed && sameStatus(rs.jira.fetchStatus(t.IssueKey).Status, rs.config.DevStatus) {
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}
