package services

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"codereviewAI/services/i18n"
)

// Test instructions: the agent writes them, the user approves them together with the push, and
// the app adds them to the Jira issue as the owner of the Jira token.

// SaveComment adds a comment, or replaces the text of the comment id when it still exists.
func (j *JiraService) SaveComment(key, id, body string) (string, error) {
	data, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return "", err
	}
	base := fmt.Sprintf("%s/rest/api/2/issue/%s/comment", j.baseURL, key)
	method, target := http.MethodPost, base
	if id != "" {
		method, target = http.MethodPut, base+"/"+url.PathEscape(id)
	}
	resp, err := j.send(method, target, data)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if id != "" && resp.StatusCode == http.StatusNotFound { // deleted in Jira
		return j.SaveComment(key, "", body)
	}
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", i18n.Errorf("dev.err.comment", resp.StatusCode, truncate(strings.TrimSpace(string(text)), 300, "…"))
	}
	var saved struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(text, &saved); err != nil || saved.ID == "" {
		return "", fmt.Errorf("jira comment %s: unexpected answer", key)
	}
	return saved.ID, nil
}

// postHowToTest sends the approved instructions. A failure does not undo the merge request: it is
// stored in the task and the user can send the comment again.
func (d *DevService) postHowToTest(id int64) {
	t, err := d.store.DevTask(id)
	if err != nil || t.HowToTest == "" || t.HowToTest == t.HowToTestSent {
		return
	}
	jira := d.rt.Review().jira
	commentID := ""
	if jira == nil {
		err = i18n.Errorf("dev.err.noJira")
	} else {
		commentID, err = jira.SaveComment(t.IssueKey, t.HowToTestID, t.HowToTest)
	}
	problem := ""
	if err != nil {
		problem = i18n.Message(i18n.UILanguage(), err)
	}
	_, saveErr := d.update(id, func(cur *DevTask) error {
		cur.HowToTestError = problem
		if err == nil {
			cur.HowToTestID, cur.HowToTestSent = commentID, t.HowToTest
			if !slices.Contains(cur.OwnComments, commentID) {
				cur.OwnComments = append(cur.OwnComments, commentID)
			}
		}
		return nil
	})
	switch {
	case err != nil:
		d.event(id, "error", d.msg("dev.ev.testFailed", problem))
	case saveErr != nil:
		d.event(id, "error", saveErr.Error())
	case t.HowToTestID == commentID:
		d.status(id, "dev.ev.testUpdated", t.IssueKey)
	default:
		d.status(id, "dev.ev.testAdded", t.IssueKey)
	}
}

// SendHowToTest repeats sending the comment after a failure. It is only called from the user's click.
func (d *DevService) SendHowToTest(id int64, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return i18n.Errorf("dev.err.noHowToTest")
	}
	if _, err := d.idle(id, []string{DevMR, DevFixes, DevDone}, func(t *DevTask) error {
		if t.HowToTestError == "" {
			return i18n.Errorf("dev.err.status")
		}
		t.HowToTest = text
		return nil
	}); err != nil {
		return err
	}
	d.postHowToTest(id)
	return nil
}
