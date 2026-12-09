package worker

import (
	"context"

	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// Pending surfaces any current blocking interaction.
func (h *SessionHandle) Pending(ctx context.Context) (*PendingInteraction, error) {
	pending, _, err := h.PendingStatus(ctx)
	return pending, err
}

// PendingStatus reports both the current interaction, if any, and whether the
// underlying runtime supports interactive blocking requests at all.
//
// It decides from the persisted session first and probes the runtime only for
// a session whose backend may hold an interaction: a closed or dormant session,
// or one served by a backend without structured interactions (a hybrid's k8s
// leg), answers (nil, false) with no runtime call. The enriched read after that
// still turns a stale active session whose runtime is gone into asleep.
func (h *SessionHandle) PendingStatus(context.Context) (*PendingInteraction, bool, error) {
	id := h.currentSessionID()
	if id == "" {
		return nil, false, nil
	}
	info, err := h.manager.GetPersisted(id)
	if err != nil {
		return nil, false, err
	}
	if pendingSkipsSession(info) || h.manager.InteractionUnsupported(info.SessionName) {
		return nil, false, nil
	}
	if pendingSkipsSession(h.manager.EnrichInfo(info)) {
		return nil, false, nil
	}
	pending, supported, err := h.manager.Pending(id)
	if err != nil {
		return nil, false, err
	}
	if !supported || pending == nil {
		return nil, supported, nil
	}
	return &PendingInteraction{
		RequestID: pending.RequestID,
		Kind:      pending.Kind,
		Prompt:    pending.Prompt,
		Options:   append([]string(nil), pending.Options...),
		Metadata:  cloneStringMap(pending.Metadata),
	}, true, nil
}

// Respond resolves the current blocking interaction, only in the
// incarnation req.Fence names when it is set.
func (h *SessionHandle) Respond(ctx context.Context, req InteractionResponse) error {
	id := h.currentSessionID()
	if id == "" {
		return sessionpkg.ErrNoPendingInteraction
	}
	response := runtime.InteractionResponse{
		RequestID: req.RequestID,
		Action:    req.Action,
		Text:      req.Text,
		Metadata:  cloneStringMap(req.Metadata),
	}
	if !req.Fence.IsZero() {
		return h.manager.RespondFenced(ctx, id, req.Fence, response)
	}
	return h.manager.Respond(id, response)
}

// pendingSkipsSession reports that a session cannot hold a pending
// interaction: it is closed, or its state is dormant.
func pendingSkipsSession(info sessionpkg.Info) bool {
	if info.Closed {
		return true
	}
	switch info.State {
	case sessionpkg.StateAsleep, sessionpkg.StateSuspended, sessionpkg.StateDrained, sessionpkg.StateArchived:
		return true
	}
	return false
}
