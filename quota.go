package beesuh

import (
	"context"
	"errors"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/rhiza"
)

// ErrQuotaExceeded is returned when a workspace reaches its configured daily
// or monthly token quota.
var ErrQuotaExceeded = errors.New("beesuh: workspace token quota exceeded")

// TokenQuotaLimits bounds per-workspace token consumption across UTC calendar
// days and months. Zero disables the corresponding limit.
type TokenQuotaLimits struct {
	DailyTokensPerWorkspace   int64
	MonthlyTokensPerWorkspace int64
}

func (q TokenQuotaLimits) valid() bool {
	return q.DailyTokensPerWorkspace >= 0 && q.MonthlyTokensPerWorkspace >= 0
}

func (q TokenQuotaLimits) enabled() bool {
	return q.DailyTokensPerWorkspace > 0 || q.MonthlyTokensPerWorkspace > 0
}

// TokenUsageSnapshot reports a workspace's current UTC day and month token
// consumption alongside its configured limits.
type TokenUsageSnapshot struct {
	WorkspaceID   string `json:"workspace_id"`
	DayKey        string `json:"day_key"`
	DailyTokens   int64  `json:"daily_tokens"`
	DailyLimit    int64  `json:"daily_limit,omitempty"`
	MonthKey      string `json:"month_key"`
	MonthlyTokens int64  `json:"monthly_tokens"`
	MonthlyLimit  int64  `json:"monthly_limit,omitempty"`
}

func tokenPeriodKeys(now time.Time) (dayKey, monthKey string) {
	u := now.UTC()
	return u.Format("2006-01-02"), u.Format("2006-01")
}

func (r *Runtime) checkTokenQuota(ctx context.Context, scopedWorkspace string) error {
	if !r.opts.TokenQuota.enabled() {
		return nil
	}
	dayKey, monthKey := tokenPeriodKeys(time.Now())
	rows, err := r.query(ctx, `SELECT period_kind, total_tokens FROM workspace_token_usage WHERE workspace=? AND ((period_kind='day' AND period_key=?) OR (period_kind='month' AND period_key=?))`, scopedWorkspace, dayKey, monthKey)
	if err != nil {
		return err
	}
	var daily, monthly int64
	for _, row := range rows {
		switch stringVal(row[0]) {
		case "day":
			daily = int64Val(row[1])
		case "month":
			monthly = int64Val(row[1])
		}
	}
	if r.opts.TokenQuota.DailyTokensPerWorkspace > 0 && daily >= r.opts.TokenQuota.DailyTokensPerWorkspace {
		return ErrQuotaExceeded
	}
	if r.opts.TokenQuota.MonthlyTokensPerWorkspace > 0 && monthly >= r.opts.TokenQuota.MonthlyTokensPerWorkspace {
		return ErrQuotaExceeded
	}
	return nil
}

func (r *Runtime) recordTokenUsage(ctx context.Context, scopedWorkspace string, usage model.Usage) error {
	prompt := max(int64(0), int64(usage.PromptTokens))
	completion := max(int64(0), int64(usage.CompletionTokens))
	total := max(int64(0), int64(usage.TotalTokens))
	if total <= 0 {
		total = prompt + completion
	}
	if total <= 0 {
		return nil
	}
	dayKey, monthKey := tokenPeriodKeys(time.Now())
	upsert := `INSERT INTO workspace_token_usage(workspace,period_kind,period_key,prompt_tokens,completion_tokens,total_tokens)
VALUES(?,?,?,?,?,?)
ON CONFLICT(workspace,period_kind,period_key) DO UPDATE SET
  prompt_tokens=prompt_tokens+excluded.prompt_tokens,
  completion_tokens=completion_tokens+excluded.completion_tokens,
  total_tokens=total_tokens+excluded.total_tokens`
	return r.mutate(ctx, []rhiza.SQLStatement{
		{SQL: upsert, Args: []any{scopedWorkspace, "day", dayKey, prompt, completion, total}},
		{SQL: upsert, Args: []any{scopedWorkspace, "month", monthKey, prompt, completion, total}},
	})
}

// WorkspaceTokenUsage returns the current UTC daily and monthly token usage
// for workspace.
func (r *Runtime) WorkspaceTokenUsage(ctx context.Context, workspace string) (TokenUsageSnapshot, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return TokenUsageSnapshot{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return TokenUsageSnapshot{}, ErrClosed
	}
	if err := validIdentity(workspace); err != nil {
		return TokenUsageSnapshot{}, ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return TokenUsageSnapshot{}, err
	}
	dayKey, monthKey := tokenPeriodKeys(time.Now())
	rows, err := r.query(ctx, `SELECT period_kind, total_tokens FROM workspace_token_usage WHERE workspace=? AND ((period_kind='day' AND period_key=?) OR (period_kind='month' AND period_key=?))`, scoped, dayKey, monthKey)
	if err != nil {
		return TokenUsageSnapshot{}, err
	}
	snap := TokenUsageSnapshot{
		WorkspaceID:  scoped,
		DayKey:       dayKey,
		DailyLimit:   r.opts.TokenQuota.DailyTokensPerWorkspace,
		MonthKey:     monthKey,
		MonthlyLimit: r.opts.TokenQuota.MonthlyTokensPerWorkspace,
	}
	for _, row := range rows {
		switch stringVal(row[0]) {
		case "day":
			snap.DailyTokens = int64Val(row[1])
		case "month":
			snap.MonthlyTokens = int64Val(row[1])
		}
	}
	return snap, nil
}
