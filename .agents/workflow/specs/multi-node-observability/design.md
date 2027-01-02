# Multi-node, team, and org observability

**Spec ID**: multi-node-observability
**KG Briefing**: none generated. Grounded in a maintainer design discussion (2026-12-29 and 30) and a
read of the shipped dashboard, ingest, and config-authority contracts.
**Status**: draft. Decisions marked *(maintainer-confirmed)* were agreed in that discussion; the
rest are proposed and open to review.

## Problem Statement

Iteration telemetry assumes one writer on one machine, publishing one project to one backend.
Each assumption fails once a second node, a teammate, or a CI runner contributes:

- **Iteration numbers are not identities.** Each checkout numbers its own iterations from the
  highest it can see. In this repository, 12 of the 76 numbers found across all refs and local
  worktrees are used for more than one plan/task pair (some may be rewrites of one record).
  Archiving the highest-numbered iterations also lets their numbers be issued again.
- **The remote read model can hide work.** Records with the same project, plan, task, and number
  are treated as versions of one iteration, so two nodes producing the same key show as one.
- **The latest score wins, not the best-supported one.** Versions are ranked by time, then by
  ingest order. A node that lacks the original transcript can rescore an iteration with less
  evidence and replace a better score.
- **Contributions are unattributed.** Ingest records tool version, OS, and runtime, but neither a
  node nor a person.
- **No node can rebuild the whole.** "Wipe the remote and resync from local" holds only when one
  machine has everything. Score sidecars are not committed, so git does not carry them either.
- **Location is treated as state.** Archiving moves records out of the directory the dashboard
  reads, so finished work disappears from it.
- **Publishing cannot be governed.** Each repository names its own endpoint, organization config
  is not consulted, and nothing limits where an organization's data may go.

## Goals

- Any number of nodes can contribute to one project without collisions, lost records, or
  coordination between them.
- A team or organization has one dashboard across all its projects.
- Each event goes only to backends that its source project's owner allows.
- The dashboard supports improving the process: see a trend, review a run, record a finding, change
  a skill, rule, or prompt, and compare results before and after.
- The same dashboard shows the work itself: plans, tasks, specs, how they connect, and which parts of
  the code they touch.
- A single user on one machine needs no backend, account, or network.

## Decisions

### D1 — Iterations are identified by ID; the number is retired *(maintainer-confirmed)*

Every iteration gets a globally unique ID when it is opened. Lookups, scores, labels, links, and
exported files use it. Every node has a random, persistent node ID that is not derived from its
hostname.

New iterations get no number. People see the task, the time, and a short form of the ID. Within a
task, attempts are shown in order ("attempt 2 of 3"). That position is worked out when displayed and
never stored, because an attempt arriving late from another node can change it.

Anything that used the number for order uses the events instead. In particular, an iteration's token
count starts from the previous checkpoint in the same session, not from the previous number, which
may belong to another session.

Imported records keep their old number as a searchable attribute. An old link by number opens the
iteration when the number is unambiguous, and lists the candidates when it is not.

*Rejected:* keeping the number as a label (it repeats across nodes, so people would still quote an
ambiguous reference); a central number allocator (needs a network and a single authority); numbering
per node (two parts to an identity that people will still shorten to the number).

### D2 — Telemetry is an append-only event log per node

Opening an iteration, recording a role's block, scoring, labeling, recording a finding, and
archiving are events. An event has a unique ID, its iteration and node, and a per-node sequence
number that exposes gaps. Events are never edited. The state of an iteration is computed from its
events, and combining nodes is a union by event ID, independent of arrival order.

Archiving is therefore an event. Moving files no longer changes what the dashboard shows.

*Rejected:* one shared index over iteration files (fixes archiving on one machine, but still assumes
one writer and still depends on file location); merging per-iteration files (concurrent writers
conflict).

### D3 — The local log lives outside the working tree, keyed by project identity

All worktrees and clones of a project on one node append to the same log, so pruning a worktree
cannot lose unsent events. It is keyed by the project's explicit identity. A project without one is
keyed by checkout path and stays local, because its events could not be attributed safely.

A local queryable projection serves the dashboard and can be deleted and rebuilt from the log. The
per-iteration file remains as a readable export, not a source of truth.

Delivery state is a position in the log per destination. This replaces the per-worktree outbox.

### D4 — A backend is the permanent record for teams and orgs *(maintainer-confirmed)*

| Setup | Permanent record | Backend |
|---|---|---|
| One user, one node | The node's log | Not needed |
| One user, several nodes | The backend, when configured | Recommended |
| Team or org | The backend | Required |

The backend stores accepted events durably before acknowledging them. Its queryable tables are a
projection that can be rebuilt from those events. This ends the guarantee that a wiped backend can
be restored from local files, so event storage needs its own backup and export.

### D5 — One deployment serves all of an org's projects *(maintainer-confirmed)*

A deployment holds a registry of the projects it accepts, replacing the single project fixed at
deploy time. Writes stay serialized per project. An event for an unregistered project is held on the
node and reported, not permanently rejected, so registering the project later recovers it.

### D6 — The source project decides the route, never the node *(maintainer-confirmed)*

1. A project governed by a team or org publishes to that org's backend.
2. Otherwise it publishes to the user's personal backend, but only if it matches a project pattern
   the user listed for that backend.
3. Otherwise it stays local.

A failure or refusal never falls through to the next rule. A repository that names a backend this
node has not approved stays local; it does not fall through to the personal backend either.

The project and its allowed destinations are recorded on the event when it is created. Switching
branches, editing config, or moving a worktree cannot reroute it.

An iteration belongs to the project it was recorded in. When one session spans projects, each
iteration follows its own project, and only the node's local dashboard is certain to show them all.

### D7 — One primary, optional mirrors

A project has one primary backend. Labels, findings, and other edits are accepted only there.
Mirrors are one-way copies with independent delivery, so a failing mirror delays nothing else.

Each mirror has a content level:

- **Metrics:** opaque IDs, times, scores, signal values, token counts, change sizes, harness, model,
  and fixed-list outcomes such as pass, fail, accept, and reject. Project, plan, and task names are
  replaced with opaque IDs.
- **Full:** everything, including summaries, reviewer notes, names, and commit references.

The metrics level is an allowlist. A field added later counts as full until it is classified.
A new mirror starts from the moment it is added; sending earlier events is a separate, explicit
action.

### D8 — Org policy limits destinations; the default is no mirrors *(maintainer-confirmed)*

Policy sets the required primary, the backends allowed as mirrors, and each mirror's content level.
For governed projects the default is the required primary and no mirrors. Teams may tighten org
policy but not loosen it; repositories and users choose only from what remains.

Policy is checked when an event is created and again before every send. A later check can remove
destinations from an event but never add one.

### D9 — Policy is held by the node, not supplied by the repository

A node receives policy when it joins an org, over an authenticated channel, and matches it to
projects by identity pattern. If policy arrived only through a repository's config inheritance,
deleting one line would lift it.

The record that a pattern is governed does not expire. The rules themselves do, and must be renewed.
If a governed project's rules are missing or expired, its events wait on the node.

This reuses the existing authority order (org over team over repo over user). It depends on
establishing org-level trust, which the config model currently defers.

### D10 — Credentials are bound to one backend; the server assigns the actor

A credential is sent only to the origin it was issued for. Each node has its own credential, limited
to an org, a set of projects, and either writing events or reading results. The backend derives the
actor from the credential. A name supplied by the client is never treated as identity.

### D11 — Score selection prefers evidence over recency

All score versions are kept. The displayed one is chosen by, in order:

1. the newest rubric version;
2. the largest share of rubric weight backed by signals that were present;
3. the latest computation time;
4. the event ID, so every node selects the same version.

Trends compare scores only within one rubric version.

### D12 — Team and org groupings are resolved, not stamped

Events carry facts: project, node, actor, session, plan, and task. Team and org come from dated
membership and ownership records, using what was in effect when the event occurred. Projects have
aliases, because repositories are renamed and change owners.

The default hierarchy is org, team, project, plan, task. Actor, node, harness, and model are
filters. Session is not a level in it: 79 of 93 distinct iterations in this repository have no
session ID.

### D13 — Every iteration records the process version it ran under

Each iteration records a fingerprint of the resolved skills, rules, prompts, hooks, and execution
profile, along with harness and model versions. Without it, a change in results cannot be linked to
a change in process, and it cannot be reconstructed later.

A finding can reference the runs that prompted it and the change made in response. Comparisons group
runs by fingerprint, state the number of runs on each side, and do not claim an effect when either
side is too small.

### D14 — Per-person results are for review, not ranking

People see their own trend against their own baseline. Reviewers can open individual runs in projects
they are assigned to. Team and org views show totals. No view or API response sorts, ranks, or
exports people by score, and the server enforces this rather than the interface.

### D15 — Full iteration records are no longer committed by default

Anyone who can read a repository or its forks can read committed records, whatever backend policy
says. New records stay in the local log, and workflow commands stop adding them to commits. A
project may opt back in unless its org forbids it.

Records already committed stay in history. They are shared already, and rewriting history to remove
them is not worth the disruption. They are imported as legacy events (see requirement 12).

### D16 — The task is the main unit; iterations are its attempts *(maintainer-confirmed)*

An iteration shows what an agent did. Whether the work succeeded is recorded against the task: its
checks, reviews, handoffs, and pull request. The dashboard therefore leads with tasks and shows
iterations as the attempts within them. Its central question is which kinds of task, model, and
process version produce work that is accepted the first time, and at what cost.

A task gets a unique ID when it is created. Its name is a label, so renaming it keeps its history.
Work with no task is still recorded and shown as unassigned.

*Rejected:* the iteration as the main unit (hides rework across attempts); the session as the main
unit (often missing, and one session can cover several tasks).

### D17 — The log carries outcomes as well as iterations *(maintainer-confirmed)*

The first version adds four sources, each as events linked to a task and, where known, an iteration:

| Source | What it answers |
|---|---|
| Verification results | Which checks fail, and how often |
| Review decisions | Which gates reject work, and why |
| Delegation, merge-back, and closeout | Cycle time, rework, and acceptance |
| Pull request and CI events | Whether independent checks agree with the agent's own claims |

Outcomes are shown beside the score and do not change it. Using one as a scoring signal requires a
new rubric version.

Raw transcripts, prompts, diffs, and tool output stay on the node that produced them. Events carry
only a reference and the numbers derived from them.

### D18 — Retention is configurable *(maintainer-confirmed; details proposed)*

Retention is set separately for each kind of data:

| Kind | Contents |
|---|---|
| Full content | Summaries, reviewer notes, names, commit references, work items, documents, and the code map (D19) |
| Metrics | The fields in the metrics level (D7) |
| Totals | Per-period totals that identify no run or person |

Each kind is kept for a set time or indefinitely. When full content expires, the run stays in trends
with its metrics only. When metrics expire, only totals remain.

An org sets the shortest and longest allowed time for each kind. Teams and projects choose within
that range. A user with no org sets their own. **With no policy, nothing is deleted**, and a new or
shorter policy shows what it would remove before it takes effect.

Runs referenced by an open finding are kept until the finding is closed, but never past the org's
longest allowed time.

A node may have a shorter policy for its own log. It never removes an event that its primary backend
has not yet acknowledged.

Expiry removes an event's content but keeps its ID and a record that it expired. This is the one
exception to events being permanent (D2). Without that record, a node still holding the original
would send it again.

*Rejected:* one duration for everything (it forces a choice between losing trends and keeping
sensitive text); deleting whole events (a later sync would restore them).

### D19 — One dashboard shows the work, its results, and the code it touches *(direction maintainer-confirmed; details proposed)*

Work and results are one connected graph with one dashboard, one API, and one deployment. It shows
the same active state as the CLI and the project files, in three views:

| View | What it shows |
|---|---|
| Detail | A plan, task, spec, or proposal: its text, status, dependencies, attempts, and outcomes |
| Graph | How items connect, from proposal to spec, plan, task, attempt, and outcome, with the decisions and lessons attached to them |
| Architecture map | The parts of the code and how they depend on each other, annotated with the specs, active tasks, results, and knowledge that touch each part |

The map's structure comes from the code graph. A task is placed on it by the files it declares it
will change, and an attempt by the files it did change. Work that declares no files is listed beside
the map, never guessed onto it.

Knowledge means decisions, lessons, and other knowledge-graph notes. The graph store can already link
a note to code, but nothing creates those links routinely, so this view needs a linking step. A link
is either recorded by a person or agent, or proposed because the note names a file. Proposed links are
shown as proposed until someone confirms them. A note with no link to code appears in the graph view
only.

**Only one thing stays separate: how each kind of data is written.** Results are events that are
added and never changed. Task state changes in place, so it needs conflict checks, and its authority
remains the project's work-tracking backend. The dashboard reads that authority directly when it can:
project files and the state ref on a user's own machine, or a work-tracking backend hosted in the same
deployment. Otherwise nodes publish read-only copies.

Each copy records the revision it came from. The newest revision in the authority wins, not the latest
to arrive, and the dashboard shows how old a copy is. Copies never decide which work is eligible. A
future action in the dashboard, such as changing a task's status, goes through the work-tracking
backend like any other client. Whether one deployment uses one database or several is an
implementation choice, not part of this contract.

Work items, documents, and the code map are full content (D7, D18), so metrics-only mirrors never
receive them. They follow their project's route (D6). Proposals kept in a user's private config are
not published. A published item that came from one says only that a private source exists.

A user's knowledge graph can cover several projects. Only notes assigned to a project are published,
and only to that project's route. An unassigned note stays on the node and is reported as unassigned.

Views ship in the order above. Each is useful without the next.

*Rejected:* a separate dashboard for work items (splits a task from its results, which is the
connection this spec exists to show); storing task state as observability events (two nodes could both
claim a task, because an append-only log has no conflict check); looking items up in git when
displayed (fails for anyone without access to the repository, and for work since archived).

## Requirements

1. Two nodes that each open an iteration for the same plan and task while offline both appear in
   full after syncing.
2. Delivering events twice, late, or out of order gives the same result as delivering them once in
   order.
3. Archiving a plan changes no iteration's visibility, score, labels, or links.
4. Removing a worktree with undelivered events loses none of them.
5. An event is acknowledged only after it is stored durably. A failed publish never changes the
   result of the local command that caused it.
6. For each destination, status output shows whether it is allowed, which rule decided that, how many
   events are waiting, and the last error.
7. An event for a governed project never reaches a backend that policy does not allow, including when
   the repository's own config names one.
8. When policy removes a destination, undelivered events for it are not sent. Events already
   delivered are listed, because they cannot be recalled.
9. A credential that can only write events cannot read results, and cannot write to projects outside
   its scope.
10. Processing one event costs work proportional to the iteration and session it touches, not to the
    size of the project.
11. A short-lived node, such as a CI job, tries to deliver everything before it exits and reports any
    events it could not deliver.
12. Importing an existing record gives the same ID on every node, so several nodes can import the same
    committed history without duplicates. Imported records are marked as legacy. Where old numbers
    are ambiguous they stay ambiguous; the import does not guess.
13. During the transition, a backend accepts both the current and the new event format, and a client
    sends only what its backend supports.
14. Several nodes reporting the same pull request or CI event produce one event, because its ID is
    derived from the external system's own identifiers.
15. A task's view includes every attempt from every node, including rejected and abandoned ones, and
    token totals per accepted task include all of them.
16. A missing outcome is shown as unknown. It is never counted as a pass or a failure.
17. Expired content is not restored by a later sync, import, or projection rebuild.
18. Expiry reaches the primary backend and every mirror. A mirror that has not confirmed it is
    listed, because its copy may still exist.
19. An event whose task or plan has no description yet is accepted and shown as unresolved. It resolves
    without being sent again once the description arrives.
20. Archiving, renaming, or removing a plan does not make earlier work unresolved.
21. For the same revision, the dashboard and the CLI show the same status, dependencies, and eligibility
    for a task.
22. Every annotation on the architecture map links to the task, attempt, or note it came from.
23. A knowledge note is never published to a project it is not assigned to.

## What policy cannot prevent

These controls stop accidental publishing, misconfiguration, and repositories that try to redirect
data. They do not stop someone from copying files off a machine they control. That needs managed
devices or network controls.

D15 covers iteration records only. Merge-back notes, review decisions, and other workflow artifacts
kept in the repository or its shared state ref remain readable by anyone with access to it.

## Open Questions

1. How is org-level trust first established on a node: an explicit join step, a signed policy
   document, or a managed-device profile?
2. How long may a node keep publishing on cached policy before it must renew?
3. Should team totals be hidden below a minimum number of contributors? In a very small team, a total
   can identify a person.
4. Which roles may see another person's individual runs by default, and is that access logged for the
   person concerned?
5. How is a request to remove one person's data handled, and how soon must expired or removed content
   also leave backups?
6. What is the minimum number of runs before a before/after comparison may be shown as meaningful?
7. How precise should the process fingerprint be? One value for everything is simple but changes
   often; one per component allows finer comparison but needs more storage and explanation.
8. How is a pull request linked to its tasks when one covers several, or when it was opened outside
   the workflow?
9. What counts as accepted the first time: no rejected review, no failed CI run, or both?
10. At what level should the architecture map open: packages, detected clusters of related code, or
    parts named by the project? Detected clusters need no upkeep but can change between builds.

## Done Criteria

1. An automated test has two nodes each open an iteration for the same plan and task offline, then
   sync. The backend returns two iterations with different IDs, and both nodes and the backend agree
   on the selected scores and the attempt order.
2. A property test applies the same events in shuffled order with duplicates and gets an identical
   projection every time.
3. An automated test archives a plan and shows that the dashboard's run and iteration responses for
   it are unchanged except for archive status.
4. An automated test configures a governed project's repository to name a disallowed backend, runs the
   publishing workflow, and shows that backend received zero requests.
5. An automated test expires a governed project's policy, shows that nothing is sent, renews it, and
   shows that the waiting events are delivered once.
6. An automated test captures everything sent to a metrics-level mirror and fails if it contains any
   field outside the allowlist.
7. One deployment serves two registered projects, and a credential scoped to one is refused for the
   other.
8. Deleting the backend's projection and rebuilding it from stored events reproduces the same API
   responses.
9. A benchmark shows that the time to process one event does not grow with the number of sessions
   already in the project.
10. A contract test shows that no API parameter or response orders people by score.
11. An automated test runs one task through a rejected attempt on one node and an accepted attempt on
    another, renames the task midway, and shows a single task with two attempts, one rework, and the
    combined token total.
12. An automated test has two nodes report the same CI result and shows one event stored.
13. An automated test expires full content, syncs again from a node that still holds the original, and
    rebuilds the projection. The content does not return, and the run still appears in trends.
14. An automated test interleaves two sessions and shows that each iteration's token count covers only
    its own session.
15. An automated test delivers an iteration before its task's description, then two task revisions in
    reverse order. The iteration resolves, and the task shows the newer revision.
16. An automated test compares every task in a fixture project between the CLI and the dashboard API and
    finds no difference in status, dependencies, or eligibility.
17. An automated test places a task on the architecture map by its declared files, and lists a task with
    no declared files as unplaced.
18. An automated test publishes from a knowledge graph holding notes for two projects and one unassigned
    note. Each project's backend receives only its own notes.

## Rollout constraints

- Iteration IDs, task IDs, node IDs, and the process fingerprint must be recorded before the rest is built.
  They cannot be added reliably to events already created.
- Origin-bound credentials must be in place before any deployment accepts more than one project.
- Policy enforcement must be in place before mirrors can be configured.
- The dot-agents project uses its own backend from the start, beginning with the current contract, and
  is the first project on each later stage *(maintainer-confirmed)*. Records sent under the current
  contract are imported as legacy (requirement 12).

## Deferred

- Syncing one user's nodes through git without a backend. It needs a second delivery path, and a
  backend is the recommended setup for several nodes.
- What happens after merge: reverts, follow-up fixes, and reopened tasks. This is the next source to
  add, because a run can score well and still ship a defect.
- Human corrections, takeovers, and waiting time; a fixed list of failure reasons; and monetary cost.
- Fold-backs and lessons as events, linked to the runs that prompted them. Until then, findings (D13)
  hold that link.
- Storing raw transcripts in the backend, and rescoring there.
- Dashboards that combine data from more than one org.
- Alerts and thresholds.

## Supersedes

The current contracts apply until their replacements ship.

| Spec | What changes |
|---|---|
| [obs-dashboard-cf-deploy](../obs-dashboard-cf-deploy/design.md) D1 | One project per deployment becomes a project registry (D5) |
| [obs-dashboard-cf-deploy](../obs-dashboard-cf-deploy/design.md) D3 | Iteration key and version selection (D1, D11); full session rebuild on each event (requirement 10) |
| [obs-dashboard-cf-deploy](../obs-dashboard-cf-deploy/design.md) D4 | The per-worktree outbox becomes a position in the log (D3); local files stop being the full record for teams (D4) |
| [r2-observability-dashboard](../r2-observability-dashboard/design.md) D2.1, OQ1 | Reading iteration directories becomes a projection over the local log (D3); archived work is included; iterations are addressed by ID, not number (D1) |
| [r5-review-labeling-access](../r5-review-labeling-access/design.md) D5.1 | Labels become events keyed by iteration ID (D1, D2) instead of sidecars keyed by number |

## Related

- [config-distribution-model](../config-distribution-model/design.md) §15: authority order and locks
  that D8 and D9 build on, and the org-trust work they depend on.
- [dashboard-subsystem-and-bus-security](../dashboard-subsystem-and-bus-security/design.md): how the
  dashboard is composed and exposed; unchanged by this spec.
- [session-handoff-journal](../session-handoff-journal/design.md): the existing append-only local log
  whose durability approach D3 follows. It serves a different purpose and stays separate.
- [unified-event-contract](../unified-event-contract/design.md): the shared event envelope, and the
  pull request and CI events used by D17.
- [work-tracking-storage-abstraction](../work-tracking-storage-abstraction/design.md): the same move
  away from the working tree, for plan and task state. It remains the authority for that state, and
  its knowledge-graph views are the model for D19.
