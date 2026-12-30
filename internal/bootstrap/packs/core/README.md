# Core pack housekeeping orders

Deterministic housekeeping for a Gas City, shipped as part of the bundled
core pack. Every order here is **mechanical** — timer comparisons,
dependency lookups, event decoding — so the controller runs them directly
via `exec` instead of spending agent context. No LLM judgment, no wisps,
no agent pipeline.

Cities that include the core pack get every order below automatically;
none requires per-city configuration.

## Orders

| Order | Trigger | What it does |
| ----- | ------- | ------------ |
| `gate-sweep` | cooldown 30s | Evaluate and close pending gates (timer, GitHub) in the city store and every non-suspended rig store |
| `orphan-sweep` | cooldown 5m | Reset beads assigned to dead agents back to the work pool |
| `cross-rig-deps` | cooldown 5m | Convert satisfied cross-rig `blocks` deps to `related` |
| `convoy-autoclose-backstop` | cooldown 1h | Close open, un-owned convoys whose members are all terminal (reconciles a missed autoclose), and the unit convoys of closed drains |
| `order-tracking-sweep` | cooldown | Close stale order-tracking beads and prune expired tracking history |
| `spawn-storm-detect` | cooldown | Detect beads repeatedly bouncing back to pool |
| `prune-branches` | cooldown | Clean stale `gc/*` branches from all rigs |
| `binding-snapshot` | cooldown 6h | Snapshot a split city's infrastructure binding (`gc storage snapshot --binding --keep 4` into the pack state dir); does nothing on a city with no binding |
| **`nudge-on-route`** | **event `bead.updated`** | **Nudge the target session when a bead is routed to it** |
| **`cascade-nudge-on-blocker-close`** | **event `bead.closed`** | **Nudge dependents' assignees or routed targets when a blocker bead closes** |
| `retry-work-nudges` | cooldown 1m | Send what the two orders above left on their waiting lists, without waiting for another event |
| **`notify-on-human-gate-creation`** | **event `bead.created`** | **Mail + nudge the addressee when a human gate bead is created** |
| **`renudge-stale-human-gates`** | **cooldown 5m** | **Re-mail + re-nudge the addressee of a human gate left open past a staleness threshold** |
| **`notify-on-claims-stalled`** | **event `agent.claims_stalled`** | **Mail the escalation recipient when an agent's seats stop claiming their work (once per stall episode)** |
| **`notify-on-claims-resumed`** | **event `agent.claims_resumed`** | **Resolve that incident and mail a short note when the agent claims its work again** |

The **event-driven nudge orders** are documented in detail below.

## `nudge-on-route`

**Why.** `gc sling` does not nudge warm-idle workers (issue #1129, closed by
design: cities that reuse warm workers were told to *"introduce orders that
trigger on new beads being created and manually nudge the workers in the warm
set"*). Without that nudge, a bead whose `metadata.gc.routed_to` is newly set
or changed sits unclaimed against any worker not currently in an active turn
cycle. This order ships that workaround.

**Event contract.** Triggers on `bead.updated`. For each event whose bead
carries a non-empty `metadata.gc.routed_to`, nudges that target with
`check for assigned work` once the bead is claimable and the target idle (see
[Which work is announced, and to whom](#which-work-is-announced-and-to-whom)).

`routed_to` may be a concrete session **or** a pool base. Sling collapses a
multi-session slot to the pool base (`NormalizePoolRouteTarget`), so a
pool-routed bead's `routed_to` is the members' `template`, not a name
`gc session nudge` can resolve. The script handles both: it enumerates the
pool's members from the `template` column of `gc session list` and nudges each
idle one. A target with no members (a single-session agent or an explicit slot)
is nudged directly, when it is idle or has no active session. Without this,
nudges to a pool base silently no-op — defeating the warm-idle pool wake this
order exists to provide.

**Idempotence.** A `(bead, routed_to)` pair is nudged at most once. The
reconciler re-emits `bead.updated` for an actively-routed bead, so the dedup
state's last-seen timestamp is refreshed on every sighting and the pair is
never pruned-then-renudged while the routing is live.

**Dedup state.** `$GC_PACK_STATE_DIR/nudge-on-route-state.json` — a JSON object
mapping `"<bead>|<routed_to>"` to an ISO timestamp. `GC_PACK_STATE_DIR`
resolves per city + pack, so multi-city installs never cross-pollinate. Entries
older than the retention window are pruned on each run.

**Configuration** (all optional, via `[order.env]` or the controller env):

| Variable | Default | Meaning |
| -------- | ------- | ------- |
| `GC_NUDGE_ON_ROUTE_WINDOW` | `1h` | Upper bound on the events one run reads |
| `GC_NUDGE_ON_ROUTE_RETENTION` | `2h` | Dedup-entry retention (Ns/Nm/Nh) |
| `GC_NUDGE_ON_ROUTE_PENDING_RETENTION` | `24h` | How long an unsent pair waits (Ns/Nm/Nh) |
| `GC_NUDGE_ON_ROUTE_MESSAGE` | `check for assigned work` | Nudge text |

## `cascade-nudge-on-blocker-close`

**Why.** When a blocker bead closes (linked via `gc bd dep <dependent> --blocks
<blocker>`), the assignee of each dependent has no event-driven signal that
work can resume — they poll, get nudged by hand, or miss the unblock. This
order removes that class of "the blocker closed but my agent didn't notice"
bug, and is especially useful for human → agent handoff where a human files a
blocker and an agent owns the dependent.

**Event contract.** Triggers on `bead.closed`. This is the event the close
transition actually emits — a closed bead only emits `bead.updated` on a later
metadata edit — so the order fires on the transition that unblocks dependents.
Delivery is at least once: one close can reach the bus twice (from the closing
process and from the controller's cache), which the per-pair dedup below
absorbs. For each closed bead it resolves dependents via:

```
gc bd dep list <blocker> --direction=up --type=blocks --json
```

and nudges every dependent, once it is claimable and its session idle (see
[Which work is announced, and to whom](#which-work-is-announced-and-to-whom))
— at its `assignee` when one holds the bead:

```
gc session nudge <assignee> "blocker <blocker> closed — your dependent <dep> may be unblocked"
```

An unassigned dependent carrying `metadata.gc.routed_to` — the graph.v2
claim shape, where the assignee stays empty until a session claims the step
— is nudged at that target instead:

```
gc session nudge <member> "blocker <blocker> closed — routed dependent <dep> may be ready to claim"
```

`routed_to` may be a pool base: sling collapses a multi-session slot to the
pool base (`NormalizePoolRouteTarget`), which is the members' `template`,
not a name `gc session nudge` can resolve. The order resolves it as
`nudge-on-route` does at route time: each idle member of the pool, else the
target itself. A dependent with both an
assignee and a route is nudged at its assignee only: a claimed bead belongs
to its session.

Either way, it skips a dependent that a `blocks` blocker still holds as gc's
readiness rule judges it
(`gc bd dep list <dep> --direction=down --type=blocks --json`): a blocker
other than the one that closed whose status is not `closed`, or any blocker,
the closing one included, that closed blocked (`gc.work_outcome=blocked`),
unless it is a formula step (`gc.step_ref` set) whose `gc.outcome` is
`pass`. Its assignee or routed target has nothing to do yet, and a nudge to
an asleep seat parked on the dependent would wake that seat for nothing; the
seat wakes on its own once the dependent is ready. A `pinned` blocker holds
too, whether the read reports it `pinned` (the bd passthrough) or `open` (the
in-process class-binding read, which folds it). bd's own readiness counts it
satisfied, so a dependent only a pinned blocker holds is not nudged, but a
seat parked on it still wakes: the park reads the store's ready query. gc
itself never pins a bead.
A pair the closing blocker's own blocked close holds is not recorded, whether
or not another blocker holds the dependent too, so that blocker's later close
that passes still nudges. A pair only another blocker holds is recorded like
a nudged one, so later runs in the lookback do not read its blockers again;
the close of the dependent's last blocker is a pair of its own, and nudges. A
row the read cannot judge (an external row, for a blocker outside the
dependent's store, or a row with no status) holds nothing, and a blocker read
that fails proves nothing: it holds no pair back.

**Cross-rig.** A `prefix -> rig` lookup built from `gc rig list` scopes the
dependency lookup and the assignee nudge to the rig that owns each bead, so
cross-rig blocker chains within a city resolve correctly. The routed nudge
runs in default scope: `gc.routed_to` is city-qualified and may name a rig
other than the dependent bead's. Cross-city cascade is out of scope.

**Idempotence.** A `(blocker, dependent)` pair is nudged at most once.

**Dedup state.**
`$GC_PACK_STATE_DIR/cascade-nudge-on-blocker-close-state.json` — a JSON object
mapping `"<blocker>|<dependent>"` to an ISO timestamp, city- and pack-scoped.
Entries older than the retention window are pruned on each run.

**Configuration** (all optional):

| Variable | Default | Meaning |
| -------- | ------- | ------- |
| `GC_CASCADE_NUDGE_LOOKBACK` | `5m` | Event lookback window |
| `GC_CASCADE_NUDGE_RETENTION` | `1h` | Dedup-entry retention (Ns/Nm/Nh) |
| `GC_CASCADE_NUDGE_PENDING_RETENTION` | `24h` | How long an unsent pair waits (Ns/Nm/Nh) |

## Which work is announced, and to whom

Both work nudges above, and `retry-work-nudges`, follow `assets/scripts/work_nudge.sh`.

**Paused and blocked beads are left alone.** A bead is announced only when
`gc ready` lists it (so it is not deferred, not waiting on a future
`defer_until`, and has no open blocker), it carries none of the hold labels,
and its `hold.until` metadata is absent, empty or past. `hold.until` is a UTC
timestamp (`2006-01-02T15:04:05Z`); any other value holds the bead, and is
logged once. A `gc ready` read that fails sends nothing and declares the run
skipped; the pairs that run saw wait for a later one, even when the read stays
broken past the event window. Over damaged state the two orders differ: a
`nudge-on-route` run with no seq mark queues nothing then, and later only records
what it sees, while `cascade-nudge-on-blocker-close` keeps its pairs waiting and
sends them, which can repeat a notice sent before the damage. The hold rule is
`assets/scripts/work_hold.jq`.

A nudge can wait in the queue before it arrives, so `gc` applies the same rule
again when it delivers a work notice: the bead must still be in `gc ready`,
pass `work_hold`, and be unassigned or assigned to that session. Otherwise the
notice is withdrawn and wakes nobody. A notice whose bead cannot be read stays
queued and is tried again after 30 seconds, until it expires. Inside a hook the
read gets at most 5 seconds of the hook's time. `gc` evaluates the
`work_hold.jq` built into it, so a city that overrides the file changes only
what the orders send.

**Only idle sessions are woken.** A session is skipped while it has been active
recently or had a nudge delivered recently, and while it reports no activity
time (which is what a session list read without the controller looks like). A
target with no active session is nudged directly. A run wakes each session at
most once. A `gc session list` that fails sends nothing and declares it.

**One pacing per session, across senders.** The orders send with
`gc session nudge --work`, and `gc` holds the notice, exiting non-zero, while
the session was sent a work notice by any sender (these orders or the
controller) within the last 3 minutes. The pair then waits.

**A pool is told one member at a time.** A route to a pool is announced to its
idle members, the longest unnudged first, only while `gc` holds fewer of them
answering a work notice than there are free beads routed to the pool
(`--pool-max-told`), plus one spare in the pair's first round. A member that
does not claim leaves room for the next once its cooldown is over. The pair
keeps who was told, by session id, and the bead each had claimed, and stays on
the list: `retry-work-nudges` tells a told member again, after the others, only
once it has claimed something else (`--unless-claim`), or once the bead it
still held open when it was told is closed. The event orders tell only members
not yet told. The pair is recorded as sent when no member is left to tell
later. A run that sees the bead held or blocked forgets who was told,
so it is announced again.

**An unsent pair waits.** A pair that is paused, has no idle session, or could
not be delivered is kept in `nudge-on-route-pending.json` or
`cascade-nudge-on-blocker-close-pending.json`, beside the dedup state, and
retested by every later run of its order, with or without a new event for the
bead, and by `retry-work-nudges`. A pair already waiting stays while its bead's
rig is suspended; the cascade order queues no new pair for a suspended rig. A
pair leaves the list when it is sent (a pool route: when its bead is claimed),
when its bead is closed, claimed or routed elsewhere, after the pending
retention, or when the list outgrows its cap (recorded pool pairs go first,
then the oldest). Dropping a pair that was never sent is logged and declared in
the run's outcome.

**`retry-work-nudges` looks only at what is due.** Each pair keeps the time of
its next check: when the cooldown it waits on ends, else 5 minutes away (1
minute when `gc` held it for no visible reason). With no pair due and no
unfinished run (below) the order exits after reading its files, with no `gc`
call and no write.
Orders that read events retest every pair, and only bring a next check forward.
A hold that is put and lifted
between two looks is not seen, and a claim made without `gc hook --claim`
leaves no record, so that session is not told of the same bead again. The three
orders take one lock over the waiting lists (`work-nudge.lock`, a directory in
the pack state dir).

**An event run that does not finish is run again.** No run writes a waiting
list without the lock. An event order keeps an unfinished file in the pack state
dir (`nudge-on-route-unfinished.*`,
`cascade-nudge-on-blocker-close-unfinished.*`) from before it reads events until
its pairs are saved. The file stays when the run is killed, cannot read events,
or cannot get the lock in 240 s. `retry-work-nudges` then runs that order, with
no further event, once the run is gone (or its file is 360 s old), so a notice
can wait one retry interval after the lock frees. The order's next run takes the
file over too. The cascade file holds the ids of the closed beads the run read;
a close it did not get to read is read again only while younger than
`GC_CASCADE_NUDGE_RETENTION`. A file older than the order's pending retention is
dropped, with a log line.

**A queued notice proves only itself.** When a nudge has to be queued, the
order keeps the notice's id and asks `gc nudge status --notice <id> --json` what
became of it. Mail and other nudges delivered meanwhile say nothing about it.

| Notice | The pair |
| ------ | -------- |
| `delivered`, or withdrawn because a work nudge reached the session after the pair's work was waiting | is sent |
| `queued` (waiting or being delivered) | waits |
| `failed`, `expired`, or withdrawn for another reason | is announced again by the next run |
| withdrawn because another seat holds the bead | is not asked of that session while that seat holds it |
| `unknown` (no record) | waits until the notice would have expired, then is announced again; the third such loss counts it as sent |

Each run reads the event log, `gc ready`, `gc session list` and `gc rig list`
at most once each, plus at most `GC_WORK_NUDGE_STATUS_CHECKS` `gc bd show`
reads to find waiting beads that have finished, one for the bead a pool member
had claimed when it was told or re-offered, and one `gc nudge status` read for
each waiting pair that has a queued notice. A told pool member that is idle
costs one `gc session nudge`, held by `gc`, each time `retry-work-nudges`
retests its pair. The
cascade order also reads
the dependency list of each closed bead and of each new dependent. A delivered
pair costs one `gc session nudge` per session it wakes.

| Variable | Default | Meaning |
| -------- | ------- | ------- |
| `GC_WORK_NUDGE_HOLD_LABELS` | `hold:mayor,hold:external,awaiting-owner` | Labels that pause a bead |
| `GC_WORK_NUDGE_IDLE_AFTER` | `90s` | Quiet time before a session counts as idle |
| `GC_WORK_NUDGE_COOLDOWN` | `3m` | Time after a delivered nudge before the next |
| `GC_WORK_NUDGE_PENDING_MAX` | `100` | Waiting pairs kept per order |
| `GC_WORK_NUDGE_STATUS_CHECKS` | `10` | Waiting beads read per run |

Human-gate notices use neither rule: a gate asks for the decision that would
lift a hold.

**Damaged dedup state.** A state file that exists but does not hold one JSON
object reads as `{}`. The work nudges cannot tell what they had already sent,
so the run that finds it records the pairs it sees without nudging them
(`nudge-on-route` only when it also has no seq mark to cut history). A
`cascade-nudge-on-blocker-close` run that cannot read `gc ready` keeps its pairs
waiting instead, and its next run that can read it sends them. The human-gate
orders send: an open gate must reach a human.

## `notify-on-claims-stalled` and `notify-on-claims-resumed`

**Why.** The controller's claims-stall guard notices when an agent
template's seats stop claiming the routed work they were spawned for: a
provider out of usage, an expired account, a CLI that never reads its prompt.
It holds the template's spawns back and records `agent.claims_stalled`; a seat
that claims again records `agent.claims_resumed`. Events alone reach only the
event log. On 2026-10-31 a review lane stood dead for ten hours while ~1,400
seats came and went, and nobody was told.

**Event contract.** Both orders run `assets/scripts/notify-claims-stall.sh`,
which reads both event types over a lookback window and mails through
`escalate.sh` to `$GC_ESCALATION_RECIPIENT` (default `human`):

- a stall mails once per episode: the incident key and fingerprint are the
  episode the guard names, so its probe alerts are not mailed again
  (`escalate.sh` reminds once a day while the stall stands);
- a resumption resolves that incident and mails one short note; an episode
  that is already over is reported by its resumption alone.

**Loud-fail.** An undeliverable mail exits non-zero, so the controller logs
the order's output. It is sent again by the next run that still finds the
event inside the lookback: the next matching event (a probe alert, the
resumption) runs the order. An event read that fails, or `gc events` output
that does not decode, also exits non-zero and mails nothing; a window with no
event is a clean run.

**Overrides.** An `escalate.sh` override written before incident keys, which
rejects `--incident-key` as a usage error, still alerts: the script sends
each alert again without the incident flags, so such a city is mailed on
every run that finds the event instead of once per episode, and the order's
output names the override.

**Configuration** (all optional):

| Variable | Default | Meaning |
| -------- | ------- | ------- |
| `GC_NOTIFY_CLAIMS_STALL_LOOKBACK` | `15m` | Event lookback window |
| `GC_ESCALATION_RECIPIENT` | `human` | Who is mailed |

## Dependencies

Both nudge scripts use only `gc`, `bd`, and `jq` — already required by the
other core-pack scripts. `gc bd` routes the request, then delegates to the
underlying `bd` binary. `jq` is a hard dependency and the scripts fail loud
at startup if it is missing.
