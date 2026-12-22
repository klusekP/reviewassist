package services

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"codereviewAI/services/i18n"

	"github.com/sirupsen/logrus"
	"github.com/xanzy/go-gitlab"
)

// After the user approved the push, the app watches the CI/CD pipeline of the merge request and
// moves the Jira task to code review when it passes. Nothing else in Jira is changed.

const (
	ciWaiting = "waiting"
	ciPassed  = "passed"
	ciFailed  = "failed" // also cancelled or skipped
	ciManual  = "manual" // stopped at a step somebody has to start
	ciNone    = "none"   // no pipeline appeared

	ciPollEvery = 30 * time.Second
	ciNoneAfter = 10 * time.Minute
)

type mrCI struct {
	mrState string // opened | merged | closed
	state   string
	url     string
}

// lastPipeline returns the newest pipeline ID of a merge request, 0 when there is none.
func (g *GitLabService) lastPipeline(iid int) (int, error) {
	pipelines, _, err := g.client.MergeRequests.ListMergeRequestPipelines(g.projectID, iid)
	last := 0
	for _, p := range pipelines {
		last = max(last, p.ID)
	}
	return last, err
}

// pipelineState sums up the pipelines started for the pushed commit. Those up to ID after belong
// to earlier commits. When several kinds run (branch, merge request), all of them have to pass.
func (g *GitLabService) pipelineState(iid int, pushed string, after int) (*mrCI, error) {
	mr, _, err := g.client.MergeRequests.GetMergeRequest(g.projectID, iid, nil)
	if err != nil {
		return nil, err
	}
	pipelines, _, err := g.client.MergeRequests.ListMergeRequestPipelines(g.projectID, iid)
	if err != nil {
		return nil, err
	}
	out := &mrCI{mrState: mr.State, state: ciNone}
	slices.SortFunc(pipelines, func(a, b *gitlab.PipelineInfo) int { return b.ID - a.ID })
	rank := []string{ciNone, ciPassed, ciManual, ciWaiting, ciFailed} // the worst one decides
	seen := map[string]bool{}
	for _, p := range pipelines {
		current := p.SHA == pushed || p.SHA == mr.SHA || strings.HasSuffix(p.Ref, "/merge")
		if p.ID <= after || !current || seen[p.Ref] {
			continue
		}
		seen[p.Ref] = true
		state := ciWaiting
		switch p.Status {
		case "success":
			state = ciPassed
		case "failed", "canceled", "skipped":
			state = ciFailed
		case "manual":
			state = ciManual
		}
		if slices.Index(rank, state) > slices.Index(rank, out.state) {
			out.state, out.url = state, p.WebURL
		}
	}
	return out, nil
}

// ---------- Jira ----------

// sameStatus compares status names ignoring case, spaces and dashes ("Code-review" = "Codereview").
func sameStatus(a, b string) bool {
	norm := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, s)
	}
	return norm(a) == norm(b)
}

// MoveIssue moves an issue to the status called to and returns its exact name.
func (j *JiraService) MoveIssue(key, to string) (string, error) {
	url := fmt.Sprintf("%s/rest/api/2/issue/%s/transitions", j.baseURL, key)
	resp, err := j.get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", jiraMoveError(key, resp)
	}
	var list struct {
		Transitions []struct {
			ID string `json:"id"`
			To struct {
				Name string `json:"name"`
			} `json:"to"`
		} `json:"transitions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", err
	}
	for _, t := range list.Transitions {
		if !sameStatus(t.To.Name, to) {
			continue
		}
		body, err := json.Marshal(map[string]any{"transition": map[string]string{"id": t.ID}})
		if err != nil {
			return "", err
		}
		resp, err := j.send(http.MethodPost, url, body)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
			return "", jiraMoveError(key, resp)
		}
		j.statusMu.Lock()
		delete(j.statusCache, key)
		j.statusMu.Unlock()
		return t.To.Name, nil
	}
	return "", i18n.Errorf("dev.err.noTransition", key, to)
}

// jiraMoveError is final (i18n.Error) when repeating the request makes no sense.
func jiraMoveError(key string, resp *http.Response) error {
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("Jira HTTP %d", resp.StatusCode)
	}
	return i18n.Errorf("dev.err.move", key, resp.StatusCode, string(bytes.TrimSpace(text)))
}

// ---------- watching ----------

// watchCI checks the pipelines of all pushed tasks that wait for CI.
func (d *DevService) watchCI() {
	rs := d.rt.Review()
	if rs.jira == nil || !rs.config.DevMoveJira {
		return
	}
	tasks, err := d.store.DevTasks()
	if err != nil {
		logrus.Errorf("[Dev] Cannot load tasks: %v", err)
		return
	}
	for _, t := range tasks {
		// corrections being written now will start another pipeline
		if t.CIWatch && slices.Contains([]string{DevMR, DevFixes, DevDone}, t.Status) {
			if err := d.checkCI(rs, t); err != nil {
				logrus.Warnf("[Dev] %s: CI check failed, will retry: %v", t.IssueKey, err)
			}
		}
	}
}

// checkCI returns an error only for problems worth retrying.
func (d *DevService) checkCI(rs *ReviewService, t *DevTask) error {
	ci, err := rs.forProject(t.ProjectID).gitlabService.pipelineState(t.MRIID, t.PushedSHA, t.CIAfter)
	if err != nil {
		return err
	}
	if ci.state == ciPassed && ci.mrState != "closed" {
		return d.moveToReview(rs, t, ci)
	}
	if ci.mrState != "opened" {
		return d.setCI(t, ci, false, "dev.ev.ciMRClosed", t.IssueKey)
	}
	if ci.state == ciNone {
		if since, err := time.Parse(time.RFC3339, t.CISince); err == nil && time.Since(since) < ciNoneAfter {
			return nil
		}
		return d.setCI(t, ci, false, "dev.ev.ciNone", t.IssueKey)
	}
	if ci.state == t.CIStatus {
		return nil
	}
	// a failed or stopped pipeline may be started again, so the task is still watched
	return d.setCI(t, ci, true, map[string]string{
		ciWaiting: "dev.ev.ciWaiting", ciFailed: "dev.ev.ciFailed", ciManual: "dev.ev.ciManual",
	}[ci.state])
}

func (d *DevService) moveToReview(rs *ReviewService, t *DevTask, ci *mrCI) error {
	target := rs.config.DevReviewStatus
	now := rs.jira.fetchStatus(t.IssueKey)
	switch {
	case now.Error != "":
		return fmt.Errorf("Jira: %s", now.Error)
	case sameStatus(now.Status, target):
		return d.setCI(t, ci, false, "dev.ev.ciAlready", t.IssueKey, now.Status)
	case !sameStatus(now.Status, rs.config.DevStatus): // e.g. already tested or blocked: never move it back
		return d.setCI(t, ci, false, "dev.ev.ciNotMoved", t.IssueKey, now.Status)
	}
	name, err := rs.jira.MoveIssue(t.IssueKey, target)
	if known, ok := err.(*i18n.Error); ok {
		text := i18n.Message(i18n.UILanguage(), known)
		if _, err := d.update(t.ID, func(cur *DevTask) error { cur.Error = text; return nil }); err != nil {
			return err
		}
		d.event(t.ID, "error", text)
		return d.setCI(t, ci, false, "dev.ev.ciPassed")
	}
	if err != nil {
		return err
	}
	if _, err := d.update(t.ID, func(cur *DevTask) error { cur.JiraStatus = name; return nil }); err != nil {
		return err
	}
	return d.setCI(t, ci, false, "dev.ev.ciMoved", t.IssueKey, name)
}

// setCI saves the result unless a newer commit was pushed meanwhile.
func (d *DevService) setCI(t *DevTask, ci *mrCI, watch bool, key string, args ...any) error {
	same := false
	_, err := d.update(t.ID, func(cur *DevTask) error {
		if same = cur.PushedSHA == t.PushedSHA && cur.MRIID == t.MRIID; same {
			cur.CIWatch, cur.CIStatus, cur.CIURL = watch, ci.state, ci.url
		}
		return nil
	})
	if err == nil && same {
		d.status(t.ID, key, args...)
	}
	return err
}
