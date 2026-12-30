package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/mrchypark/beesuh"
)

func (h handler) decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
		return false
	}
	if len(b) > maxBodyBytes {
		h.fail(w, errBodyTooLarge, beesuh.Result{State: "failed"})
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(new(any)) != io.EOF {
		h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
		return false
	}
	return true
}

func (h handler) resolveWorkspace(w http.ResponseWriter, r *http.Request, requested string) (string, bool) {
	if !h.identity {
		if !validID(requested) {
			h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
			return "", false
		}
		return requested, true
	}
	p, ok := beesuh.PrincipalFromContext(r.Context())
	if !ok {
		h.fail(w, beesuh.ErrUnauthenticated, beesuh.Result{State: "failed"})
		return "", false
	}
	if requested != "" && requested != p.WorkspaceID {
		h.fail(w, beesuh.ErrForbidden, beesuh.Result{State: "failed"})
		return "", false
	}
	return p.WorkspaceID, true
}

func (h handler) ingestEvent(w http.ResponseWriter, r *http.Request) {
	var evt beesuh.AgentEvent
	if !h.decodeStrictJSON(w, r, &evt) {
		return
	}
	if h.identity && evt.Prompt.System != "" {
		h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
		return
	}
	ws, ok := h.resolveWorkspace(w, r, evt.WorkspaceID)
	if !ok {
		return
	}
	evt.WorkspaceID = ws
	res, err := h.runtime.IngestEvent(r.Context(), evt)
	if errors.Is(err, beesuh.ErrAwaitingApproval) {
		h.writeJSON(w, http.StatusAccepted, res)
		return
	}
	if err != nil {
		h.fail(w, err, beesuh.Result{RequestID: res.RequestID, State: res.State})
		return
	}
	status := http.StatusAccepted
	if res.State == "timers_cancelled" || res.State == "succeeded" || res.State == "cancelled" {
		status = http.StatusOK
	}
	h.writeJSON(w, status, res)
}

func (h handler) scheduleTimer(w http.ResponseWriter, r *http.Request) {
	var spec beesuh.TimerSpec
	if !h.decodeStrictJSON(w, r, &spec) {
		return
	}
	if h.identity && spec.Prompt.System != "" {
		h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
		return
	}
	ws, ok := h.resolveWorkspace(w, r, spec.WorkspaceID)
	if !ok {
		return
	}
	spec.WorkspaceID = ws
	timer, err := h.runtime.ScheduleTimer(r.Context(), spec)
	if err != nil {
		h.fail(w, err, beesuh.Result{State: "failed"})
		return
	}
	h.writeJSON(w, http.StatusCreated, timer)
}

func (h handler) listTimers(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.resolveWorkspace(w, r, r.URL.Query().Get("workspace_id"))
	if !ok {
		return
	}
	timers, err := h.runtime.ListTimers(r.Context(), ws, r.URL.Query().Get("target_key"))
	if err != nil {
		h.fail(w, err, beesuh.Result{State: "failed"})
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"timers": timers})
}

func (h handler) cancelTimer(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.resolveWorkspace(w, r, r.URL.Query().Get("workspace_id"))
	if !ok {
		return
	}
	timerID := r.PathValue("timer_id")
	if !validID(timerID) {
		h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
		return
	}
	if err := h.runtime.CancelTimer(r.Context(), ws, timerID); err != nil {
		h.fail(w, err, beesuh.Result{State: "failed"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h handler) setCheckpoint(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceID    string          `json:"workspace_id"`
		AgentID        string          `json:"agent_id,omitempty"`
		TargetKey      string          `json:"target_key"`
		CheckpointJSON json.RawMessage `json:"checkpoint_json"`
		LastRequestID  string          `json:"last_request_id,omitempty"`
	}
	if !h.decodeStrictJSON(w, r, &body) {
		return
	}
	ws, ok := h.resolveWorkspace(w, r, body.WorkspaceID)
	if !ok {
		return
	}
	if err := h.runtime.SetCheckpoint(r.Context(), ws, body.AgentID, body.TargetKey, body.CheckpointJSON, body.LastRequestID); err != nil {
		h.fail(w, err, beesuh.Result{State: "failed"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h handler) getCheckpoint(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.resolveWorkspace(w, r, r.URL.Query().Get("workspace_id"))
	if !ok {
		return
	}
	cp, found, err := h.runtime.GetCheckpoint(r.Context(), ws, r.URL.Query().Get("agent_id"), r.URL.Query().Get("target_key"))
	if err != nil {
		h.fail(w, err, beesuh.Result{State: "failed"})
		return
	}
	if !found {
		h.fail(w, beesuh.ErrNotFound, beesuh.Result{State: "failed"})
		return
	}
	h.writeJSON(w, http.StatusOK, cp)
}

func (h handler) listProfiles(w http.ResponseWriter, r *http.Request) {
	profiles := h.runtime.ListAgentProfiles()
	if profiles == nil {
		profiles = []beesuh.AgentProfileSummary{}
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
}

func (h handler) getProfileTimerPolicy(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.resolveWorkspace(w, r, r.URL.Query().Get("workspace_id"))
	if !ok {
		return
	}
	agentID := r.PathValue("agent_id")
	if !validID(agentID) {
		h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
		return
	}
	policy, found, err := h.runtime.GetProfileTimerPolicy(r.Context(), ws, agentID)
	if err != nil {
		h.fail(w, err, beesuh.Result{State: "failed"})
		return
	}
	if !found {
		h.fail(w, beesuh.ErrNotFound, beesuh.Result{State: "failed"})
		return
	}
	h.writeJSON(w, http.StatusOK, policy)
}

func (h handler) syncProfileTimerPolicy(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agent_id")
	if !validID(agentID) {
		h.fail(w, beesuh.ErrInvalidInput, beesuh.Result{State: "failed"})
		return
	}
	var policy beesuh.ProfileTimerPolicy
	if !h.decodeStrictJSON(w, r, &policy) {
		return
	}
	ws, ok := h.resolveWorkspace(w, r, policy.WorkspaceID)
	if !ok {
		return
	}
	policy.WorkspaceID = ws
	synced, err := h.runtime.SyncProfileTimerPolicy(r.Context(), agentID, policy)
	if err != nil {
		h.fail(w, err, beesuh.Result{State: "failed"})
		return
	}
	h.writeJSON(w, http.StatusOK, synced)
}
