//go:build e2e

package rafthelpers

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"time"
)

// bootstrapAdminPasswordPath is where the supervisor writes the generated
// first-boot admin password: <database.dir>/bootstrap-admin-password, and the
// chart renders database.dir=/var/lib/dagger-kubernetes (templates/configmap.yaml).
const bootstrapAdminPasswordPath = "/var/lib/dagger-kubernetes/bootstrap-admin-password" //nolint:gosec // file path, not a credential

// perWriteTimeout bounds one write-loop HTTP attempt. It must exceed the
// forwarder's total retry budget (server.forward_retry.total_budget, 5s) so a
// slow but honest 502/503 is recorded with its status instead of surfacing as
// a client-side timeout.
const perWriteTimeout = 15 * time.Second

// ControlAccess is an authenticated HTTP path from the test host into the
// control Service. Keep-alives are disabled so every request takes a fresh
// trip through the Service's kube-proxy endpoint selection — the same
// semantics as the curl-per-write live rollout test, and the path that
// exercises endpoint propagation during pod transitions.
//
// The control plane serves HTTPS with the cluster-minted dataplane keypair
// (chart: supervisor.probes.scheme=HTTPS; internal_control_url is https://),
// so the base URL is https:// and TLS verification is deliberately skipped:
// the serving certificate is minted per cluster by a CA that exists only
// inside the cluster, and its SANs are in-cluster DNS names, never the node
// IP the test host dials. This is a disposable kind cluster; skipping
// verification here does not weaken any production path.
type ControlAccess struct {
	BaseURL string
	Client  *http.Client
	Token   string
}

// newDirectClient returns an HTTP client that talks to the cluster directly:
// no proxy (the cluster node IP must never be routed through an ambient
// HTTP_PROXY), no keep-alives, and no TLS verification (see ControlAccess).
func newDirectClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			Proxy:             nil,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // documented on ControlAccess
		},
	}
}

// ExposeControlService patches the control Service to type NodePort so the
// test host can reach it, and returns the base URL plus a restore function
// that returns the Service to ClusterIP.
//
// The host cannot route the Service ClusterIP, and `kubectl port-forward` to a
// Service pins one backend pod for the lifetime of the forward — a dying pod
// would then surface as connection-refused failures that the Service itself
// would have routed around, masking exactly the endpoint-propagation behaviour
// these scenarios measure. NodePort traffic enters the node and is DNAT'd by
// the same kube-proxy endpoint rules as ClusterIP traffic, so writes still
// traverse the real Service load-balancing.
func (c *Cluster) ExposeControlService(ctx context.Context) (serviceURL string, restoreFn func(context.Context), err error) {
	svc := fmt.Sprintf("%s-dagger-kubernetes-control", c.Release)
	if _, err := c.Run(ctx, "kubectl", "patch", "svc", svc, "-n", c.Namespace,
		"--type=merge", "-p", `{"spec":{"type":"NodePort"}}`); err != nil {
		return "", nil, fmt.Errorf("patch %s to NodePort: %w", svc, err)
	}
	restore := func(rctx context.Context) {
		// Best-effort: the disposable cluster is torn down right after.
		_, _ = c.Run(rctx, "kubectl", "patch", "svc", svc, "-n", c.Namespace,
			"--type=merge", "-p", `{"spec":{"type":"ClusterIP"}}`)
	}

	var nodePort string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := c.Run(ctx, "kubectl", "get", "svc", svc, "-n", c.Namespace,
			"-o", "jsonpath={.spec.ports[0].nodePort}")
		if err == nil && strings.TrimSpace(out) != "" {
			nodePort = strings.TrimSpace(out)
			break
		}
		select {
		case <-ctx.Done():
			return "", restore, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if nodePort == "" {
		return "", restore, fmt.Errorf("service %s was not assigned a nodePort within 30s", svc)
	}

	out, err := c.Run(ctx, "kubectl", "get", "nodes",
		"-o", "jsonpath={.items[*].status.addresses[?(@.type==\"InternalIP\")].address}")
	if err != nil {
		return "", restore, fmt.Errorf("list node InternalIPs: %w", err)
	}

	// kube-proxy needs a moment to program the NodePort rules after the
	// patch; probe /healthz (unauthenticated) on every node IP until one
	// answers, bounded by the scenario context. The last probe error is
	// kept so a failure says what actually happened.
	probeDeadline := time.Now().Add(60 * time.Second)
	var lastProbeErr error
	for _, ip := range strings.Fields(out) {
		baseURL := fmt.Sprintf("https://%s:%s", ip, nodePort)
		for time.Now().Before(probeDeadline) {
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/healthz", http.NoBody)
			if err != nil {
				cancel()
				return "", restore, err
			}
			resp, err := newDirectClient().Do(req)
			cancel()
			if err != nil {
				lastProbeErr = err
			} else {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return baseURL, restore, nil
				}
				lastProbeErr = fmt.Errorf("GET %s/healthz returned %d", baseURL, resp.StatusCode)
			}
			select {
			case <-ctx.Done():
				return "", restore, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return "", restore, fmt.Errorf("no node IP answered /healthz through the NodePort within 60s (last probe: %v)", lastProbeErr)
}

// BootstrapAdminPassword reads the generated first-boot admin password from
// the supervisor pods. Only the pod that created the user holds the recovery
// file, and only until that pod's volume is replaced, so callers must read it
// while the install is still fresh.
func (c *Cluster) BootstrapAdminPassword(ctx context.Context) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		pods, err := c.SupervisorPods(ctx)
		if err != nil {
			lastErr = err
		} else {
			for _, pod := range pods {
				out, err := c.Run(ctx, "kubectl", "exec", "-n", c.Namespace, pod, "--",
					"cat", bootstrapAdminPasswordPath)
				if err == nil {
					if pw := strings.TrimSpace(out); pw != "" {
						return pw, nil
					}
				} else {
					lastErr = err
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return "", fmt.Errorf("no supervisor pod holds %s: %v", bootstrapAdminPasswordPath, lastErr)
}

// NewControlAccess logs in as the bootstrap admin and regenerates the admin
// API token, returning an authenticated ControlAccess. Regenerate (not create)
// is used so repeated calls across scenarios stay idempotent — create returns
// 409 once a token exists and its plaintext is unrecoverable.
func NewControlAccess(ctx context.Context, baseURL, username, password string) (*ControlAccess, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("cookie jar: %w", err)
	}
	client := newDirectClient()
	client.Jar = jar
	access := &ControlAccess{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Client:  client,
	}

	loginBody, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		return nil, err
	}
	status, respBody, err := access.do(ctx, http.MethodPost, "/api/v1/auth/login", loginBody, "application/json")
	if err != nil {
		return nil, fmt.Errorf("login: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("login returned %d: %s", status, truncate(string(respBody), 256))
	}

	// The session cookie from the login is carried by the jar; the access
	// JWT is short-lived (15m), so mint a long-lived API token for the loop.
	status, respBody, err = access.do(ctx, http.MethodPut, "/api/v1/tokens/me/regenerate", nil, "")
	if err != nil {
		return nil, fmt.Errorf("regenerate token: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("regenerate token returned %d: %s", status, truncate(string(respBody), 256))
	}
	var tokenResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(respBody, &tokenResp); err != nil || tokenResp.Token == "" {
		return nil, fmt.Errorf("regenerate token response missing token: %s", truncate(string(respBody), 256))
	}
	access.Token = tokenResp.Token
	return access, nil
}

// do performs one authenticated request (bearer token when set, otherwise the
// session cookie jar) and returns the status code and body.
func (a *ControlAccess) do(ctx context.Context, method, path string, body []byte, contentType string) (statusCode int, bodyBytes []byte, err error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.BaseURL+path, reader)
	if err != nil {
		return 0, nil, err
	}
	if a.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}

// RaftStatus is the subset of GET /api/v1/status the scenarios need. The status
// route is deliberately not leader-pinned, so any pod answers from its own Raft
// view within milliseconds — including while the cluster has no leader — which
// keeps leader observation latency out of the failover measurement. The keyring
// fields carry no key material and prove transport-PKI migration progress.
type RaftStatus struct {
	NodeID   string
	LeaderID string

	KeyringTerm   uint64
	KeyCount      int
	KeyModes      []string
	ActiveKeyID   string
	RotationPhase string
}

// RaftStatus reads the authenticated platform status through the Service.
func (a *ControlAccess) RaftStatus(ctx context.Context) (RaftStatus, error) {
	status, body, err := a.do(ctx, http.MethodGet, "/api/v1/status", nil, "")
	if err != nil {
		return RaftStatus{}, err
	}
	if status != http.StatusOK {
		return RaftStatus{}, fmt.Errorf("status returned %d: %s", status, truncate(string(body), 256))
	}
	var payload struct {
		Raft *struct {
			NodeID        string   `json:"node_id"`
			LeaderID      string   `json:"leader_id"`
			KeyringTerm   uint64   `json:"keyring_term"`
			KeyCount      int      `json:"key_count"`
			KeyModes      []string `json:"key_modes"`
			ActiveKeyID   string   `json:"active_key_id"`
			RotationPhase string   `json:"rotation_phase"`
		} `json:"raft"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return RaftStatus{}, fmt.Errorf("decode status: %w", err)
	}
	if payload.Raft == nil {
		return RaftStatus{}, fmt.Errorf("status response carries no raft diagnostics")
	}
	return RaftStatus{
		NodeID:        payload.Raft.NodeID,
		LeaderID:      payload.Raft.LeaderID,
		KeyringTerm:   payload.Raft.KeyringTerm,
		KeyCount:      payload.Raft.KeyCount,
		KeyModes:      payload.Raft.KeyModes,
		ActiveKeyID:   payload.Raft.ActiveKeyID,
		RotationPhase: payload.Raft.RotationPhase,
	}, nil
}

// GroupRow is one row of GET /api/v1/orgs/:org/groups.
type GroupRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ListGroups returns the org's groups as seen by whichever pod the Service
// routes to. Reads are local FSM reads, so callers must let apply lag settle
// before treating the list as authoritative.
func (a *ControlAccess) ListGroups(ctx context.Context, org string) ([]GroupRow, error) {
	status, body, err := a.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/orgs/%s/groups", org), nil, "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("list groups returned %d: %s", status, truncate(string(body), 256))
	}
	var rows []GroupRow
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("decode group list: %w", err)
	}
	return rows, nil
}

// DeleteGroup deletes one group by ID (204 on success).
func (a *ControlAccess) DeleteGroup(ctx context.Context, org, id string) error {
	status, body, err := a.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/orgs/%s/groups/%s", org, id), nil, "")
	if err != nil {
		return err
	}
	if status != http.StatusNoContent {
		return fmt.Errorf("delete group %s returned %d: %s", id, status, truncate(string(body), 256))
	}
	return nil
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}

// WriteRecord is one HTTP write attempt made by WriteLoop, recorded honestly:
// failures are kept with their timestamp, status and body, never retried away.
type WriteRecord struct {
	Seq     int
	Op      string // "create" | "delete"
	Group   string
	GroupID string
	Start   time.Time
	End     time.Time
	Status  int    // HTTP status; 0 when the request never completed
	Err     string // transport or timeout error text
	Body    string // truncated response body, kept for failures
}

// OK reports whether the attempt succeeded (2xx with no transport error).
func (r *WriteRecord) OK() bool {
	return r.Err == "" && r.Status >= 200 && r.Status < 300
}

// Overlaps reports whether the attempt was in flight at any point of
// [winStart, winEnd], including writes that started before winStart and
// finished inside or after it.
func (r *WriteRecord) Overlaps(winStart, winEnd time.Time) bool {
	return r.End.After(winStart) && r.Start.Before(winEnd)
}

// WriteLoop continuously creates and deletes one group per interval through
// the control Service, recording every attempt.
type WriteLoop struct {
	access   *ControlAccess
	org      string
	prefix   string
	interval time.Duration

	mu      sync.Mutex
	seq     int
	records []WriteRecord

	firstOK   chan struct{}
	firstOnce sync.Once
	stop      chan struct{}
	stopOnce  sync.Once
	done      chan struct{}
}

// StartWriteLoop starts the loop goroutine. The caller must call Stop.
func StartWriteLoop(ctx context.Context, access *ControlAccess, org, prefix string, interval time.Duration) *WriteLoop {
	w := &WriteLoop{
		access:   access,
		org:      org,
		prefix:   prefix,
		interval: interval,
		firstOK:  make(chan struct{}),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go w.run(ctx)
	return w
}

func (w *WriteLoop) run(ctx context.Context) {
	defer close(w.done)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.pair(ctx)
		}
	}
}

// pair performs one create+delete cycle. A failed create has no ID to delete,
// so only the create is recorded; a committed create whose response was lost
// is detected afterwards by the leftover-group check, not by retrying.
func (w *WriteLoop) pair(ctx context.Context) {
	w.mu.Lock()
	w.seq++
	seq := w.seq
	w.mu.Unlock()

	name := fmt.Sprintf("%s-%06d", w.prefix, seq)
	createPath := fmt.Sprintf("/api/v1/orgs/%s/groups", w.org)
	createBody := []byte(fmt.Sprintf(`{"name":%q}`, name))

	create := w.attempt(ctx, seq, "create", http.MethodPost, createPath, createBody, name, "")
	var groupID string
	if create.OK() {
		var row struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(create.Body), &row); err == nil {
			groupID = row.ID
		}
	}
	w.record(&create)
	if groupID == "" {
		return
	}

	deletePath := fmt.Sprintf("/api/v1/orgs/%s/groups/%s", w.org, groupID)
	del := w.attempt(ctx, seq, "delete", http.MethodDelete, deletePath, nil, name, groupID)
	w.record(&del)
	if create.OK() && del.OK() {
		w.firstOnce.Do(func() { close(w.firstOK) })
	}
}

// attempt runs one HTTP call with a bounded context and captures the outcome.
// The response body is retained (truncated) so failures are diagnosable and
// successful creates can yield the group ID.
func (w *WriteLoop) attempt(ctx context.Context, seq int, op, method, path string, body []byte, group, groupID string) WriteRecord {
	rec := WriteRecord{Seq: seq, Op: op, Group: group, GroupID: groupID, Start: time.Now()}
	reqCtx, cancel := context.WithTimeout(ctx, perWriteTimeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, w.access.BaseURL+path, reader)
	if err != nil {
		rec.End = time.Now()
		rec.Err = err.Error()
		return rec
	}
	req.Header.Set("Authorization", "Bearer "+w.access.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := w.access.Client.Do(req)
	rec.End = time.Now()
	if err != nil {
		rec.Err = err.Error()
		return rec
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	rec.Status = resp.StatusCode
	if err != nil {
		rec.Err = fmt.Sprintf("read body: %v", err)
		return rec
	}
	rec.Body = truncate(string(respBody), 512)
	return rec
}

func (w *WriteLoop) record(rec *WriteRecord) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.records = append(w.records, *rec)
}

// WaitFirstSuccess blocks until the loop completed one fully successful
// create+delete pair, proving the path works before the scenario disturbs the
// cluster.
func (w *WriteLoop) WaitFirstSuccess(ctx context.Context, timeout time.Duration) bool {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-w.firstOK:
		return true
	case <-tctx.Done():
		return false
	}
}

// Stop terminates the loop goroutine and returns every recorded attempt.
// It is idempotent so it can also be deferred as a safety net.
func (w *WriteLoop) Stop() []WriteRecord {
	w.stopOnce.Do(func() { close(w.stop) })
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]WriteRecord(nil), w.records...)
}
