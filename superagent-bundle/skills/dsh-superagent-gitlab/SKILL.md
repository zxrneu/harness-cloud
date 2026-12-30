---
name: dsh-superagent-gitlab
description: Read GitLab issues, merge requests, discussions and notes using glab.
---

Workers use orchestrator_read for GitLab repository context when needed: gitlab/issues/<iid> or gitlab/merge_requests/<iid> for the description; gitlab/issues/<iid>/notes/1 or gitlab/merge_requests/<iid>/notes/1 for comments; gitlab/merge_requests/<iid>/discussions/1 for review discussions. A page holds 20 entries and names next_resource while another may follow. Follow next_offset to finish the current response; offset 0 reads afresh, later offsets the same snapshot. Reading does not create tickets or send replies.

Before substantial work on a new human request or MR discussion comment, call `orchestrator_ack` with its original trigger ID and a brief request-specific `text`, even within an existing ticket; the host replies once in that source thread. Do not acknowledge bots.

For GitLab CLI operations beyond `orchestrator_read`, use `glab` (configured with `$DSH_SUPERAGENT_GITLAB_HOST` and `$DSH_SUPERAGENT_GITLAB_PROJECT` from the execution environment section). Push branches to the configured GitLab remote and open or update Merge Requests with `glab mr create` / `glab api`.

Immediately after creating or adopting a ticket Merge Request, call `orchestrator_report` with `state: progress` and `mr_number` set to the MR IID; do not wait for pipeline completion or handoff. Worker reports still go to the orchestrator for concise source-conversation delivery.
