package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codereviewAI/services/i18n"

	"github.com/gin-gonic/gin"
)

// fakeAgent answers like `claude -p --output-format stream-json`; the answer depends on the schema.
const fakeAgent = `#!/bin/sh
prompt=$(cat)
printf '%s\n===\n' "$*" >> "$FAKE_LOG"
say() { printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"working"},{"type":"tool_use","name":"Read","input":{"file_path":"'"$PWD"'/a.txt"}}]}}'; }
answer() { say; printf '{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.5,"structured_output":%s}\n' "$1"; }
case "$*" in
*'"score"'*)
  [ "$FAKE_MODE" = badreview ] && { echo broken >&2; exit 1; }
  printf '{"type":"result","subtype":"success","is_error":false,"structured_output":{"summary":"ok","score":8,"verdict":"approve_with_comments","issues":[],"suggestions":[]}}\n';;
*'"certain"'*)
  case "$FAKE_MODE" in
  unsure) answer '{"project_id":0,"certain":false,"candidates":[7,999],"reason":"two match"}';;
  *) answer '{"project_id":7,"certain":true,"candidates":[7],"reason":"shop"}';;
  esac;;
*'"repository_ok"'*)
  case "$prompt" in
  *'A: blue'*) answer '{"repository_ok":true,"understanding":"u","plan":"- edit a.txt","questions":[]}';;
  *) answer '{"repository_ok":true,"understanding":"u","plan":"p","questions":[{"question":"Which color?","why":"not given"}]}';;
  esac;;
*'"verdict"'*)
  answer '{"summary":"s","items":[{"comment":1,"verdict":"fix","title":"Rename","plan":"rename x"},{"comment":2,"verdict":"no_change","title":"Fine","plan":"ok"},{"comment":99,"verdict":"fix","title":"x","plan":"x"}]}';;
*'"completed"'*)
  printf '%s\n=====\n' "$prompt" >> "$FAKE_LOG.prompts"
  if [ "$FAKE_MODE" = hang ]; then echo partial > partial.txt; say; exec sleep 60; fi
  echo changed >> a.txt; echo new > "new file.txt"
  answer '{"completed":true,"questions":[],"summary":"done","tests":"none","commit_message":"SHOP-1: blue button","mr_title":"SHOP-1: blue button","mr_description":"desc"}';;
esac
`

type devEnv struct {
	*DevService
	t                     *testing.T
	remote                string
	log                   string
	mu                    sync.Mutex
	issues                string // Jira search result
	openMRs, discussions  string
	pipelines, jiraStatus string
	staleHead             string // MR head reported by GitLab instead of the pushed commit
	moves                 []string
	mrs                   []map[string]any
}

func newDevEnv(t *testing.T) *devEnv {
	e := &devEnv{t: t, remote: t.TempDir()}
	gitT(t, e.remote, "init", "-q", "-b", "develop")
	os.WriteFile(filepath.Join(e.remote, "a.txt"), []byte("v1\n"), 0o644)
	gitT(t, e.remote, "add", ".")
	gitT(t, e.remote, "commit", "-qm", "base")

	e.issues = `{"key":"SHOP-1","fields":{"summary":"Blue button","status":{"name":"In Progress","statusCategory":{"key":"indeterminate"}},"issuetype":{"name":"Task"}}}`
	project := fmt.Sprintf(`{"id":7,"name":"shop","path_with_namespace":"g/shop","default_branch":"master","http_url_to_repo":"file://%s"}`, e.remote)
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/2/search", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if strings.Contains(r.URL.Query().Get("jql"), "openSprints()") {
			fmt.Fprint(w, `{"issues":[{"key":"SHOP-1"}]}`)
			return
		}
		fmt.Fprintf(w, `{"issues":[%s]}`, e.issues)
	})
	mux.HandleFunc("/rest/api/2/issue/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"key":"`+filepath.Base(r.URL.Path)+`","fields":{"summary":"Blue button","description":"Make it nice","status":{"name":"`+e.jira()+`"}}}`)
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":5,"username":"jan","name":"Jan","email":"jan@example.com"}`)
	})
	mux.HandleFunc("/api/v4/projects", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `[%s]`, project) })
	mux.HandleFunc("/api/v4/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("scope") != "created_by_me" || r.URL.Query().Get("state") != "opened" {
			t.Errorf("wrong MR query: %s", r.URL.RawQuery)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		fmt.Fprintf(w, `[%s]`, e.openMRs)
	})
	mux.HandleFunc("/api/v4/projects/7/merge_requests/3/discussions", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		fmt.Fprintf(w, `[%s]`, e.discussions)
	})
	mux.HandleFunc("/api/v4/projects/7/merge_requests/3", func(w http.ResponseWriter, r *http.Request) {
		sha, _ := exec.Command("git", "-C", e.remote, "rev-parse", "feature/SHOP-1").Output()
		head := strings.TrimSpace(string(sha))
		e.mu.Lock()
		if e.staleHead != "" {
			head = e.staleHead
		}
		e.mu.Unlock()
		base, _ := exec.Command("git", "-C", e.remote, "rev-parse", "develop").Output()
		fmt.Fprintf(w, `{"id":1,"iid":3,"state":"opened","title":"SHOP-1","source_branch":"feature/SHOP-1","target_branch":"develop","sha":"%s","diff_refs":{"base_sha":"%s","start_sha":"%[2]s","head_sha":"%[1]s"}}`,
			head, strings.TrimSpace(string(base)))
	})
	mux.HandleFunc("/api/v4/projects/7/merge_requests/3/diffs", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"old_path":"a.txt","new_path":"a.txt","diff":"@@ -1 +1,2 @@\n v1\n+changed\n"}]`)
	})
	mux.HandleFunc("/api/v4/projects/7/merge_requests/3/pipelines", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		sha, _ := exec.Command("git", "-C", e.remote, "rev-parse", "feature/SHOP-1").Output()
		fmt.Fprintf(w, `[%s]`, strings.ReplaceAll(e.pipelines, "HEAD", strings.TrimSpace(string(sha))))
	})
	mux.HandleFunc("/rest/api/2/issue/SHOP-1/transitions", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			e.moves = append(e.moves, string(body))
			e.jiraStatus = "Codereview"
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, `{"transitions":[{"id":"5","name":"CLOSED","to":{"name":"CLOSED"}},{"id":"3","name":"Przekaż do CR","to":{"name":"Codereview"}}]}`)
	})
	mux.HandleFunc("/api/v4/projects/7", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, project) })
	mux.HandleFunc("/api/v4/projects/7/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fmt.Fprint(w, `[]`)
			return
		}
		var mr map[string]any
		json.NewDecoder(r.Body).Decode(&mr)
		e.mu.Lock()
		e.mrs = append(e.mrs, mr)
		e.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":1,"iid":3,"web_url":"https://gitlab.example/mr/3"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte(fakeAgent), 0o755)
	e.log = filepath.Join(t.TempDir(), "args.log")
	for k, v := range map[string]string{
		"GITLAB_URL": srv.URL, "GITLAB_TOKEN": "gl-secret", "GITLAB_PROJECTS": "", "GITLAB_PROJECT_ID": "",
		"JIRA_URL": srv.URL, "JIRA_API_TOKEN": "x", "JIRA_EMAIL": "", "REVIEW_WORKDIR": t.TempDir(),
		"CLAUDE_CODE_BIN": bin, "FAKE_LOG": e.log, "FAKE_MODE": "", "DEV_COMMANDS": "go test", "UI_LANGUAGE": "en",
	} {
		t.Setenv(k, v)
	}
	store := openTestStore(t)
	settings, err := NewSettingsManager(store)
	if err != nil {
		t.Fatal(err)
	}
	hub := NewWSHub()
	rt, err := NewRuntime(hub, store, settings)
	if err != nil {
		t.Fatal(err)
	}
	e.DevService = NewDevService(rt, store, hub)
	return e
}

func (e *devEnv) wait(id int64, status string) *DevTask {
	e.t.Helper()
	var task *DevTask
	for range 400 {
		e.DevService.mu.Lock()
		busy := e.running[id] != nil
		e.DevService.mu.Unlock()
		task, _ = e.store.DevTask(id)
		if !busy && task.Status == status {
			return task
		}
		time.Sleep(25 * time.Millisecond)
	}
	e.t.Fatalf("status %s (%s), want %s", task.Status, task.Error, status)
	return nil
}

func errKey(err error) string {
	var e *i18n.Error
	if errors.As(err, &e) {
		return e.Key
	}
	return fmt.Sprint(err)
}

func TestDevFlow(t *testing.T) {
	e := newDevEnv(t)
	e.issues += "," + strings.NewReplacer("SHOP-1", "SHOP-2", `"name":"In Progress"`, `"name":"BLOCKED"`).Replace(e.issues)
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}

	if first, _ := e.store.DevTask(1); !first.InSprint {
		t.Error("active sprint not marked")
	}
	if other, _ := e.store.DevTask(2); other.Status != DevNew || other.InSprint {
		t.Errorf("blocked task was analysed: %s", other.Status)
	}

	// automatic analysis finds the repository and asks; nothing is written before approval
	task := e.wait(1, DevNeedsInfo)
	if task.ProjectID != 7 || len(task.Questions) != 1 || task.CostUSD != 1 {
		t.Fatalf("after analysis: %+v", task)
	}
	if err := e.Publish(1, DevPublish{Branch: "x", CommitMessage: "c", MRTitle: "t"}); errKey(err) != "dev.err.status" {
		t.Errorf("publish before development: %v", err)
	}
	if err := e.Analyze(1, &DevInput{ProjectID: 7, Prompt: "be brief", Answers: map[string]string{"q1": "blue"}}); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevReady)
	if len(task.Questions) != 0 || len(task.Answers) != 1 || task.Prompt != "be brief" {
		t.Fatalf("after answer: %+v", task)
	}
	if e.rt.Review().forProject(7).repo.hasDevChanges(context.Background(), task.WorktreeDir, task.BaseSHA) {
		t.Error("files changed before approval")
	}

	if err := e.Approve(1, &DevInput{ProjectID: 7, TargetBranch: "other"}); errKey(err) != "dev.err.reanalyze" {
		t.Errorf("approve with another branch: %v", err)
	}
	if err := e.Approve(1, &DevInput{ProjectID: 7, Prompt: "be brief"}); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevReview)
	if task.Branch != "feature/SHOP-1" {
		t.Errorf("branch = %q", task.Branch)
	}
	repo := e.rt.Review().forProject(7).repo
	diffs, err := repo.DevDiff(context.Background(), task.WorktreeDir, task.BaseSHA)
	if err != nil || len(diffs) != 2 {
		t.Fatalf("diff: %+v %v", diffs, err)
	}
	if diffs[1].NewPath != "new file.txt" || !diffs[1].NewFile || !strings.Contains(diffs[0].Diff, "+changed") {
		t.Errorf("diff: %+v", diffs)
	}

	if err := e.Revise(1, "again"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevReview)
	if out := gitT(t, e.remote, "branch", "--list"); out != "* develop" {
		t.Errorf("pushed before approval: %s", out)
	}

	// an existing branch of someone else is never touched
	gitT(t, e.remote, "branch", "release")
	in := DevPublish{Branch: "release", CommitMessage: "SHOP-1: blue", MRTitle: "SHOP-1", MRDescription: "d", Draft: true}
	if err := e.Publish(1, in); err != nil {
		t.Fatal(err)
	}
	if task = e.wait(1, DevReview); !strings.Contains(task.Error, "already exists") {
		t.Errorf("error = %q", task.Error)
	}
	in.Branch = task.TargetBranch
	e.Publish(1, in)
	if task = e.wait(1, DevReview); !strings.Contains(task.Error, "must differ") {
		t.Errorf("error = %q", task.Error)
	}

	in.Branch = "feature/SHOP-1"
	if err := e.Publish(1, in); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevMR)
	if task.MRURL != "https://gitlab.example/mr/3" || len(e.mrs) != 1 || e.mrs[0]["title"] != "Draft: SHOP-1" || e.mrs[0]["target_branch"] != "develop" {
		t.Errorf("MR: %q %v", task.MRURL, e.mrs)
	}
	if got := gitT(t, e.remote, "log", "-1", "--format=%an <%ae> %s", in.Branch); got != "Jan <jan@example.com> SHOP-1: blue" {
		t.Errorf("commit = %q", got)
	}
	if got := gitT(t, e.remote, "show", in.Branch+":a.txt"); got != "v1\nchanged\nchanged" {
		t.Errorf("a.txt = %q", got)
	}
	if got := gitT(t, e.remote, "rev-list", "--count", "develop.."+in.Branch); got != "1" {
		t.Errorf("commits = %s, want 1", got)
	}

	// corrections after opening the MR go to the same branch as a second commit
	if err := e.Revise(1, "after code review"); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevReview)
	in.CommitMessage = "SHOP-1: fix"
	if err := e.Publish(1, in); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevMR)
	if got := gitT(t, e.remote, "rev-list", "--count", "develop.."+in.Branch); got != "2" {
		t.Errorf("commits after correction = %s, want 2", got)
	}

	// the directory lives until the user marks the task as done
	dir := task.WorktreeDir
	if got := gitT(t, dir, "branch", "--show-current"); got != "feature/SHOP-1" {
		t.Errorf("local branch = %q", got)
	}
	if err := e.Finish(1); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevDone)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("directory not deleted")
	}

	// permissions: only the developing agent may edit and run DEV_COMMANDS
	log, _ := os.ReadFile(e.log)
	for _, args := range strings.Split(string(log), "===\n") {
		dev := strings.Contains(args, `"completed"`)
		if strings.Contains(args, "acceptEdits") != dev || strings.Contains(args, "Bash(go test:*)") != dev {
			t.Errorf("wrong permissions: %s", args)
		}
	}
	// a finished task is not picked up again
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevDone)
}

func TestDevUnknownRepositoryAndInactive(t *testing.T) {
	e := newDevEnv(t)
	t.Setenv("FAKE_MODE", "unsure")
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	task := e.wait(1, DevNeedsInfo)
	if !task.NeedsProject || len(task.Candidates) != 1 || task.Candidates[0] != 7 {
		t.Fatalf("%+v", task)
	}
	if err := e.Approve(1, &DevInput{}); errKey(err) != "dev.err.noProject" {
		t.Errorf("approve without repository: %v", err)
	}
	e.mu.Lock()
	e.issues = ""
	e.mu.Unlock()
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	if task = e.wait(1, DevNeedsInfo); task.Active {
		t.Error("task no longer in progress is still active")
	}
}

func TestDevStopKeepsPartialChanges(t *testing.T) {
	e := newDevEnv(t)
	t.Setenv("DEV_AUTO_ANALYZE", "false")
	e.rt.Reload()
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevNew)
	t.Setenv("FAKE_MODE", "hang")
	e.update(1, func(t *DevTask) error { t.Status = DevReady; return nil })
	if err := e.Approve(1, &DevInput{ProjectID: 7}); err != nil {
		t.Fatal(err)
	}
	if err := e.Dismiss(1); errKey(err) != "dev.err.busy" {
		t.Errorf("dismiss while working: %v", err)
	}
	for range 400 { // the agent has started
		if evs, _ := e.store.DevEvents(1, 0); strings.Contains(fmt.Sprint(evs), "working") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := e.Stop(1); err != nil {
		t.Fatal(err)
	}
	task := e.wait(1, DevReview)
	if !strings.Contains(task.Error, "Stopped") || task.Branch != "feature/SHOP-1" {
		t.Errorf("%+v", task)
	}
	if err := e.Dismiss(1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(task.WorktreeDir); !os.IsNotExist(err) {
		t.Error("worktree not removed")
	}
}

func TestDevRecoversAfterRestart(t *testing.T) {
	e := newDevEnv(t)
	for i, st := range []string{DevAnalyzing, DevDeveloping, DevPublishing} {
		if err := e.store.SaveDevTask(&DevTask{IssueKey: fmt.Sprintf("SHOP-%d", i+1), Status: st, ProjectID: 7}); err != nil {
			t.Fatal(err)
		}
	}
	e.recoverInterrupted()
	for i, want := range []string{DevNew, DevFailed, DevReview} {
		if task, _ := e.store.DevTask(int64(i + 1)); task.Status != want {
			t.Errorf("task %d: %s, want %s", i+1, task.Status, want)
		}
	}
}

func TestDevAPIRejectsOtherSites(t *testing.T) {
	gin.SetMode(gin.TestMode)
	e := newDevEnv(t)
	router := gin.New()
	e.Routes(router.Group("/dev"))
	for origin, want := range map[string]int{"": 200, "http://example.com": 200, "http://evil.test": 403} {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/dev/tasks", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("origin %q: %d, want %d", origin, w.Code, want)
		}
	}
}

func TestSplitGitDiff(t *testing.T) {
	diffs := splitGitDiff("diff --git a/old.go b/new.go\nsimilarity index 90%\nrename from old.go\nrename to new.go\n--- a/old.go\n+++ b/new.go\n@@ -1 +1 @@\n-a\n+b\n" +
		"diff --git a/gone.txt b/gone.txt\ndeleted file mode 100644\n--- a/gone.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n" +
		"diff --git a/img.png b/img.png\nnew file mode 100644\nBinary files /dev/null and b/img.png differ")
	if len(diffs) != 3 {
		t.Fatalf("%d diffs", len(diffs))
	}
	if d := diffs[0]; !d.RenamedFile || d.OldPath != "old.go" || d.NewPath != "new.go" || d.Diff != "@@ -1 +1 @@\n-a\n+b" {
		t.Errorf("%+v", d)
	}
	if d := diffs[1]; !d.DeletedFile || d.NewPath != "gone.txt" {
		t.Errorf("%+v", d)
	}
	if d := diffs[2]; !d.NewFile || d.NewPath != "img.png" || d.Diff != "" {
		t.Errorf("%+v", d)
	}
}

// Two tasks of one repository are developed at the same time in separate directories.
func TestDevParallelTasksInOneRepository(t *testing.T) {
	e := newDevEnv(t)
	e.issues += "," + strings.ReplaceAll(e.issues, "SHOP-1", "SHOP-2")
	t.Setenv("DEV_AUTO_ANALYZE", "false")
	t.Setenv("FAKE_MODE", "hang")
	e.rt.Reload()
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= 2; id++ {
		e.update(id, func(t *DevTask) error { t.Status = DevReady; return nil })
		if err := e.Approve(id, &DevInput{ProjectID: 7}); err != nil {
			t.Fatal(err)
		}
	}
	started := func(id int64) bool {
		evs, _ := e.store.DevEvents(id, 0)
		return strings.Contains(fmt.Sprint(evs), "working")
	}
	for i := 0; !started(1) || !started(2); i++ { // both agents hang, so both are running now
		if i > 400 {
			t.Fatal("tasks do not run in parallel")
		}
		time.Sleep(25 * time.Millisecond)
	}
	e.Stop(1)
	e.Stop(2)
	a, b := e.wait(1, DevReview), e.wait(2, DevReview)
	if a.WorktreeDir == b.WorktreeDir || a.Branch == b.Branch {
		t.Errorf("shared workspace: %s %s", a.WorktreeDir, a.Branch)
	}
	e.Dismiss(1)
	if _, err := os.Stat(filepath.Join(b.WorktreeDir, "partial.txt")); err != nil {
		t.Errorf("removing one task touched the other: %v", err)
	}
}

func TestDevMissingBaseBranch(t *testing.T) {
	e := newDevEnv(t)
	t.Setenv("DEV_BASE_BRANCH", "trunk")
	e.rt.Reload()
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	if task := e.wait(1, DevFailed); !strings.Contains(task.Error, "no branch trunk") {
		t.Errorf("error = %q", task.Error)
	}
}

const (
	testMR      = `{"id":1,"iid":3,"project_id":7,"source_project_id":7,"title":"Button","web_url":"https://gitlab.example/mr/3","source_branch":"feature/shop-1-by-hand","target_branch":"develop","references":{"full":"g/shop!3"}}`
	testThreads = `{"id":"d1","notes":[{"id":10,"body":"rename it","author":{"id":9,"name":"Ola"},"resolvable":true,"resolved":false,"position":{"new_path":"a.txt","new_line":1}},{"id":12,"body":"will do","author":{"id":5,"name":"Jan"},"resolvable":true}]},
		{"id":"d2","notes":[{"id":11,"body":"why? <!-- codereviewAI -->","author":{"id":5,"name":"Jan"},"resolvable":true,"resolved":false}]},
		{"id":"d3","notes":[{"id":13,"body":"old","author":{"id":9,"name":"Ola"},"resolvable":true,"resolved":true}]},
		{"id":"d4","notes":[{"id":14,"body":"AI summary <!-- codereviewAI -->","author":{"id":5,"name":"Jan"}}]},
		{"id":"d5","notes":[{"id":15,"body":"added 1 commit","system":true,"author":{"id":9,"name":"Ola"}}]},
		{"id":"d6","notes":[{"id":16,"body":"<!-- This is an auto-generated comment: skip review --> Review skipped","author":{"id":8,"name":"****"}}]}`
)

// A merge request opened by hand: comments are read, corrections wait for approval and go to its branch.
func TestDevReviewFixes(t *testing.T) {
	e := newDevEnv(t)
	t.Setenv("DEV_AUTO_ANALYZE", "false")
	e.rt.Reload()
	const branch = "feature/shop-1-by-hand"
	gitT(t, e.remote, "checkout", "-q", "-b", branch)
	os.WriteFile(filepath.Join(e.remote, "mine.txt"), []byte("mine\n"), 0o644)
	gitT(t, e.remote, "add", ".")
	gitT(t, e.remote, "commit", "-qm", "my work")
	gitT(t, e.remote, "checkout", "-q", "develop")
	head := gitT(t, e.remote, "rev-parse", branch)
	e.openMRs, e.discussions = testMR, testThreads
	sync := func() *DevTask {
		t.Helper()
		if err := e.Sync(); err != nil {
			t.Fatal(err)
		}
		task, err := e.store.DevTask(1)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}

	task := sync()
	if task.Status != DevNew || task.ReviewOpen != 2 || task.OpenMR == nil || task.OpenMR.IID != 3 {
		t.Fatalf("after sync: %s open=%d mr=%+v", task.Status, task.ReviewOpen, task.OpenMR)
	}
	if err := e.CheckReview(1); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevFixes)
	if len(task.Fixes) != 2 || task.Fixes[0].Verdict != fixNeeded || task.Fixes[1].Verdict != fixNone || task.Fixes[0].File != "a.txt" {
		t.Fatalf("fixes = %+v", task.Fixes)
	}
	if task.Branch != branch || task.BaseSHA != head {
		t.Errorf("workspace: %s %s, want %s %s", task.Branch, task.BaseSHA, branch, head)
	}
	if got := gitT(t, task.WorktreeDir, "status", "--porcelain"); got != "" {
		t.Errorf("code changed before the approval: %s", got)
	}

	if err := e.ApproveFixes(1, DevFixInput{}); errKey(err) != "dev.err.noFixes" {
		t.Errorf("empty approval: %v", err)
	}
	if err := e.ApproveFixes(1, DevFixInput{Selected: []string{"f1"}, Notes: map[string]string{"f1": "call it y"}, Prompt: "be brief"}); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevReview)
	prompts, _ := os.ReadFile(os.Getenv("FAKE_LOG") + ".prompts")
	for _, want := range []string{"rename x", "call it y", "be brief", "> Ola: rename it"} {
		if !strings.Contains(string(prompts), want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(string(prompts), "### Fine") {
		t.Error("prompt contains a correction that was not selected")
	}
	if got := gitT(t, e.remote, "rev-parse", branch); got != head {
		t.Error("pushed before the approval")
	}

	// a commit of someone else that arrived meanwhile stays under the corrections
	gitT(t, e.remote, "checkout", "-q", branch)
	os.WriteFile(filepath.Join(e.remote, "other.txt"), []byte("other\n"), 0o644)
	gitT(t, e.remote, "add", ".")
	gitT(t, e.remote, "commit", "-qm", "other work")
	gitT(t, e.remote, "checkout", "-q", "develop")
	if err := e.Publish(1, DevPublish{Branch: "ignored", CommitMessage: "SHOP-1: after review"}); err != nil {
		t.Fatal(err)
	}
	task = e.wait(1, DevMR)
	if got := gitT(t, e.remote, "log", "--format=%s", "develop.."+branch); got != "SHOP-1: after review\nother work\nmy work" {
		t.Errorf("branch history:\n%s", got)
	}

	// dealt-with comments return only after a new reply
	if task = sync(); task.ReviewOpen != 0 || len(task.Fixes) != 0 {
		t.Errorf("handled comments are back: %d", task.ReviewOpen)
	}
	e.mu.Lock()
	e.discussions = strings.Replace(testThreads, `{"id":12,"body":"will do","author":{"id":5,"name":"Jan"}`, `{"id":20,"body":"still wrong","author":{"id":9,"name":"Ola"}`, 1)
	e.mu.Unlock()
	if task = sync(); task.ReviewOpen != 1 {
		t.Errorf("new reply not noticed: %d", task.ReviewOpen)
	}
	if err := e.CheckReview(1); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevFixes)
	if err := e.SkipFixes(1); err != nil {
		t.Fatal(err)
	}
	if task = sync(); task.Status != DevMR || task.ReviewOpen != 0 {
		t.Errorf("after skipping: %s %d", task.Status, task.ReviewOpen)
	}
}

// A conflict with a commit pushed meanwhile stops publishing and keeps the corrections.
func TestDevReviewConflict(t *testing.T) {
	e := newDevEnv(t)
	t.Setenv("DEV_AUTO_ANALYZE", "false")
	e.rt.Reload()
	const branch = "feature/shop-1-by-hand"
	gitT(t, e.remote, "branch", branch)
	e.openMRs, e.discussions = testMR, testThreads
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := e.CheckReview(1); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevFixes)
	if err := e.ApproveFixes(1, DevFixInput{Selected: []string{"f1"}}); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevReview)
	gitT(t, e.remote, "checkout", "-q", branch)
	os.WriteFile(filepath.Join(e.remote, "a.txt"), []byte("theirs\n"), 0o644)
	gitT(t, e.remote, "commit", "-qam", "theirs")
	head := gitT(t, e.remote, "rev-parse", "HEAD")
	gitT(t, e.remote, "checkout", "-q", "develop")
	for range 2 { // repeating gives the same result
		if err := e.Publish(1, DevPublish{CommitMessage: "x"}); err != nil {
			t.Fatal(err)
		}
		task := e.wait(1, DevReview)
		if task.Error == "" || gitT(t, e.remote, "rev-parse", branch) != head {
			t.Fatalf("conflict pushed or not reported: %q", task.Error)
		}
		if data, _ := os.ReadFile(filepath.Join(task.WorktreeDir, "a.txt")); !strings.Contains(string(data), "changed") {
			t.Errorf("corrections lost: %q", data)
		}
	}
}

func (e *devEnv) jira() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.jiraStatus == "" {
		return "In Progress"
	}
	return e.jiraStatus
}

// The Jira task moves to code review only when the pipeline of the pushed commit passes.
func TestDevMovesJiraAfterCI(t *testing.T) {
	e := newDevEnv(t)
	t.Setenv("DEV_AUTO_ANALYZE", "false")
	e.rt.Reload()
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	e.update(1, func(t *DevTask) error { t.Status = DevReady; return nil })
	if err := e.Approve(1, &DevInput{ProjectID: 7}); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevReview)
	publish := func() {
		t.Helper()
		if err := e.Publish(1, DevPublish{Branch: "feature/SHOP-1", CommitMessage: "c", MRTitle: "t"}); err != nil {
			t.Fatal(err)
		}
		e.wait(1, DevMR)
	}
	check := func(name, pipelines, state string, watch bool, moves int) {
		t.Helper()
		e.mu.Lock()
		e.pipelines = pipelines
		e.mu.Unlock()
		e.watchCI()
		task, _ := e.store.DevTask(1)
		if task.CIStatus != state || task.CIWatch != watch || len(e.moves) != moves {
			t.Errorf("%s: ci=%s watch=%v moves=%v error=%q", name, task.CIStatus, task.CIWatch, e.moves, task.Error)
		}
	}
	publish()
	check("no pipeline yet", ``, ciWaiting, true, 0)
	check("running", `{"id":10,"sha":"HEAD","ref":"mr","status":"running"}`, ciWaiting, true, 0)
	check("manual", `{"id":10,"sha":"HEAD","ref":"mr","status":"manual"}`, ciManual, true, 0)
	check("failed", `{"id":10,"sha":"HEAD","ref":"mr","status":"failed"}`, ciFailed, true, 0)
	check("one of two", `{"id":11,"sha":"HEAD","ref":"mr","status":"success"},{"id":10,"sha":"HEAD","ref":"branch","status":"running"}`, ciWaiting, true, 0)
	check("retry passed", `{"id":10,"sha":"HEAD","ref":"mr","status":"failed"},{"id":12,"sha":"HEAD","ref":"mr","status":"success"}`, ciPassed, false, 1)
	if task, _ := e.store.DevTask(1); e.moves[0] != `{"transition":{"id":"3"}}` || task.JiraStatus != "Codereview" {
		t.Errorf("move = %v, status %s", e.moves, task.JiraStatus)
	}

	// a correction: the success of the previous commit does not count
	e.mu.Lock()
	e.jiraStatus = "In Progress"
	e.mu.Unlock()
	if err := e.Revise(1, "more"); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevReview)
	publish()
	check("old pipeline", `{"id":12,"sha":"0ld","ref":"mr","status":"success"}`, ciWaiting, true, 1)
	e.mu.Lock()
	e.jiraStatus = "BLOCKED"
	e.mu.Unlock()
	check("other Jira status", `{"id":13,"sha":"HEAD","ref":"mr","status":"success"}`, ciPassed, false, 1)
}

func TestSameStatus(t *testing.T) {
	if !sameStatus("Code-review", "CODEREVIEW") || !sameStatus("Code Review", "codereview") || sameStatus("In Review", "Codereview") {
		t.Error("wrong comparison")
	}
}

// The regular code review starts after the push, but only when GitLab shows the pushed commit.
func TestDevReviewsMergeRequestAfterPush(t *testing.T) {
	e := newDevEnv(t)
	t.Setenv("DEV_AUTO_ANALYZE", "false")
	t.Setenv("REVIEW_ENGINE", "claude-code")
	t.Setenv("REVIEW_POST_TO_GITLAB", "false")
	e.rt.Reload()
	if err := e.Sync(); err != nil {
		t.Fatal(err)
	}
	e.update(1, func(t *DevTask) error { t.Status = DevReady; return nil })
	if err := e.Approve(1, &DevInput{ProjectID: 7}); err != nil {
		t.Fatal(err)
	}
	if task := e.wait(1, DevReview); task.AIReview != "" {
		t.Errorf("review requested before the push: %s", task.AIReview)
	}
	waitAI := func(state string) *DevTask {
		t.Helper()
		for range 400 {
			if task, _ := e.store.DevTask(1); task.AIReview == state {
				return task
			}
			time.Sleep(25 * time.Millisecond)
		}
		task, _ := e.store.DevTask(1)
		evs, _ := e.store.DevEvents(1, 0)
		t.Fatalf("ai review = %q, want %q; %v", task.AIReview, state, evs[len(evs)-1])
		return nil
	}
	publish := func() {
		t.Helper()
		if err := e.Publish(1, DevPublish{Branch: "feature/SHOP-1", CommitMessage: "c", MRTitle: "t"}); err != nil {
			t.Fatal(err)
		}
		e.wait(1, DevMR)
	}
	publish()
	e.mu.Lock()
	e.staleHead = "0ld"
	e.mu.Unlock()
	e.startPendingReviews()
	waitAI(aiPending)
	e.mu.Lock()
	e.staleHead = ""
	e.mu.Unlock()
	e.startPendingReviews()
	task := waitAI(aiDone)
	if task.AIVerdict != "approve_with_comments" || task.AIScore != 8 {
		t.Errorf("verdict = %q %d", task.AIVerdict, task.AIScore)
	}
	recs, _ := e.store.ReviewHistory(7, 3)
	if len(recs) != 1 || recs[0].SHA != task.PushedSHA {
		t.Errorf("stored reviews = %d", len(recs))
	}
	e.startPendingReviews() // one push, one review
	if recs, _ = e.store.ReviewHistory(7, 3); len(recs) != 1 {
		t.Errorf("reviewed again without a push")
	}

	// corrections are reviewed too; a failure is reported and does not affect the task
	if err := e.Revise(1, "more"); err != nil {
		t.Fatal(err)
	}
	e.wait(1, DevReview)
	publish()
	t.Setenv("FAKE_MODE", "badreview")
	e.startPendingReviews()
	if task = waitAI(aiFailed); task.Status != DevMR {
		t.Errorf("status = %s", task.Status)
	}
}
