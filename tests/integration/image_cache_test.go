package integration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/handler"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// fakeOCIRegistry is a minimal in-memory OCI Distribution v2 registry (the Zot
// API contract): ping, catalog, tags, manifest GET (with Docker-Content-Digest),
// manifest DELETE by digest, and config blob GET (for ManifestCreated).
type fakeOCIRegistry struct {
	mu       sync.Mutex
	repos    map[string]map[string]fakeOCIImage // repo -> tag -> image
	children map[string]fakeOCIChild            // digest -> child (flat manifest)
	configs  map[string]string                  // config digest -> created RFC3339 ("" = no created field)
	srv      *httptest.Server
}

type fakeOCIImage struct {
	digest string
	size   int64
	layers int64
	// created, when non-empty, is served as the OCI config "created" timestamp
	// (RFC3339) for this image's config blob; empty = config without created.
	created string
	// children, when non-nil, turns this tag into an OCI image index whose
	// entries are platform manifests served by digest.
	children []fakeOCIChild
	// annotations, when non-nil, is rendered into the index manifest (e.g.
	// org.opencontainers.image.created).
	annotations map[string]string
}

type fakeOCIChild struct {
	digest      string
	os          string
	arch        string
	size        int64
	layers      int64
	attestation bool // BuildKit SBOM/provenance entry to be skipped
	// created, when non-empty, is served as this child's config "created"
	// timestamp (RFC3339); empty = child config without created. Children with
	// distinct layer counts get distinct config digests.
	created string
}

func newFakeOCIRegistry(t *testing.T, repos map[string]map[string]fakeOCIImage) *fakeOCIRegistry {
	t.Helper()
	f := &fakeOCIRegistry{repos: repos, children: map[string]fakeOCIChild{}, configs: map[string]string{}}
	for _, tags := range repos {
		for _, img := range tags {
			for _, ch := range img.children {
				f.children[ch.digest] = ch
				// Children are served as flat manifests, so their config
				// digest derives from their layer count and shares one
				// config-digest space with flat images: a fixture must give
				// every distinct created timestamp its own layer count.
				f.configs[flatConfigDigest(ch.layers)] = ch.created
			}
			if img.children == nil {
				// flatManifestBody derives the config digest from the layer
				// count; register the matching config blob so ManifestCreated
				// can read it. Tests that need distinct created timestamps per
				// tag must use distinct layer counts.
				f.configs[flatConfigDigest(img.layers)] = img.created
			}
		}
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// flatConfigDigest returns the config descriptor digest flatManifestBody
// generates for a manifest with the given layer count.
func flatConfigDigest(layers int64) string {
	return fmt.Sprintf("sha256:%064x", layers)
}

// flatManifestBody renders a direct manifest whose config + layers sum to size
// with the given layer count (config and each layer = size/(layers+1), so the
// sum is exact for sizes divisible by layers+1).
func flatManifestBody(size, layers int64) []byte {
	per := size / (layers + 1)
	ls := make([]map[string]any, 0, layers)
	for i := int64(0); i < layers; i++ {
		ls = append(ls, map[string]any{"digest": fmt.Sprintf("sha256:%064x", i), "size": per})
	}
	body, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"config":        map[string]any{"digest": fmt.Sprintf("sha256:%064x", layers), "size": per},
		"layers":        ls,
	})
	return body
}

// indexManifestBody renders an OCI image index for img.children.
func indexManifestBody(img *fakeOCIImage) []byte {
	manifests := make([]map[string]any, 0, len(img.children))
	for _, ch := range img.children {
		entry := map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"digest":    ch.digest,
			"size":      ch.size,
			"platform":  map[string]any{"os": ch.os, "architecture": ch.arch},
		}
		if ch.attestation {
			entry["annotations"] = map[string]any{"vnd.docker.reference.type": "attestation-manifest"}
		}
		manifests = append(manifests, entry)
	}
	index := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     manifests,
	}
	if len(img.annotations) > 0 {
		index["annotations"] = img.annotations
	}
	body, _ := json.Marshal(index)
	return body
}

func (f *fakeOCIRegistry) host() string {
	return strings.TrimPrefix(f.srv.URL, "http://")
}

func fakeDigest(repo, tag string) string {
	sum := sha256.Sum256([]byte(repo + ":" + tag))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (f *fakeOCIRegistry) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch path {
	case "/v2/", "/v2":
		w.WriteHeader(http.StatusOK)
		return
	case "/v2/_catalog":
		f.mu.Lock()
		names := make([]string, 0, len(f.repos))
		for name := range f.repos {
			names = append(names, name)
		}
		f.mu.Unlock()
		sort.Strings(names)
		writeJSONRaw(w, map[string]any{"repositories": names})
		return
	}

	rest := strings.TrimPrefix(path, "/v2/")
	if repo, ok := strings.CutSuffix(rest, "/tags/list"); ok {
		f.mu.Lock()
		tags := make([]string, 0)
		for tag := range f.repos[repo] {
			tags = append(tags, tag)
		}
		f.mu.Unlock()
		sort.Strings(tags)
		writeJSONRaw(w, map[string]any{"name": repo, "tags": tags})
		return
	}

	if idx := strings.LastIndex(rest, "/blobs/"); idx >= 0 {
		digest := rest[idx+len("/blobs/"):]
		f.mu.Lock()
		created, ok := f.configs[digest]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if created == "" {
			writeJSONRaw(w, map[string]any{"architecture": "amd64"})
			return
		}
		writeJSONRaw(w, map[string]any{"created": created})
		return
	}

	idx := strings.LastIndex(rest, "/manifests/")
	if idx < 0 {
		http.NotFound(w, r)
		return
	}
	repo, ref := rest[:idx], rest[idx+len("/manifests/"):]

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		f.mu.Lock()
		img, ok := f.repos[repo][ref]
		var child *fakeOCIChild
		if !ok {
			if ch, ok2 := f.children[ref]; ok2 {
				child = &ch
				ok = true
			}
		}
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if child != nil {
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", child.digest)
			_, _ = w.Write(flatManifestBody(child.size, child.layers))
			return
		}
		if img.children != nil {
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Docker-Content-Digest", img.digest)
			_, _ = w.Write(indexManifestBody(&img))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", img.digest)
		_, _ = w.Write(flatManifestBody(img.size, img.layers))
	case http.MethodDelete:
		f.mu.Lock()
		removed := false
		for tag, img := range f.repos[repo] {
			if img.digest == ref {
				delete(f.repos[repo], tag)
				removed = true
			}
		}
		f.mu.Unlock()
		if !removed {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func writeJSONRaw(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// imageCacheTestEnv is a running supervisor with the image-cache service wired
// to a fake OCI registry, plus an admin API token.
type imageCacheTestEnv struct {
	base       string
	adminToken string
	store      *repository.RaftStore
}

func newImageCacheTestEnv(t *testing.T, fake *fakeOCIRegistry) *imageCacheTestEnv {
	t.Helper()
	return newImageCacheTestEnvWithGC(t, fake, domain.ImageCacheGCConfig{})
}

// newImageCacheTestEnvWithGC builds the env with the TTL GC wired to the
// integration Raft store (usage records) and the given gc config.
func newImageCacheTestEnvWithGC(t *testing.T, fake *fakeOCIRegistry, gcCfg domain.ImageCacheGCConfig) *imageCacheTestEnv {
	t.Helper()
	logger := observ.NewTestLogger()
	store := newIntegrationStore(t)

	userRepo := repository.NewUserRepo(store)
	groupRepo := repository.NewGroupRepo(store)
	tokenRepo := repository.NewTokenRepo(store)
	traceMetaRepo := repository.NewTraceMetaRepo(store)

	usersSvc := service.NewUserService(userRepo, groupRepo, logger)
	groupsSvc := service.NewGroupService(groupRepo, userRepo, logger)
	tokensSvc := service.NewTokenService(tokenRepo, logger, nil)
	jwtSvc := service.NewJWTService([]byte("integration-secret-32-bytes-ok!!"), 15*time.Minute, 168*time.Hour)

	admin, err := usersSvc.Create(context.Background(), service.CreateUserParams{Username: "admin", Password: "password123", Role: domain.RoleAdmin})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	adminToken, _, err := tokensSvc.Generate(context.Background(), admin.ID)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	authSvc := service.NewAuthService(usersSvc, groupRepo, tokensSvc, jwtSvc, nil, logger)

	mintingCA, _ := repository.NewMintingCA(2 * time.Hour)
	versionResolver, _ := service.NewResolver("v0.19.0", nil, nil)
	sessions := service.NewStore(2 * time.Minute)
	store.SetSessionSink(sessions)
	provider := repository.NewStubProvider()
	fleetManager := service.NewManager(provider, sessions, service.ManagerConfig{
		MaxReplicasPerVersion: 3, MaxSessionsPerReplica: 8, ReplicaIdleTTL: 5 * time.Minute,
	}, logger, observ.NewMetrics(nil))

	mirrors := []domain.ImageCacheMirror{
		{ID: "docker-io", Host: "docker.io", Upstream: "https://registry-1.docker.io", InternalAddr: fake.host(), Backend: "s3"},
		{ID: "down", Host: "down.example", Upstream: "https://down.example", InternalAddr: "127.0.0.1:1", Backend: "pvc"},
	}
	imageCacheSvc := service.NewImageCacheService(mirrors, func(m domain.ImageCacheMirror) domain.DistributionClient {
		return repository.NewDistributionClientForMirror(m, nil)
	}, logger)
	imageCacheSvc.SetUsageRepo(store)
	imageCacheSvc.SetGCConfig(gcCfg)
	imageCacheSvc.SetMetrics(observ.NewMetrics(nil))

	quotaSvc := service.NewQuotaService(sessions, groupRepo, logger)
	attributionSvc := service.NewAttributionService(
		service.NewProjectService(repository.NewProjectRepo(store), groupRepo, logger),
		groupRepo, traceMetaRepo, logger)
	traces := repository.NewSpanTreeReconstructor("")
	logsClient := repository.NewLogsClient("")

	controlLn, dataLn := freeListener(t), freeListener(t)
	controlAddr := listenerAddr(controlLn)
	srv := handler.NewServer(&handler.ServerConfig{
		ControlAddr:     controlAddr,
		DataAddr:        listenerAddr(dataLn),
		ControlListener: controlLn,
		DataListener:    dataLn,
		DataHost:        "localhost",
	}, &handler.Deps{
		Logger: logger, Metrics: observ.NewMetrics(nil), MintingCA: mintingCA,
		FleetManager: fleetManager, Sessions: sessions, SessionRegistry: repository.NewSessionRepo(store),
		VersionResolver: versionResolver, Auth: authSvc,
		Users: usersSvc, Groups: groupsSvc, Tokens: tokensSvc, Quota: quotaSvc,
		Attribution: attributionSvc, TraceMeta: traceMetaRepo, Traces: traces,
		Logs: logsClient, JWT: jwtSvc, ImageCache: imageCacheSvc, ImageCacheGC: imageCacheSvc,
	})

	serverTLS, _ := mintingCA.TLSCertificate()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Start(ctx, serverTLS); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	})
	time.Sleep(500 * time.Millisecond)

	return &imageCacheTestEnv{base: fmt.Sprintf("http://localhost%s", controlAddr), adminToken: adminToken, store: store}
}

func (e *imageCacheTestEnv) do(t *testing.T, method, path, payload string) (status int, body []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.base+path, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+e.adminToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw
}

func TestImageCacheListPrunePruneAllIntegration(t *testing.T) {
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: fakeDigest("library/alpine", "3.20"), size: 300, layers: 2},
			"3.21": {digest: fakeDigest("library/alpine", "3.21"), size: 310, layers: 2},
		},
		"library/busybox": {
			"latest": {digest: fakeDigest("library/busybox", "latest"), size: 200, layers: 1},
		},
	})
	env := newImageCacheTestEnv(t, fake)

	// --- List ---
	status, body := env.do(t, "GET", "/api/v1/image-cache", "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", status, body)
	}
	var info domain.ImageCacheInfo
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(info.Mirrors) != 2 {
		t.Fatalf("mirrors = %d, want 2", len(info.Mirrors))
	}
	if !info.Mirrors[0].Reachable || info.Mirrors[0].Error != "" {
		t.Fatalf("reachable mirror = %+v", info.Mirrors[0])
	}
	if len(info.Mirrors[0].Repositories) != 2 || info.Mirrors[0].RepositoryCount != 2 {
		t.Fatalf("repos = %+v, want 2 names", info.Mirrors[0].Repositories)
	}
	if !hasRepo(info.Mirrors[0].Repositories, "library/alpine") || !hasRepo(info.Mirrors[0].Repositories, "library/busybox") {
		t.Fatalf("repos = %v, want library/alpine and library/busybox", info.Mirrors[0].Repositories)
	}
	// The list is catalog-only; tags/sizes come from the per-repo detail call.
	busybox := env.repoDetail(t, "library/busybox")
	if len(busybox.Tags) != 1 || busybox.Tags[0].Tag != "latest" || busybox.Tags[0].SizeBytes != 200 || busybox.Tags[0].LayerCount != 1 {
		t.Fatalf("busybox detail = %+v, want one resolved tag", busybox)
	}
	if busybox.Tags[0].Digest != fakeDigest("library/busybox", "latest") {
		t.Fatalf("busybox digest = %q, want the tag's manifest digest", busybox.Tags[0].Digest)
	}
	if status, _ := env.do(t, "GET", "/api/v1/image-cache/mirrors/missing/repositories/library/alpine", ""); status != http.StatusNotFound {
		t.Fatalf("unknown mirror detail status = %d, want 404", status)
	}
	if info.Mirrors[1].Reachable || info.Mirrors[1].Error == "" {
		t.Fatalf("down mirror = %+v, want reachable:false + error in the 200 body", info.Mirrors[1])
	}

	// --- Prune selected (tag -> digest) ---
	status, body = env.do(t, "POST", "/api/v1/image-cache/prune",
		`{"mirror_id":"docker-io","refs":[{"repository":"library/alpine","tag":"3.20"}]}`)
	if status != http.StatusOK {
		t.Fatalf("prune status = %d, body=%s", status, body)
	}
	var prune domain.ImageCachePruneResult
	if err := json.Unmarshal(body, &prune); err != nil {
		t.Fatalf("decode prune: %v", err)
	}
	if prune.Pruned != 1 || prune.Errors != 0 {
		t.Fatalf("prune = %+v, want 1 pruned", prune)
	}

	// The tag is gone from a re-list.
	status, body = env.do(t, "GET", "/api/v1/image-cache", "")
	if status != http.StatusOK {
		t.Fatalf("re-list status = %d", status)
	}
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode re-list: %v", err)
	}
	alpine := env.repoDetail(t, "library/alpine")
	if len(alpine.Tags) != 1 || alpine.Tags[0].Tag != "3.21" {
		t.Fatalf("alpine after prune = %+v, want only 3.21", alpine.Tags)
	}

	// --- Prune invalid digest -> 400 ---
	status, _ = env.do(t, "POST", "/api/v1/image-cache/prune",
		`{"mirror_id":"docker-io","refs":[{"repository":"library/alpine","digest":"nope"}]}`)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid digest status = %d, want 400", status)
	}

	// --- Unknown mirror -> 404 ---
	status, _ = env.do(t, "POST", "/api/v1/image-cache/prune",
		`{"mirror_id":"missing","refs":[{"repository":"library/alpine","tag":"3.21"}]}`)
	if status != http.StatusNotFound {
		t.Fatalf("unknown mirror status = %d, want 404", status)
	}

	// --- Prune all ---
	status, body = env.do(t, "POST", "/api/v1/image-cache/prune-all", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("prune-all status = %d, body=%s", status, body)
	}
	var all domain.ImageCachePruneAllResult
	if err := json.Unmarshal(body, &all); err != nil {
		t.Fatalf("decode prune-all: %v", err)
	}
	if len(all.Mirrors) != 1 || all.Mirrors[0].ManifestsPruned != 2 || all.Mirrors[0].RepositoriesProcessed != 2 {
		t.Fatalf("prune-all = %+v, want 2 manifests across 2 repos", all.Mirrors)
	}

	// Everything is pruned. The registry may still list the (now empty)
	// repositories in its catalog, so assert on the per-repo detail: no tag
	// must remain resolvable.
	status, body = env.do(t, "GET", "/api/v1/image-cache", "")
	if status != http.StatusOK {
		t.Fatalf("final list status = %d", status)
	}
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode final list: %v", err)
	}
	for _, repo := range info.Mirrors[0].Repositories {
		if detail := env.repoDetail(t, repo); len(detail.Tags) != 0 {
			t.Fatalf("%s tags after prune-all = %+v, want none", repo, detail.Tags)
		}
	}
}

func TestImageCachePruneAbsentIsIdempotentIntegration(t *testing.T) {
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {"3.20": {digest: fakeDigest("library/alpine", "3.20"), size: 300, layers: 1}},
	})
	env := newImageCacheTestEnv(t, fake)

	body := `{"mirror_id":"docker-io","refs":[{"repository":"library/alpine","tag":"does-not-exist"}]}`
	status, raw := env.do(t, "POST", "/api/v1/image-cache/prune", body)
	if status != http.StatusOK {
		t.Fatalf("prune status = %d, body=%s", status, raw)
	}
	var prune domain.ImageCachePruneResult
	if err := json.Unmarshal(raw, &prune); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if prune.Pruned != 1 || prune.Errors != 0 {
		t.Fatalf("absent manifest prune = %+v, want idempotent success", prune)
	}
}

func TestImageCacheListIndexManifestIntegration(t *testing.T) {
	indexDig := fakeDigest("library/alpine", "3.20")
	amd64Dig := "sha256:" + strings.Repeat("a", 64)
	arm64Dig := "sha256:" + strings.Repeat("b", 64)
	attestDig := "sha256:" + strings.Repeat("c", 64)
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: indexDig, children: []fakeOCIChild{
				{digest: amd64Dig, os: "linux", arch: "amd64", size: 300, layers: 2},
				{digest: arm64Dig, os: "linux", arch: "arm64", size: 310, layers: 2},
				{digest: attestDig, os: "unknown", arch: "unknown", size: 50, layers: 1, attestation: true},
			}},
		},
	})
	env := newImageCacheTestEnv(t, fake)

	// List: the index tag reports the amd64 child's nonzero size/layers and the
	// INDEX digest (the bug was size_bytes=0/layer_count=0 for index tags).
	status, body := env.do(t, "GET", "/api/v1/image-cache", "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", status, body)
	}
	var info domain.ImageCacheInfo
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(info.Mirrors) != 2 || !info.Mirrors[0].Reachable {
		t.Fatalf("mirrors = %+v", info.Mirrors)
	}
	if !hasRepo(info.Mirrors[0].Repositories, "library/alpine") {
		t.Fatalf("repos = %v, want library/alpine", info.Mirrors[0].Repositories)
	}
	alpine := env.repoDetail(t, "library/alpine")
	if len(alpine.Tags) != 1 {
		t.Fatalf("alpine = %+v, want one tag", alpine.Tags)
	}
	tag := alpine.Tags[0]
	if tag.Digest != indexDig {
		t.Errorf("digest = %q, want top-level index digest %q", tag.Digest, indexDig)
	}
	if tag.SizeBytes != 300 {
		t.Errorf("size_bytes = %d, want 300 (amd64 child)", tag.SizeBytes)
	}
	if tag.LayerCount != 2 {
		t.Errorf("layer_count = %d, want 2 (amd64 child)", tag.LayerCount)
	}

	// Prune by tag resolves to the index digest and unlinks the tag.
	status, body = env.do(t, "POST", "/api/v1/image-cache/prune",
		`{"mirror_id":"docker-io","refs":[{"repository":"library/alpine","tag":"3.20"}]}`)
	if status != http.StatusOK {
		t.Fatalf("prune status = %d, body=%s", status, body)
	}
	var prune domain.ImageCachePruneResult
	if err := json.Unmarshal(body, &prune); err != nil {
		t.Fatalf("decode prune: %v", err)
	}
	if prune.Pruned != 1 || prune.Errors != 0 {
		t.Fatalf("prune = %+v, want 1 pruned", prune)
	}

	// Re-list: the tag is gone.
	status, body = env.do(t, "GET", "/api/v1/image-cache", "")
	if status != http.StatusOK {
		t.Fatalf("re-list status = %d", status)
	}
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode re-list: %v", err)
	}
	if hasRepo(info.Mirrors[0].Repositories, "library/alpine") {
		alpine := env.repoDetail(t, "library/alpine")
		if len(alpine.Tags) != 0 {
			t.Fatalf("alpine after prune = %+v, want no tags", alpine.Tags)
		}
	}
}

// repoDetail resolves a docker-io repository's tags/sizes through the lazy
// detail endpoint the UI calls when a repository is expanded.
func (e *imageCacheTestEnv) repoDetail(t *testing.T, repo string) *domain.ImageCacheRepositoryDetail {
	t.Helper()
	status, body := e.do(t, "GET", fmt.Sprintf("/api/v1/image-cache/mirrors/docker-io/repositories/%s", repo), "")
	if status != http.StatusOK {
		t.Fatalf("repo detail docker-io/%s status = %d, body=%s", repo, status, body)
	}
	var detail domain.ImageCacheRepositoryDetail
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode repo detail: %v", err)
	}
	return &detail
}

// hasRepo reports whether the catalog listing contains name.
func hasRepo(repos []string, name string) bool {
	for _, repo := range repos {
		if repo == name {
			return true
		}
	}
	return false
}

func TestImageCacheGCFullCycleIntegration(t *testing.T) {
	oldCreated := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	newCreated := time.Now().UTC().Format(time.RFC3339)
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: fakeDigest("library/alpine", "3.20"), size: 300, layers: 1, created: oldCreated},
			"3.21": {digest: fakeDigest("library/alpine", "3.21"), size: 310, layers: 2, created: newCreated},
		},
	})
	env := newImageCacheTestEnvWithGC(t, fake, domain.ImageCacheGCConfig{Enabled: true, MaxAge: time.Hour, Schedule: time.Hour})
	ctx := context.Background()

	// Seed an idle usage record for 3.20: same digest, no activity for 2h
	// (> max_age 1h), old build (48h > max_age, so no recent-build protection).
	old := time.Now().Add(-2 * time.Hour)
	if err := env.store.PutUsage(ctx, &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: fakeDigest("library/alpine", "3.20"), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	status, body := env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("gc run status = %d, body=%s", status, body)
	}
	var summary domain.ImageCacheGCRunSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode gc run: %v", err)
	}
	if summary.Candidates != 1 || summary.Pruned != 1 || summary.Errors != 0 {
		t.Fatalf("summary = %+v, want 1 candidate pruned", summary)
	}

	// 3.20 is gone from the registry; 3.21 remains (first-seen this run).
	alpine := env.repoDetail(t, "library/alpine")
	if len(alpine.Tags) != 1 || alpine.Tags[0].Tag != "3.21" {
		t.Fatalf("alpine after gc = %+v, want only 3.21", alpine.Tags)
	}

	// The pruned tag's usage record is deleted; 3.21 was recorded first-seen.
	if _, err := env.store.GetUsage(ctx, "docker-io", "library/alpine", "3.20"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("3.20 usage err = %v, want ErrNotFound after prune", err)
	}
	if _, err := env.store.GetUsage(ctx, "docker-io", "library/alpine", "3.21"); err != nil {
		t.Fatalf("3.21 usage err = %v, want a first-seen record", err)
	}

	// The status endpoint reflects the run and the tracked tags.
	status, body = env.do(t, "GET", "/api/v1/image-cache/gc", "")
	if status != http.StatusOK {
		t.Fatalf("gc status = %d, body=%s", status, body)
	}
	var gcStatus domain.ImageCacheGCStatus
	if err := json.Unmarshal(body, &gcStatus); err != nil {
		t.Fatalf("decode gc status: %v", err)
	}
	if !gcStatus.GC.Enabled || gcStatus.GC.LastRunAt == "" || gcStatus.TrackedTags != 1 {
		t.Fatalf("gc status = %+v, want enabled with a last run and 1 tracked tag", gcStatus)
	}
}

func TestImageCacheGCDryRunIntegration(t *testing.T) {
	oldCreated := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: fakeDigest("library/alpine", "3.20"), size: 300, layers: 1, created: oldCreated},
		},
	})
	env := newImageCacheTestEnvWithGC(t, fake, domain.ImageCacheGCConfig{
		Enabled: true, MaxAge: time.Hour, Schedule: time.Hour, DryRun: true,
	})
	ctx := context.Background()

	old := time.Now().Add(-2 * time.Hour)
	if err := env.store.PutUsage(ctx, &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: fakeDigest("library/alpine", "3.20"), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// Config dry_run: the candidate is reported, nothing is deleted.
	status, body := env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("gc run status = %d, body=%s", status, body)
	}
	var summary domain.ImageCacheGCRunSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !summary.DryRun || summary.Candidates != 1 || summary.Pruned != 0 {
		t.Fatalf("summary = %+v, want dry-run with 1 candidate and 0 pruned", summary)
	}
	if alpine := env.repoDetail(t, "library/alpine"); len(alpine.Tags) != 1 {
		t.Fatalf("alpine after dry-run = %+v, want the tag kept", alpine.Tags)
	}

	// A per-request override flips dry_run off and prunes.
	status, body = env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io","dry_run":false}`)
	if status != http.StatusOK {
		t.Fatalf("gc run override status = %d, body=%s", status, body)
	}
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if summary.DryRun || summary.Pruned != 1 {
		t.Fatalf("summary = %+v, want the override to prune", summary)
	}
	if alpine := env.repoDetail(t, "library/alpine"); len(alpine.Tags) != 0 {
		t.Fatalf("alpine after override = %+v, want the tag pruned", alpine.Tags)
	}
}

func TestImageCacheGCDigestChangeIntegration(t *testing.T) {
	oldCreated := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: fakeDigest("library/alpine", "3.20"), size: 300, layers: 1, created: oldCreated},
		},
	})
	env := newImageCacheTestEnvWithGC(t, fake, domain.ImageCacheGCConfig{Enabled: true, MaxAge: time.Hour, Schedule: time.Hour})
	ctx := context.Background()

	// Seed an idle record whose digest differs from the registry's current
	// one: the tag was re-pushed since the record was written.
	old := time.Now().Add(-2 * time.Hour)
	if err := env.store.PutUsage(ctx, &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: "sha256:" + strings.Repeat("f", 64), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	status, body := env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("gc run status = %d, body=%s", status, body)
	}
	var summary domain.ImageCacheGCRunSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if summary.Candidates != 0 || summary.Pruned != 0 {
		t.Fatalf("summary = %+v, want the re-pushed tag protected", summary)
	}
	entry, err := env.store.GetUsage(ctx, "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if entry.Digest != fakeDigest("library/alpine", "3.20") {
		t.Fatalf("digest = %q, want the new digest recorded", entry.Digest)
	}
	if time.Since(entry.LastActivityAt) > time.Minute {
		t.Fatalf("last_activity_at = %v, want reset to now", entry.LastActivityAt)
	}
}

func TestImageCacheGCMultiArchCreatedIntegration(t *testing.T) {
	// Multi-arch index tags must be datable: the OCI created annotation on the
	// index (3.20), or else a representative child's config created (3.21).
	// Neither tag may be counted unknown-age, and both must be tracked with
	// first-seen grace until their record ages past max_age.
	oldCreated := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	digest320 := fakeDigest("library/alpine", "3.20")
	digest321 := fakeDigest("library/alpine", "3.21")
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: digest320, annotations: map[string]string{
				"org.opencontainers.image.created": oldCreated,
			}, children: []fakeOCIChild{
				{digest: "sha256:" + strings.Repeat("a", 64), os: "linux", arch: "amd64", size: 300, layers: 2, created: oldCreated},
				{digest: "sha256:" + strings.Repeat("b", 64), os: "linux", arch: "arm64", size: 310, layers: 3},
				{digest: "sha256:" + strings.Repeat("c", 64), os: "unknown", arch: "unknown", size: 50, layers: 1, attestation: true},
			}},
			// No index annotation: the created timestamp comes from the
			// representative (linux/amd64) child config.
			"3.21": {digest: digest321, children: []fakeOCIChild{
				{digest: "sha256:" + strings.Repeat("d", 64), os: "linux", arch: "amd64", size: 300, layers: 4, created: oldCreated},
				{digest: "sha256:" + strings.Repeat("e", 64), os: "linux", arch: "arm64", size: 310, layers: 5},
			}},
		},
	})
	env := newImageCacheTestEnvWithGC(t, fake, domain.ImageCacheGCConfig{
		Enabled: true, MaxAge: time.Hour, Schedule: time.Hour, DryRun: true,
	})
	ctx := context.Background()

	// Run 1: both tags are first-seen, so nothing is a candidate and neither is
	// unknown-age.
	status, body := env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("gc run status = %d, body=%s", status, body)
	}
	var summary domain.ImageCacheGCRunSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode gc run: %v", err)
	}
	if summary.Candidates != 0 || summary.Pruned != 0 || summary.Errors != 0 || summary.SkippedUnknown != 0 {
		t.Fatalf("summary = %+v, want 2 tracked tags, 0 candidates and 0 unknown-age", summary)
	}
	for _, tag := range []string{"3.20", "3.21"} {
		entry, err := env.store.GetUsage(ctx, "docker-io", "library/alpine", tag)
		if err != nil {
			t.Fatalf("%s usage record: %v", tag, err)
		}
		if time.Since(entry.LastActivityAt) > time.Minute {
			t.Fatalf("%s last_activity_at = %v, want the first-seen grace to start now", tag, entry.LastActivityAt)
		}
	}
	if entry, _ := env.store.GetUsage(ctx, "docker-io", "library/alpine", "3.20"); entry.Digest != digest320 {
		t.Fatalf("3.20 digest = %q, want the index digest %q", entry.Digest, digest320)
	}

	// Age both records past max_age: the resolved (48h old) created timestamps
	// are older than max_age, so candidacy comes from idle time alone.
	old := time.Now().Add(-2 * time.Hour)
	for _, tag := range []string{"3.20", "3.21"} {
		if err := env.store.PutUsage(ctx, &domain.ImageCacheUsageEntry{
			MirrorID: "docker-io", Repository: "library/alpine", Tag: tag,
			Digest: fakeDigest("library/alpine", tag), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
		}); err != nil {
			t.Fatalf("age %s usage record: %v", tag, err)
		}
	}

	// Run 2 (dry-run): both index tags are candidates, nothing is deleted.
	status, body = env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("gc run status = %d, body=%s", status, body)
	}
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode gc run: %v", err)
	}
	if summary.Candidates != 2 || summary.Pruned != 0 || summary.Errors != 0 {
		t.Fatalf("summary = %+v, want 2 dry-run candidates and 0 pruned", summary)
	}
	if alpine := env.repoDetail(t, "library/alpine"); len(alpine.Tags) != 2 {
		t.Fatalf("alpine after dry-run = %+v, want both tags kept", alpine.Tags)
	}

	// Run 3: the per-request override prunes both index manifests by digest and
	// drops their usage records.
	status, body = env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io","dry_run":false}`)
	if status != http.StatusOK {
		t.Fatalf("gc run override status = %d, body=%s", status, body)
	}
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode gc run: %v", err)
	}
	if summary.DryRun || summary.Pruned != 2 || summary.Errors != 0 {
		t.Fatalf("summary = %+v, want the override to prune both index tags", summary)
	}
	if alpine := env.repoDetail(t, "library/alpine"); len(alpine.Tags) != 0 {
		t.Fatalf("alpine after prune = %+v, want no tags", alpine.Tags)
	}
	if n, _, err := env.store.UsageStats(ctx); err != nil || n != 0 {
		t.Fatalf("usage stats = (%d, %v), want 0 records after pruning", n, err)
	}
}

func TestImageCacheGCUnknownAgeGraceIntegration(t *testing.T) {
	// An index with no created annotation whose children have no created field
	// stays unknown-age: it is still tracked (never pruned during the
	// first-seen grace) and only ages into a candidate afterwards.
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: fakeDigest("library/alpine", "3.20"), children: []fakeOCIChild{
				{digest: "sha256:" + strings.Repeat("a", 64), os: "linux", arch: "amd64", size: 300, layers: 2},
				{digest: "sha256:" + strings.Repeat("b", 64), os: "linux", arch: "arm64", size: 310, layers: 3},
				{digest: "sha256:" + strings.Repeat("c", 64), os: "unknown", arch: "unknown", size: 50, layers: 1, attestation: true},
			}},
		},
	})
	env := newImageCacheTestEnvWithGC(t, fake, domain.ImageCacheGCConfig{
		Enabled: true, MaxAge: time.Hour, Schedule: time.Hour, DryRun: true,
	})
	ctx := context.Background()

	status, body := env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("gc run status = %d, body=%s", status, body)
	}
	var summary domain.ImageCacheGCRunSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode gc run: %v", err)
	}
	if summary.SkippedUnknown != 1 || summary.Candidates != 0 || summary.Errors != 0 {
		t.Fatalf("summary = %+v, want 1 unknown-age tag and no candidates", summary)
	}
	entry, err := env.store.GetUsage(ctx, "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("unknown-age tag must still be tracked: %v", err)
	}
	if time.Since(entry.LastActivityAt) > time.Minute {
		t.Fatalf("last_activity_at = %v, want the first-seen grace to start now", entry.LastActivityAt)
	}

	// Past the grace, the tracked unknown-age tag is an ordinary candidate.
	old := time.Now().Add(-2 * time.Hour)
	if err := env.store.PutUsage(ctx, &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: fakeDigest("library/alpine", "3.20"), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("age usage record: %v", err)
	}
	status, body = env.do(t, "POST", "/api/v1/image-cache/gc/run", `{"mirror_id":"docker-io"}`)
	if status != http.StatusOK {
		t.Fatalf("gc run status = %d, body=%s", status, body)
	}
	if err := json.Unmarshal(body, &summary); err != nil {
		t.Fatalf("decode gc run: %v", err)
	}
	if summary.Candidates != 1 || summary.Pruned != 0 || summary.SkippedUnknown != 0 {
		t.Fatalf("summary = %+v, want the aged unknown-age tag as a dry-run candidate", summary)
	}
	if alpine := env.repoDetail(t, "library/alpine"); len(alpine.Tags) != 1 {
		t.Fatalf("alpine after dry-run = %+v, want the tag kept", alpine.Tags)
	}
}

func TestImageCacheGCLeaderOnlyIntegration(t *testing.T) {
	fake := newFakeOCIRegistry(t, map[string]map[string]fakeOCIImage{
		"library/alpine": {
			"3.20": {digest: fakeDigest("library/alpine", "3.20"), size: 300, layers: 1, created: time.Now().UTC().Format(time.RFC3339)},
		},
	})
	store := newIntegrationStore(t)
	logger := observ.NewTestLogger()
	mirrors := []domain.ImageCacheMirror{
		{ID: "docker-io", Host: "docker.io", Upstream: "https://registry-1.docker.io", InternalAddr: fake.host(), Backend: "s3"},
	}
	svc := service.NewImageCacheService(mirrors, func(m domain.ImageCacheMirror) domain.DistributionClient {
		return repository.NewDistributionClientForMirror(m, nil)
	}, logger)
	svc.SetUsageRepo(store)
	svc.SetGCConfig(domain.ImageCacheGCConfig{Enabled: true, MaxAge: time.Hour, Schedule: 50 * time.Millisecond})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Follower: the sweeper tick is skipped, no usage records appear.
	stop := svc.StartGCSweeper(ctx, func() bool { return false })
	time.Sleep(300 * time.Millisecond)
	stop()
	if n, _, err := store.UsageStats(ctx); err != nil || n != 0 {
		t.Fatalf("follower usage stats = (%d, %v), want 0 records", n, err)
	}

	// Leader: the sweeper runs and records the first-seen tag.
	stop = svc.StartGCSweeper(ctx, func() bool { return true })
	defer stop()
	deadline := time.Now().Add(10 * time.Second)
	for {
		n, _, err := store.UsageStats(ctx)
		if err != nil {
			t.Fatalf("UsageStats: %v", err)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("leader sweeper never recorded the tag")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
