package services

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"codereviewAI/services/i18n"

	"github.com/gin-gonic/gin"
)

// Routes registers the development API. These endpoints run an agent and push code, so they
// are not available to other websites open in the user's browser.
func (d *DevService) Routes(g *gin.RouterGroup) {
	g.Use(sameOrigin)
	g.GET("/tasks", d.listTasks)
	g.POST("/sync", d.syncNow)
	g.GET("/tasks/:id", d.withID(d.getTask))
	g.GET("/tasks/:id/diff", d.withID(d.getDiff))
	g.GET("/tasks/:id/comments", d.withID(d.getComments))
	g.POST("/tasks/:id/how-to-test", withBody(d, func(id int64, in *struct {
		Text string `json:"text"`
	}) error {
		return d.SendHowToTest(id, in.Text)
	}))
	g.POST("/tasks/:id/analyze", withBody(d, func(id int64, in *DevInput) error { return d.Analyze(id, in) }))
	g.POST("/tasks/:id/approve", withBody(d, func(id int64, in *DevInput) error { return d.Approve(id, in) }))
	g.POST("/tasks/:id/revise", withBody(d, func(id int64, in *struct {
		Feedback string `json:"feedback"`
	}) error {
		return d.Revise(id, in.Feedback)
	}))
	g.POST("/tasks/:id/check-review", withBody(d, func(id int64, _ *struct{}) error { return d.CheckReview(id) }))
	g.POST("/tasks/:id/fix", withBody(d, func(id int64, in *DevFixInput) error { return d.ApproveFixes(id, *in) }))
	g.POST("/tasks/:id/skip-fixes", withBody(d, func(id int64, _ *struct{}) error { return d.SkipFixes(id) }))
	g.POST("/tasks/:id/publish", withBody(d, func(id int64, in *DevPublish) error { return d.Publish(id, *in) }))
	g.POST("/tasks/:id/stop", withBody(d, func(id int64, _ *struct{}) error { return d.Stop(id) }))
	g.POST("/tasks/:id/finish", withBody(d, func(id int64, _ *struct{}) error { return d.Finish(id) }))
	g.POST("/tasks/:id/dismiss", withBody(d, func(id int64, _ *struct{}) error { return d.Dismiss(id) }))
	g.POST("/tasks/:id/reopen", withBody(d, func(id int64, _ *struct{}) error { return d.Reopen(id) }))
}

func sameOrigin(c *gin.Context) {
	if origin := c.GetHeader("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || u.Host != c.Request.Host {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": i18n.T(uiLang(c), "api.crossOrigin")})
		}
	}
}

func devError(c *gin.Context, err error) {
	code := http.StatusBadGateway // GitLab, Jira, git
	var known *i18n.Error
	if errors.As(err, &known) {
		code = http.StatusConflict
		if known.Key == "dev.err.notFound" {
			code = http.StatusNotFound
		}
	}
	c.JSON(code, gin.H{"error": i18n.Message(uiLang(c), err)})
}

func (d *DevService) withID(f func(*gin.Context, int64)) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil {
			devError(c, i18n.Errorf("dev.err.notFound"))
			return
		}
		f(c, id)
	}
}

// withBody parses the JSON body, runs the action and returns the changed task.
func withBody[T any](d *DevService, f func(int64, *T) error) gin.HandlerFunc {
	return d.withID(func(c *gin.Context, id int64) {
		in := new(T)
		if err := c.ShouldBindJSON(in); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(uiLang(c), "api.invalidData", err.Error())})
			return
		}
		if err := f(id, in); err != nil {
			devError(c, err)
			return
		}
		t, err := d.store.DevTask(id)
		if err != nil {
			devError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"task": t})
	})
}

func (d *DevService) listTasks(c *gin.Context) {
	tasks, err := d.store.DevTasks()
	if err != nil {
		devError(c, err)
		return
	}
	rs := d.rt.Review()
	d.infoMu.Lock()
	defer d.infoMu.Unlock()
	c.JSON(http.StatusOK, gin.H{
		"tasks": tasks, "enabled": rs.config.DevEnabled, "jira_enabled": rs.jira != nil,
		"can_run_commands": len(rs.config.DevCommands) > 0, "base_branch": rs.config.DevBaseBranch, "jira_status": rs.config.DevStatus, "move_jira": rs.config.DevMoveJira, "auto_review": rs.config.DevAutoReview, "review_status": rs.config.DevReviewStatus, "last_sync": d.lastSync, "sync_error": d.syncErr,
	})
}

func (d *DevService) syncNow(c *gin.Context) {
	if err := d.Sync(); err != nil {
		devError(c, err)
		return
	}
	d.listTasks(c)
}

// getTask returns a task with its log; ?after= limits the log to newer events.
func (d *DevService) getTask(c *gin.Context, id int64) {
	t, err := d.store.DevTask(id)
	if err != nil {
		devError(c, err)
		return
	}
	after, _ := strconv.ParseInt(c.Query("after"), 10, 64)
	events, err := d.store.DevEvents(id, after)
	if err != nil {
		devError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"task": t, "events": events})
}

func (d *DevService) getComments(c *gin.Context, id int64) {
	comments, err := d.Comments(id)
	if err != nil {
		devError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"comments": comments})
}

func (d *DevService) getDiff(c *gin.Context, id int64) {
	t, err := d.store.DevTask(id)
	if err != nil {
		devError(c, err)
		return
	}
	if t.Status != DevReview || t.WorktreeDir == "" {
		c.JSON(http.StatusOK, gin.H{"diffs": []Diff{}})
		return
	}
	diffs, err := d.rt.Review().forProject(t.ProjectID).repo.DevDiff(c.Request.Context(), t.WorktreeDir, t.BaseSHA)
	if err != nil {
		devError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"diffs": diffs})
}
