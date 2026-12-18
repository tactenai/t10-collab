---
title: "Code host events"
audience: consumer
kind: design
status: current
summary: "How a work group connects GitHub: the hooks an owner adds, how collab checks and keeps each delivery, which items a pull request event finds, and the workflow moves merged, checks_failed and closed make."
---

# Code host events

Status: built, December 18, 2026 (workspace change `add-code-host-events`). A work group connects its code host, so a pull request merged on GitHub passes the stage that waits for it, and a check that fails sends the item back, with nobody typing it into t10. Collab only listens: it holds no GitHub token and calls nothing.

## Hooks

A work group owner adds a **hook**: `POST /v1/work-groups/{id}/code-hooks` with `{"provider": "github", "name": "payments-api"}`. The answer carries:

- `id`, such as `hk_3fa9…`, 32 hex characters after `hk_`, unguessable and unique across tenants;
- `path`, `/hooks/v1/code/{id}`, which Workbench serves at its public address;
- `secret`, shown in this answer only.

The owner pastes the payload URL (Workbench's public address followed by `path`) and the secret into the repository's or organization's webhook settings on GitHub, content type `application/json`, and picks the events **Pull requests**, **Check suites** and **Check runs**.

- Only owners add, list and remove hooks; a plain member gets `403`, and someone not on the work group `404`.
- A work group has at most 5 hooks: a sixth answers `400 too_many_hooks`.
- `GET` lists the hooks, without secrets, each with its last 10 deliveries: time, event, pull request and outcome.
- `DELETE /v1/work-groups/{id}/code-hooks/{hook}` removes one. Deliveries to it then answer `404`.
- Adding and removing are kept in the work group's history, as `work_group.code_hook_added` and `work_group.code_hook_removed`.
- A hook belongs to the work group, not to whoever added it: it keeps working when they stop being an owner, and its moves are the hook's, not theirs.

A hook's secret is never stored. It's derived: `hex(HMAC-SHA256(CODE_HOOK_KEY, tenant_id + ":" + hook_id))`. To change one hook's secret, add a new hook and remove the old one.

## Deliveries

GitHub posts each event to `POST /hooks/v1/code/{hook}`, which takes no bearer token. In order:

1. A body over 5 MB answers `413`.
2. An unknown or removed hook, or one whose work group is archived or gone, answers `404`.
3. `X-Hub-Signature-256` must be the HMAC-SHA256 of the exact body under the hook's secret, compared in constant time, or the answer is `401`.
4. More than 60 deliveries a minute to one hook answer `429`; GitHub retries.
5. `ping` answers `200`. An event collab doesn't read answers `202` and changes nothing.
6. A delivery whose `X-GitHub-Delivery` was already taken answers `200` with `repeated` and changes nothing.

Nothing is read from the body, and nothing is recorded, before the signature holds.

## Events and their effects

Collab reads three GitHub events:

| GitHub event | Read as |
| --- | --- |
| `pull_request` closed, merged | `merged` |
| `pull_request` closed, not merged | `closed` |
| `pull_request` opened, reopened, synchronize | The pull request's latest commit, kept for stale checks; moves nothing |
| `check_suite` or `check_run` completed with `failure` or `timed_out` | `checks_failed`, for each pull request it names |

Any other action or conclusion, such as a check that passed, is taken and moves nothing (outcome `ignored`).

A workflow stage takes the events named in its `code_events` (see [workflows.md](workflows.md)). Each event has one fixed effect:

| Event | Effect at a stage that takes it |
| --- | --- |
| `merged` | `pass`, with no output |
| `checks_failed` | `changes`: back to the stage's "on changes" stage, a round more, with the check's name and link as the note |
| `closed` | The item goes to the lead, off the workflow, reason `pull_request_closed` |

Saving a workflow answers `400 invalid_workflow` where a stage couldn't make its move:

- a stage taking `merged` has required outputs, `approvals` or `pass_if`, or two or more ways that aren't checked (at a checked split, the pass is decided with no output, so only `item.priority` conditions or the fallback apply);
- a stage taking `checks_failed` has no "on changes" stage;
- an event isn't one of the three, or is named twice.

A stage saved without `code_events` takes none, so a work group with no hook moves as before.

## Which items move

An event is about one pull request, by its web address. Collab finds the open items on the **hook's own work group** that link that address, compared without a trailing slash, query or fragment, and with the host in any case. A stage's `pull_request` link output already joins the item's links, so the Build stage's pass is enough.

Each such item whose stage takes the event moves; the others stay. One pull request linked from several items moves each of them. An item on another work group never moves, even if it links the same pull request.

**Stale checks.** Collab keeps each pull request's latest head commit from `opened`, `reopened` and `synchronize`. A failed check on any other commit moves nothing, with outcome `stale_commit`. When no head is known yet, for a hook added while a pull request was open, the failure counts: better than missing one.

## How a move is recorded

A code host move is a workflow move like a person's:

- its hand-off has `by` the hook's ID and `source` `code_host` (a person's or an agent's reads `person` or `agent`);
- `workflow.moved`'s detail carries `source`, `hook_id`, `delivery_id` and `code_event`;
- the next holder is told and woken as for any move, and the move resets the item's agent hops, as workflow moves do;
- the brief shows such a hand-off with `by_kind` `code_host`, and a stage's `code_events` with what each does, so an agent at Review knows a failing check will send the item back without it.

## What is kept

Each taken delivery is kept for 7 days: its ID, event, pull request address, outcome (`moved`, `no_item`, `no_stage`, `stale_commit` or `ignored`) and the items it moved. Each pull request's head commit is kept until 90 days without a new one. The sweep prunes both. The payload itself is never stored or logged: only the fields above are read out of it.

## Setting up

Collab reads the key every secret is derived from as `CODE_HOOK_KEY`, which t10-deploy makes as the core module's `collab_code_hooks` secret. Without it, the hook routes answer `503 code_hooks_off`.

**Rotating the key breaks every hook.** Every secret changes with it, so every delivery answers `401` until each work group's owners add their hooks again and paste the new secrets into GitHub. Rotate it only on a new deployment, or when every hook must go.

Workbench carries deliveries from its public address to collab unchanged; see Workbench's `docs/design.md`.

## Not now

- `checks_passed` passing a stage. Knowing that every required check passed takes a call to GitHub with a token.
- GitLab, Bitbucket and a generic signed format.
- Reviews on GitHub as approvals.
- Opening items from issues.
