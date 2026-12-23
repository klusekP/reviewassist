package services

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"codereviewAI/services/i18n"
)

// Statuses of a development task. Only the user moves a task from ready to developing
// (writing code) and from review to publishing (commit, push, merge request).
const (
	DevNew        = "new"        // found in Jira, not analysed yet
	DevAnalyzing  = "analyzing"  // read-only agent checks the repository and the requirements
	DevNeedsInfo  = "needs_info" // waiting for answers
	DevReady      = "ready"      // waiting for approval to write code
	DevDeveloping = "developing" // agent writes code in a local worktree
	DevReview     = "review"     // waiting for approval to commit, push and open an MR
	DevPublishing = "publishing"
	DevMR         = "mr"       // merge request opened; the working directory stays for corrections
	DevChecking   = "checking" // read-only agent reads the review comments of the merge request
	DevFixes      = "fixes"    // corrections proposed; waiting for approval to change the code
	DevDone       = "done"     // marked by the user; the working directory is deleted
	DevFailed     = "failed"
	DevDismissed  = "dismissed"
)

type DevQuestion struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	Why      string `json:"why,omitempty"`
}

type DevAnswer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// DevTask is a Jira issue being developed by the agent. Everything except the ID and
// status is stored as one JSON document.
type DevTask struct {
	ID         int64  `json:"id"`
	IssueKey   string `json:"issue_key"`
	Status     string `json:"status"`
	URL        string `json:"url"`
	Summary    string `json:"summary"`
	Type       string `json:"type"`
	JiraStatus string `json:"jira_status"`
	Active     bool   `json:"active"`    // still returned by the JQL query
	InSprint   bool   `json:"in_sprint"` // in an active sprint

	ProjectID    int    `json:"project_id"`
	ProjectPath  string `json:"project_path"`
	TargetBranch string `json:"target_branch"`
	NeedsProject bool   `json:"needs_project"` // the user has to choose the repository
	Candidates   []int  `json:"candidates"`    // likely repositories when NeedsProject

	Understanding string        `json:"understanding"`
	Plan          string        `json:"plan"`
	Questions     []DevQuestion `json:"questions"`
	Answers       []DevAnswer   `json:"answers"`
	Prompt        string        `json:"prompt"`   // additional instructions of the user
	Feedback      []string      `json:"feedback"` // corrections requested after seeing the code

	Reopened      bool        `json:"reopened"` // finished before and started again
	Earlier       *DevEarlier `json:"earlier"`  // earlier branch or merge request; nil: not checked yet
	Fresh         bool        `json:"fresh"`    // the user does not want to continue the earlier branch
	CommentsRead  bool        `json:"comments_read"`
	CommentsUntil time.Time   `json:"comments_until"` // newest Jira comment seen by the agent

	WorktreeDir string `json:"worktree_dir"`
	BaseSHA     string `json:"base_sha"`
	PushedSHA   string `json:"pushed_sha"`

	Result        string `json:"result"` // what the agent did
	Tests         string `json:"tests"`  // how it was verified
	Branch        string `json:"branch"`
	CommitMessage string `json:"commit_message"`
	MRTitle       string `json:"mr_title"`
	MRDescription string `json:"mr_description"`
	MRIID         int    `json:"mr_iid"`
	MRURL         string `json:"mr_url"`

	HowToTest      string   `json:"how_to_test"`       // test instructions for a Jira comment
	HowToTestID    string   `json:"how_to_test_id"`    // the comment; later pushes update it
	HowToTestSent  string   `json:"how_to_test_sent"`  // its last sent text
	HowToTestError string   `json:"how_to_test_error"` // sending failed
	OwnComments    []string `json:"own_comments"`      // IDs of all comments added by the app

	CIWatch  bool   `json:"ci_watch"`  // the pipeline of the last push is watched
	CIStatus string `json:"ci_status"` // waiting | passed | failed | manual | none
	CIURL    string `json:"ci_url"`
	CIAfter  int    `json:"ci_after"` // newest pipeline before the last push
	CISince  string `json:"ci_since"` // time of the last push

	AIReview  string `json:"ai_review"` // code review by this app: pending | running | done | failed
	AIVerdict string `json:"ai_verdict"`
	AIScore   int    `json:"ai_score"`

	OpenMR     *DevOpenMR     `json:"open_mr"`     // open merge request found in GitLab
	ReviewOpen int            `json:"review_open"` // review comments waiting for the user
	Fixes      []DevFix       `json:"fixes"`
	FixSummary string         `json:"fix_summary"`
	Handled    map[string]int `json:"handled"` // discussion ID -> last note already dealt with

	Error     string  `json:"error"`
	CostUSD   float64 `json:"cost_usd"`
	StartedAt string  `json:"started_at"` // start of the current agent run
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

// DevEvent is one line of the task log shown live in the panel.
type DevEvent struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"` // status | text | tool | error | user
	Text      string `json:"text"`
	CreatedAt string `json:"created_at"`
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

func (s *Store) SaveDevTask(t *DevTask) error {
	t.UpdatedAt = nowRFC3339()
	if t.CreatedAt == "" {
		t.CreatedAt = t.UpdatedAt
	}
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if t.ID != 0 {
		_, err = s.db.Exec(`UPDATE dev_tasks SET status = ?, data = ?, updated_at = ? WHERE id = ?`, t.Status, string(data), t.UpdatedAt, t.ID)
		return err
	}
	res, err := s.db.Exec(`INSERT INTO dev_tasks (issue_key, status, data, updated_at) VALUES (?, ?, ?, ?)`, t.IssueKey, t.Status, string(data), t.UpdatedAt)
	if err != nil {
		return err
	}
	t.ID, err = res.LastInsertId()
	return err
}

func scanDevTask(scan func(...any) error) (*DevTask, error) {
	var id int64
	var status, data string
	if err := scan(&id, &status, &data); err != nil {
		return nil, err
	}
	t := &DevTask{}
	if err := json.Unmarshal([]byte(data), t); err != nil {
		return nil, err
	}
	t.ID, t.Status = id, status
	return t, nil
}

func (s *Store) DevTask(id int64) (*DevTask, error) {
	t, err := scanDevTask(s.db.QueryRow(`SELECT id, status, data FROM dev_tasks WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, i18n.Errorf("dev.err.notFound")
	}
	return t, err
}

// DevTasks returns all tasks, most recently updated first.
func (s *Store) DevTasks() ([]*DevTask, error) {
	rows, err := s.db.Query(`SELECT id, status, data FROM dev_tasks ORDER BY updated_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*DevTask{}
	for rows.Next() {
		t, err := scanDevTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) AddDevEvent(taskID int64, kind, text string) error {
	_, err := s.db.Exec(`INSERT INTO dev_events (task_id, kind, text, created_at) VALUES (?, ?, ?, ?)`, taskID, kind, text, nowRFC3339())
	return err
}

// DevEvents returns events newer than after, oldest first (at most the newest 1000).
func (s *Store) DevEvents(taskID, after int64) ([]DevEvent, error) {
	rows, err := s.db.Query(`SELECT id, kind, text, created_at FROM (
		SELECT * FROM dev_events WHERE task_id = ? AND id > ? ORDER BY id DESC LIMIT 1000
	) ORDER BY id`, taskID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevEvent{}
	for rows.Next() {
		var e DevEvent
		if err := rows.Scan(&e.ID, &e.Kind, &e.Text, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
