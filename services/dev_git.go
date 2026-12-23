package services

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"codereviewAI/services/i18n"
)

const (
	devDiffMaxFile  = 200_000   // characters of one file diff sent to the panel
	devDiffMaxTotal = 2_000_000 // characters of the whole diff
)

// Config overrides for git commands run in a worktree edited by the agent: no hooks,
// no user-specific diff format, no interactive signing.
var devGitConfig = []string{
	"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.quotePath=false", "-c", "commit.gpgsign=false",
}

func (m *RepoManager) devDir(key string) (string, error) {
	base, err := filepath.Abs(m.baseDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "dev", fmt.Sprintf("%s-%d", key, m.gitlab.projectID)), nil
}

// inDir runs git in a development worktree after checking that it still belongs to our clone.
func (m *RepoManager) inDir(ctx context.Context, auth bool, dir string, args ...string) (string, error) {
	link, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return "", i18n.Errorf("dev.err.noWorktree")
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(string(link), "gitdir:"))
	bare, _ := filepath.Abs(m.bareDir())
	if realPath(filepath.Dir(filepath.Dir(gitDir))) != realPath(bare) {
		return "", fmt.Errorf("unexpected git directory %s", gitDir)
	}
	full := append([]string{"-C", dir}, devGitConfig...)
	return m.git(ctx, auth, append(full, args...)...)
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// PrepareDevWorktree returns the worktree of a task and its base commit. A worktree that already
// contains changes is kept; otherwise a fresh one is created with branch t.Branch starting at the
// current target branch. Every task has its own directory, so tasks of one repository can run in parallel.
func (m *RepoManager) PrepareDevWorktree(ctx context.Context, t *DevTask) (dir, base string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if dir, err = m.devDir(t.IssueKey); err != nil {
		return "", "", err
	}
	if m.devChangesKept(ctx, t) {
		return dir, t.BaseSHA, nil
	}
	if err := m.ensureClone(ctx); err != nil {
		return "", "", err
	}
	bare := m.bareDir()
	ref := "refs/heads/" + t.TargetBranch
	remote, err := m.git(ctx, true, "ls-remote", m.cloneURL, ref)
	if err != nil {
		return "", "", err
	}
	if remote == "" {
		return "", "", i18n.Errorf("dev.err.noBaseBranch", t.TargetBranch, t.ProjectPath)
	}
	if _, err := m.git(ctx, true, "--git-dir", bare, "fetch", "--no-tags", "--force", m.cloneURL, "+"+ref+":"+ref); err != nil {
		return "", "", err
	}
	if base, err = m.git(ctx, false, "--git-dir", bare, "rev-parse", ref+"^{commit}"); err != nil {
		return "", "", err
	}
	if t.MRIID != 0 || t.continues() { // continue from the current state of the branch
		if base, err = m.fetchHead(ctx, t.Branch); err != nil {
			return "", "", err
		}
		t.PushedSHA = base
	}
	m.removeWorktree(dir)
	if _, err := m.git(ctx, false, "--git-dir", bare, "worktree", "add", "--no-track", "-B", t.Branch, dir, base); err != nil {
		return "", "", err
	}
	return dir, base, nil
}

// devChangesKept tells that the worktree of a task contains changes that were not pushed yet.
func (m *RepoManager) devChangesKept(ctx context.Context, t *DevTask) bool {
	dir, err := m.devDir(t.IssueKey)
	start := t.BaseSHA
	if t.MRIID != 0 { // only changes that are not in the merge request yet
		start = t.PushedSHA
	}
	return err == nil && t.WorktreeDir == dir && start != "" && m.hasDevChanges(ctx, dir, start)
}

// fetchHead downloads a branch and returns its commit; local branches stay unchanged because
// one may be checked out in a worktree. The caller must hold m.mu.
func (m *RepoManager) fetchHead(ctx context.Context, branch string) (string, error) {
	if _, err := m.git(ctx, true, "--git-dir", m.bareDir(), "fetch", "--no-tags", m.cloneURL, "refs/heads/"+branch); err != nil {
		return "", err
	}
	return m.git(ctx, false, "--git-dir", m.bareDir(), "rev-parse", "FETCH_HEAD^{commit}")
}

// removeWorktree deletes a worktree if it exists. The caller must hold m.mu.
func (m *RepoManager) removeWorktree(dir string) {
	bg := context.Background()
	if _, err := os.Stat(dir); err == nil {
		if _, err := m.git(bg, false, "--git-dir", m.bareDir(), "worktree", "remove", "--force", dir); err != nil {
			_ = os.RemoveAll(dir)
		}
	}
	_, _ = m.git(bg, false, "--git-dir", m.bareDir(), "worktree", "prune")
}

// RemoveDevWorktree deletes the local copy of a task together with uncommitted changes.
func (m *RepoManager) RemoveDevWorktree(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if dir, err := m.devDir(key); err == nil {
		m.removeWorktree(dir)
	}
}

func (m *RepoManager) hasDevChanges(ctx context.Context, dir, base string) bool {
	status, err := m.inDir(ctx, false, dir, "status", "--porcelain")
	if err != nil {
		return false
	}
	head, err := m.inDir(ctx, false, dir, "rev-parse", "HEAD")
	return err == nil && (status != "" || head != base)
}

// DevDiff returns all changes of a task relative to its base commit, including new files.
func (m *RepoManager) DevDiff(ctx context.Context, dir, base string) ([]Diff, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.inDir(ctx, false, dir, "add", "-A"); err != nil {
		return nil, err
	}
	out, err := m.inDir(ctx, false, dir, "diff", "--cached", "--no-color", "--no-ext-diff", "--no-textconv", "-M",
		"--src-prefix=a/", "--dst-prefix=b/", base)
	if err != nil {
		return nil, err
	}
	return splitGitDiff(out), nil
}

// splitGitDiff splits `git diff` output into the per-file form used by the GitLab API
// (hunks only, without file headers).
func splitGitDiff(out string) []Diff {
	diffs := []Diff{}
	total := 0
	for _, part := range strings.Split("\n"+out, "\ndiff --git ") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		header, hunks := part, ""
		if i := strings.Index(part, "\n@@ "); i >= 0 {
			header, hunks = part[:i], part[i+1:]
		}
		var d Diff
		for i, line := range strings.Split(header, "\n") {
			unquote := func(prefix string) string { return strings.Trim(strings.TrimPrefix(line, prefix), "\"\t") }
			switch {
			case i == 0: // a/path b/path - the same path unless renamed
				names := strings.ReplaceAll(line, `"`, "")
				if half := len(names) / 2; half > 2 {
					d.OldPath = strings.TrimPrefix(names[:half], "a/")
					d.NewPath = d.OldPath
				}
			case strings.HasPrefix(line, "rename from "):
				d.OldPath, d.RenamedFile = unquote("rename from "), true
			case strings.HasPrefix(line, "rename to "):
				d.NewPath = unquote("rename to ")
			case strings.HasPrefix(line, "new file mode"):
				d.NewFile = true
			case strings.HasPrefix(line, "deleted file mode"):
				d.DeletedFile = true
			}
		}
		if total >= devDiffMaxTotal {
			hunks = ""
		}
		if len(hunks) > devDiffMaxFile {
			hunks = hunks[:strings.LastIndex(hunks[:devDiffMaxFile], "\n")+1] + "@@ … @@ (diff truncated)"
		}
		total += len(hunks)
		d.Diff = hunks
		diffs = append(diffs, d)
	}
	return diffs
}

// CommitAndPush puts all changes of a task in one commit on top of the last pushed one (or the
// base) and pushes it to branch. It never force-pushes and never writes to a branch that has
// commits from someone else.
func (m *RepoManager) CommitAndPush(ctx context.Context, t *DevTask, author *GitLabUser) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t.Branch == t.TargetBranch {
		return "", i18n.Errorf("dev.err.branchTarget", t.TargetBranch)
	}
	if _, err := m.git(ctx, false, "check-ref-format", "--branch", t.Branch); err != nil || strings.HasPrefix(t.Branch, "-") {
		return "", i18n.Errorf("dev.err.branch", t.Branch)
	}
	if err := m.ensureClone(ctx); err != nil { // sets cloneURL after a restart
		return "", err
	}
	ref := "refs/heads/" + t.Branch
	remote, err := m.git(ctx, true, "ls-remote", m.cloneURL, ref)
	if err != nil {
		return "", err
	}
	remoteSHA, _, _ := strings.Cut(remote, "\t")
	moved := remoteSHA != "" && remoteSHA != t.PushedSHA
	if moved && t.MRIID == 0 && !t.continues() {
		return "", i18n.Errorf("dev.err.branchExists", t.Branch)
	}

	// the user may have changed the branch name; files and index stay as they are
	if _, err := m.inDir(ctx, false, t.WorktreeDir, "checkout", "-q", "-B", t.Branch); err != nil {
		return "", err
	}
	parent := t.BaseSHA
	if t.PushedSHA != "" {
		parent = t.PushedSHA
	}
	if _, err := m.inDir(ctx, false, t.WorktreeDir, "reset", "--soft", parent); err != nil {
		return "", err
	}
	if _, err := m.inDir(ctx, false, t.WorktreeDir, "add", "-A"); err != nil {
		return "", err
	}
	changed, err := m.inDir(ctx, false, t.WorktreeDir, "diff", "--cached", "--name-only", parent)
	if err != nil {
		return "", err
	}
	if changed == "" && t.PushedSHA == "" {
		return "", i18n.Errorf("dev.err.noChanges")
	}
	if changed != "" {
		if _, err := m.inDir(ctx, false, t.WorktreeDir, "-c", "user.name="+author.Name, "-c", "user.email="+author.Email,
			"commit", "--no-verify", "-m", t.CommitMessage); err != nil {
			return "", err
		}
	}
	head, err := m.inDir(ctx, false, t.WorktreeDir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	own := head
	if moved && changed != "" { // someone pushed to the merge request meanwhile: put our commit on top
		onto, err := m.fetchHead(ctx, t.Branch)
		if err != nil {
			return "", err
		}
		if _, err := m.inDir(ctx, false, t.WorktreeDir, "-c", "user.name="+author.Name, "-c", "user.email="+author.Email,
			"rebase", "--onto", onto, parent); err != nil {
			_, _ = m.inDir(ctx, false, t.WorktreeDir, "rebase", "--abort")
			return "", i18n.Errorf("dev.err.branchMoved", t.Branch, t.WorktreeDir)
		}
		if head, err = m.inDir(ctx, false, t.WorktreeDir, "rev-parse", "HEAD"); err != nil {
			return "", err
		}
	}
	if _, err := m.inDir(ctx, true, t.WorktreeDir, "push", m.cloneURL, head+":"+ref); err != nil {
		if head != own { // a repeated attempt starts from our own commit again
			_, _ = m.inDir(context.Background(), false, t.WorktreeDir, "reset", "-q", "--hard", own)
		}
		return "", err
	}
	return head, nil
}
