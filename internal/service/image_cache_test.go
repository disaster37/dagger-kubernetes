package service

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"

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
