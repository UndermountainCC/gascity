package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/platform/filelock"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// The controller's backstops, the warm-bind reminder and `gc session nudge
// --work` each ask workNoticeLimit before they type a work notice into a
// seat, so one rule per seat and per pool holds across processes. A sender
// reserves the seat under a city-wide lock, releases the lock, and then types.
// The reservation lapses after the backoff and proves no delivery: a sender
// that dies before typing delays the seat's next notice and loses none.

const (
	workNoticeLockFile = "work-notice.lock"
	// workNoticeCommandLockWait bounds how long a command waits for the lock.
	// The controller does not wait: it leaves the seat for a later tick.
	workNoticeCommandLockWait = 5 * time.Second
	workNoticeLockPoll        = 10 * time.Millisecond
)

// workNoticeHold says why a work notice may not be sent now; "" lets it go.
type workNoticeHold string

const (
	// workNoticeHeldSeat: a work notice reached the seat, or is on its way to
	// it, less than the backoff ago.
	workNoticeHeldSeat workNoticeHold = "seat"
	// workNoticeHeldPool: as many other seats of the pool are answering a work
	// notice as the sender allows.
	workNoticeHeldPool workNoticeHold = "pool"
	// workNoticeHeldLock: another sender holds the lock.
	workNoticeHeldLock workNoticeHold = "lock"
	// workNoticeHeldTold: the seat was told of this work and has claimed
	// nothing since (--unless-claim, --told-since).
	workNoticeHeldTold workNoticeHold = "told"
)

// reason words the hold for a person.
func (h workNoticeHold) reason() string {
	switch h {
	case workNoticeHeldSeat:
		return "it was sent a work notice within the last " + idleClaimNudgeBackoff.String()
	case workNoticeHeldTold:
		return "it has claimed nothing since it was told of this work"
	case workNoticeHeldPool:
		return "as many sessions of its pool as the work calls for are answering one"
	default:
		return "another sender holds the work notice lock"
	}
}

// workNoticeLimit is one sender's access to the limit. A nil limit holds
// nothing.
type workNoticeLimit struct {
	cityPath string
	cfg      *config.City
	// wait is how long to wait for the lock.
	wait time.Duration
	log  io.Writer
}

// newWorkNoticeLimit is the limit of the city at cityPath, or nil when there
// is no city to hold the lock in.
func newWorkNoticeLimit(cityPath string, cfg *config.City, wait time.Duration, log io.Writer) *workNoticeLimit {
	if strings.TrimSpace(cityPath) == "" {
		return nil
	}
	return &workNoticeLimit{cityPath: cityPath, cfg: cfg, wait: wait, log: log}
}

// firstWorkNoticeLimit is the limit of a sender that takes it optionally.
func firstWorkNoticeLimit(limit []*workNoticeLimit) *workNoticeLimit {
	if len(limit) == 0 {
		return nil
	}
	return limit[0]
}

// workNoticeRequest is one notice a sender wants to type.
type workNoticeRequest struct {
	sessionID string
	// poolMax answers, from the open seats of the target's pool, the most of
	// them that may be answering a work notice at once. nil, or an answer of
	// 0, sets no pool limit.
	poolMax func(pool []sessionpkg.ListedSession) int
	// queuesOnly marks a notice that will be queued rather than typed. A seat
	// told within the backoff still takes it: its delivery withdraws it if it
	// is stale by then.
	queuesOnly bool
	// toldSince, an epoch second, holds the notice from a pool seat a work
	// notice reached at or after it that has claimed nothing since (0: off).
	toldSince int64
	// heard, when not nil, receives the delivery time and claim of the notice
	// toldSince held the request for.
	heard *sessionNudgeHeldNotice
}

// reserve reserves the seat for req, or says why the notice is held. The
// caller calls release when the notice was neither typed nor queued.
//
// A lock or a session list that cannot be read holds nothing: a notice told
// twice is better than one that is never told.
func (l *workNoticeLimit) reserve(sessFront *sessionpkg.Store, req workNoticeRequest, now time.Time) (release func(), held workNoticeHold) {
	release = func() {}
	if l == nil || sessFront == nil || req.sessionID == "" {
		return release, ""
	}
	unlock, err := lockWorkNotices(l.cityPath, l.wait)
	switch {
	case errors.Is(err, filelock.ErrBusy):
		return release, workNoticeHeldLock
	case err != nil:
		l.logf("sending without the lock: %v", err)
	default:
		defer unlock()
	}
	// Live: another process's reservation must show.
	listed, err := sessFront.ListAllWithResponses(sessionpkg.ListAllOptions{Live: true})
	if err != nil {
		l.logf("reading sessions: %v", err)
	}
	var seat *sessionpkg.ListedSession
	for i := range listed {
		if listed[i].Info.ID == req.sessionID {
			seat = &listed[i]
			break
		}
	}
	if seat == nil {
		return release, ""
	}
	if req.toldSince > 0 && l.claimsThroughHook(seat.Info) {
		at, claim, ok := sessionpkg.WorkNoticeSince(seat.Response.Metadata, time.Unix(req.toldSince, 0))
		if ok {
			if req.heard != nil {
				req.heard.DeliveredAt, req.heard.Claim = at, claim
			}
			return release, workNoticeHeldTold
		}
	}
	if sessionpkg.WorkNoticeRecent(seat.Response.Metadata, now, idleClaimNudgeBackoff) {
		if req.queuesOnly {
			return release, ""
		}
		return release, workNoticeHeldSeat
	}
	if req.poolMax != nil && l.poolFull(*seat, listed, req.poolMax, now) {
		return release, workNoticeHeldPool
	}
	if err := sessFront.ReserveWorkNudge(req.sessionID, now); err != nil {
		l.logf("reserving %s: %v", req.sessionID, err)
		return release, ""
	}
	return l.releaser(sessFront, req.sessionID), ""
}

// claimsThroughHook reports whether seat takes its work with `gc hook
// --claim`, which stamps its claim: a pool seat, the only one of a pool of one
// included. A named session, or one a person opened, may work without ever
// stamping one, so an unchanged claim says nothing about it.
func (l *workNoticeLimit) claimsThroughHook(seat sessionpkg.Info) bool {
	if isNamedSessionInfo(seat) || isManualSessionInfo(seat) {
		return false
	}
	if isPoolManagedSessionInfo(seat) {
		return true
	}
	if l.cfg == nil {
		return false
	}
	agent := findAgentByTemplate(l.cfg, normalizedSessionTemplateInfo(seat, l.cfg))
	return agent != nil && agent.UsesCanonicalSingletonPoolIdentity()
}

// releaser drops the reservation of sessionID.
func (l *workNoticeLimit) releaser(sessFront *sessionpkg.Store, sessionID string) func() {
	return func() {
		if err := sessFront.ReleaseWorkNudge(sessionID); err != nil {
			l.logf("releasing %s: %v", sessionID, err)
		}
	}
}

// reserveOrDefer reserves the seat for a notice that may not be dropped. A seat
// the limit holds takes it later, and held says why: notBefore is when to
// deliver it, the backoff after the seat's last notice (after now when the lock
// kept the seat from being read), and the same for every notice deferred while
// one waits, so that they arrive as one. release undoes the reservation when
// the notice was neither typed nor queued.
func (l *workNoticeLimit) reserveOrDefer(sessFront *sessionpkg.Store, sessionID string, now time.Time) (release func(), notBefore time.Time, held workNoticeHold) {
	release, held := l.reserve(sessFront, workNoticeRequest{sessionID: sessionID}, now)
	if held == "" {
		return release, time.Time{}, ""
	}
	from := now
	if _, persisted, err := sessFront.GetPersistedResponse(sessionID); err == nil {
		reserved := parseRFC3339OrZero(persisted.Metadata[sessionpkg.MetadataWorkNudgeReservedAt])
		if reserved.After(now) {
			return release, reserved, held
		}
		last := parseRFC3339OrZero(persisted.Metadata[sessionpkg.MetadataLastWorkNudgeDeliveredAt])
		if reserved.After(last) {
			last = reserved
		}
		if held == workNoticeHeldSeat && !last.IsZero() {
			from = last
		}
	}
	// A second past the backoff: the stamps keep whole seconds.
	notBefore = from.Add(idleClaimNudgeBackoff + time.Second).Truncate(time.Second)
	if err := sessFront.ReserveWorkNudge(sessionID, notBefore); err != nil {
		l.logf("reserving %s: %v", sessionID, err)
		return release, notBefore, held
	}
	return l.releaser(sessFront, sessionID), notBefore, held
}

// slingNoticeCanWait reports whether a notice queued for target's running
// session is delivered without the session taking a turn first. A session on
// the acp transport has no such delivery unless the supervisor dispatches
// nudges (startNudgePollerUnlessDispatched).
func slingNoticeCanWait(target nudgeTarget) bool {
	return nudgeDispatcherIsSupervisor(target.cfg) || target.sessionTransport() != "acp"
}

// workNoticeRecentSessions is the session names of the open sessions that were
// sent a work notice, or have one reserved, within the backoff. A list that
// cannot be read names none.
func workNoticeRecentSessions(sessFront *sessionpkg.Store, now time.Time) map[string]bool {
	if sessFront == nil {
		return nil
	}
	listed, err := sessFront.ListAllWithResponses(sessionpkg.ListAllOptions{Live: true})
	if err != nil {
		return nil
	}
	recent := make(map[string]bool)
	for _, s := range listed {
		if sessionpkg.WorkNoticeRecent(s.Response.Metadata, now, idleClaimNudgeBackoff) {
			recent[s.Info.SessionName] = true
		}
	}
	return recent
}

// poolFull reports whether as many seats of seat's pool, seat apart, are
// answering a work notice as poolMax allows.
func (l *workNoticeLimit) poolFull(seat sessionpkg.ListedSession, listed []sessionpkg.ListedSession, poolMax func([]sessionpkg.ListedSession) int, now time.Time) bool {
	if l.cfg == nil || !isPoolManagedSessionInfo(seat.Info) {
		return false
	}
	template := normalizedSessionTemplateInfo(seat.Info, l.cfg)
	if template == "" {
		return false
	}
	var pool []sessionpkg.ListedSession
	for _, s := range listed {
		if isPoolManagedSessionInfo(s.Info) && normalizedSessionTemplateInfo(s.Info, l.cfg) == template {
			pool = append(pool, s)
		}
	}
	most := poolMax(pool)
	if most <= 0 {
		return false
	}
	answering := 0
	for _, s := range pool {
		if s.Info.ID != seat.Info.ID && sessionpkg.WorkNoticeAnswering(s.Response.Metadata, now, idleClaimNudgeBackoff) {
			answering++
		}
	}
	return answering >= most
}

func (l *workNoticeLimit) logf(format string, args ...any) {
	if l.log == nil {
		return
	}
	fmt.Fprintf(l.log, "work-notice-limit: "+format+"\n", args...) //nolint:errcheck // best-effort
}

// reserveSessionWorkNotice asks the limit for target's seat before `gc
// session nudge --work` types or queues its message. notice.Held says why it
// may not ("" when it may).
func reserveSessionWorkNotice(target nudgeTarget, sessFront *sessionpkg.Store, mode nudgeDeliveryMode, stderr io.Writer) (release func(), notice sessionNudgeHeldNotice) {
	req := workNoticeRequest{
		sessionID:  target.sessionID,
		queuesOnly: nudgeOnlyQueues(target, mode),
		toldSince:  target.toldSince,
		heard:      &notice,
	}
	if target.poolMaxTold > 0 {
		req.poolMax = atMostTold(target.poolMaxTold)
	}
	limit := newWorkNoticeLimit(target.cityPath, target.cfg, workNoticeCommandLockWait, stderr)
	release, notice.Held = limit.reserve(sessFront, req, time.Now())
	return release, notice
}

// readWorkClaim reads the bead target's seat has claimed into
// target.workClaim, and reports whether it is still the one
// --unless-claim names: the seat was told of the work and has claimed nothing
// since. A claim that cannot be read holds nothing.
func readWorkClaim(target *nudgeTarget, sessFront *sessionpkg.Store, stderr io.Writer) (unchanged bool) {
	if target.sessionID == "" {
		return false
	}
	claim, err := sessFront.CurrentClaimBeadID(target.sessionID)
	if err != nil {
		fmt.Fprintf(stderr, "gc session nudge: reading the claim of %s: %v\n", target.agentKey(), err) //nolint:errcheck // best-effort stderr
		return false
	}
	target.workClaim = claim
	return target.unlessClaim != nil && claim == *target.unlessClaim
}

// nudgeOnlyQueues reports a nudge to target that is queued whatever its
// session is doing.
func nudgeOnlyQueues(target nudgeTarget, mode nudgeDeliveryMode) bool {
	return mode == nudgeDeliveryQueue ||
		(mode == nudgeDeliveryWaitIdle && target.sessionTransport() != "acp" && target.providerFamily() != "claude")
}

// slingSeatFront is the front door a sling notice reads the seat through:
// bound, the one over the store the sling resolved its target in, or, when that
// holds no session row, as a rig's store does not, one over the store of the
// city at cityPath. closeFront closes what it opened.
func slingSeatFront(cfg *config.City, cityPath string, bound *sessionpkg.Store) (front *sessionpkg.Store, closeFront func()) {
	front, closeFront = bound, func() {}
	if front != nil {
		if rows, err := front.ListAllWithResponses(sessionpkg.ListAllOptions{Live: true}); err != nil || len(rows) > 0 {
			return front, closeFront
		}
	}
	if cityPath == "" {
		return front, closeFront
	}
	if _, err := os.Stat(filepath.Join(cityPath, "city.toml")); err != nil {
		return front, closeFront
	}
	_, opened := openOwnedNudgeBeadStore(cityPath)
	if opened == nil {
		return front, closeFront
	}
	return cliSessionFrontDoor(opened, cfg, cityPath), func() {
		closeBeadStoreHandle(opened) //nolint:errcheck // best-effort
	}
}

// slingSeatID is the id of target's session: the one its fence names, else
// that of the open row in sessFront under its session name.
func slingSeatID(sessFront *sessionpkg.Store, target nudgeTarget) string {
	if target.sessionID != "" || target.sessionName == "" || sessFront == nil {
		return target.sessionID
	}
	listed, err := sessFront.ListAllWithResponses(sessionpkg.ListAllOptions{Live: true})
	if err != nil {
		return ""
	}
	for _, s := range listed {
		if s.Info.SessionName == target.sessionName {
			return s.Info.ID
		}
	}
	return ""
}

// sessionNudgeHeldErrorCode is the error code of a --json run whose work
// notice was held.
const sessionNudgeHeldErrorCode = "work_notice_held"

// sessionNudgeHeldJSON is the --json payload of a held work notice: the shared
// failure envelope (schemas/failure.schema.json) and why it was held.
type sessionNudgeHeldJSON struct {
	jsonSchemaErrorPayload
	WorkNotice sessionNudgeHeldNotice `json:"work_notice"`
}

type sessionNudgeHeldNotice struct {
	// Held is "seat", "pool", "lock" or "told" (workNoticeHold).
	Held workNoticeHold `json:"held"`
	// DeliveredAt and Claim describe the notice a --told-since hold found:
	// when it reached the session, and the bead the session had claimed then,
	// omitted for none.
	DeliveredAt string `json:"delivered_at,omitempty"`
	Claim       string `json:"claim,omitempty"`
}

// writeHeldSessionNudge reports a held work notice. It exits non-zero, so that
// a sender that only reads the exit status keeps its notice to send again.
func writeHeldSessionNudge(target nudgeTarget, notice sessionNudgeHeldNotice, jsonOutput bool, stdout, stderr io.Writer) int {
	message := fmt.Sprintf("work notice to %s held: %s", target.agentKey(), notice.Held.reason())
	fmt.Fprintf(stderr, "gc session nudge: %s\n", message) //nolint:errcheck // best-effort stderr
	if !jsonOutput {
		return 1
	}
	if err := writeCLIJSONLine(stdout, sessionNudgeHeldJSON{
		jsonSchemaErrorPayload: jsonSchemaErrorPayload{
			SchemaVersion: "1",
			Error:         jsonSchemaErrorDetail{Code: sessionNudgeHeldErrorCode, Message: message, ExitCode: 1},
		},
		WorkNotice: notice,
	}); err != nil {
		fmt.Fprintf(stderr, "gc session nudge: writing JSON result: %v\n", err) //nolint:errcheck // best-effort stderr
	}
	return 1
}

// atMostTold is the pool limit of a sender that knows how many seats the
// pool's demand calls for.
func atMostTold(n int) func([]sessionpkg.ListedSession) int {
	return func([]sessionpkg.ListedSession) int { return n }
}

// boundTriggerSeats is the pool limit of a first notice about a bound trigger:
// one seat for each trigger a seat of the pool is bound to and has not
// claimed, and one spare.
func boundTriggerSeats(pool []sessionpkg.ListedSession) int {
	triggers := make(map[string]bool)
	for _, s := range pool {
		trigger := strings.TrimSpace(s.Response.Metadata[beadmeta.TriggerBeadIDMetadataKey])
		if trigger != "" && trigger != strings.TrimSpace(s.Response.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey]) {
			triggers[trigger] = true
		}
	}
	return len(triggers) + 1
}

// lockWorkNotices takes the city's work-notice lock, polling for at most wait.
// A lock another sender still holds then answers filelock.ErrBusy.
func lockWorkNotices(cityPath string, wait time.Duration) (unlock func(), err error) {
	path := citylayout.RuntimePath(cityPath, workNoticeLockFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating the work notice lock directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the work notice lock: %w", err)
	}
	deadline := time.Now().Add(wait)
	for {
		lock, err := filelock.Acquire(f, filelock.Options{Mode: filelock.Exclusive, NonBlocking: true, Label: path})
		if err == nil {
			return func() {
				_ = lock.Release()
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, filelock.ErrBusy) || !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("locking work notices: %w", err)
		}
		time.Sleep(workNoticeLockPoll)
	}
}
