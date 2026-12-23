package services

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"codereviewAI/services/i18n"

	"github.com/sirupsen/logrus"
	"github.com/xanzy/go-gitlab"
)

// GitLab adds the default description template only in its "New merge request" form, not to merge
// requests created through the API, so the app adds it itself. Quick actions of the template
// (/assign_reviewer ...) are executed by GitLab when the merge request is created.

const mrTemplateDir = ".gitlab/merge_request_templates"

// MRTemplate returns the default description template: from the project settings or, when they have
// none, Default.md of the repository. Templates inherited from a group are not supported.
func (g *GitLabService) MRTemplate(ref string) (string, error) {
	p, _, err := g.client.Projects.GetProject(g.projectID, nil)
	if err != nil {
		return "", err
	}
	if text := cleanTemplate(p.MergeRequestsTemplate); text != "" {
		return text, nil
	}
	files, err := g.ListTree(mrTemplateDir, ref, false, 0)
	if err != nil {
		var resp *gitlab.ErrorResponse
		if errors.As(err, &resp) && resp.Response != nil && resp.Response.StatusCode == http.StatusNotFound {
			return "", nil // no templates
		}
		return "", err
	}
	for _, f := range files {
		if strings.EqualFold(f.Name, "default.md") {
			text, err := g.GetRawFile(f.Path, ref)
			return cleanTemplate(text), err
		}
	}
	return "", nil
}

func cleanTemplate(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// mrTemplate is MRTemplate for a task that has no merge request yet. A failure is only reported:
// the user can still add the actions to the description before approving it.
func (d *DevService) mrTemplate(rs *ReviewService, t *DevTask) string {
	if t.MRIID != 0 {
		return ""
	}
	text, err := rs.gitlabService.MRTemplate(t.TargetBranch)
	if err != nil {
		logrus.Warnf("[Dev] %s: cannot read the merge request template: %v", t.IssueKey, err)
		d.event(t.ID, "error", d.msg("dev.ev.noTemplate", i18n.Message(i18n.UILanguage(), err)))
	}
	return text
}

var quickActionLine = regexp.MustCompile(`(?m)^([ \t]*)/([a-z_]+)([ \t\r]|$)`)

// escapeQuickActions keeps text written by the agent from running GitLab commands.
func escapeQuickActions(s string) string {
	return quickActionLine.ReplaceAllString(s, `$1\/$2$3`)
}

var (
	readyAction          = regexp.MustCompile(`(?m)^/ready[ \t\r]*(\n|$)`)
	assignAction         = regexp.MustCompile(`(?m)^/assign[ \t]`)
	removeMeFromReviewer = regexp.MustCompile(`(?m)^/(remove|unassign)_reviewer[ \t].*\bme\b`)
)

// expandMRVariables replaces the variables which GitLab fills in only in its form.
func expandMRVariables(s string, t *DevTask, commits []string) string {
	if !strings.Contains(s, "%{") {
		return s
	}
	first, multiline, multilineBody := "", t.MRTitle, ""
	var all []string
	for i, c := range commits {
		title, body, _ := strings.Cut(c, "\n")
		body = strings.TrimSpace(body)
		if i == 0 {
			first = c
		}
		if body != "" && multilineBody == "" {
			multiline, multilineBody = c, body
		}
		all = append(all, strings.TrimSpace("* "+title+"\n\n"+body))
	}
	return strings.TrimSpace(strings.NewReplacer(
		"%{all_commits}", strings.Join(all, "\n\n"),
		"%{first_commit}", first,
		"%{first_multiline_commit}", multiline,
		"%{first_multiline_commit_description}", multilineBody,
		"%{source_branch}", t.Branch,
		"%{target_branch}", t.TargetBranch,
		"%{closes_issue}", "", // the task is in Jira, not in GitLab
		"%{co_authored_by}", "", // the only author is the author of the merge request
	).Replace(s))
}

// commitMessages returns the messages of the commits of a task that are not in base, oldest first.
func (m *RepoManager) commitMessages(ctx context.Context, t *DevTask) []string {
	out, err := m.inDir(ctx, false, t.WorktreeDir, "log", "--no-merges", "--reverse", "-n", "100", "--format=%B%x00", t.BaseSHA+"..HEAD")
	var msgs []string
	for _, c := range strings.Split(out, "\x00") {
		if c = strings.TrimSpace(c); c != "" {
			msgs = append(msgs, c)
		}
	}
	if err != nil || len(msgs) == 0 {
		return []string{t.CommitMessage}
	}
	return msgs
}

// removeReviewer takes the user off the reviewers: GitLab may ignore /remove_reviewer in the
// description of a merge request that is just being created.
func (g *GitLabService) removeReviewer(mr *MergeRequest, userID int) error {
	if !containsInt(mr.reviewerIDs, userID) {
		return nil
	}
	ids := []int{}
	for _, id := range mr.reviewerIDs {
		if id != userID {
			ids = append(ids, id)
		}
	}
	_, _, err := g.client.MergeRequests.UpdateMergeRequest(g.projectID, mr.IID, &gitlab.UpdateMergeRequestOptions{ReviewerIDs: &ids})
	return err
}
