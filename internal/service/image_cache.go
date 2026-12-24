package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
)

const (
	// Per-mirror operation budgets. The client applies its own 10s per-request
	// timeout; these bound the whole mirror walk so a slow/hung mirror cannot
	// stall the admin request indefinitely (partial results are returned).
	imageCacheListTimeout     = 30 * time.Second
	imageCachePruneTimeout    = 30 * time.Second
	imageCachePruneAllTimeout = 10 * time.Minute
	imageCacheGCTimeout       = 10 * time.Minute

	// Enumeration caps bound the per-mirror walk the way a registry's
	// catalog max-entries setting would; truncation is noted in the result.
	imageCacheRepoCap = 1000
	imageCacheTagCap  = 1000

	// imageCachePruneConcurrency bounds concurrent manifest deletes per mirror.
	imageCachePruneConcurrency = 4
)

// ImageCacheService lists and prunes the local image mirrors over their OCI
// Distribution v2 API. The mirror client is constructed by an injected factory
// so the service layer stays free of the repository import.
type ImageCacheService struct {
	mirrors   []domain.ImageCacheMirror
	byID      map[string]domain.ImageCacheMirror
	newClient func(m domain.ImageCacheMirror) domain.DistributionClient
	logger    *logrus.Logger

	// TTL garbage collector (issue #84, ADR-079). Wired by setters so the
	// existing constructor signature stays stable for tests.
	usageRepo  domain.ImageCacheUsageRepository
	gcCfg      domain.ImageCacheGCConfig
	metricsObs *observ.Metrics // may be nil

	gcMu      sync.Mutex // serializes RunGC (sweeper + manual triggers)
	gcStateMu sync.Mutex // guards lastGC / lastGCAt / nextGCAt
	lastGC    *domain.ImageCacheGCRunSummary
	lastGCAt  time.Time
	nextGCAt  time.Time
}

var _ domain.ImageCacheService = (*ImageCacheService)(nil)

var _ domain.ImageCacheGC = (*ImageCacheService)(nil)

// NewImageCacheService builds the image-cache service. newClient is wired to
// repository.NewDistributionClientForMirror in main (it sees the whole mirror,
// including TLS); mirrors come from image_cache.mirrors (chart-rendered).
func NewImageCacheService(
	mirrors []domain.ImageCacheMirror,
	newClient func(m domain.ImageCacheMirror) domain.DistributionClient,
	logger *logrus.Logger,
) *ImageCacheService {
	byID := make(map[string]domain.ImageCacheMirror, len(mirrors))
	for _, m := range mirrors {
		byID[m.ID] = m
	}
	return &ImageCacheService{mirrors: mirrors, byID: byID, newClient: newClient, logger: logger}
}

// List probes every mirror and enumerates its repository names. Tags and
// sizes are deliberately NOT resolved here: that walk is O(repositories×tags)
// registry calls, so it runs per repository on demand (Repository) while the
// list stays a single catalog call per mirror. repoFilter keeps only repository
// names containing it (case-insensitive). Errors are per-mirror (never a hard
// failure): an unreachable or catalog-disabled mirror yields reachable:false +
// an Error string in the 200 body, and an empty mirror yields reachable:true
// with no repositories.
func (s *ImageCacheService) List(ctx context.Context, repoFilter string) (*domain.ImageCacheInfo, error) {
	info := &domain.ImageCacheInfo{
		Mirrors:     make([]domain.ImageCacheMirrorInfo, len(s.mirrors)),
		CollectedAt: rfc3339(time.Now()),
	}
	// Mirrors are probed concurrently (bounded by the configured mirror
	// count): each walk carries its own 30s budget, so the whole list
	// returns in roughly one budget instead of mirrors×30s. Each goroutine
	// writes only its own slot.
	var wg sync.WaitGroup
	for i := range s.mirrors {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			info.Mirrors[i] = s.listMirror(ctx, &s.mirrors[i], repoFilter)
		}(i)
	}
	wg.Wait()
	return info, nil
}

func (s *ImageCacheService) listMirror(ctx context.Context, m *domain.ImageCacheMirror, repoFilter string) domain.ImageCacheMirrorInfo {
	out := domain.ImageCacheMirrorInfo{
		ID:           m.ID,
		Host:         m.Host,
		Upstream:     m.Upstream,
		Backend:      m.Backend,
		Repositories: []string{},
	}
	c, opCtx, cancel, err := s.dialMirror(ctx, m, imageCacheListTimeout)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	defer cancel()
	out.Reachable = true

	repos, err := c.Catalog(opCtx)
	if err != nil {
		out.Error = err.Error()
		s.logger.WithError(err).WithField("mirror", m.ID).Warn("image cache catalog failed")
		return out
	}
	filtered, truncated := filterImageCacheRepos(repos, repoFilter, imageCacheRepoCap)
	out.Repositories = filtered
	if truncated {
		out.Error = truncationNote("repository", imageCacheRepoCap)
	}
	out.RepositoryCount = len(out.Repositories)
	return out
}

// filterImageCacheRepos applies the optional case-insensitive name filter and
// the enumeration cap, reporting whether the cap cut the result.
func filterImageCacheRepos(repos []string, repoFilter string, limit int) (out []string, truncated bool) {
	out = make([]string, 0, len(repos))
	needle := strings.ToLower(strings.TrimSpace(repoFilter))
	for _, repo := range repos {
		if needle != "" && !strings.Contains(strings.ToLower(repo), needle) {
			continue
		}
		out = append(out, repo)
	}
	if len(out) > limit {
		return out[:limit], true
	}
	return out, false
}

// Repository resolves one repository's tags and manifest sizes. It is the
// on-demand half of List: the registry walk costs one Tags call plus one
// ManifestSize call per tag, so it runs only for the repository being
// expanded. Per-item failures are merged into detail.Error; only a request
// level failure (unknown mirror, unreachable mirror) returns an error.
func (s *ImageCacheService) Repository(ctx context.Context, mirrorID, repo string) (*domain.ImageCacheRepositoryDetail, error) {
	m, ok := s.byID[mirrorID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrImageCacheMirrorNotFound, mirrorID)
	}
	if strings.TrimSpace(repo) == "" {
		return nil, fmt.Errorf("%w: repository is required", domain.ErrImageCacheInvalidRef)
	}
	c, opCtx, cancel, err := s.dialMirror(ctx, &m, imageCacheListTimeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrImageCacheUnreachable, err)
	}
	defer cancel()

	detail := &domain.ImageCacheRepositoryDetail{
		MirrorID:   mirrorID,
		Repository: repo,
		Tags:       []domain.ImageCacheTag{},
	}
	tags, err := c.Tags(opCtx, repo)
	if err != nil {
		detail.Error = err.Error()
		return detail, nil
	}
	if len(tags) > imageCacheTagCap {
		tags = tags[:imageCacheTagCap]
		detail.Error = mergeNote(detail.Error, truncationNote("tag", imageCacheTagCap))
	}
	for _, tag := range tags {
		if opCtx.Err() != nil {
			detail.Error = mergeNote(detail.Error, "listing cancelled before completion")
			break
		}
		digest, size, layers, err := c.ManifestSize(opCtx, repo, tag)
		if err != nil {
			detail.Error = mergeNote(detail.Error, fmt.Sprintf("manifest %s:%s: %v", repo, tag, err))
			continue
		}
		detail.Tags = append(detail.Tags, domain.ImageCacheTag{
			Tag:        tag,
			Digest:     digest,
			SizeBytes:  size,
			LayerCount: layers,
		})
	}
	return detail, nil
}

// Prune deletes the requested refs from one mirror. The tag→digest step uses
// ManifestSize; a supplied digest is validated and used directly. Failures are
// per-item (the request stays valid), except a delete-disabled mirror, which is
// a mirror-wide condition and is surfaced so the handler can answer 409.
func (s *ImageCacheService) Prune(ctx context.Context, mirrorID string, refs []domain.ImageCachePruneRef) (*domain.ImageCachePruneResult, error) {
	m, ok := s.byID[mirrorID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrImageCacheMirrorNotFound, mirrorID)
	}
	if err := validateImageCacheRefs(refs); err != nil {
		return nil, err
	}

	c, opCtx, cancel, err := s.dialMirror(ctx, &m, imageCachePruneTimeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrImageCacheUnreachable, err)
	}
	defer cancel()

	result := &domain.ImageCachePruneResult{
		MirrorID: mirrorID,
		Items:    make([]domain.ImageCachePruneItem, 0, len(refs)),
	}
	deleteDisabled := false
	for _, o := range s.pruneRefs(opCtx, c, refs) {
		result.Items = append(result.Items, o.item)
		if o.item.Pruned {
			result.Pruned++
		}
		if o.item.Error != "" {
			result.Errors++
		}
		if errors.Is(o.err, domain.ErrRegistryDeleteDisabled) {
			deleteDisabled = true
		}
	}
	if deleteDisabled {
		return nil, domain.ErrRegistryDeleteDisabled
	}
	result.Message = pruneResultMessage(result)
	return result, nil
}

// PruneAll enumerates and deletes every manifest reachable by tag on the
// selected mirror(s). mirrorID empty = all mirrors. It issues only OCI
// Distribution v2 API calls against the mirror Service — no workload scaling,
// PVC deletion, storage wipe, or rollout restart.
func (s *ImageCacheService) PruneAll(ctx context.Context, mirrorID string) (*domain.ImageCachePruneAllResult, error) {
	mirrors, err := s.selectMirrors(mirrorID)
	if err != nil {
		return nil, err
	}
	result := &domain.ImageCachePruneAllResult{
		Mirrors: make([]domain.ImageCachePruneAllMirror, 0, len(mirrors)),
	}
	for i := range mirrors {
		result.Mirrors = append(result.Mirrors, s.pruneAllMirror(ctx, &mirrors[i]))
	}
	result.Message = pruneAllResultMessage(result)
	return result, nil
}

// selectMirrors resolves the requested mirror set. An empty id means every
// configured mirror.
func (s *ImageCacheService) selectMirrors(mirrorID string) ([]domain.ImageCacheMirror, error) {
	if mirrorID == "" {
		return s.mirrors, nil
	}
	m, ok := s.byID[mirrorID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrImageCacheMirrorNotFound, mirrorID)
	}
	return []domain.ImageCacheMirror{m}, nil
}

func (s *ImageCacheService) pruneAllMirror(ctx context.Context, m *domain.ImageCacheMirror) domain.ImageCachePruneAllMirror {
	out := domain.ImageCachePruneAllMirror{MirrorID: m.ID}
	c, opCtx, cancel, err := s.dialMirror(ctx, m, imageCachePruneAllTimeout)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	defer cancel()

	repos, err := c.Catalog(opCtx)
	if err != nil {
		out.Error = err.Error()
		s.logger.WithError(err).WithField("mirror", m.ID).Warn("image cache prune-all catalog failed")
		return out
	}
	truncated := false
	if len(repos) > imageCacheRepoCap {
		repos = repos[:imageCacheRepoCap]
		truncated = true
	}

	var refs []domain.ImageCachePruneRef
	for _, repo := range repos {
		if opCtx.Err() != nil {
			truncated = true
			break
		}
		tags, err := c.Tags(opCtx, repo)
		if err != nil {
			out.Errors++
			out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{Repository: repo, Error: err.Error()})
			continue
		}
		out.RepositoriesProcessed++
		if len(tags) > imageCacheTagCap {
			tags = tags[:imageCacheTagCap]
			truncated = true
		}
		for _, tag := range tags {
			refs = append(refs, domain.ImageCachePruneRef{Repository: repo, Tag: tag})
		}
	}

	for _, o := range s.pruneRefs(opCtx, c, refs) {
		if o.item.Pruned {
			out.ManifestsPruned++
			continue
		}
		if o.item.Error != "" {
			out.Errors++
			out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{
				Repository: o.item.Repository,
				Tag:        o.item.Tag,
				Digest:     o.item.Digest,
				Error:      o.item.Error,
			})
		}
		if errors.Is(o.err, domain.ErrRegistryDeleteDisabled) {
			out.Error = domain.ErrRegistryDeleteDisabled.Error()
		}
	}
	if opCtx.Err() != nil {
		truncated = true
	}
	out.Message = pruneAllMirrorMessage(&out, truncated)
	return out
}

// imageCachePruneOutcome is one prune attempt: its API item plus the raw error
// (used to detect mirror-wide conditions like delete-disabled).
type imageCachePruneOutcome struct {
	item domain.ImageCachePruneItem
	err  error
}

// pruneRefs runs pruneRef over refs with a fixed worker pool, preserving
// input order (each worker writes only its own outcome slot). A pool — rather
// than a goroutine per ref — keeps memory flat: a prune-all at the 1000×1000
// enumeration caps yields a million refs, and a million parked goroutines
// would exceed the supervisor's 1Gi limit (CWE-400).
func (s *ImageCacheService) pruneRefs(ctx context.Context, c domain.DistributionClient, refs []domain.ImageCachePruneRef) []imageCachePruneOutcome {
	outcomes := make([]imageCachePruneOutcome, len(refs))
	indices := make(chan int)
	var wg sync.WaitGroup
	wg.Add(imageCachePruneConcurrency)
	for w := 0; w < imageCachePruneConcurrency; w++ {
		go func() {
			defer wg.Done()
			for i := range indices {
				outcomes[i] = s.pruneRef(ctx, c, refs[i])
			}
		}()
	}
	for i := range refs {
		indices <- i
	}
	close(indices)
	wg.Wait()
	return outcomes
}

// pruneRef resolves a ref's digest (tag → ManifestSize, or a validated digest)
// and deletes the manifest. A manifest already absent counts as already pruned
// (idempotent), not an error.
func (s *ImageCacheService) pruneRef(ctx context.Context, c domain.DistributionClient, ref domain.ImageCachePruneRef) imageCachePruneOutcome {
	item := domain.ImageCachePruneItem{Repository: ref.Repository, Tag: ref.Tag, Digest: ref.Digest}

	digest := ref.Digest
	if digest == "" {
		resolved, _, _, err := c.ManifestSize(ctx, ref.Repository, ref.Tag)
		if err != nil {
			if errors.Is(err, domain.ErrManifestNotFound) {
				item.Pruned = true
				return imageCachePruneOutcome{item: item}
			}
			item.Error = err.Error()
			return imageCachePruneOutcome{item: item, err: err}
		}
		digest = resolved
		item.Digest = resolved
	}

	if err := c.DeleteManifest(ctx, ref.Repository, digest); err != nil {
		if errors.Is(err, domain.ErrManifestNotFound) {
			item.Pruned = true
			return imageCachePruneOutcome{item: item}
		}
		item.Error = err.Error()
		return imageCachePruneOutcome{item: item, err: err}
	}
	item.Pruned = true
	return imageCachePruneOutcome{item: item}
}

// dialMirror builds the client for m and pings it under a fresh per-mirror
// timeout. The returned cancel must always be deferred by the caller.
func (s *ImageCacheService) dialMirror(ctx context.Context, m *domain.ImageCacheMirror, timeout time.Duration) (domain.DistributionClient, context.Context, context.CancelFunc, error) {
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	if s.newClient == nil {
		return nil, opCtx, cancel, errors.New("image cache client not configured")
	}
	c := s.newClient(*m)
	if err := c.Ping(opCtx); err != nil {
		return nil, opCtx, cancel, err
	}
	return c, opCtx, cancel, nil
}

// validateImageCacheRefs rejects a malformed prune request (mapped to 400).
func validateImageCacheRefs(refs []domain.ImageCachePruneRef) error {
	if len(refs) == 0 {
		return fmt.Errorf("%w: at least one ref is required", domain.ErrImageCacheInvalidRef)
	}
	for i, ref := range refs {
		if strings.TrimSpace(ref.Repository) == "" {
			return fmt.Errorf("%w: refs[%d].repository must not be empty", domain.ErrImageCacheInvalidRef, i)
		}
		switch {
		case ref.Tag == "" && ref.Digest == "":
			return fmt.Errorf("%w: refs[%d] must set tag or digest", domain.ErrImageCacheInvalidRef, i)
		case ref.Tag != "" && ref.Digest != "":
			return fmt.Errorf("%w: refs[%d] must not set both tag and digest", domain.ErrImageCacheInvalidRef, i)
		case ref.Digest != "" && !domain.ValidDigest(ref.Digest):
			return fmt.Errorf("%w: refs[%d].digest must be sha256:<hex>", domain.ErrImageCacheInvalidRef, i)
		}
	}
	return nil
}

func truncationNote(kind string, limit int) string {
	return fmt.Sprintf("%s cap (%d) reached; results truncated", kind, limit)
}

// mergeNote appends note to existing with a separator, keeping the first
// (root-cause) error first.
func mergeNote(existing, note string) string {
	if existing == "" {
		return note
	}
	return fmt.Sprintf("%s; %s", existing, note)
}

func pruneResultMessage(r *domain.ImageCachePruneResult) string {
	switch {
	case r.Errors > 0:
		return fmt.Sprintf("pruned %d of %d refs; %d failed", r.Pruned, len(r.Items), r.Errors)
	case r.Pruned > 0:
		return "manifests unlinked; blob bytes are reclaimed automatically by Zot GC after gcDelay"
	default:
		return ""
	}
}

func pruneAllMirrorMessage(out *domain.ImageCachePruneAllMirror, truncated bool) string {
	var notes []string
	if truncated {
		notes = append(notes, "repository/tag cap reached; enumeration truncated")
	}
	if out.Error == "" && out.ManifestsPruned > 0 {
		notes = append(notes, "untagged/orphaned manifests are not enumerable by tag; Zot GC reclaims their bytes automatically")
	}
	return strings.Join(notes, "; ")
}

func pruneAllResultMessage(r *domain.ImageCachePruneAllResult) string {
	total, errs := 0, 0
	for _, m := range r.Mirrors {
		total += m.ManifestsPruned
		errs += m.Errors
	}
	switch {
	case errs > 0:
		return fmt.Sprintf("pruned %d manifests; %d errors", total, errs)
	case total > 0:
		return fmt.Sprintf("pruned %d manifests; blob bytes are reclaimed automatically by Zot GC after gcDelay", total)
	default:
		return ""
	}
}

// --- TTL garbage collector (issue #84, ADR-079) ---

// SetUsageRepo wires the FSM-backed usage-record repository.
func (s *ImageCacheService) SetUsageRepo(repo domain.ImageCacheUsageRepository) { s.usageRepo = repo }

// SetGCConfig wires the image_cache.gc.* configuration.
func (s *ImageCacheService) SetGCConfig(cfg domain.ImageCacheGCConfig) { s.gcCfg = cfg }

// SetMetrics wires the Prometheus collectors (nil disables GC metrics).
func (s *ImageCacheService) SetMetrics(m *observ.Metrics) { s.metricsObs = m }

// RunGC executes one GC sweep over the selected mirrors (mirrorID empty = all
// mirrors). Activity signals — first sighting, digest change, or a manifest
// created within max_age — reset a tag's idle clock; a tag whose
// lastActivityAt is older than max_age becomes a prune candidate. Runs are
// serialized: a concurrent call returns ErrImageCacheGCRunning. A disabled or
// misconfigured GC answers with an explanatory message rather than an error so
// a manual trigger still returns a 200 body.
func (s *ImageCacheService) RunGC(ctx context.Context, mirrorID string, dryRunOverride *bool) (*domain.ImageCacheGCRunSummary, error) {
	now := time.Now()
	summary := &domain.ImageCacheGCRunSummary{StartedAt: rfc3339(now), FinishedAt: rfc3339(now)}

	switch {
	case !s.gcCfg.Enabled:
		summary.Message = "image cache GC is disabled"
		return summary, nil
	case s.gcCfg.MaxAge <= 0:
		summary.Message = "max_age must be positive; image cache GC is disabled"
		return summary, nil
	case s.usageRepo == nil:
		return nil, errors.New("image cache GC usage repository not configured")
	}

	if !s.gcMu.TryLock() {
		return nil, domain.ErrImageCacheGCRunning
	}
	defer s.gcMu.Unlock()

	dryRun := s.gcCfg.DryRun
	if dryRunOverride != nil {
		dryRun = *dryRunOverride
	}
	summary.DryRun = dryRun

	mirrors, err := s.selectMirrors(mirrorID)
	if err != nil {
		return nil, err
	}

	cancelled := false
	for i := range mirrors {
		if ctx.Err() != nil {
			cancelled = true
			break
		}
		res := s.gcMirror(ctx, &mirrors[i], dryRun)
		summary.Mirrors = append(summary.Mirrors, res)
		summary.Candidates += res.Candidates
		summary.Pruned += res.Pruned
		summary.Errors += res.Errors
		summary.SkippedUnknown += res.SkippedUnknown
		s.observeGCMetrics(&res)
	}
	summary.FinishedAt = rfc3339(time.Now())
	switch {
	case cancelled:
		summary.Message = "cancelled"
	case len(summary.Mirrors) == 0:
		summary.Message = "no mirrors configured"
	case summary.Candidates == 0 && summary.Errors == 0:
		summary.Message = "no tags past max_age"
	}
	s.recordGC(summary)
	return summary, nil
}

// gcMirror runs one mirror's GC walk: catalog → tags → per-tag usage
// observation, then stale-record cleanup and candidate pruning.
func (s *ImageCacheService) gcMirror(ctx context.Context, m *domain.ImageCacheMirror, dryRun bool) domain.ImageCacheGCMirrorResult {
	out := domain.ImageCacheGCMirrorResult{MirrorID: m.ID}
	c, opCtx, cancel, err := s.dialMirror(ctx, m, imageCacheGCTimeout)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	defer cancel()

	repos, err := c.Catalog(opCtx)
	if err != nil {
		out.Error = err.Error()
		s.logger.WithError(err).WithField("mirror", m.ID).Warn("image cache gc catalog failed")
		return out
	}
	truncated := false
	complete := true
	if len(repos) > imageCacheRepoCap {
		repos = repos[:imageCacheRepoCap]
		truncated = true
		complete = false
	}

	// seen tracks the tags positively observed during this walk so stale
	// usage records can be cleaned up afterwards — but only when the walk
	// completed fully: a truncated or cancelled walk must never make
	// unvisited tags look deleted.
	seen := make(map[string]struct{})
	var candidates []domain.ImageCachePruneRef

	for _, repo := range repos {
		if opCtx.Err() != nil {
			complete = false
			break
		}
		tags, err := c.Tags(opCtx, repo)
		if err != nil {
			out.Errors++
			out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{Repository: repo, Error: err.Error()})
			complete = false
			continue
		}
		out.Repositories++
		if len(tags) > imageCacheTagCap {
			tags = tags[:imageCacheTagCap]
			truncated = true
			complete = false
		}
		for _, tag := range tags {
			if opCtx.Err() != nil {
				complete = false
				break
			}
			candidate, observed := s.gcScanTag(opCtx, c, m.ID, repo, tag, &out)
			if observed {
				seen[domain.ImageCacheUsageKey(m.ID, repo, tag)] = struct{}{}
			}
			if candidate {
				candidates = append(candidates, domain.ImageCachePruneRef{Repository: repo, Tag: tag})
			}
		}
	}

	// Stale usage-record cleanup bounds FSM growth: records for tags that
	// are no longer in the catalog are deleted. Skipped unless the walk
	// completed, so a partial walk never deletes live records.
	if complete {
		s.gcCleanupStaleUsage(opCtx, m.ID, seen)
	}

	s.gcPruneCandidates(opCtx, c, m.ID, candidates, dryRun, &out)
	out.Message = gcMirrorMessage(&out, truncated, dryRun)
	return out
}

// gcCleanupStaleUsage deletes the usage records of tags that were not
// observed during a complete mirror walk (they left the catalog), bounding
// FSM growth. Failures are logged, never fatal to the run.
func (s *ImageCacheService) gcCleanupStaleUsage(ctx context.Context, mirrorID string, seen map[string]struct{}) {
	records, err := s.usageRepo.ListUsage(ctx, mirrorID)
	if err != nil {
		s.logger.WithError(err).WithField("mirror", mirrorID).Warn("image cache gc list usage failed")
		return
	}
	for _, rec := range records {
		if _, ok := seen[domain.ImageCacheUsageKey(rec.MirrorID, rec.Repository, rec.Tag)]; ok {
			continue
		}
		if err := s.usageRepo.DeleteUsage(ctx, rec.MirrorID, rec.Repository, rec.Tag); err != nil {
			s.logger.WithError(err).WithField("mirror", mirrorID).Warn("image cache gc stale usage cleanup failed")
		}
	}
}

// gcPruneCandidates prunes the candidate refs — skipped entirely in dry-run,
// which only counts them — and deletes each pruned tag's usage record.
func (s *ImageCacheService) gcPruneCandidates(ctx context.Context, c domain.DistributionClient, mirrorID string, candidates []domain.ImageCachePruneRef, dryRun bool, out *domain.ImageCacheGCMirrorResult) {
	out.Candidates = len(candidates)
	for _, ref := range candidates {
		if ctx.Err() != nil {
			break
		}
		if dryRun {
			continue
		}
		o := s.pruneRef(ctx, c, ref)
		if o.item.Pruned {
			out.Pruned++
			if err := s.usageRepo.DeleteUsage(ctx, mirrorID, ref.Repository, ref.Tag); err != nil {
				s.logger.WithError(err).WithField("mirror", mirrorID).Warn("image cache gc usage record delete failed")
			}
			continue
		}
		out.Errors++
		out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{
			Repository: o.item.Repository,
			Tag:        o.item.Tag,
			Digest:     o.item.Digest,
			Error:      o.item.Error,
		})
		if errors.Is(o.err, domain.ErrRegistryDeleteDisabled) {
			out.Error = domain.ErrRegistryDeleteDisabled.Error()
		}
	}
}

// gcScanTag observes one repo:tag and updates its usage record. It returns
// whether the tag is a prune candidate and whether the tag was positively
// observed in the registry (its manifest fetch succeeded). Any evaluation
// failure skips the tag conservatively — the GC never prunes what it could
// not fully evaluate.
func (s *ImageCacheService) gcScanTag(ctx context.Context, c domain.DistributionClient, mirrorID, repo, tag string, out *domain.ImageCacheGCMirrorResult) (candidate, observed bool) {
	now := time.Now()

	digest, _, _, err := c.ManifestSize(ctx, repo, tag)
	if err != nil {
		if errors.Is(err, domain.ErrManifestNotFound) {
			// The tag vanished between tags/list and now: not observed, and
			// its usage record (if any) is stale.
			return false, false
		}
		// Any other failure is transient (the tag was listed by tags/list):
		// still observed, so stale cleanup must not drop its usage record.
		out.Errors++
		out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{Repository: repo, Tag: tag, Error: err.Error()})
		return false, true
	}
	out.TagsScanned++

	created, err := c.ManifestCreated(ctx, repo, tag)
	if err != nil {
		if errors.Is(err, domain.ErrManifestNotFound) {
			return false, false
		}
		out.Errors++
		out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{
			Repository: repo,
			Tag:        tag,
			Error:      fmt.Sprintf("manifest created: %v", err),
		})
		return false, true
	}

	entry, err := s.usageRepo.GetUsage(ctx, mirrorID, repo, tag)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		entry = nil
	case err != nil:
		out.Errors++
		out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{
			Repository: repo,
			Tag:        tag,
			Error:      fmt.Sprintf("usage record: %v", err),
		})
		return false, true
	}

	if entry == nil {
		// First sighting starts the idle clock (the built-in grace period),
		// so the tag can never be a candidate on this run. An unknown created
		// timestamp is counted as unknown-age for this run only: the record is
		// still created, so the tag ages like any other instead of being
		// skipped forever.
		if created.IsZero() {
			out.SkippedUnknown++
		}
		entry = &domain.ImageCacheUsageEntry{
			MirrorID:       mirrorID,
			Repository:     repo,
			Tag:            tag,
			Digest:         digest,
			FirstSeenAt:    now,
			LastSeenAt:     now,
			LastActivityAt: now,
		}
		if err := s.usageRepo.PutUsage(ctx, entry); err != nil {
			out.Errors++
			out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{
				Repository: repo,
				Tag:        tag,
				Error:      fmt.Sprintf("usage record put: %v", err),
			})
		}
		return false, true
	}

	// Existing record: refresh lastSeen and detect activity signals — a
	// digest change (re-push) or a manifest created within max_age (recent
	// build) resets the idle clock.
	entry.LastSeenAt = now
	activity := false
	if entry.Digest != digest {
		entry.Digest = digest
		activity = true
	}
	if !created.IsZero() && now.Sub(created) <= s.gcCfg.MaxAge {
		activity = true
	}
	if activity {
		entry.LastActivityAt = now
	}
	if err := s.usageRepo.PutUsage(ctx, entry); err != nil {
		out.Errors++
		out.Failed = append(out.Failed, domain.ImageCachePruneAllItem{
			Repository: repo,
			Tag:        tag,
			Error:      fmt.Sprintf("usage record put: %v", err),
		})
		return false, true
	}
	return now.Sub(entry.LastActivityAt) > s.gcCfg.MaxAge, true
}

// gcMirrorMessage summarizes one mirror's GC outcome.
func gcMirrorMessage(out *domain.ImageCacheGCMirrorResult, truncated, dryRun bool) string {
	var notes []string
	if truncated {
		notes = append(notes, "repository/tag cap reached; enumeration truncated")
	}
	if dryRun && out.Candidates > 0 {
		notes = append(notes, fmt.Sprintf("dry run: %d candidates reported without deleting", out.Candidates))
	}
	if out.Error == "" && out.Pruned > 0 {
		notes = append(notes, "blob bytes are reclaimed automatically by Zot GC after gcDelay")
	}
	return strings.Join(notes, "; ")
}

// observeGCMetrics records one mirror's GC outcome on the Prometheus
// collectors. A nil Metrics is a no-op.
func (s *ImageCacheService) observeGCMetrics(res *domain.ImageCacheGCMirrorResult) {
	if s.metricsObs == nil {
		return
	}
	status := "success"
	if res.Error != "" || res.Errors > 0 {
		status = "error"
	}
	s.metricsObs.ImageCacheGCRunTotal.WithLabelValues(status, res.MirrorID).Inc()
	s.metricsObs.ImageCacheGCCandidates.WithLabelValues(res.MirrorID).Set(float64(res.Candidates))
	if res.Pruned > 0 {
		s.metricsObs.ImageCacheGCPrunedTotal.WithLabelValues(res.MirrorID).Add(float64(res.Pruned))
	}
}

// recordGC stores the last run summary and schedules the next estimated run.
func (s *ImageCacheService) recordGC(summary *domain.ImageCacheGCRunSummary) {
	s.gcStateMu.Lock()
	defer s.gcStateMu.Unlock()
	s.lastGC = summary
	s.lastGCAt = time.Now()
	s.nextGCAt = s.lastGCAt.Add(s.gcCfg.Schedule)
}

// GCRules implements domain.ImageCacheGC.
func (s *ImageCacheService) GCRules() domain.ImageCacheGCRules {
	rules := domain.ImageCacheGCRules{
		Enabled:  s.gcCfg.Enabled,
		MaxAge:   s.gcCfg.MaxAge.String(),
		Schedule: s.gcCfg.Schedule.String(),
		DryRun:   s.gcCfg.DryRun,
	}

	s.gcStateMu.Lock()
	defer s.gcStateMu.Unlock()
	if !s.lastGCAt.IsZero() {
		rules.LastRunAt = rfc3339(s.lastGCAt)
		rules.LastRunSummary = s.lastGC
	}
	if s.gcCfg.Enabled && !s.nextGCAt.IsZero() {
		rules.NextRunAt = rfc3339(s.nextGCAt)
	}
	return rules
}

// GCStatus implements domain.ImageCacheGC: the GC rules plus the
// usage-tracking summary.
func (s *ImageCacheService) GCStatus(ctx context.Context) (*domain.ImageCacheGCStatus, error) {
	status := &domain.ImageCacheGCStatus{
		GC:          s.GCRules(),
		CollectedAt: rfc3339(time.Now()),
	}
	if s.usageRepo == nil {
		return status, nil
	}
	count, oldest, err := s.usageRepo.UsageStats(ctx)
	if err != nil {
		return nil, fmt.Errorf("image cache usage stats: %w", err)
	}
	status.TrackedTags = count
	if !oldest.IsZero() {
		status.OldestActivity = rfc3339(oldest)
	}
	return status, nil
}

// StartGCSweeper implements domain.ImageCacheGC. The ticker runs only on the
// Raft leader: the GC performs destructive deletes against external mirrors,
// so every node must not attempt them (ADR-079). No-op when disabled.
func (s *ImageCacheService) StartGCSweeper(ctx context.Context, isLeader func() bool) (stop func()) {
	if !s.gcCfg.Enabled {
		return func() {}
	}
	if s.gcCfg.Schedule <= 0 {
		s.logger.Warn("image cache gc schedule is non-positive; sweeper disabled")
		return func() {}
	}
	ticker := time.NewTicker(s.gcCfg.Schedule)
	done := make(chan struct{})
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				if isLeader != nil && !isLeader() {
					continue
				}
				if _, err := s.RunGC(ctx, "", nil); err != nil {
					s.logger.WithError(err).Error("image cache gc run failed")
				}
			}
		}
	}()
	return func() { close(done) }
}
