package main

import (
	"cmp"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// Session-bead metadata keys for the unnamed-demand backstop. Like the claim
// backstop's, its state is persisted on the pool slot's session bead so a
// controller restart does not reset its grace, backoff or attempt cap. The
// keys are its own: the claim backstop clears its marker on every seat with no
// trigger, which is every seat this one acts on.
const (
	unnamedDemandNudgeCountKey = "unnamed_demand_nudge_count" // delivery attempts reserved
	unnamedDemandNudgeAtKey    = "unnamed_demand_nudge_at"    // RFC3339 of last attempt / first observation
	unnamedDemandNudgeTokenKey = "unnamed_demand_nudge_token" // the incarnation (instance_token) the marker paces
	// unnamedDemandNudgeClaimKey is the seat's current-claim stamp as of the
	// marker's write, so a claim made between two ticks, even one already
	// finished, resets the attempts.
	unnamedDemandNudgeClaimKey = "unnamed_demand_nudge_claim"
	// unnamedDemandNudgeHoldKey is this backstop's hold breadcrumb
	// (observeClaimHold).
	unnamedDemandNudgeHoldKey = "unnamed_demand_nudge_hold"
	// unnamedDemandNudgeExhaustedKey is the RFC3339 time this run of attempts
	// was first logged as spent. It lets the run re-arm
	// (unnamedDemandNudgeRearm) and keeps the log line to one per run.
	unnamedDemandNudgeExhaustedKey = "unnamed_demand_nudge_exhausted"
	// unnamedDemandNudgeDemandKey is the pool's count as of the seat's last
	// tick, so that a risen count starts a new run of attempts.
	unnamedDemandNudgeDemandKey = "unnamed_demand_nudge_demand"
)

const (
	unnamedDemandNudgeLabel = "unnamed-demand-nudge"
	// unnamedDemandTargetID stands in for a work bead in the shared engine,
	// which paces one target at a time. It names no bead: a custom work_query
	// selects its own work.
	unnamedDemandTargetID = "unnamed-demand"
	// unnamedDemandNudgeRearm paces a seat whose attempts are spent while its
	// pool still counts demand: no bead is named, so there is nothing to drain
	// it for, and silence would leave the demand unserved. It is nudged at most
	// once per this long.
	unnamedDemandNudgeRearm = 30 * time.Minute
)

// unnamedDemand is what the unnamed-demand backstop needs from its caller.
type unnamedDemand struct {
	// counts is DesiredStateResult.UnnamedDemandCounts.
	counts map[string]int
	// assignedWork is the tick's assigned-work snapshot.
	assignedWork []beads.Bead
	// holdsWork reads live whether the session holds open or in-progress work.
	// It gates every delivery, so nil holds them all.
	holdsWork func(sessionBead beads.Bead) (bool, error)
	// draining reports a session the controller is draining.
	draining func(sessionID string) bool
	// noticeQueued reports a work notice waiting in the nudge queue for the
	// session (queuedWorkNotices); nil reports none.
	noticeQueued func(sessionID, continuationEpoch string) bool
	// limit is the work notice limit every nudge goes through; nil holds none.
	limit *workNoticeLimit
}

// unnamedDemandSeatWork is unnamedDemand.holdsWork over legs, the tick's work
// legs. It asks under the seat's widest identity set: finding more work only
// withholds a nudge.
func unnamedDemandSeatWork(legs WorkLegs) func(beads.Bead) (bool, error) {
	return func(s beads.Bead) (bool, error) {
		scope := refuseScope(sessionInfoFromBead(s), legs.cfg)
		return seatWorkFor(legs, scope).has(seatWorkQuery{scope: scope, statuses: seatWorkStatuses})
	}
}

// nudgeUnnamedPoolDemand is the claim backstop for demand that names no bead.
// A pool with a custom scale_check and a custom work_query gets a demand count
// only, so its seats carry no trigger bead and the trigger backstop
// (nudgeStalledPoolClaims) never tells an idle one that work is waiting.
//
// It sends the built-in claim line to a running, quiet, trigger-less pool seat
// that holds no work while that pool's scale_check counts demand, through the
// shared grace → nudge → backoff → give-up engine (nudge_backstop.go). It names
// and binds no bead, starts and drains nothing, and changes no desired count.
// Per pool it has no more nudges outstanding than the count, less the seats
// already starting for it or still answering a work notice from any sender
// (sessionpkg.WorkNoticeUnanswered). Two work notices to one seat are at least
// the backoff apart, and a work notice another sender delivered counts as an
// attempt. Seats are taken in turn: fewest attempts, then the longest without a
// work notice, then ID. A nudge the runtime refused spends neither an attempt
// nor any of the count, and a delivered one is stamped in
// last_nudge_delivered_at and last_work_nudge_delivered_at. Spent attempts are
// logged once and then re-arm one at a time (unnamedDemandNudgeRearm).
//
// The attempts reset when the seat claims work, the count returns to 0, or the
// count rises, since the new demand has had no nudge. A scale_check that
// failed, was partial or did not run holds: it proves neither demand nor its
// absence.
func nudgeUnnamedPoolDemand(
	sp runtime.Provider,
	cfg *config.City,
	store beads.SessionStore,
	sessionBeads []beads.Bead,
	demand unnamedDemand,
	now time.Time,
	stdout io.Writer,
) {
	if sp == nil || cfg == nil || beads.IsNilStore(store) {
		return // hot reconcile path: never panic on a half-built dependency
	}
	pred := unnamedDemandBackstop{
		poolClaimBackstop: poolClaimBackstop{
			cfg: cfg, sp: sp, now: now, stdout: stdout, unnamed: true,
			stamp: workNudgeStamp(sessionpkg.NewStore(store), now), sessions: sessionpkg.NewStore(store), limit: demand.limit,
		},
		demand: demand,
	}
	pred.settle(store, sessionBeads)
	pred.spent, pred.busyTold = unnamedDemandSpent(sp, cfg, sessionBeads, demand, now)
	runNudgeBackstop(sp, store, pred.turnOrder(sessionBeads), nil, now, stdout, unnamedDemandNudgeLabel, pred)
}

// workNudgeStamp records, as of now, a work nudge delivered to a session.
func workNudgeStamp(sessFront *sessionpkg.Store, now time.Time) func(sessionID string) {
	return func(sessionID string) {
		stampLastNudgeDeliveredAt(sessFront, sessionID, now)
		stampLastWorkNudgeDeliveredAt(sessFront, sessionID, now)
	}
}

// unnamedDemandSpent counts, per pool template, the seats already answering the
// template's demand: one being started (pending create, creating or
// start-pending), one whose start was confirmed within the claim grace and may
// still be on its way to claim, and one that was sent a work notice, by this
// backstop or any other sender, and still has its backoff to claim. busyTold
// counts, per template, the seats that answer a work notice while holding work
// of their own: they answer none of the demand.
func unnamedDemandSpent(sp runtime.Provider, cfg *config.City, sessionBeads []beads.Bead, demand unnamedDemand, now time.Time) (spent, busyTold map[string]int) {
	spent, busyTold = make(map[string]int), make(map[string]int)
	for _, s := range sessionBeads {
		agent := findAgentByTemplate(cfg, normalizedSessionTemplate(s, cfg))
		if agent == nil {
			continue
		}
		started := parseRFC3339OrZero(s.Metadata["creation_complete_at"])
		switch {
		case poolSessionConsumesNewDemandInfo(sessionInfoFromBead(s)):
		case !started.IsZero() && now.Sub(started) < idleClaimNudgeGrace:
		case demand.holdsAssigned(s):
			if sessionpkg.WorkNoticeAnswering(s.Metadata, now, idleClaimNudgeBackoff) {
				busyTold[agent.QualifiedName()]++
			}
			continue // its own work answers none of the count
		case unnamedDemandNudgeOutstanding(sp, s, now):
		case sessionpkg.WorkNoticeUnanswered(s.Metadata, now, idleClaimNudgeBackoff) && sp.IsRunning(strings.TrimSpace(s.Metadata["session_name"])):
		default:
			continue
		}
		spent[agent.QualifiedName()]++
	}
	return spent, busyTold
}

// unnamedDemandNudgeOutstanding reports whether s was sent a nudge that its
// running incarnation still has its backoff to answer.
func unnamedDemandNudgeOutstanding(sp runtime.Provider, s beads.Bead, now time.Time) bool {
	return atoiOr0(s.Metadata[unnamedDemandNudgeCountKey]) > 0 &&
		now.Sub(parseRFC3339OrZero(s.Metadata[unnamedDemandNudgeAtKey])) < idleClaimNudgeBackoff &&
		strings.TrimSpace(s.Metadata[unnamedDemandNudgeTokenKey]) == strings.TrimSpace(s.Metadata["instance_token"]) &&
		strings.TrimSpace(s.Metadata[beadmeta.TriggerBeadIDMetadataKey]) == "" &&
		strings.TrimSpace(s.Metadata[unnamedDemandNudgeClaimKey]) == strings.TrimSpace(s.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey]) &&
		sp.IsRunning(strings.TrimSpace(s.Metadata["session_name"]))
}

// unnamedDemandBackstop is the backstopPredicate behind nudgeUnnamedPoolDemand.
// It takes the claim backstop's seats (governs), text (content) and store
// writes (unnamed), and brings its own target, pacing state and delivery gate.
type unnamedDemandBackstop struct {
	poolClaimBackstop
	demand unnamedDemand
	// spent is unnamedDemandSpent's count, plus each delivery this tick allows.
	spent map[string]int
	// busyTold is unnamedDemandSpent's second count.
	busyTold map[string]int
}

// reserveSend implements backstopSendLimit: the pool may have as many seats
// answering as the demand counts, besides those busy with work of their own.
// spent holds the tick's view to that; this holds it against a notice another
// sender has reserved or delivered since.
func (p unnamedDemandBackstop) reserveSend(s beads.Bead, _ int, _ time.Time) (func(), workNoticeHold) {
	template, count, _ := p.count(s)
	return p.limit.reserve(p.sessions, workNoticeRequest{sessionID: s.ID, poolMax: atMostTold(count + p.busyTold[template])}, p.now)
}

// count is the demand the scale_check of s's template counted this tick: known
// is false when the check did not answer, and a template that is not both
// custom-checked and custom-queried reads as a known zero.
func (p unnamedDemandBackstop) count(s beads.Bead) (template string, count int, known bool) {
	agent := findAgentByTemplate(p.cfg, normalizedSessionTemplate(s, p.cfg))
	if agent == nil || !countsUnnamedDemand(agent) {
		return "", 0, true
	}
	template = agent.QualifiedName()
	count, known = p.demand.counts[template]
	return template, count, known
}

// holdsAssigned reports whether the tick's snapshot shows open or in-progress
// work assigned to s.
func (d unnamedDemand) holdsAssigned(s beads.Bead) bool {
	identities := make(map[string]bool)
	for _, identity := range currentSessionAssigneeIdentities(s) {
		identities[identity] = true
	}
	for _, w := range d.assignedWork {
		status := strings.ToLower(strings.TrimSpace(w.Status))
		if (status == "open" || status == "in_progress") && identities[strings.TrimSpace(w.Assignee)] {
			return true
		}
	}
	return false
}

func (p unnamedDemandBackstop) resolve(s beads.Bead, _ map[string]beads.Bead, _ string) (backstopTarget, backstopResolution) {
	// A seat with a trigger is the claim backstop's.
	if strings.TrimSpace(s.Metadata[beadmeta.TriggerBeadIDMetadataKey]) != "" || p.demand.holdsAssigned(s) {
		return backstopTarget{}, backstopResolutionClear
	}
	_, count, known := p.count(s)
	switch {
	case !known:
		return backstopTarget{}, backstopResolutionHold
	case count <= 0:
		return backstopTarget{}, backstopResolutionClear
	case poolSessionConsumesNewDemandInfo(sessionInfoFromBead(s)),
		p.demand.draining != nil && p.demand.draining(s.ID):
		return backstopTarget{}, backstopResolutionHold
	}
	return backstopTarget{ID: unnamedDemandTargetID}, backstopResolutionOutstanding
}

func (p unnamedDemandBackstop) state(s beads.Bead, _ backstopTarget) (same bool, attempts int, last time.Time) {
	last = parseRFC3339OrZero(s.Metadata[unnamedDemandNudgeAtKey])
	if last.IsZero() ||
		strings.TrimSpace(s.Metadata[unnamedDemandNudgeTokenKey]) != strings.TrimSpace(s.Metadata["instance_token"]) ||
		strings.TrimSpace(s.Metadata[unnamedDemandNudgeClaimKey]) != strings.TrimSpace(s.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey]) {
		return false, 0, time.Time{}
	}
	attempts = atoiOr0(s.Metadata[unnamedDemandNudgeCountKey])
	// A run logged as spent reads as one attempt short once the re-arm has
	// passed, so the engine's ordinary path, with every gate, delivers it.
	if attempts >= idleClaimNudgeMaxAttempts && s.Metadata[unnamedDemandNudgeExhaustedKey] != "" &&
		p.now.Sub(last) >= unnamedDemandNudgeRearm {
		attempts = idleClaimNudgeMaxAttempts - 1
	}
	return true, attempts, last
}

// settle brings the marker of each seat waiting on the count up to date before
// the engine reads it: a count above the one last seen starts a new run, and a
// work notice another sender delivered since the marker was written counts as
// one attempt of the run.
func (p unnamedDemandBackstop) settle(store beads.SessionStore, sessionBeads []beads.Bead) {
	for i := range sessionBeads {
		s := &sessionBeads[i]
		name := strings.TrimSpace(s.Metadata["session_name"])
		if !p.governs(*s) || name == "" || !p.sp.IsRunning(name) {
			continue
		}
		if _, res := p.resolve(*s, nil, name); res != backstopResolutionOutstanding {
			continue
		}
		_, count, _ := p.count(*s)
		same, _, at := p.state(*s, backstopTarget{ID: unnamedDemandTargetID})
		told := parseRFC3339OrZero(s.Metadata[sessionpkg.MetadataLastWorkNudgeDeliveredAt])
		if !same {
			// Told before this run's first look: the run starts one attempt in.
			if !sessionpkg.WorkNoticeUnanswered(s.Metadata, p.now, idleClaimNudgeBackoff) {
				continue
			}
			writeSessionMetadata(store, s, unnamedDemandMarkerPatch(unnamedDemandMarkerArgs(*s, 1, told, "")), unnamedDemandNudgeLabel, p.stdout)
			writeSessionMetadata(store, s, unnamedDemandCountPatch(strconv.Itoa(count)), unnamedDemandNudgeLabel, p.stdout)
			continue
		}
		attempts, exhausted := atoiOr0(s.Metadata[unnamedDemandNudgeCountKey]), s.Metadata[unnamedDemandNudgeExhaustedKey]
		seen := atoiOr0(s.Metadata[unnamedDemandNudgeDemandKey])
		changed := false
		if seen > 0 && count > seen {
			attempts, exhausted, changed = 0, "", true
		}
		if told.After(at) {
			attempts, at, changed = min(attempts+1, idleClaimNudgeMaxAttempts), told, true
		}
		if changed && !writeSessionMetadata(store, s, unnamedDemandMarkerPatch(unnamedDemandMarkerArgs(*s, attempts, at, exhausted)), unnamedDemandNudgeLabel, p.stdout) {
			continue // the count is recorded only once the run it starts is
		}
		if count != seen {
			writeSessionMetadata(store, s, unnamedDemandCountPatch(strconv.Itoa(count)), unnamedDemandNudgeLabel, p.stdout)
		}
	}
}

// turnOrder is sessionBeads in the order their seats are offered the count's
// nudges: fewest attempts, then the longest without a work notice, then ID. The
// beads share their metadata with sessionBeads, so the tick sees every write.
func (p unnamedDemandBackstop) turnOrder(sessionBeads []beads.Bead) []beads.Bead {
	attempts := func(s beads.Bead) int {
		_, n, _ := p.state(s, backstopTarget{ID: unnamedDemandTargetID})
		return n
	}
	told := func(s beads.Bead) time.Time {
		return parseRFC3339OrZero(s.Metadata[sessionpkg.MetadataLastWorkNudgeDeliveredAt])
	}
	ordered := slices.Clone(sessionBeads)
	slices.SortStableFunc(ordered, func(a, b beads.Bead) int {
		return cmp.Or(cmp.Compare(attempts(a), attempts(b)), told(a).Compare(told(b)), strings.Compare(a.ID, b.ID))
	})
	return ordered
}

// revalidate confirms, immediately before an attempt is reserved, that the count
// still has a nudge to give, that the seat is quiet (boundedBusyHold, the claim
// backstop's test), that no work notice reached it within the backoff, that no
// other delivery or claim nudge reached it within the current grace or backoff,
// that no work notice waits in the queue for it, that no interaction is pending
// on it, and that it holds no work by a live read. Only a seat that passes takes
// from the count, so one that cannot be nudged leaves it to the next.
func (p unnamedDemandBackstop) revalidate(s beads.Bead, sessName string, _ backstopTarget) (backstopResolution, string) {
	template, count, _ := p.count(s)
	if p.spent[template] >= count {
		return backstopResolutionHold, "" // first, so a surplus seat reads nothing
	}
	hold, overdue := boundedBusyHold(p.sp, s, sessName, unnamedDemandNudgeHoldKey, p.now)
	if hold != "" {
		return backstopResolutionHold, hold
	}
	if workNoticeTooRecent(s, p.now) {
		return backstopResolutionHold, ""
	}
	window := idleClaimNudgeBackoff
	if atoiOr0(s.Metadata[unnamedDemandNudgeCountKey]) == 0 {
		window = idleClaimNudgeGrace
	}
	for _, key := range []string{sessionpkg.MetadataLastNudgeDeliveredAt, idleClaimNudgeAtKey} {
		if at := parseRFC3339OrZero(s.Metadata[key]); !at.IsZero() && p.now.Sub(at) < window {
			return backstopResolutionHold, ""
		}
	}
	if p.demand.noticeQueued != nil && p.demand.noticeQueued(s.ID, s.Metadata["continuation_epoch"]) {
		return backstopResolutionHold, "" // the queue delivers this news
	}
	if pendingInteractionBlocked(p.sp, sessName) {
		return backstopResolutionHold, backstopHoldPendingInteraction
	}
	if p.demand.holdsWork == nil {
		return backstopResolutionHold, ""
	}
	held, err := p.demand.holdsWork(s)
	switch {
	case err != nil:
		return backstopResolutionHold, ""
	case held:
		return backstopResolutionClear, ""
	}
	p.spent[template]++
	logOverdueBusyHold(p.stdout, unnamedDemandNudgeLabel, s, sessName, unnamedDemandNudgeHoldKey, overdue)
	return backstopResolutionOutstanding, ""
}

// undelivered implements backstopDeliveryObserver: a refused nudge typed
// nothing, so the seat's share of the count goes to the next seat and its
// attempt is refunded. Any other error may have reached the seat, and stays
// spent and counted.
func (p unnamedDemandBackstop) undelivered(s beads.Bead, err error) bool {
	if !errors.Is(err, runtime.ErrSessionBusy) && !nudgeRefusedBehindPendingInteraction(err) &&
		!errors.Is(err, runtime.ErrAgentBlocked) && !errors.Is(err, runtime.ErrSessionNotFound) {
		return false
	}
	template, _, _ := p.count(s)
	p.spent[template]--
	return true
}

// unnamedDemandMarkerArgs are unnamedDemandMarkerPatch's arguments for the
// marker recording attempts delivery attempts on seat s as of now; exhausted is
// unnamedDemandNudgeExhaustedKey's value. Each write calls the patch builder
// itself, where TestLegacyRawSessionWrites can resolve the keys.
func unnamedDemandMarkerArgs(s beads.Bead, attempts int, now time.Time, exhausted string) (count, at, token, claim, exhaustedAt string) {
	return strconv.Itoa(attempts),
		now.UTC().Format(time.RFC3339),
		strings.TrimSpace(s.Metadata["instance_token"]),
		strings.TrimSpace(s.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey]),
		exhausted
}

// unnamedDemandMarkerPatch is the patch that writes, or with empty values
// clears, the unnamed-demand marker. It is the keys' writer site in the session
// field registry.
func unnamedDemandMarkerPatch(count, at, token, claim, exhausted string) map[string]string {
	return map[string]string{
		unnamedDemandNudgeCountKey:     count,
		unnamedDemandNudgeAtKey:        at,
		unnamedDemandNudgeTokenKey:     token,
		unnamedDemandNudgeClaimKey:     claim,
		unnamedDemandNudgeExhaustedKey: exhausted,
	}
}

// unnamedDemandCountPatch is the patch that records the count a seat's marker
// last saw. It is the key's writer site in the session field registry.
func unnamedDemandCountPatch(count string) map[string]string {
	return map[string]string{unnamedDemandNudgeDemandKey: count}
}

// countsUnnamedDemand reports whether agent's pool demand is a count that names
// no bead: its own scale_check counts it and its own work_query selects the
// work.
func countsUnnamedDemand(agent *config.Agent) bool {
	return strings.TrimSpace(agent.ScaleCheck) != "" && agent.WorkQuery != ""
}

// unnamedDemandCountsFor is the DesiredStateResult.UnnamedDemandCounts of one
// scale_check pass: counts and partials as evaluatePendingPoolsMap answered for
// pendingPools.
func unnamedDemandCountsFor(cfg *config.City, pendingPools []poolEvalWork, counts map[string]int, partials map[string]bool) map[string]int {
	var out map[string]int
	for _, pw := range pendingPools {
		agent := &cfg.Agents[pw.agentIdx]
		template := agent.QualifiedName()
		if !countsUnnamedDemand(agent) || partials[template] {
			continue
		}
		if out == nil {
			out = make(map[string]int)
		}
		out[template] = counts[template]
	}
	return out
}
