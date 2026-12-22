# Jira tasks: from issue to merge request

The app can work on Jira tasks assigned to you with the Claude Code agent. You approve twice:
before any code is written, and before anything is committed, pushed or opened in GitLab.

Requirements: [Jira and GitLab](integrations.md) configured (the token needs the `api` scope and
permission to push branches), `git` and the `claude` CLI logged in. `REVIEW_ENGINE` does not matter.

## Flow

| Step | Status | What happens |
|---|---|---|
| 1. Analysis | *analyzing* | Every `DEV_POLL_MIN` minutes the app fetches tasks matching `DEV_JQL`. A read-only agent finds the repository, reads the code and prepares a plan |
| 2. Your approval | *information needed* | The repository is not clear or the agent has questions. Answer them, choose the repository, and send: the analysis runs again |
| | *waiting for approval* | Everything is known. Check the plan, add your own instructions if you want, and approve |
| 3. Writing code | *writing code* | The agent edits a local copy of the repository. The log shows each step; **Stop** interrupts it |
| 4. Code check | *code to check* | See the summary, verification and diff. Ask for corrections as many times as you need, or edit the branch, commit message and MR text |
| 5. MR | *MR created* | After the second approval the app commits, pushes the branch and opens the MR assigned to you. You can still send corrections, e.g. after a code review; they become another commit in the same MR |
| 6. Done | *done* | **Mark as done** deletes the working directory of the task |

The list shows tasks in the Jira status `DEV_JIRA_STATUS` (*In Progress*); the filter switches to other
fetched statuses. Tasks the agent has already started stay visible regardless of the filter.
The *active sprint* label marks tasks of a sprint that is running now.

Open the view with the `</>` button in the sidebar; the badge counts tasks waiting for you.

## Good to know

- Every task gets its own directory (`REVIEW_WORKDIR/dev/<KEY>-<project id>`) with branch
  `feature/<KEY>` created from `develop`, so several tasks of one repository can run in parallel.
  A repository without `develop` reports an error; enter another base branch in the form.
- One task is done in one repository. Attachments of the issue are not read, only their names.
- The app never writes to Jira, never force-pushes, and refuses to push to a branch that already
  has other commits.
- By default the agent cannot run tests. Add commands to `DEV_COMMANDS`, e.g.
  `go test, npm test`. They execute repository code with your user account.
- When the agent is stopped, times out or the app restarts, changes made so far are kept for review.
- **Skip** deletes the local changes of a task. Finished and skipped tasks are not started again
  unless you use **Start over** / **Restore**.
- The automatic analysis uses your Claude limit. Turn it off with `DEV_AUTO_ANALYZE=false`.

Settings: [Configuration reference](configuration.md#jira-tasks). Permissions of the agent:
[Security](security.md#the-developing-agent).

## AI code review of the merge request

After every push you approve, the app runs its regular code review of the MR: same engine, settings,
history and publishing as the button in the MR view. It starts when GitLab shows the pushed commit. The
task shows the verdict with a link to the result. With `REVIEW_GITLAB_MODE=draft` the comments are drafts
visible only to you; after you submit them, **Check review** turns them into a list of corrections.
`DEV_AUTO_REVIEW=false` turns this off.

## CI/CD and the Jira status

After every push you approve, the app watches the pipelines of that commit (every 30 seconds). When they
pass, a task in `DEV_JIRA_STATUS` is moved to `DEV_JIRA_REVIEW_STATUS`; this also works after **Mark as
done**. This is the only thing the app changes in Jira.

- Failed, cancelled or waiting for a manual step: the task stays; the pipeline is still watched, so a
  successful retry moves it.
- No pipeline within 10 minutes, or the MR is closed first: the task is not moved and the log says so.
- A task in any other Jira status (e.g. *BLOCKED*, *READY TO TEST*) is never moved.

The Jira token needs the *Transition issues* permission. `DEV_MOVE_JIRA=false` turns this off.

## Review comments

Together with Jira the app reads unresolved threads of your open merge requests (created by the owner of
the GitLab token) whose branch or title contains the task key, also those opened by hand. A task with
comments moves to the top of the list whatever its Jira status is.

1. **Check review** starts a read-only agent. For each comment it proposes: *to fix*, *no change* (with the
   reason) or *your decision* (with a question).
2. You select what to correct, answer, and may add your own instructions. Nothing changes before
   **Approve and correct the code**. **Change nothing** closes the comments in the app.
3. The code and diff wait for the usual approval; then the corrections become a new commit in the same MR.
   If someone pushed to the branch meanwhile, the commit is put on top; a conflict stops the push.

The app does not reply to or resolve threads in GitLab. A comment already dealt with returns only when
someone else replies in its thread. With `DEV_AUTO_ANALYZE=true` step 1 starts by itself.
