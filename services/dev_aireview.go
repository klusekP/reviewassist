package services

import (
	"slices"
	"time"

	"codereviewAI/services/i18n"

	"github.com/sirupsen/logrus"
)

// After an approved push the merge request is reviewed by the regular code review of this app
// (same engine, settings, history and publishing as the button in the MR view).

const (
	aiPending = "pending" // waiting until GitLab has the pushed commit
	aiRunning = "running"
	aiDone    = "done"
	aiFailed  = "failed"

	aiCommitWait = 2 * time.Minute  // then the current state of the MR is reviewed
	aiGiveUp     = 10 * time.Minute // for errors of GitLab
)

func (d *DevService) startPendingReviews() {
	tasks, err := d.store.DevTasks()
	if err != nil {
		logrus.Errorf("[Dev] Cannot load tasks: %v", err)
		return
	}
	for _, t := range tasks {
		if t.AIReview == aiPending && t.MRIID != 0 && !slices.Contains([]string{DevPublishing, DevDismissed}, t.Status) {
			d.startAIReview(t)
		}
	}
}

func (d *DevService) startAIReview(t *DevTask) {
	rs := d.rt.Review().forProject(t.ProjectID)
	age := aiGiveUp
	if since, err := time.Parse(time.RFC3339, t.CISince); err == nil {
		age = time.Since(since)
	}
	refs, err := rs.gitlabService.GetDiffRefs(t.MRIID)
	if err == nil && refs.HeadSha != t.PushedSHA && age < aiCommitWait {
		return // GitLab still shows the previous commit
	}
	var job *reviewJob
	if err == nil {
		job, err = rs.prepareReview(t.MRIID)
	}
	if err != nil {
		if age >= aiGiveUp {
			d.finishAIReview(t, aiFailed, "", 0, err)
		} else {
			logrus.Warnf("[Dev] %s: cannot start the code review, will retry: %v", t.IssueKey, err)
		}
		return
	}
	if len(job.all) == 0 && age < aiCommitWait {
		return // the diff is not ready yet
	}
	if job.mr.State != "opened" {
		d.finishAIReview(t, "", "", 0, nil)
		return
	}
	if !rs.startRunning(t.MRIID, len(job.files)) {
		return // an earlier review of this MR has to finish first
	}
	if !d.setAIReview(t, aiRunning, "", 0) {
		rs.stopRunning(t.MRIID)
		return
	}
	d.status(t.ID, "dev.ev.aiStarted", t.MRIID)
	go func() {
		review, err := rs.runReview(job)
		rs.stopRunning(t.MRIID)
		if err != nil {
			d.finishAIReview(t, aiFailed, "", 0, err)
			return
		}
		d.finishAIReview(t, aiDone, review.Verdict, review.Score, nil)
	}()
}

// setAIReview saves the state unless a newer commit was pushed meanwhile (it gets its own review).
func (d *DevService) setAIReview(t *DevTask, state, verdict string, score int) bool {
	same := false
	if _, err := d.update(t.ID, func(cur *DevTask) error {
		if same = cur.PushedSHA == t.PushedSHA && cur.MRIID == t.MRIID; same {
			cur.AIReview, cur.AIVerdict, cur.AIScore = state, verdict, score
		}
		return nil
	}); err != nil {
		logrus.Errorf("[Dev] %s: %v", t.IssueKey, err)
		return false
	}
	return same
}

func (d *DevService) finishAIReview(t *DevTask, state, verdict string, score int, err error) {
	if !d.setAIReview(t, state, verdict, score) {
		return
	}
	switch state {
	case aiFailed:
		d.event(t.ID, "error", d.msg("dev.ev.aiFailed", i18n.Message(i18n.UILanguage(), err)))
	case aiDone:
		d.status(t.ID, "dev.ev.aiDone", t.MRIID)
	}
}
