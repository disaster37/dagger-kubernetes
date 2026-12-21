package domain

import (
	"context"
	"regexp"
	"time"
)

// validTraceIDRe bounds client-supplied trace IDs: they are persisted as the
// trace_meta primary key and reflected into delete selectors, so their length
// and charset are constrained. Real Dagger trace IDs are 32-char hex; the
// 16..128 range tolerates shorter/longer hex IDs while rejecting unbounded
// inputs that would blow up delete-selector URLs or FSM memory (CWE-20/CWE-400).
var validTraceIDRe = regexp.MustCompile(`^[a-fA-F0-9]{16,128}$`)

// ValidTraceID reports whether id is a syntactically valid trace ID (hex, at
// least 16 chars) — the same shape the Loki/VictoriaMetrics delete paths and
// the trace_meta primary key require.
func ValidTraceID(id string) bool {
	return validTraceIDRe.MatchString(id)
}

// validTraceIDKeyRe bounds the tolerant client-supplied trace_meta primary key
// charset: a leading alphanumeric followed by up to 127 alphanumerics, dots,
// underscores, or hyphens (CWE-20/CWE-770). This is NOT the hex-only
// delete-target charset enforced by ValidTraceID.
var validTraceIDKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidTraceIDKey reports whether id is a valid trace_meta primary key (the
// tolerant client-supplied charset; NOT the hex-only delete-target charset
// enforced by ValidTraceID).
func ValidTraceIDKey(id string) bool {
	return validTraceIDKeyRe.MatchString(id)
}

// TraceMeta is the persisted metadata for a trace, used for scoped listing
// and visibility checks.
type TraceMeta struct {
	TraceID       string `json:"trace_id"`
	OrgID         string `json:"org_id,omitempty"`
	UserID        string `json:"user_id,omitempty"`
	GroupID       string `json:"group_id,omitempty"`
	ProjectName   string `json:"project_name,omitempty"`
	Status        string `json:"status,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	Version       string `json:"version,omitempty"`
	CIProvider    string `json:"ci_provider,omitempty"`
	CIRepo        string `json:"ci_repo,omitempty"`
	// CheckName and ModuleCommit are derived from client-influenced OTLP span
	// attributes (`dagger.io/check.name`, `dagger.io/module.commit`). They are
	// lookup keys for server-side check correlation only and are never trusted
	// for authorization decisions.
	CheckName    string `json:"check_name,omitempty"`
	ModuleCommit string `json:"module_commit,omitempty"`
	// Origin classifies where the pipeline executed (issue #91). "" (legacy) = "user".
	Origin     string    `json:"origin,omitempty"`   // "user" | "dagger-kubernetes" | "remote-ci"
	RunKind    string    `json:"run_kind,omitempty"` // "checks" | "workflow" | ""
	DurationMS int64     `json:"duration_ms"`
	StartedAt  time.Time `json:"started_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TraceListResult enriches TraceMeta with joined display names.
type TraceListResult struct {
	TraceMeta
	GroupName string `json:"group_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

// Listing limits shared by the handler (query parsing) and the repository
// (defensive clamping).
const (
	DefaultTraceLimit = 100
	MaxTraceLimit     = 500
)

// TraceFilter scopes a trace listing query.
type TraceFilter struct {
	OrgID             string   // "" = no org restriction
	GroupIDs          []string // empty = no group restriction (admin)
	IncludeUnassigned bool     // admin: true (all); user: only their own user_id fallback
	UnassignedOnly    bool     // admin "unassigned" view: only traces without a group
	UserID            string   // owner fallback for unassigned traces
	CIRepo            string   // case-insensitive substring on ci_repo/project_name; "" = none
	Username          string   // case-insensitive substring on joined username; "" = none
	Limit             int      // default DefaultTraceLimit, max MaxTraceLimit
	// Issue #91 pipeline visibility filters. These can only narrow, never widen,
	// the existing org/group/user scoping above.
	Origins  []string // empty = server default (["user","dagger-kubernetes"]); values: "user","dagger-kubernetes","remote-ci"
	RunKinds []string // empty = all; values: "checks","workflow"
	Mine     *bool    // nil = server default; true = only caller's user_id; false = exclude caller's
}

// TraceMetaRepository is the persistence interface for trace metadata.
type TraceMetaRepository interface {
	UpsertProvision(ctx context.Context, orgID, traceID, userID, version string) error
	UpsertIngest(ctx context.Context, m *TraceMeta) error
	Get(ctx context.Context, traceID string) (*TraceMeta, error)
	List(ctx context.Context, f *TraceFilter) ([]*TraceListResult, error)

	// ListByCheck returns trace_meta rows for one organization whose check
	// name matches exactly and whose module commit matches commitSHA (equal
	// case-insensitively, or a hex prefix of at least 7 characters). Used by
	// check-trace backfill; an empty org/name/commit matches nothing.
	ListByCheck(ctx context.Context, orgID, checkName, commitSHA string) ([]*TraceMeta, error)

	// ListBefore returns trace_meta rows whose COALESCE(started_at, updated_at)
	// is older than cutoff. When protectRunning is true, rows with status ""
	// or "running" are excluded. Used by the history GC sweeper to enumerate
	// purge candidates without the 500-row List cap.
	ListBefore(ctx context.Context, cutoff time.Time, protectRunning bool) ([]*TraceMeta, error)

	// ListRunning returns trace_meta rows with a non-terminal status ("" or
	// "running") and a non-empty engine version, sorted for determinism. Used by
	// the metrics recorder to enumerate in-flight pipelines.
	ListRunning(ctx context.Context) ([]*TraceMeta, error)

	// Delete removes a single trace_meta row. Idempotent: a missing row
	// returns nil.
	Delete(ctx context.Context, traceID string) error

	// MarkFailed transitions a non-terminal trace (status "" or "running") to
	// "failed" with the given reason. Idempotent: a trace already in a terminal
	// state ("success"/"failed") is not modified. Returns transitioned=true
	// when the status actually changed.
	MarkFailed(ctx context.Context, traceID, reason string) (transitioned bool, err error)

	// Stats returns the total trace count and the oldest COALESCE(started_at,
	// updated_at) timestamp (zero time when no traces exist). Cheap FSM read.
	Stats(ctx context.Context, orgID string) (count int, oldest time.Time, err error)
}
