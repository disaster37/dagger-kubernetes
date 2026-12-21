// Package canary hosts post-deploy, environment-gated validations that need a
// live deployment and therefore MUST NOT run in CI: they are skipped unless
// the operator points them at the cluster (see the runbook in
// deploy/helm/dagger-kubernetes/README.md, "Log ingest size ladder").
package canary

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// TestLokiIngestSizeCanary replays the two shapes of the large-batch incident against
// a LIVE collector + Loki and fails if any log record is dropped:
//
//  1. the batch shape (default): CANARY_RECORDS x CANARY_RECORD_BYTES records
//     in ONE OTLP request, reproducing the incident's 3 581-record / 5.1 MB
//     burst that the 4 MiB gRPC default rejected wholesale;
//  2. the single-record shape: CANARY_RECORDS=1 with
//     CANARY_RECORD_BYTES=5242880 — one >4 MiB record, which no batch setting
//     can split (the case batching cannot solve).
//
// Required env:
//
//	CANARY_OTLP_URL   collector OTLP/HTTP logs endpoint, e.g.
//	                  http://localhost:4318/v1/logs (kubectl port-forward
//	                  svc/<release>-opentelemetry-collector 4318:4318)
//
// Optional env (verification phase; without it the test only asserts the
// collector accepted the request):
//
//	CANARY_LOKI_URL   Loki HTTP endpoint, e.g. http://localhost:3100
//	                  (kubectl port-forward svc/<release>-loki 3100:3100);
//	                  used to read loki_distributor_lines_received_total and
//	                  to confirm the canary stream is queryable.
//	CANARY_RECORDS    default 3600 (the incident batch shape)
//	CANARY_RECORD_BYTES default 1400 (measured ~1.4 KiB/record)
//	CANARY_TRACE_HEX  hex trace id (default: random)
//
// Runbook (after deploying the log ingest size ladder):
//
//	kubectl -n <ns> port-forward svc/<release>-opentelemetry-collector 4318:4318 &
//	kubectl -n <ns> port-forward svc/<release>-loki 3100:3100 &
//	CANARY_OTLP_URL=http://localhost:4318/v1/logs CANARY_LOKI_URL=http://localhost:3100 \
//	  go test ./tests/canary/ -run TestLokiIngestSizeCanary -v            # batch shape
//	CANARY_RECORDS=1 CANARY_RECORD_BYTES=5242880 \
//	CANARY_OTLP_URL=http://localhost:4318/v1/logs CANARY_LOKI_URL=http://localhost:3100 \
//	  go test ./tests/canary/ -run TestLokiIngestSizeCanary -v            # single >4 MiB record
//
// The single >4 MiB record is INGESTIBLE under the ladder but is NOT readable
// back through one query_range response (Loki's bounded read path, see
// ADR-074): the canary therefore checks ingestion via the distributor counter
// only for records above canaryQueryableBytes.
const (
	canaryQueryableBytes = 1 << 20 // records above this are counted, not queried back
	canaryDrainTimeout   = 5 * time.Minute
)

func TestLokiIngestSizeCanary(t *testing.T) {
	otlpURL := os.Getenv("CANARY_OTLP_URL")
	if otlpURL == "" {
		t.Skip("CANARY_OTLP_URL not set; the log-ingest canary needs a live collector (see the runbook in deploy/helm/dagger-kubernetes/README.md)")
	}
	records := envCount(t, "CANARY_RECORDS", 3600)
	recordBytes := envCount(t, "CANARY_RECORD_BYTES", 1400)
	lokiURL := os.Getenv("CANARY_LOKI_URL")
	traceHex := os.Getenv("CANARY_TRACE_HEX")
	if traceHex == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatalf("generate trace id: %v", err)
		}
		traceHex = hex.EncodeToString(b[:])
	}
	traceID, err := hex.DecodeString(traceHex)
	if err != nil || len(traceID) != 16 {
		t.Fatalf("CANARY_TRACE_HEX must be 32 hex chars, got %q", traceHex)
	}

	before := readLokiSnapshot(t, lokiURL)

	payload, err := buildOTLPLogs(traceID, traceHex, records, recordBytes)
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	t.Logf("pushing %d records x %d B (%d bytes) to %s (trace %s)",
		records, recordBytes, len(payload), otlpURL, traceHex)
	resp, err := http.Post(otlpURL, "application/x-protobuf", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST %s: %v", otlpURL, err)
	}
	defer resp.Body.Close()
	body := new(bytes.Buffer)
	body.ReadFrom(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("collector refused the canary: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(body.String()))
	}
	t.Logf("collector accepted the request (HTTP 200)")

	if lokiURL == "" {
		t.Log("CANARY_LOKI_URL not set: skipping the ingestion-verification phase (the collector accepting the request does NOT prove Loki ingested it)")
		return
	}

	// `before` was snapshotted BEFORE the push: every delta below is caused
	// by the canary (on a quiet system) and a 4xx/5xx-rejected push cannot
	// fake acceptance (see the layer notes).

	// Drain: even under retry churn (rate limits on extreme bursts) the
	// ladder must ingest every record well before the collector's retry
	// budget expires.
	deadline := time.Now().Add(canaryDrainTimeout)
	for {
		now := readLokiSnapshot(t, lokiURL)
		if now.lines-before.lines >= int64(records) && now.streamsCreated > before.streamsCreated {
			t.Logf("Loki received %d lines for the canary trace (distributor lines delta: %d)", records, now.lines-before.lines)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Loki never confirmed the canary trace after %v (lines delta %d, streams created %d->%d) — data was dropped or rejected (check collector logs for 'Dropping data' and Loki logs for 4xx/5xx)", canaryDrainTimeout, now.lines-before.lines, before.streamsCreated, now.streamsCreated)
		}
		time.Sleep(2 * time.Second)
	}

	// A system that just ingested the canary must expose the lines and
	// stream counters (registered by the first push). loki_discarded_samples_total
	// registers only when a discard actually happens: its absence after the
	// push is the GOOD case (zero discards ever), so a missing discarded
	// counter is read as 0.
	after := readLokiSnapshot(t, lokiURL)
	for _, m := range after.missing {
		if m == "lines" || m == "streamsCreated" {
			t.Fatalf("Loki does not expose the %s acceptance counter after ingesting the canary — cannot prove the records were not dropped", m)
		}
	}

	// Acceptance, layer 1: nothing was silently discarded by Loki's
	// validators (line_too_long, stream limits, rate-limit discards...).
	// NOTE the distributor lines counter counts ATTEMPTS, not accepted
	// lines (a 500-rejected push still increments it), so it is only a
	// liveness signal — the layers below prove acceptance.
	if d := after.discarded - before.discarded; d != 0 {
		t.Fatalf("Loki discarded %d samples during the canary (loki_discarded_samples_total %d -> %d): the ladder did not preserve the records", d, before.discarded, after.discarded)
	}
	// Acceptance, layer 2: the canary's stream was created in the ingester
	// (a push rejected with 4xx/5xx never creates it).
	if after.streamsCreated <= before.streamsCreated {
		t.Fatalf("no ingester stream was created for the canary trace (streams created %d -> %d): the push never reached the ingester", before.streamsCreated, after.streamsCreated)
	}

	// Acceptance, layer 3: count the queryable lines. Records above
	// canaryQueryableBytes exceed Loki's bounded read path by themselves
	// (ADR-074) and cannot be returned by any single query — for those the
	// two layers above are the proof.
	if recordBytes <= canaryQueryableBytes {
		verifyQueryableCount(t, lokiURL, traceHex, records)
	} else {
		t.Logf("record size %d B exceeds the queryable bound (%d B): ingestion is proven by no-discards + stream creation (a >4 MiB record is preserved in Loki but cannot be returned by a single bounded query — read path, ADR-074)", recordBytes, canaryQueryableBytes)
	}
}

// lokiIngestSnapshot reads the Loki counters that together prove acceptance.
type lokiIngestSnapshot struct {
	lines          int64 // loki_distributor_lines_received_total — counts ATTEMPTS
	discarded      int64 // loki_discarded_samples_total — validator discards
	streamsCreated int64 // loki_ingester_streams_created_total — ingester acceptance
	// A fresh Loki registers loki_discarded_samples_total /
	// loki_ingester_streams_created_total only once the first data flowed, so
	// a missing counter at the pre-push snapshot is read as 0 (counters only
	// grow). The post-push snapshot must have all three: a system that just
	// ingested the canary exposes them.
	missing []string
}

func readLokiSnapshot(t *testing.T, lokiURL string) lokiIngestSnapshot {
	t.Helper()
	resp, err := http.Get(lokiURL + "/metrics")
	if err != nil {
		t.Fatalf("GET %s/metrics: %v", lokiURL, err)
	}
	defer resp.Body.Close()
	raw := new(bytes.Buffer)
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read metrics: %v", err)
	}
	s := lokiIngestSnapshot{lines: -1, discarded: -1, streamsCreated: -1}
	missing := map[string]bool{"lines": true, "discarded": true, "streamsCreated": true}
	for _, line := range strings.Split(raw.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		var out *int64
		switch {
		case strings.HasPrefix(line, "loki_distributor_lines_received_total{"):
			out = &s.lines
		case strings.HasPrefix(line, "loki_discarded_samples_total{"):
			out = &s.discarded
		case strings.HasPrefix(line, "loki_ingester_streams_created_total{"):
			out = &s.streamsCreated
		default:
			continue
		}
		v, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil {
			t.Fatalf("parse metric %q: %v", line, err)
		}
		if v > math.MaxInt64 {
			t.Fatalf("counter overflow: %v", v)
		}
		*out = int64(v)
		switch out {
		case &s.lines:
			missing["lines"] = false
		case &s.discarded:
			missing["discarded"] = false
		case &s.streamsCreated:
			missing["streamsCreated"] = false
		}
	}
	for k, v := range missing {
		if v {
			s.missing = append(s.missing, k)
		}
	}
	return s
}

// buildOTLPLogs marshals an ExportLogsServiceRequest (field 1: repeated
// ResourceLogs) with `records` log records of exactly `recordBytes` string
// bodies, mirroring the shape the supervisor relays (one OTLP request, many
// records, stdio-style attributes).
func buildOTLPLogs(traceID []byte, traceHex string, records, recordBytes int) ([]byte, error) {
	line := bytes.Repeat([]byte("c"), recordBytes-2)
	now := uint64(time.Now().UnixNano())
	var out []byte
	for i := 0; i < records; i++ {
		lr := &logspb.LogRecord{
			TimeUnixNano: now + uint64(i),
			SeverityText: "INFO",
			TraceId:      traceID,
			Body:         &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: string(line)}},
			Attributes: []*commonpb.KeyValue{
				{Key: "stdio.stream", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "1"}}},
				// The chart's transform/logs processor promotes trace_id to a
				// Loki stream label; setting both keeps the canary faithful to
				// a real run even if that processor is reordered.
				{Key: "trace_id", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: traceHex}}},
			},
		}
		rlBytes, err := proto.Marshal(&logspb.ResourceLogs{
			ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{lr}}},
		})
		if err != nil {
			return nil, err
		}
		out = append(out, 0x0a)
		out = protowire.AppendVarint(out, uint64(len(rlBytes)))
		out = append(out, rlBytes...)
	}
	return out, nil
}

// verifyQueryableCount pages through query_range for the canary trace and
// asserts the EXACT number of retrievable lines: only a full read-back proves
// every record survived ingest, validation, chunking, and indexing. Pages are
// kept under Loki's internal ~4 MiB response limit; the cursor advances one
// nanosecond past the last returned timestamp (canary records carry distinct
// timestamps), so no line is double-counted.
func verifyQueryableCount(t *testing.T, lokiURL, traceHex string, want int) {
	t.Helper()
	const pageSize = 1000
	start := time.Now().Add(-10 * time.Minute).UnixNano()
	end := time.Now().Add(time.Minute).UnixNano()
	got := 0
	for {
		q := fmt.Sprintf("%s/loki/api/v1/query_range?query=%s&limit=%d&direction=forward&start=%d&end=%d",
			lokiURL,
			fmt.Sprintf("{trace_id=%q}", traceHex),
			pageSize, start, end)
		resp, err := http.Get(q)
		if err != nil {
			t.Fatalf("query Loki: %v", err)
		}
		var parsed struct {
			Status string `json:"status"`
			Data   struct {
				Result []struct {
					Values [][]any `json:"values"`
				} `json:"result"`
			} `json:"data"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&parsed)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decodeErr != nil || parsed.Status != "success" {
			t.Fatalf("query_range page failed (status=%d, decodeErr=%v): the canary stream is not retrievable", resp.StatusCode, decodeErr)
		}
		pageCount, lastTS := 0, int64(-1)
		for _, s := range parsed.Data.Result {
			pageCount += len(s.Values)
			for _, v := range s.Values {
				if len(v) == 0 {
					continue
				}
				if ts, err := strconv.ParseInt(fmt.Sprintf("%v", v[0]), 10, 64); err == nil && ts > lastTS {
					lastTS = ts
				}
			}
		}
		got += pageCount
		if pageCount < pageSize || lastTS < 0 {
			break
		}
		start = lastTS + 1
	}
	if got != want {
		t.Fatalf("retrievable lines for trace %s = %d, want %d — records were dropped between ingest and index (check loki_discarded_samples_total and the collector logs)", traceHex, got, want)
	}
	t.Logf("all %d records for trace %s are retrievable through Loki", want, traceHex)
}

func envCount(t *testing.T, key string, def int) int {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("%s must be a positive integer, got %q", key, v)
	}
	return n
}
