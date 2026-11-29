package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// TestCacheRootsNormalizeIdentity proves telemetry's "<id>/<generation>" cache
// attribute lands on the same key as the bare Hello.CacheID.
func TestCacheRootsNormalizeIdentity(t *testing.T) {
	index, err := repository.OpenBboltCacheIndex(t.TempDir() + "/index.db")
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { _ = index.Close() })
	svc := NewRemoteCacheService(index, nil, time.Hour, 0, 1, 0, time.Hour, nil, testLogger())

	svc.RecordCacheRoots("org-a", []CacheRootRef{
		{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7"},
		{CacheID: "cache-abc/1", Number: 8, Recipe: "sha256:r8"},
		{CacheID: "other/2", Number: 9, Recipe: "sha256:r9"},
	})
	roots := svc.cacheRoots("org-a", "cache-abc")
	if len(roots) != 2 || roots[0].Number != 7 || roots[1].Number != 8 {
		t.Fatalf("cacheRoots(org-a, cache-abc) = %+v, want roots 7 and 8", roots)
	}
	if got := svc.cacheRoots("org-a", "other"); len(got) != 1 || got[0].Number != 9 {
		t.Fatalf("cacheRoots(org-a, other) = %+v", got)
	}
	// A different namespace must not see the roots: the map is per-org.
	if got := svc.cacheRoots("org-b", "cache-abc"); len(got) != 0 {
		t.Fatalf("cacheRoots(org-b, cache-abc) = %+v, want empty (cross-org isolation)", got)
	}

	svc.forgetCacheRoots("org-a", "cache-abc/1", []uint64{7})
	if got := svc.cacheRoots("org-a", "cache-abc"); len(got) != 1 || got[0].Number != 8 {
		t.Fatalf("after forget = %+v, want only root 8", got)
	}
}

func TestRecipesForStoredDropsSkippedRoots(t *testing.T) {
	roots := []CacheRootRef{
		{Number: 1, Recipe: "sha256:r1"},
		{Number: 2, Recipe: "sha256:r2"},
		{Number: 3, Recipe: "sha256:r3"},
	}
	skipped := []domain.SkippedRoot{{Number: 2, Reason: "not found"}}
	got := recipesForStored(roots, skipped)
	if len(got) != 2 || got[0] != "sha256:r1" || got[1] != "sha256:r3" {
		t.Fatalf("recipesForStored = %v, want [r1 r3]", got)
	}
	if got := recipesForStored(roots, nil); len(got) != 3 {
		t.Fatalf("recipesForStored(no skips) = %v, want all three", got)
	}
	if got := recipesForStored(roots, []domain.SkippedRoot{{Number: 1}, {Number: 2}, {Number: 3}}); len(got) != 0 {
		t.Fatalf("recipesForStored(all skipped) = %v, want empty", got)
	}
}

// TestCacheRootsPartRefresh covers the parts lifecycle: a later span completes
// a root's part list, a parts-less report leaves it intact, and a number that
// now names another recipe drops the old parts.
func TestCacheRootsPartRefresh(t *testing.T) {
	index, err := repository.OpenBboltCacheIndex(t.TempDir() + "/index.db")
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { _ = index.Close() })
	svc := NewRemoteCacheService(index, nil, time.Hour, 0, 1, 0, time.Hour, nil, testLogger())

	metadata := CachePartRef{Address: `{"part":"metadata"}`, Part: "metadata"}
	fs := CachePartRef{Address: `{"part":"fs"}`, Part: "fs", Size: 8470528}
	svc.RecordCacheRoots("org-a", []CacheRootRef{
		{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7", Parts: []CachePartRef{metadata}},
	})
	svc.RecordCacheRoots("org-a", []CacheRootRef{
		{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7", Parts: []CachePartRef{fs, metadata}},
	})
	roots := svc.cacheRoots("org-a", "cache-abc")
	if len(roots) != 1 || len(roots[0].Parts) != 2 || roots[0].Parts[0] != fs {
		t.Fatalf("after completing parts = %+v", roots)
	}

	// A span without parts must not erase the list an earlier one completed.
	svc.RecordCacheRoots("org-a", []CacheRootRef{{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7"}})
	if roots = svc.cacheRoots("org-a", "cache-abc"); len(roots[0].Parts) != 2 {
		t.Fatalf("parts-less report erased parts: %+v", roots[0].Parts)
	}

	// The number now names a new value: its old parts no longer apply.
	svc.RecordCacheRoots("org-a", []CacheRootRef{{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7b"}})
	roots = svc.cacheRoots("org-a", "cache-abc")
	if roots[0].Recipe != "sha256:r7b" || len(roots[0].Parts) != 0 {
		t.Fatalf("after recipe change = %+v", roots[0])
	}

	// Returned roots are copies: mutating them must not corrupt the store.
	svc.RecordCacheRoots("org-a", []CacheRootRef{{CacheID: "cache-abc/1", Number: 7, Recipe: "sha256:r7b", Parts: []CachePartRef{fs}}})
	got := svc.cacheRoots("org-a", "cache-abc")
	got[0].Parts[0].Part = "mutated"
	if again := svc.cacheRoots("org-a", "cache-abc"); again[0].Parts[0].Part != "fs" {
		t.Fatalf("cacheRoots leaked its backing parts: %+v", again[0].Parts)
	}
}

// TestExportOutputs proves an export selects every telemetry part except the
// metadata part, which the bundle's record already carries.
func TestExportOutputs(t *testing.T) {
	roots := []CacheRootRef{
		{Number: 7, Parts: []CachePartRef{
			{Address: `{"part":"execMeta"}`, Part: "execMeta", Size: 16384},
			{Address: `{"part":"fs"}`, Part: "fs", Size: 8740864},
			{Address: `{"part":"metadata"}`, Part: "metadata"},
		}},
		{Number: 8, Parts: []CachePartRef{{Address: `{"part":"fs"}`, Part: "fs"}}},
	}
	got := exportOutputs(roots)
	if len(got) != 3 {
		t.Fatalf("outputs = %+v, want execMeta, fs, fs", got)
	}
	if got[0].Number != 7 || string(got[0].Address) != `{"part":"execMeta"}` {
		t.Fatalf("output[0] = %+v", got[0])
	}
	if got[1].Number != 7 || string(got[1].Address) != `{"part":"fs"}` {
		t.Fatalf("output[1] = %+v", got[1])
	}
	// A zero-byte part is still selected: an empty directory/file is a value.
	if got[2].Number != 8 || string(got[2].Address) != `{"part":"fs"}` {
		t.Fatalf("output[2] = %+v", got[2])
	}
	if got := exportOutputs([]CacheRootRef{{Number: 9, Parts: []CachePartRef{{Part: "metadata", Address: `{"part":"metadata"}`}}}}); len(got) != 0 {
		t.Fatalf("metadata-only roots must select no outputs: %+v", got)
	}

	// The per-request cap bounds a root with many mounts.
	many := CacheRootRef{Number: 10}
	for i := 0; i < maxExportOutputs+10; i++ {
		many.Parts = append(many.Parts, CachePartRef{Address: `{"part":"mount:/m"}`, Part: "mount:/m"})
	}
	if got := exportOutputs([]CacheRootRef{many}); len(got) != maxExportOutputs {
		t.Fatalf("outputs = %d, want capped at %d", len(got), maxExportOutputs)
	}
}

// TestExportBatchSendsOutputs asserts the wire request carries the part
// selections: the engine captures only the outputs it is asked for, so an
// empty Outputs list is the container-cache regression.
func TestExportBatchSendsOutputs(t *testing.T) {
	svc := NewRemoteCacheService(nil, nil, time.Hour, 0, 1, 0, time.Hour, nil, testLogger())
	frames := make(chan domain.RCEnvelope, 1)
	var conn *RemoteCacheConn
	conn = newRemoteCacheConn(svc, "org-a", false, func(raw []byte) error {
		env, err := domain.DecodeRCEnvelope(raw)
		if err != nil {
			return err
		}
		frames <- env
		go func() {
			reply, err := domain.NewRCEnvelope(env.ID+1000, env.ID, domain.RCTypeExported, domain.Exported{})
			if err != nil {
				return
			}
			rawReply, err := reply.Marshal()
			if err != nil {
				return
			}
			conn.HandleFrame(context.Background(), rawReply)
		}()
		return nil
	})
	t.Cleanup(conn.Close)

	roots := []CacheRootRef{
		{Number: 7, Recipe: "sha256:r7", Parts: []CachePartRef{
			{Address: `{"part":"fs"}`, Part: "fs", Size: 8470528},
			{Address: `{"part":"metadata"}`, Part: "metadata"},
		}},
		{Number: 8, Recipe: "sha256:r8", Parts: []CachePartRef{
			{Address: `{"outputPath":["out"],"part":"mount:/src"}`, Part: "mount:/src", Size: 12},
		}},
	}
	if err := conn.exportBatch(context.Background(), roots); err != nil {
		t.Fatalf("exportBatch: %v", err)
	}
	env := <-frames
	if env.Type != domain.RCTypeExport {
		t.Fatalf("frame type = %s, want export", env.Type)
	}
	var sent domain.Export
	if err := env.DecodeBody(&sent); err != nil {
		t.Fatalf("decode export: %v", err)
	}
	if len(sent.Roots) != 2 || sent.Roots[0] != 7 || sent.Roots[1] != 8 {
		t.Fatalf("roots = %v", sent.Roots)
	}
	if len(sent.Outputs) != 2 {
		t.Fatalf("outputs = %+v, want fs and the mount", sent.Outputs)
	}
	if sent.Outputs[0].Number != 7 || string(sent.Outputs[0].Address) != `{"part":"fs"}` {
		t.Fatalf("output[0] = %+v", sent.Outputs[0])
	}
	if sent.Outputs[1].Number != 8 || string(sent.Outputs[1].Address) != `{"outputPath":["out"],"part":"mount:/src"}` {
		t.Fatalf("output[1] = %+v", sent.Outputs[1])
	}
}

// TestBundleLayersParsesEngineExport covers the engine's marshaling: its
// ExportLayer fields are untagged, so the layer descriptor is `Descriptor`
// (capital). The previous parser read only `descriptor` and silently found no
// layers, so no upload was requested and the engine's export timed out.
func TestBundleLayersParsesEngineExport(t *testing.T) {
	const digest = "sha256:25f1d6b1951ac8eb3740558fe94cb83d377bdadf95fd9f98b50d2e1b96130471"
	inline := []byte(`{"version":7,"outputs":[{"ordinal":2,"address":{"part":"fs"},` +
		`"state":"completed","chain":{"layers":[{"Descriptor":{"digest":"` + digest + `","size":3630321}}]}}]}`)
	got, unparsed := bundleLayers(inline)
	if len(got) != 1 || got[0].Digest != digest || got[0].Size != 3630321 {
		t.Fatalf("inline chain layers = %+v", got)
	}
	if unparsed {
		t.Fatalf("valid engine export flagged unparsed")
	}

	// ShareChainLayers form: the output names its layers by index.
	shared := []byte(`{"version":7,"layers":[{"Descriptor":{"digest":"` + digest + `","size":3630321}},` +
		`{"Descriptor":{"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":9}}],` +
		`"outputs":[{"ordinal":2,"layers":[0,1]}]}`)
	got, unparsed = bundleLayers(shared)
	if len(got) != 2 || got[0].Digest != digest || got[1].Size != 9 {
		t.Fatalf("shared chain layers = %+v", got)
	}
	if unparsed {
		t.Fatalf("valid shared-layer export flagged unparsed")
	}

	// Duplicates collapse: two outputs naming the same layer upload it once.
	dupes := []byte(`{"version":7,"layers":[{"Descriptor":{"digest":"` + digest + `","size":1}},` +
		`{"Descriptor":{"digest":"` + digest + `","size":1}}],` +
		`"outputs":[{"ordinal":2,"layers":[0]},{"ordinal":3,"layers":[0]}]}`)
	if got, _ := bundleLayers(dupes); len(got) != 1 || got[0].Size != 1 {
		t.Fatalf("deduped layers = %+v", got)
	}

	// No outputs (metadata-only export) yields nothing and is not flagged.
	if got, unparsed := bundleLayers([]byte(`{"version":7,"values":[]}`)); len(got) != 0 || unparsed {
		t.Fatalf("metadata-only bundle layers = %+v unparsed=%v", got, unparsed)
	}
	// Malformed input yields nothing and IS flagged (shape/beta drift signal).
	if got, unparsed := bundleLayers([]byte(`not-json`)); len(got) != 0 || !unparsed {
		t.Fatalf("malformed bundle layers = %+v unparsed=%v", got, unparsed)
	}
	// A bundle that names layers in an unknown shape yields nothing and is
	// flagged: the parser must not silently store a bundle with no blobs.
	unknownShape := []byte(`{"version":7,"outputs":[{"chain":{"layers":[{"digest":"` + digest + `","size":1}]}}]}`)
	if got, unparsed := bundleLayers(unknownShape); len(got) != 0 || !unparsed {
		t.Fatalf("unknown-shape bundle layers = %+v unparsed=%v", got, unparsed)
	}
}

// TestExportBatchAnswersEmptyUpload proves the service still answers an export
// whose bundle has no layer blobs: the engine holds the chains until Upload, so
// silence fails the export after its pause window.
func TestExportBatchAnswersEmptyUpload(t *testing.T) {
	index, err := repository.OpenBboltCacheIndex(t.TempDir() + "/index.db")
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { _ = index.Close() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	store, err := repository.NewS3RemoteCacheStore(strings.TrimPrefix(srv.URL, "http://"), "us-east-1", "key", "secret", false, "", "bucket", "remote-cache", time.Hour)
	if err != nil {
		t.Fatalf("s3 store: %v", err)
	}
	svc := NewRemoteCacheService(index, store, time.Hour, 0, 1, 0, time.Hour, nil, testLogger())

	frames := make(chan domain.RCEnvelope, 4)
	var conn *RemoteCacheConn
	conn = newRemoteCacheConn(svc, "org-a", false, func(raw []byte) error {
		env, err := domain.DecodeRCEnvelope(raw)
		if err != nil {
			return err
		}
		frames <- env
		go func() {
			var reply domain.RCEnvelope
			var err error
			switch env.Type {
			case domain.RCTypeExport:
				reply, err = domain.NewRCEnvelope(env.ID+1000, env.ID, domain.RCTypeExported, domain.Exported{
					ExportID: "export-1",
					Bundle:   json.RawMessage(`{"version":7,"roots":[],"values":[]}`),
				})
			case domain.RCTypeUpload:
				reply, err = domain.NewRCEnvelope(env.ID+1000, env.ID, domain.RCTypeUploaded, domain.Uploaded{})
			default:
				return
			}
			if err != nil {
				return
			}
			rawReply, err := reply.Marshal()
			if err != nil {
				return
			}
			conn.HandleFrame(context.Background(), rawReply)
		}()
		return nil
	})
	t.Cleanup(conn.Close)

	if err := conn.exportBatch(context.Background(), []CacheRootRef{{Number: 7, Recipe: "sha256:r7"}}); err != nil {
		t.Fatalf("exportBatch: %v", err)
	}
	<-frames // export
	upload := <-frames
	if upload.Type != domain.RCTypeUpload {
		t.Fatalf("second frame = %s, want upload", upload.Type)
	}
	var sent domain.Upload
	if err := upload.DecodeBody(&sent); err != nil {
		t.Fatalf("decode upload: %v", err)
	}
	if sent.ExportID != "export-1" || len(sent.URLs) != 0 || len(sent.Packs) != 0 {
		t.Fatalf("empty upload = %+v", sent)
	}
	if !sent.Merged {
		t.Fatal("upload must report the bundle as merged")
	}
}

func TestCacheIdentity(t *testing.T) {
	tests := map[string]string{
		"":              "",
		"plain":         "plain",
		"id/generation": "id",
		"id/":           "id",
	}
	for in, want := range tests {
		if got := cacheIdentity(in); got != want {
			t.Errorf("cacheIdentity(%q) = %q, want %q", in, got, want)
		}
	}
}
