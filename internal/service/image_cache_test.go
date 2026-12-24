package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// fakeImageCacheClient is a configurable domain.DistributionClient used by the
// service tests. It records deletes and lets each call fail independently so
// partial-failure behaviour can be asserted.
type fakeImageCacheClient struct {
	host        string
	pingErr     error
	catalog     []string
	catalogErr  error
	tags        map[string][]string
	tagsErr     map[string]error
	manifests   map[string]fakeImageCacheManifest
	manifestErr map[string]error
	deleteErr   map[string]error
	created     map[string]time.Time
	createdErr  map[string]error

	mu            sync.Mutex
	deleted       []string
	tagCalls      int
	manifestCalls int
}

type fakeImageCacheManifest struct {
	digest string
	size   int64
	layers int64
}

func (c *fakeImageCacheClient) Host() string { return c.host }

func (c *fakeImageCacheClient) Ping(context.Context) error { return c.pingErr }

func (c *fakeImageCacheClient) Catalog(context.Context) ([]string, error) {
	return c.catalog, c.catalogErr
}

func (c *fakeImageCacheClient) Tags(_ context.Context, repo string) ([]string, error) {
	c.mu.Lock()
	c.tagCalls++
	c.mu.Unlock()
	if err := c.tagsErr[repo]; err != nil {
		return nil, err
	}
	return c.tags[repo], nil
}

// walkCalls reports how often the expensive per-repository calls ran, so tests
// can prove the list endpoint never walks tags/manifests.
func (c *fakeImageCacheClient) walkCalls() (tags, manifests int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tagCalls, c.manifestCalls
}

func (c *fakeImageCacheClient) ManifestSize(_ context.Context, repo, tag string) (dg string, sizeBytes, layers int64, err error) {
	c.mu.Lock()
	c.manifestCalls++
	c.mu.Unlock()
	if err := c.manifestErr[repo+"@"+tag]; err != nil {
		return "", 0, 0, err
	}
	m, ok := c.manifests[repo+"@"+tag]
	if !ok {
		return "", 0, 0, domain.ErrManifestNotFound
	}
	return m.digest, m.size, m.layers, nil
}

func (c *fakeImageCacheClient) DeleteManifest(_ context.Context, repo, digest string) error {
	key := repo + "@" + digest
	if err := c.deleteErr[key]; err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleted = append(c.deleted, key)
	return nil
}

// ManifestCreated returns the fake's configured created timestamp for
// repo:tag (zero time when unset = unknown age).
func (c *fakeImageCacheClient) ManifestCreated(_ context.Context, repo, tag string) (time.Time, error) {
	key := fmt.Sprintf("%s@%s", repo, tag)
	if err := c.createdErr[key]; err != nil {
		return time.Time{}, err
	}
	return c.created[key], nil
}

func (c *fakeImageCacheClient) deletedSorted() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]string(nil), c.deleted...)
	sort.Strings(out)
	return out
}

func digest(ch byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = ch
	}
	return "sha256:" + string(b)
}

// newFakeImageCacheService wires the service to a static mirror→client map.
func newFakeImageCacheService(mirrors []domain.ImageCacheMirror, clients map[string]*fakeImageCacheClient) *ImageCacheService {
	return NewImageCacheService(mirrors, func(m domain.ImageCacheMirror) domain.DistributionClient {
		return clients[m.InternalAddr]
	}, testLogger())
}

var imageCacheTestMirrors = []domain.ImageCacheMirror{
	{ID: "docker-io", Host: "docker.io", Upstream: "https://registry-1.docker.io", InternalAddr: "mirror-docker:5000", Backend: "s3"},
	{ID: "ghcr-io", Host: "ghcr.io", Upstream: "https://ghcr.io", InternalAddr: "mirror-ghcr:5000", Backend: "pvc"},
}

func TestImageCacheServiceListCatalogOnly(t *testing.T) {
	clients := map[string]*fakeImageCacheClient{
		"mirror-docker:5000": {
			catalog: []string{"library/alpine", "library/busybox"},
			tags: map[string][]string{
				"library/alpine":  {"3.20"},
				"library/busybox": {"1.36", "latest"},
			},
			manifests: map[string]fakeImageCacheManifest{
				"library/alpine@3.20":    {digest: digest('a'), size: 3000, layers: 1},
				"library/busybox@1.36":   {digest: digest('b'), size: 2000, layers: 2},
				"library/busybox@latest": {digest: digest('c'), size: -1, layers: 3},
			},
		},
		"mirror-ghcr:5000": {pingErr: errors.New("connection refused")},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, clients)

	info, err := svc.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(info.Mirrors) != 2 {
		t.Fatalf("mirrors = %d, want 2", len(info.Mirrors))
	}
	if info.CollectedAt == "" {
		t.Fatal("collected_at must be set")
	}

	docker := info.Mirrors[0]
	if !docker.Reachable || docker.Error != "" {
		t.Fatalf("docker mirror = %+v, want reachable without error", docker)
	}
	if docker.RepositoryCount != 2 || len(docker.Repositories) != 2 {
		t.Fatalf("docker repos = %+v, want 2 names", docker.Repositories)
	}
	if docker.Repositories[0] != "library/alpine" || docker.Repositories[1] != "library/busybox" {
		t.Fatalf("docker repos = %v, want the catalog names in order", docker.Repositories)
	}
	// The list must stay catalog-only: tags/sizes are resolved per repository.
	if tags, manifests := clients["mirror-docker:5000"].walkCalls(); tags != 0 || manifests != 0 {
		t.Fatalf("list walked tags=%d manifests=%d, want 0 registry walks", tags, manifests)
	}

	ghcr := info.Mirrors[1]
	if ghcr.Reachable {
		t.Fatalf("ghcr mirror = %+v, want reachable:false", ghcr)
	}
	if ghcr.Error == "" {
		t.Fatal("ghcr mirror must carry an error")
	}
	if len(ghcr.Repositories) != 0 {
		t.Fatalf("ghcr repos = %d, want 0", len(ghcr.Repositories))
	}
}

func TestImageCacheServiceListFilter(t *testing.T) {
	clients := map[string]*fakeImageCacheClient{
		"mirror-docker:5000": {catalog: []string{"library/alpine", "library/busybox", "owner/Web"}},
		"mirror-ghcr:5000":   {},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, clients)

	info, err := svc.List(context.Background(), "BU")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := info.Mirrors[0].Repositories; len(got) != 1 || got[0] != "library/busybox" {
		t.Fatalf("filtered repos = %v, want only library/busybox (case-insensitive)", got)
	}
	if info.Mirrors[0].RepositoryCount != 1 {
		t.Fatalf("repository_count = %d, want 1", info.Mirrors[0].RepositoryCount)
	}
}

func TestImageCacheServiceRepository(t *testing.T) {
	client := &fakeImageCacheClient{
		tags: map[string][]string{"library/busybox": {"1.36", "latest"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/busybox@1.36":   {digest: digest('b'), size: 2000, layers: 2},
			"library/busybox@latest": {digest: digest('c'), size: -1, layers: 3},
		},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{"mirror-docker:5000": client})

	detail, err := svc.Repository(context.Background(), "docker-io", "library/busybox")
	if err != nil {
		t.Fatalf("Repository: %v", err)
	}
	if detail.MirrorID != "docker-io" || detail.Repository != "library/busybox" {
		t.Fatalf("detail = %+v, want the requested mirror/repo", detail)
	}
	if len(detail.Tags) != 2 {
		t.Fatalf("tags = %+v, want 2", detail.Tags)
	}
	if detail.Tags[0].Digest != digest('b') || detail.Tags[0].SizeBytes != 2000 || detail.Tags[0].LayerCount != 2 {
		t.Fatalf("tag = %+v, want resolved digest/size/layers", detail.Tags[0])
	}
	if detail.Tags[1].SizeBytes != -1 || detail.Error != "" {
		t.Fatalf("detail = %+v, want unknown-size passthrough without error", detail)
	}
}

func TestImageCacheServiceRepositoryErrors(t *testing.T) {
	clients := map[string]*fakeImageCacheClient{
		"mirror-docker:5000": {
			tagsErr:     map[string]error{"library/broken": errors.New("tags unavailable")},
			manifestErr: map[string]error{"library/alpine@3.20": errors.New("manifest boom")},
			tags:        map[string][]string{"library/alpine": {"3.20", "3.21"}},
			manifests:   map[string]fakeImageCacheManifest{"library/alpine@3.21": {digest: digest('a'), size: 10, layers: 1}},
		},
		"mirror-ghcr:5000": {pingErr: errors.New("down")},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, clients)
	ctx := context.Background()

	if _, err := svc.Repository(ctx, "nope", "library/alpine"); !errors.Is(err, domain.ErrImageCacheMirrorNotFound) {
		t.Fatalf("unknown mirror err = %v, want ErrImageCacheMirrorNotFound", err)
	}
	if _, err := svc.Repository(ctx, "ghcr-io", "library/alpine"); !errors.Is(err, domain.ErrImageCacheUnreachable) {
		t.Fatalf("unreachable err = %v, want ErrImageCacheUnreachable", err)
	}
	if _, err := svc.Repository(ctx, "docker-io", ""); !errors.Is(err, domain.ErrImageCacheInvalidRef) {
		t.Fatalf("empty repo err = %v, want ErrImageCacheInvalidRef", err)
	}

	// A tags failure is carried per repository, not as a request error.
	detail, err := svc.Repository(ctx, "docker-io", "library/broken")
	if err != nil {
		t.Fatalf("tags failure must not fail the request: %v", err)
	}
	if detail.Error == "" || len(detail.Tags) != 0 {
		t.Fatalf("detail = %+v, want an error note and no tags", detail)
	}

	// A per-tag manifest failure keeps the resolvable tags and notes the rest.
	detail, err = svc.Repository(ctx, "docker-io", "library/alpine")
	if err != nil {
		t.Fatalf("per-tag failure must not fail the request: %v", err)
	}
	if len(detail.Tags) != 1 || detail.Tags[0].Tag != "3.21" {
		t.Fatalf("tags = %+v, want only the resolvable tag", detail.Tags)
	}
	if detail.Error == "" {
		t.Fatal("detail error should note the unresolved manifest")
	}
}

func TestImageCacheServiceListEmptyAndPartialFailure(t *testing.T) {
	// An empty (reachable) mirror is a successful empty listing; an unreachable
	// one is a per-mirror note, never a hard failure.
	clients := map[string]*fakeImageCacheClient{
		"mirror-docker:5000": {catalog: []string{"library/alpine"}},
		"mirror-ghcr:5000":   {},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, clients)

	info, err := svc.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := info.Mirrors[0].Repositories; len(got) != 1 || got[0] != "library/alpine" {
		t.Fatalf("repos = %v, want library/alpine", got)
	}
	empty := info.Mirrors[1]
	if !empty.Reachable || empty.Error != "" || len(empty.Repositories) != 0 {
		t.Fatalf("empty mirror = %+v, want reachable with no repos and no error", empty)
	}
}

func TestImageCacheServiceListCatalogDisabled(t *testing.T) {
	clients := map[string]*fakeImageCacheClient{
		"mirror-docker:5000": {catalogErr: domain.ErrRegistryCatalogDisabled},
		"mirror-ghcr:5000":   {},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, clients)

	info, err := svc.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List must not hard-fail on a catalog-disabled mirror: %v", err)
	}
	m := info.Mirrors[0]
	if !m.Reachable || m.Error == "" {
		t.Fatalf("catalog-disabled mirror = %+v, want reachable with an error string", m)
	}
}

func TestImageCacheServicePruneTagToDigest(t *testing.T) {
	client := &fakeImageCacheClient{
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a'), size: 1, layers: 1},
		},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{"mirror-docker:5000": client})

	res, err := svc.Prune(context.Background(), "docker-io", []domain.ImageCachePruneRef{{Repository: "library/alpine", Tag: "3.20"}})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Pruned != 1 || res.Errors != 0 {
		t.Fatalf("result = %+v, want 1 pruned/0 errors", res)
	}
	if got := res.Items[0].Digest; got != digest('a') {
		t.Fatalf("item digest = %q, want resolved digest", got)
	}
	if got := client.deletedSorted(); len(got) != 1 || got[0] != "library/alpine@"+digest('a') {
		t.Fatalf("deleted = %v, want the resolved manifest", got)
	}
	if res.Message == "" {
		t.Fatal("message should describe GC reclamation timing")
	}
}

func TestImageCacheServicePruneByDigestAndAbsent(t *testing.T) {
	client := &fakeImageCacheClient{
		deleteErr: map[string]error{
			"library/gone@" + digest('c'): domain.ErrManifestNotFound,
		},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{"mirror-docker:5000": client})

	// digest supplied directly is used verbatim.
	res, err := svc.Prune(context.Background(), "docker-io", []domain.ImageCachePruneRef{{Repository: "library/alpine", Digest: digest('b')}})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res.Pruned != 1 || len(client.deletedSorted()) != 1 {
		t.Fatalf("digest prune = %+v deleted=%v", res, client.deletedSorted())
	}

	// a manifest already missing is "already pruned", not an error.
	res, err = svc.Prune(context.Background(), "docker-io", []domain.ImageCachePruneRef{{Repository: "library/gone", Digest: digest('c')}})
	if err != nil {
		t.Fatalf("Prune absent: %v", err)
	}
	if !res.Items[0].Pruned || res.Errors != 0 {
		t.Fatalf("absent manifest = %+v, want pruned idempotently", res.Items[0])
	}
}

func TestImageCacheServicePruneValidationAndErrors(t *testing.T) {
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{
		"mirror-docker:5000": {},
		"mirror-ghcr:5000":   {pingErr: errors.New("down")},
	})
	ctx := context.Background()

	if _, err := svc.Prune(ctx, "nope", []domain.ImageCachePruneRef{{Repository: "r", Tag: "t"}}); !errors.Is(err, domain.ErrImageCacheMirrorNotFound) {
		t.Fatalf("unknown mirror err = %v, want ErrImageCacheMirrorNotFound", err)
	}
	if _, err := svc.Prune(ctx, "docker-io", nil); !errors.Is(err, domain.ErrImageCacheInvalidRef) {
		t.Fatalf("empty refs err = %v, want ErrImageCacheInvalidRef", err)
	}
	if _, err := svc.Prune(ctx, "docker-io", []domain.ImageCachePruneRef{{Repository: "", Tag: "t"}}); !errors.Is(err, domain.ErrImageCacheInvalidRef) {
		t.Fatalf("empty repo err = %v, want ErrImageCacheInvalidRef", err)
	}
	if _, err := svc.Prune(ctx, "docker-io", []domain.ImageCachePruneRef{{Repository: "r"}}); !errors.Is(err, domain.ErrImageCacheInvalidRef) {
		t.Fatalf("no tag/digest err = %v, want ErrImageCacheInvalidRef", err)
	}
	if _, err := svc.Prune(ctx, "docker-io", []domain.ImageCachePruneRef{{Repository: "r", Tag: "t", Digest: digest('a')}}); !errors.Is(err, domain.ErrImageCacheInvalidRef) {
		t.Fatalf("both tag+digest err = %v, want ErrImageCacheInvalidRef", err)
	}
	if _, err := svc.Prune(ctx, "docker-io", []domain.ImageCachePruneRef{{Repository: "r", Digest: "not-a-digest"}}); !errors.Is(err, domain.ErrImageCacheInvalidRef) {
		t.Fatalf("bad digest err = %v, want ErrImageCacheInvalidRef", err)
	}
	if _, err := svc.Prune(ctx, "ghcr-io", []domain.ImageCachePruneRef{{Repository: "r", Tag: "t"}}); !errors.Is(err, domain.ErrImageCacheUnreachable) {
		t.Fatalf("unreachable err = %v, want ErrImageCacheUnreachable", err)
	}
}

func TestImageCacheServicePruneDeleteDisabled(t *testing.T) {
	client := &fakeImageCacheClient{
		deleteErr: map[string]error{"library/alpine@" + digest('a'): domain.ErrRegistryDeleteDisabled},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{"mirror-docker:5000": client})

	_, err := svc.Prune(context.Background(), "docker-io", []domain.ImageCachePruneRef{{Repository: "library/alpine", Digest: digest('a')}})
	if !errors.Is(err, domain.ErrRegistryDeleteDisabled) {
		t.Fatalf("err = %v, want ErrRegistryDeleteDisabled", err)
	}
}

func TestImageCacheServicePruneItemFailure(t *testing.T) {
	client := &fakeImageCacheClient{
		manifestErr: map[string]error{"library/broken@3.20": errors.New("boom")},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{"mirror-docker:5000": client})

	res, err := svc.Prune(context.Background(), "docker-io", []domain.ImageCachePruneRef{
		{Repository: "library/broken", Tag: "3.20"},
		{Repository: "library/alpine", Digest: digest('a')},
	})
	if err != nil {
		t.Fatalf("per-item failure must not fail the request: %v", err)
	}
	if res.Errors != 1 || res.Pruned != 1 {
		t.Fatalf("result = %+v, want 1 pruned/1 error", res)
	}
	if res.Items[0].Error == "" || res.Items[1].Error != "" {
		t.Fatalf("items = %+v, want first failed, second pruned", res.Items)
	}
}

func TestImageCacheServicePruneAll(t *testing.T) {
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine", "library/busybox", "library/empty"},
		tags: map[string][]string{
			"library/alpine":  {"3.20", "3.21"},
			"library/busybox": {"latest"},
			// library/empty has no tags (catalogued but pruned to nothing).
		},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20":    {digest: digest('a')},
			"library/alpine@3.21":    {digest: digest('b')},
			"library/busybox@latest": {digest: digest('c')},
		},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{"mirror-docker:5000": client})

	res, err := svc.PruneAll(context.Background(), "docker-io")
	if err != nil {
		t.Fatalf("PruneAll: %v", err)
	}
	if len(res.Mirrors) != 1 {
		t.Fatalf("mirrors = %d, want 1", len(res.Mirrors))
	}
	m := res.Mirrors[0]
	if m.ManifestsPruned != 3 || m.RepositoriesProcessed != 3 || m.Errors != 0 {
		t.Fatalf("mirror result = %+v, want 3 pruned across 3 repos", m)
	}
	want := []string{
		"library/alpine@" + digest('a'),
		"library/alpine@" + digest('b'),
		"library/busybox@" + digest('c'),
	}
	if got := client.deletedSorted(); len(got) != len(want) {
		t.Fatalf("deleted = %v, want %v", got, want)
	}
}

func TestImageCacheServicePruneAllAcrossMirrors(t *testing.T) {
	docker := &fakeImageCacheClient{
		catalog:   []string{"library/alpine"},
		tags:      map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{"library/alpine@3.20": {digest: digest('a')}},
	}
	ghcr := &fakeImageCacheClient{
		catalog:   []string{"owner/app"},
		tags:      map[string][]string{"owner/app": {"v1"}},
		manifests: map[string]fakeImageCacheManifest{"owner/app@v1": {digest: digest('d')}},
	}
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{
		"mirror-docker:5000": docker,
		"mirror-ghcr:5000":   ghcr,
	})

	// empty mirror id means every mirror.
	res, err := svc.PruneAll(context.Background(), "")
	if err != nil {
		t.Fatalf("PruneAll: %v", err)
	}
	if len(res.Mirrors) != 2 {
		t.Fatalf("mirrors = %d, want 2", len(res.Mirrors))
	}
	if len(docker.deletedSorted()) != 1 || len(ghcr.deletedSorted()) != 1 {
		t.Fatalf("deletes docker=%v ghcr=%v, want one each", docker.deletedSorted(), ghcr.deletedSorted())
	}
	if res.Message == "" {
		t.Fatal("aggregate message expected")
	}

	if _, err := svc.PruneAll(context.Background(), "unknown"); !errors.Is(err, domain.ErrImageCacheMirrorNotFound) {
		t.Fatalf("unknown mirror err = %v, want ErrImageCacheMirrorNotFound", err)
	}
}

func TestImageCacheServicePruneAllUnreachableAndEmpty(t *testing.T) {
	svc := newFakeImageCacheService(imageCacheTestMirrors, map[string]*fakeImageCacheClient{
		"mirror-docker:5000": {pingErr: errors.New("down")},
		"mirror-ghcr:5000":   {},
	})
	res, err := svc.PruneAll(context.Background(), "")
	if err != nil {
		t.Fatalf("PruneAll: %v", err)
	}
	if res.Mirrors[0].Error == "" || res.Mirrors[0].ManifestsPruned != 0 {
		t.Fatalf("unreachable mirror = %+v, want per-mirror error", res.Mirrors[0])
	}
	if res.Mirrors[1].Error != "" || res.Mirrors[1].ManifestsPruned != 0 {
		t.Fatalf("empty mirror = %+v, want clean no-op", res.Mirrors[1])
	}
}

func TestImageCacheServiceNoMirrors(t *testing.T) {
	svc := NewImageCacheService(nil, nil, testLogger())
	info, err := svc.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(info.Mirrors) != 0 {
		t.Fatalf("mirrors = %d, want 0", len(info.Mirrors))
	}
	res, err := svc.PruneAll(context.Background(), "")
	if err != nil {
		t.Fatalf("PruneAll: %v", err)
	}
	if len(res.Mirrors) != 0 {
		t.Fatalf("mirrors = %d, want 0", len(res.Mirrors))
	}
}

// fakeUsageRepo is an in-memory domain.ImageCacheUsageRepository for the GC
// tests.
type fakeUsageRepo struct {
	mu      sync.Mutex
	records map[string]*domain.ImageCacheUsageEntry
}

func newFakeUsageRepo() *fakeUsageRepo {
	return &fakeUsageRepo{records: map[string]*domain.ImageCacheUsageEntry{}}
}

func (r *fakeUsageRepo) GetUsage(_ context.Context, mirrorID, repo, tag string) (*domain.ImageCacheUsageEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.records[domain.ImageCacheUsageKey(mirrorID, repo, tag)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *e
	return &cp, nil
}

func (r *fakeUsageRepo) PutUsage(_ context.Context, entry *domain.ImageCacheUsageEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *entry
	r.records[domain.ImageCacheUsageKey(entry.MirrorID, entry.Repository, entry.Tag)] = &cp
	return nil
}

func (r *fakeUsageRepo) DeleteUsage(_ context.Context, mirrorID, repo, tag string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.records, domain.ImageCacheUsageKey(mirrorID, repo, tag))
	return nil
}

func (r *fakeUsageRepo) ListUsage(_ context.Context, mirrorID string) ([]*domain.ImageCacheUsageEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*domain.ImageCacheUsageEntry
	for _, e := range r.records {
		if mirrorID != "" && e.MirrorID != mirrorID {
			continue
		}
		cp := *e
		out = append(out, &cp)
	}
	return out, nil
}

func (r *fakeUsageRepo) UsageStats(_ context.Context) (int, time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var oldest time.Time
	for _, e := range r.records {
		if oldest.IsZero() || e.LastActivityAt.Before(oldest) {
			oldest = e.LastActivityAt
		}
	}
	return len(r.records), oldest, nil
}

func (r *fakeUsageRepo) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.records)
}

// newGCTestService wires a single-mirror service with the GC enabled.
func newGCTestService(client *fakeImageCacheClient, repo *fakeUsageRepo, gcCfg domain.ImageCacheGCConfig) *ImageCacheService {
	svc := newFakeImageCacheService(imageCacheTestMirrors[:1], map[string]*fakeImageCacheClient{"mirror-docker:5000": client})
	svc.SetUsageRepo(repo)
	svc.SetGCConfig(gcCfg)
	return svc
}

func enabledGCConfig() domain.ImageCacheGCConfig {
	return domain.ImageCacheGCConfig{Enabled: true, MaxAge: time.Hour, Schedule: time.Hour}
}

func TestImageCacheGCDisabledConfig(t *testing.T) {
	svc := newGCTestService(&fakeImageCacheClient{}, newFakeUsageRepo(), domain.ImageCacheGCConfig{})
	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Message == "" || summary.Candidates != 0 || len(summary.Mirrors) != 0 {
		t.Fatalf("summary = %+v, want a disabled message and no work", summary)
	}
}

func TestImageCacheGCFirstRunNoPrunes(t *testing.T) {
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20", "3.21"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
			"library/alpine@3.21": {digest: digest('b')},
		},
		created: map[string]time.Time{
			"library/alpine@3.20": time.Now().Add(-24 * time.Hour),
			"library/alpine@3.21": time.Now().Add(-24 * time.Hour),
		},
	}
	repo := newFakeUsageRepo()
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	// First sighting starts the idle clock: nothing is pruned on the first
	// run even though the images were built 24h ago (> max_age).
	if summary.Candidates != 0 || summary.Pruned != 0 {
		t.Fatalf("summary = %+v, want 0 candidates on the first run", summary)
	}
	if repo.count() != 2 {
		t.Fatalf("usage records = %d, want 2 first-seen records", repo.count())
	}
	if len(client.deletedSorted()) != 0 {
		t.Fatalf("deleted = %v, want none", client.deletedSorted())
	}
}

func TestImageCacheGCIdleTagPruned(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
	}
	repo := newFakeUsageRepo()
	// Pre-seed an idle record: same digest, no activity for 2h (> max_age 1h).
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: digest('a'), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Candidates != 1 || summary.Pruned != 1 || summary.Errors != 0 {
		t.Fatalf("summary = %+v, want 1 candidate pruned", summary)
	}
	if got := client.deletedSorted(); len(got) != 1 || got[0] != "library/alpine@"+digest('a') {
		t.Fatalf("deleted = %v, want the idle manifest", got)
	}
	// The pruned tag's usage record is cleaned up.
	if repo.count() != 0 {
		t.Fatalf("usage records = %d, want 0 after prune", repo.count())
	}
}

func TestImageCacheGCDigestChangeResetsActivity(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('b')}, // re-pushed: digest changed
		},
	}
	repo := newFakeUsageRepo()
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: digest('a'), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Candidates != 0 || summary.Pruned != 0 {
		t.Fatalf("summary = %+v, want the re-pushed tag protected", summary)
	}
	entry, err := repo.GetUsage(context.Background(), "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if entry.Digest != digest('b') {
		t.Fatalf("digest = %q, want the new digest recorded", entry.Digest)
	}
	if time.Since(entry.LastActivityAt) > time.Minute {
		t.Fatalf("last_activity_at = %v, want reset to now", entry.LastActivityAt)
	}
}

func TestImageCacheGCRecentBuildProtected(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
		created: map[string]time.Time{"library/alpine@3.20": time.Now()}, // built just now
	}
	repo := newFakeUsageRepo()
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: digest('a'), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Candidates != 0 || summary.Pruned != 0 {
		t.Fatalf("summary = %+v, want the recently-built tag protected", summary)
	}
}

func TestImageCacheGCUnknownAgeTrackedWithGrace(t *testing.T) {
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
		// no created timestamp: unknown age (e.g. a multi-arch index that even
		// child resolution could not date)
	}
	repo := newFakeUsageRepo()
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	// Unknown age is counted for the run but no longer skips tracking: the
	// record is created so the first-seen grace applies from now on.
	if summary.SkippedUnknown != 1 || summary.Candidates != 0 || summary.Pruned != 0 {
		t.Fatalf("summary = %+v, want 1 unknown-age tag and no candidates", summary)
	}
	if repo.count() != 1 {
		t.Fatalf("usage records = %d, want 1 first-seen record", repo.count())
	}
	entry, err := repo.GetUsage(context.Background(), "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if entry.Digest != digest('a') {
		t.Fatalf("digest = %q, want the observed digest", entry.Digest)
	}
	if time.Since(entry.LastActivityAt) > time.Minute {
		t.Fatalf("last_activity_at = %v, want the first-seen grace to start now", entry.LastActivityAt)
	}

	// A second run inside the grace window keeps it a non-candidate.
	summary, err = svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC (second run): %v", err)
	}
	if summary.Candidates != 0 || summary.SkippedUnknown != 0 {
		t.Fatalf("summary = %+v, want the tracked unknown-age tag inside its grace window", summary)
	}
}

func TestImageCacheGCUnknownAgeAgedRecordIsCandidate(t *testing.T) {
	// An unknown-age tag with a record idle past max_age is a normal
	// candidate: the grace only protects the first max_age of observation.
	old := time.Now().Add(-2 * time.Hour)
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
	}
	repo := newFakeUsageRepo()
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: digest('a'), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cfg := enabledGCConfig()
	cfg.DryRun = true
	svc := newGCTestService(client, repo, cfg)

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Candidates != 1 || summary.Pruned != 0 || summary.SkippedUnknown != 0 {
		t.Fatalf("summary = %+v, want 1 dry-run candidate and 0 pruned", summary)
	}
	if repo.count() != 1 {
		t.Fatalf("usage records = %d, want the record kept in dry-run", repo.count())
	}
}

func TestImageCacheGCUnknownAgeDigestChangeResetsActivity(t *testing.T) {
	// First sighting records an unknown-age tag; a later re-push of that tag
	// fires the digest-change activity signal and resets the idle clock.
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
	}
	repo := newFakeUsageRepo()
	svc := newGCTestService(client, repo, enabledGCConfig())

	if _, err := svc.RunGC(context.Background(), "", nil); err != nil {
		t.Fatalf("RunGC (first run): %v", err)
	}

	client.manifests["library/alpine@3.20"] = fakeImageCacheManifest{digest: digest('b')}
	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC (second run): %v", err)
	}
	if summary.Candidates != 0 || summary.SkippedUnknown != 0 {
		t.Fatalf("summary = %+v, want the re-pushed tag protected", summary)
	}
	entry, err := repo.GetUsage(context.Background(), "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if entry.Digest != digest('b') {
		t.Fatalf("digest = %q, want the new digest recorded", entry.Digest)
	}
	if time.Since(entry.LastActivityAt) > time.Minute {
		t.Fatalf("last_activity_at = %v, want the digest change to reset it", entry.LastActivityAt)
	}
}

func TestImageCacheGCCreatedErrorKeepsRecordAndSkipsCandidate(t *testing.T) {
	// A ManifestCreated failure is a transient registry problem: it counts as
	// an error, the record survives, and the tag is never a candidate.
	old := time.Now().Add(-2 * time.Hour)
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
		createdErr: map[string]error{"library/alpine@3.20": domain.ErrImageCacheUnreachable},
	}
	repo := newFakeUsageRepo()
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: digest('a'), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Errors != 1 || summary.Candidates != 0 || summary.SkippedUnknown != 0 {
		t.Fatalf("summary = %+v, want 1 error and no candidates", summary)
	}
	if summary.Mirrors[0].TagsScanned != 1 {
		t.Fatalf("tags_scanned = %d, want the tag counted as observed", summary.Mirrors[0].TagsScanned)
	}
	entry, err := repo.GetUsage(context.Background(), "docker-io", "library/alpine", "3.20")
	if err != nil {
		t.Fatalf("usage record must survive a created-timestamp error: %v", err)
	}
	if !entry.LastActivityAt.Equal(old) {
		t.Fatalf("last_activity_at = %v, want it left untouched", entry.LastActivityAt)
	}
}

func TestImageCacheGCDryRunNoDelete(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	newIdleClient := func() *fakeImageCacheClient {
		return &fakeImageCacheClient{
			catalog: []string{"library/alpine"},
			tags:    map[string][]string{"library/alpine": {"3.20"}},
			manifests: map[string]fakeImageCacheManifest{
				"library/alpine@3.20": {digest: digest('a')},
			},
		}
	}
	seed := func(repo *fakeUsageRepo) {
		if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
			MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
			Digest: digest('a'), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// Config dry_run: candidates reported, nothing deleted.
	client := newIdleClient()
	repo := newFakeUsageRepo()
	seed(repo)
	cfg := enabledGCConfig()
	cfg.DryRun = true
	svc := newGCTestService(client, repo, cfg)
	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if !summary.DryRun || summary.Candidates != 1 || summary.Pruned != 0 {
		t.Fatalf("summary = %+v, want dry-run with 1 candidate and 0 pruned", summary)
	}
	if len(client.deletedSorted()) != 0 {
		t.Fatalf("deleted = %v, want none in dry-run", client.deletedSorted())
	}

	// Manual override flips dry_run off for one run.
	client2 := newIdleClient()
	repo2 := newFakeUsageRepo()
	seed(repo2)
	svc2 := newGCTestService(client2, repo2, cfg)
	falseOverride := false
	summary, err = svc2.RunGC(context.Background(), "", &falseOverride)
	if err != nil {
		t.Fatalf("RunGC override: %v", err)
	}
	if summary.DryRun || summary.Pruned != 1 {
		t.Fatalf("summary = %+v, want the override to disable dry-run and prune", summary)
	}
	if len(client2.deletedSorted()) != 1 {
		t.Fatalf("deleted = %v, want 1 with the override", client2.deletedSorted())
	}
}

func TestImageCacheGCUnreachableAndCatalogDisabled(t *testing.T) {
	repo := newFakeUsageRepo()

	// Unreachable mirror: per-mirror error, run continues.
	svc := newGCTestService(&fakeImageCacheClient{pingErr: errors.New("down")}, repo, enabledGCConfig())
	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if len(summary.Mirrors) != 1 || summary.Mirrors[0].Error == "" {
		t.Fatalf("summary = %+v, want a per-mirror error", summary)
	}

	// Catalog disabled: per-mirror error.
	svc = newGCTestService(&fakeImageCacheClient{catalogErr: domain.ErrRegistryCatalogDisabled}, repo, enabledGCConfig())
	summary, err = svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if len(summary.Mirrors) != 1 || summary.Mirrors[0].Error == "" {
		t.Fatalf("summary = %+v, want a catalog-disabled mirror error", summary)
	}
}

func TestImageCacheGCDeleteDisabled(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
		deleteErr: map[string]error{"library/alpine@" + digest('a'): domain.ErrRegistryDeleteDisabled},
	}
	repo := newFakeUsageRepo()
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: digest('a'), FirstSeenAt: old, LastSeenAt: old, LastActivityAt: old,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	m := summary.Mirrors[0]
	if m.Error == "" || m.Errors != 1 || m.Pruned != 0 {
		t.Fatalf("mirror = %+v, want a delete-disabled error and no prune", m)
	}
}

func TestImageCacheGCConcurrentRunRejected(t *testing.T) {
	svc := newGCTestService(&fakeImageCacheClient{}, newFakeUsageRepo(), enabledGCConfig())
	svc.gcMu.Lock()
	defer svc.gcMu.Unlock()
	if _, err := svc.RunGC(context.Background(), "", nil); !errors.Is(err, domain.ErrImageCacheGCRunning) {
		t.Fatalf("err = %v, want ErrImageCacheGCRunning", err)
	}
}

func TestImageCacheGCStaleUsageRecordCleanup(t *testing.T) {
	now := time.Now()
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
		created: map[string]time.Time{"library/alpine@3.20": now},
	}
	repo := newFakeUsageRepo()
	// Live record (tag still in catalog) + stale record (tag gone).
	for _, e := range []*domain.ImageCacheUsageEntry{
		{MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20", Digest: digest('a'), LastActivityAt: now},
		{MirrorID: "docker-io", Repository: "library/gone", Tag: "old", Digest: digest('b'), LastActivityAt: now},
	} {
		if err := repo.PutUsage(context.Background(), e); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	if _, err := svc.RunGC(context.Background(), "", nil); err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if repo.count() != 1 {
		t.Fatalf("usage records = %d, want only the live record", repo.count())
	}
	if _, err := repo.GetUsage(context.Background(), "docker-io", "library/gone", "old"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale record err = %v, want ErrNotFound", err)
	}
}

func TestImageCacheGCContextCancelled(t *testing.T) {
	svc := newGCTestService(&fakeImageCacheClient{}, newFakeUsageRepo(), enabledGCConfig())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	summary, err := svc.RunGC(ctx, "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Message != "cancelled" {
		t.Fatalf("message = %q, want cancelled", summary.Message)
	}
}

func TestImageCacheGCUnknownMirror(t *testing.T) {
	svc := newGCTestService(&fakeImageCacheClient{}, newFakeUsageRepo(), enabledGCConfig())
	if _, err := svc.RunGC(context.Background(), "nope", nil); !errors.Is(err, domain.ErrImageCacheMirrorNotFound) {
		t.Fatalf("err = %v, want ErrImageCacheMirrorNotFound", err)
	}
}

func TestImageCacheGCRulesAndStatus(t *testing.T) {
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifests: map[string]fakeImageCacheManifest{
			"library/alpine@3.20": {digest: digest('a')},
		},
		created: map[string]time.Time{"library/alpine@3.20": time.Now()},
	}
	repo := newFakeUsageRepo()
	svc := newGCTestService(client, repo, enabledGCConfig())

	// Before any run: no last/next run.
	rules := svc.GCRules()
	if !rules.Enabled || rules.MaxAge != "1h0m0s" || rules.Schedule != "1h0m0s" || rules.DryRun {
		t.Fatalf("rules = %+v", rules)
	}
	if rules.LastRunAt != "" || rules.NextRunAt != "" {
		t.Fatalf("rules = %+v, want no run info before the first run", rules)
	}

	if _, err := svc.RunGC(context.Background(), "", nil); err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	rules = svc.GCRules()
	if rules.LastRunAt == "" || rules.LastRunSummary == nil || rules.NextRunAt == "" {
		t.Fatalf("rules = %+v, want last/next run after a run", rules)
	}

	status, err := svc.GCStatus(context.Background())
	if err != nil {
		t.Fatalf("GCStatus: %v", err)
	}
	if status.TrackedTags != 1 || status.OldestActivity == "" || status.CollectedAt == "" {
		t.Fatalf("status = %+v, want 1 tracked tag with activity timestamps", status)
	}
	if status.GC.LastRunAt == "" {
		t.Fatalf("status.gc = %+v, want the last run embedded", status.GC)
	}
}

func TestImageCacheGCStartGCSweeperDisabled(t *testing.T) {
	svc := newGCTestService(&fakeImageCacheClient{}, newFakeUsageRepo(), domain.ImageCacheGCConfig{})
	stop := svc.StartGCSweeper(context.Background(), func() bool { return true })
	stop() // must be a safe no-op
}

func TestImageCacheGCRepoCapTruncationKeepsRecords(t *testing.T) {
	// A catalog beyond imageCacheRepoCap truncates the walk: the truncated
	// walk must NOT run stale-record cleanup, or usage records for repos past
	// the cap would be deleted although their tags still exist.
	now := time.Now()
	client := &fakeImageCacheClient{
		catalog:   make([]string, 0, imageCacheRepoCap+1),
		tags:      map[string][]string{},
		manifests: map[string]fakeImageCacheManifest{},
		created:   map[string]time.Time{},
	}
	for i := 0; i <= imageCacheRepoCap; i++ {
		repo := fmt.Sprintf("repo-%04d", i)
		client.catalog = append(client.catalog, repo)
		client.tags[repo] = []string{"latest"}
		client.manifests[repo+"@latest"] = fakeImageCacheManifest{digest: digest(byte('a' + i%26)), size: 100, layers: 1}
		client.created[repo+"@latest"] = now
	}
	repo := newFakeUsageRepo()
	beyond := fmt.Sprintf("repo-%04d", imageCacheRepoCap) // not visited: past the cap
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: beyond, Tag: "latest",
		Digest: digest('z'), FirstSeenAt: now, LastSeenAt: now, LastActivityAt: now,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if len(summary.Mirrors) != 1 || !strings.Contains(summary.Mirrors[0].Message, "truncated") {
		t.Fatalf("mirrors = %+v, want a truncation note", summary.Mirrors)
	}
	if _, err := repo.GetUsage(context.Background(), "docker-io", beyond, "latest"); err != nil {
		t.Fatalf("usage record past the repo cap must survive a truncated walk, got %v", err)
	}
}

func TestImageCacheGCTransientManifestErrorKeepsRecord(t *testing.T) {
	// A non-404 manifest fetch failure is transient: the tag was listed by
	// tags/list, so it stays "observed" and its usage record must not be
	// dropped by stale cleanup.
	now := time.Now()
	client := &fakeImageCacheClient{
		catalog: []string{"library/alpine"},
		tags:    map[string][]string{"library/alpine": {"3.20"}},
		manifestErr: map[string]error{
			"library/alpine@3.20": domain.ErrImageCacheUnreachable,
		},
	}
	repo := newFakeUsageRepo()
	if err := repo.PutUsage(context.Background(), &domain.ImageCacheUsageEntry{
		MirrorID: "docker-io", Repository: "library/alpine", Tag: "3.20",
		Digest: digest('a'), FirstSeenAt: now, LastSeenAt: now, LastActivityAt: now,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := newGCTestService(client, repo, enabledGCConfig())

	summary, err := svc.RunGC(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if summary.Errors != 1 || summary.Candidates != 0 {
		t.Fatalf("summary = %+v, want 1 error and no candidates", summary)
	}
	if _, err := repo.GetUsage(context.Background(), "docker-io", "library/alpine", "3.20"); err != nil {
		t.Fatalf("usage record must survive a transient manifest error, got %v", err)
	}
}
