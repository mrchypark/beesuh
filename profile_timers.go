package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mrchypark/beesuh/auth"
	"github.com/mrchypark/rhiza"
)

const (
	maxSchedulesPerProfile = 32
	maxFollowUpTTLSeconds  = 604800 // 7 days
)

// ProfileSchedule defines one recurring 5-field cron schedule synced to an
// AgentProfile in a workspace.
type ProfileSchedule struct {
	ScheduleID       string `json:"schedule_id"`
	Cron             string `json:"cron"`
	Timezone         string `json:"timezone,omitempty"`
	TargetKey        string `json:"target_key,omitempty"`
	SessionKey       string `json:"session_key,omitempty"`
	Prompt           string `json:"prompt,omitempty"`
	Provider         string `json:"provider,omitempty"`
	ModelTier        string `json:"model_tier,omitempty"`
	ConnectionID     string `json:"connection_id,omitempty"`
	ToolConnectionID string `json:"tool_connection_id,omitempty"`
	Enabled          bool   `json:"enabled"`
}

// FollowUpPolicy bounds agent-initiated follow-up timers for a profile.
type FollowUpPolicy struct {
	Enabled               bool  `json:"enabled"`
	MaxChainDepth         int   `json:"max_chain_depth,omitempty"`
	MaxActivePerWorkspace int   `json:"max_active_per_workspace,omitempty"`
	MaxTTLSeconds         int64 `json:"max_ttl_seconds,omitempty"`
}

// ProfileTimerPolicy is the declarative schedule and follow-up policy synced
// via GET/PUT /v1/profiles/{agent_id}/timers.
type ProfileTimerPolicy struct {
	WorkspaceID    string            `json:"workspace_id"`
	AgentID        string            `json:"agent_id,omitempty"`
	Schedules      []ProfileSchedule `json:"schedules,omitempty"`
	FollowUpPolicy FollowUpPolicy    `json:"followup_policy"`
	UpdatedAt      int64             `json:"updated_at,omitempty"`
}

// SyncProfileTimerPolicy atomically persists policy for (workspace, agentID),
// creates/updates recurring cron schedule timers for enabled entries, and
// cancels disabled or removed schedule timers for that profile.
func (r *Runtime) SyncProfileTimerPolicy(ctx context.Context, agentID string, policy ProfileTimerPolicy) (ProfileTimerPolicy, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return ProfileTimerPolicy{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ProfileTimerPolicy{}, ErrClosed
	}
	if !validSkillName(agentID) || validIdentity(policy.WorkspaceID) != nil {
		return ProfileTimerPolicy{}, ErrInvalidInput
	}
	if _, ok := r.native.lookupAgentProfile(agentID); !ok {
		return ProfileTimerPolicy{}, ErrNotFound
	}
	if len(policy.Schedules) > maxSchedulesPerProfile {
		return ProfileTimerPolicy{}, errors.Join(ErrInvalidInput, fmt.Errorf("beesuh: at most %d schedules per profile", maxSchedulesPerProfile))
	}
	if policy.FollowUpPolicy.MaxChainDepth < 0 || policy.FollowUpPolicy.MaxChainDepth > r.native.opts.MaxTimerChainDepth {
		return ProfileTimerPolicy{}, errors.Join(ErrForbidden, errors.New("beesuh: followup_policy.max_chain_depth exceeds runtime ceiling"))
	}
	if policy.FollowUpPolicy.MaxActivePerWorkspace < 0 || policy.FollowUpPolicy.MaxActivePerWorkspace > maxPendingTimersPerWorkspace {
		return ProfileTimerPolicy{}, errors.Join(ErrInvalidInput, errors.New("beesuh: invalid followup_policy.max_active_per_workspace"))
	}
	if policy.FollowUpPolicy.MaxTTLSeconds < 0 || policy.FollowUpPolicy.MaxTTLSeconds > maxFollowUpTTLSeconds {
		return ProfileTimerPolicy{}, errors.Join(ErrInvalidInput, errors.New("beesuh: invalid followup_policy.max_ttl_seconds"))
	}

	var principal Principal
	var err error
	if r.opts.RequireIdentity {
		principal, err = r.requirePrincipal(ctx)
		if err != nil {
			return ProfileTimerPolicy{}, err
		}
		if r.opts.PrepareAsync == nil {
			return ProfileTimerPolicy{}, auth.ErrUnavailable
		}
	}
	scoped, err := r.scopedWorkspace(ctx, policy.WorkspaceID)
	if err != nil {
		return ProfileTimerPolicy{}, err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return ProfileTimerPolicy{}, err
	}
	if r.opts.RequireIdentity {
		_, cleanup, err := r.prepareAsyncContext(WithPrincipal(context.Background(), principal), principal)
		cleanup()
		if err != nil {
			return ProfileTimerPolicy{}, auth.ErrUnavailable
		}
	}

	policy.AgentID = agentID
	now := time.Now().UTC()
	nowUnix := now.Unix()
	policy.UpdatedAt = nowUnix

	seenSched := map[string]bool{}
	activeTimerIDs := make([]string, 0, len(policy.Schedules))
	stmts := make([]rhiza.SQLStatement, 0, len(policy.Schedules)+3)

	// Cancel previously synced recurring schedule timers for this profile before
	// upserting currently enabled ones so disabled/removed schedules stop firing.
	schedPrefix := "sched_" + agentID + "_%"
	stmts = append(stmts, rhiza.SQLStatement{
		SQL:  `UPDATE agent_timers SET state='cancelled', updated_at=? WHERE workspace=? AND agent_id=? AND kind='schedule' AND cron_expr<>'' AND timer_id LIKE ? AND state='pending'`,
		Args: []any{nowUnix, scoped, agentID, schedPrefix},
	})

	maxDepth := policy.FollowUpPolicy.MaxChainDepth
	if maxDepth == 0 {
		maxDepth = r.native.opts.MaxTimerChainDepth
	}

	for _, sched := range policy.Schedules {
		if !validSkillName(sched.ScheduleID) || seenSched[sched.ScheduleID] {
			return ProfileTimerPolicy{}, errors.Join(ErrInvalidInput, errors.New("beesuh: schedule_id must be unique and valid"))
		}
		seenSched[sched.ScheduleID] = true
		if len(sched.TargetKey) > 256 || len(sched.SessionKey) > 256 || len(sched.Prompt) > 4096 || strings.ContainsAny(sched.TargetKey+sched.SessionKey+sched.Prompt, "\x00") {
			return ProfileTimerPolicy{}, ErrInvalidInput
		}
		if !validModelTier(sched.ModelTier) {
			return ProfileTimerPolicy{}, ErrInvalidInput
		}
		nextFire, err := nextCronTime(sched.Cron, sched.Timezone, now)
		if err != nil {
			return ProfileTimerPolicy{}, errors.Join(ErrInvalidInput, err)
		}
		if !sched.Enabled {
			continue
		}
		timerID := "sched_" + agentID + "_" + sched.ScheduleID
		activeTimerIDs = append(activeTimerIDs, timerID)
		sessionKey := strings.TrimSpace(sched.SessionKey)
		if sessionKey == "" {
			sessionKey = "sched_" + agentID + "_" + sched.ScheduleID
		}
		promptText := strings.TrimSpace(sched.Prompt)
		if promptText == "" {
			promptText = fmt.Sprintf("Scheduled run %q for target %q", sched.ScheduleID, sched.TargetKey)
		}
		req := Request{
			WorkspaceID:      policy.WorkspaceID,
			SessionKey:       sessionKey,
			RequestID:        "sched_" + digest([]string{scoped, timerID, strconv.FormatInt(nextFire.Unix(), 10)})[:32],
			Provider:         sched.Provider,
			ModelTier:        sched.ModelTier,
			AgentID:          agentID,
			TargetKey:        sched.TargetKey,
			ChainDepth:       0,
			MaxChainDepth:    maxDepth,
			ConnectionID:     sched.ConnectionID,
			ToolConnectionID: sched.ToolConnectionID,
			Prompt:           Prompt{Text: promptText},
		}
		prepared, _, _, err := r.prepareRun(ctx, req)
		if err != nil {
			return ProfileTimerPolicy{}, err
		}
		req.Provider = prepared.Provider
		payload, principalJSON, err := encodeAgentTask(principal, req)
		if err != nil {
			return ProfileTimerPolicy{}, err
		}
		tz := strings.TrimSpace(sched.Timezone)
		if tz == "" {
			tz = "UTC"
		}
		stmts = append(stmts, rhiza.SQLStatement{
			SQL: `INSERT INTO agent_timers(workspace,timer_id,agent_id,session_key,target_key,kind,fire_at,cron_expr,timezone,cancel_on_event_key,chain_depth,max_chain_depth,principal,request,state,fired_request_id,created_at,updated_at)
SELECT ?,?,?,?,?,'schedule',?,?,?,'',0,?,?,?,'pending','',?,?
WHERE (SELECT COUNT(*) FROM agent_timers WHERE workspace=? AND state='pending') < ?
  AND (SELECT COUNT(*) FROM agent_timers WHERE state='pending') < ?
ON CONFLICT(workspace,timer_id) DO UPDATE SET
  agent_id=excluded.agent_id,
  session_key=excluded.session_key,
  target_key=excluded.target_key,
  kind='schedule',
  fire_at=excluded.fire_at,
  cron_expr=excluded.cron_expr,
  timezone=excluded.timezone,
  cancel_on_event_key='',
  chain_depth=0,
  max_chain_depth=excluded.max_chain_depth,
  principal=excluded.principal,
  request=excluded.request,
  state='pending',
  fired_request_id='',
  updated_at=excluded.updated_at`,
			Args: []any{
				scoped, timerID, agentID, sessionKey, sched.TargetKey,
				nextFire.UTC().Unix(), strings.TrimSpace(sched.Cron), tz,
				maxDepth, principalJSON, payload, nowUnix, nowUnix,
				scoped, maxPendingTimersPerWorkspace, maxPendingTimersGlobal,
			},
			ExpectedRowsAffected: one(),
		})
	}

	policyRaw, err := json.Marshal(policy)
	if err != nil || len(policyRaw) > 32<<10 {
		return ProfileTimerPolicy{}, ErrInvalidInput
	}
	stmts = append(stmts, rhiza.SQLStatement{
		SQL:  `INSERT INTO agent_timer_policies(workspace,agent_id,policy_json,updated_at) VALUES(?,?,?,?) ON CONFLICT(workspace,agent_id) DO UPDATE SET policy_json=excluded.policy_json,updated_at=excluded.updated_at`,
		Args: []any{scoped, agentID, string(policyRaw), nowUnix},
	})
	if err := r.mutate(ctx, stmts); err != nil {
		if capacityRejected(err) {
			return ProfileTimerPolicy{}, &CapacityError{Resource: "pending timers", Limit: maxPendingTimersPerWorkspace}
		}
		return ProfileTimerPolicy{}, err
	}
	if len(activeTimerIDs) > 0 {
		r.wakeTimerWorker()
	}
	return policy, nil
}

// GetProfileTimerPolicy retrieves the synced schedule and follow-up policy for
// (workspace, agentID).
func (r *Runtime) GetProfileTimerPolicy(ctx context.Context, workspace, agentID string) (ProfileTimerPolicy, bool, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return ProfileTimerPolicy{}, false, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ProfileTimerPolicy{}, false, ErrClosed
	}
	if !validSkillName(agentID) || validIdentity(workspace) != nil {
		return ProfileTimerPolicy{}, false, ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return ProfileTimerPolicy{}, false, err
	}
	return r.loadProfileTimerPolicy(ctx, scoped, workspace, agentID)
}

func (r *Runtime) loadProfileTimerPolicy(ctx context.Context, scopedWorkspace, publicWorkspace, agentID string) (ProfileTimerPolicy, bool, error) {
	if agentID == "" {
		return ProfileTimerPolicy{}, false, nil
	}
	rows, err := r.query(ctx, `SELECT policy_json, updated_at FROM agent_timer_policies WHERE workspace=? AND agent_id=?`, scopedWorkspace, agentID)
	if err != nil || len(rows) == 0 {
		return ProfileTimerPolicy{}, false, err
	}
	var policy ProfileTimerPolicy
	if err := json.Unmarshal([]byte(stringVal(rows[0][0])), &policy); err != nil {
		return ProfileTimerPolicy{}, false, err
	}
	policy.WorkspaceID = publicWorkspace
	policy.AgentID = agentID
	policy.UpdatedAt = int64Val(rows[0][1])
	return policy, true, nil
}

// --- Minimal stdlib-only 5-field cron evaluator (min hour dom month dow) ---

type cronSpec struct {
	min     [60]bool
	hour    [24]bool
	dom     [32]bool
	month   [13]bool
	dow     [7]bool
	domWild bool
	dowWild bool
}

func parseCronField(field string, minVal, maxVal int, dst []bool) error {
	if field == "" {
		return errors.New("beesuh: empty cron field")
	}
	for _, part := range strings.Split(field, ",") {
		step := 1
		rangePart := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			s, err := strconv.Atoi(part[idx+1:])
			if err != nil || s <= 0 {
				return fmt.Errorf("beesuh: invalid cron step %q", part)
			}
			step = s
			rangePart = part[:idx]
		}
		var start, end int
		switch {
		case rangePart == "*":
			start, end = minVal, maxVal
		case strings.Contains(rangePart, "-"):
			bounds := strings.SplitN(rangePart, "-", 2)
			a, err1 := strconv.Atoi(bounds[0])
			b, err2 := strconv.Atoi(bounds[1])
			if err1 != nil || err2 != nil || a < minVal || b > maxVal || a > b {
				return fmt.Errorf("beesuh: invalid cron range %q", part)
			}
			start, end = a, b
		default:
			v, err := strconv.Atoi(rangePart)
			if err != nil || v < minVal || v > maxVal {
				return fmt.Errorf("beesuh: invalid cron value %q", part)
			}
			start, end = v, v
			if strings.Contains(part, "/") {
				end = maxVal
			}
		}
		for v := start; v <= end; v += step {
			dst[v] = true
		}
	}
	return nil
}

func parseCron5(expr string) (cronSpec, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronSpec{}, errors.New("beesuh: cron expression must have exactly 5 fields")
	}
	var spec cronSpec
	if err := parseCronField(fields[0], 0, 59, spec.min[:]); err != nil {
		return cronSpec{}, err
	}
	if err := parseCronField(fields[1], 0, 23, spec.hour[:]); err != nil {
		return cronSpec{}, err
	}
	spec.domWild = fields[2] == "*"
	spec.dowWild = fields[4] == "*"
	if err := parseCronField(fields[2], 1, 31, spec.dom[:]); err != nil {
		return cronSpec{}, err
	}
	if err := parseCronField(fields[3], 1, 12, spec.month[:]); err != nil {
		return cronSpec{}, err
	}
	// Accept 0..7 in dow field, folding 7 into Sunday (0) after parsing so
	// ranges like 5-7, 1-7, 0-7, and */7 behave per standard 5-field cron.
	var dow [8]bool
	if err := parseCronField(fields[4], 0, 7, dow[:]); err != nil {
		return cronSpec{}, err
	}
	copy(spec.dow[:], dow[:7])
	if dow[7] {
		spec.dow[0] = true
	}
	return spec, nil
}

func nextCronTime(expr, timezone string, after time.Time) (time.Time, error) {
	spec, err := parseCron5(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc := time.UTC
	if strings.TrimSpace(timezone) != "" {
		loaded, err := time.LoadLocation(strings.TrimSpace(timezone))
		if err != nil {
			return time.Time{}, fmt.Errorf("beesuh: invalid timezone %q", timezone)
		}
		loc = loaded
	}
	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !spec.month[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		domMatch := spec.dom[t.Day()]
		dowMatch := spec.dow[int(t.Weekday())]
		dayOK := domMatch && dowMatch
		if !spec.domWild && !spec.dowWild {
			dayOK = domMatch || dowMatch
		}
		if !dayOK {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !spec.hour[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !spec.min[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t.UTC(), nil
	}
	return time.Time{}, errors.New("beesuh: cron expression has no occurrence within 5 years")
}
