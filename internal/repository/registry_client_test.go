package repository

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// digestRepeat builds a valid sha256:<64 hex> digest by repeating c, so test
// fakes use realistic digest shapes (the client validates digest shape before
// placing it in a request path).
func digestRepeat(c string) string {
	return "sha256:" + strings.Repeat(c, 64)
}

func testClient(t *testing.T, handler http.HandlerFunc) *DistributionClient {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return NewDistributionClient(ts.Listener.Addr().String())
}

func TestRegistryCatalog(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    []string
		wantErr error
	}{
		{
			name: "ok",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/_catalog" {
					t.Errorf("path = %q", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"repositories":["dagger-cache","other"]}`))
			},
			want: []string{"dagger-cache", "other"},
		},
		{
			name: "disabled-404",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			},
			wantErr: ErrRegistryCatalogDisabled,
		},
		{
			name: "disabled-403",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
			},
			wantErr: ErrRegistryCatalogDisabled,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, tc.handler)
			got, err := c.Catalog(context.Background())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestRegistryUnreachable(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	c := NewDistributionClient(ts.Listener.Addr().String())
	ts.Close() // now unreachable

	_, err := c.Catalog(context.Background())
	if !errors.Is(err, ErrRegistryUnreachable) {
		t.Fatalf("err = %v, want ErrRegistryUnreachable", err)
	}
	if err := c.Ping(context.Background()); !errors.Is(err, ErrRegistryUnreachable) {
		t.Fatalf("ping err = %v, want ErrRegistryUnreachable", err)
	}
}

func TestRegistryTags(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/dagger-cache/tags/list" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"dagger-cache","tags":["v0-21-4","v0-20-0"]}`))
	})

	got, err := c.Tags(context.Background(), "dagger-cache")
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(got) != 2 || got[0] != "v0-21-4" || got[1] != "v0-20-0" {
		t.Fatalf("got %v", got)
	}
}

func TestRegistryManifestSize(t *testing.T) {
	tests := []struct {
		name       string
		handler    http.HandlerFunc
		wantDigest string
		wantSize   int64
		wantLayers int64
		wantErr    error
	}{
		{
			name: "with-sizes",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("method = %q", r.Method)
				}
				w.Header().Set("Docker-Content-Digest", digestRepeat("a"))
				_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg","size":10},"layers":[{"digest":"sha256:l1","size":20},{"digest":"sha256:l2","size":30}]}`))
			},
			wantDigest: digestRepeat("a"),
			wantSize:   60,
			wantLayers: 2,
		},
		{
			name: "no-sizes-unknown",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg"},"layers":[{"digest":"sha256:l1"},{"digest":"sha256:l2"}]}`))
			},
			wantDigest: "", // computed from body hash
			wantSize:   -1,
			wantLayers: 2,
		},
		{
			name: "not-found",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			},
			wantErr: ErrManifestNotFound,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, tc.handler)
			digest, size, layers, err := c.ManifestSize(context.Background(), "dagger-cache", "v0-21-4")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if tc.wantDigest != "" && digest != tc.wantDigest {
				t.Errorf("digest = %q, want %q", digest, tc.wantDigest)
			}
			if tc.wantDigest == "" && digest == "" {
				t.Error("digest should be computed when header absent")
			}
			if size != tc.wantSize {
				t.Errorf("size = %d, want %d", size, tc.wantSize)
			}
			if layers != tc.wantLayers {
				t.Errorf("layers = %d, want %d", layers, tc.wantLayers)
			}
		})
	}
}

// indexChild renders one image-index child descriptor with a platform.
// The param is osName (not os) so it does not shadow the os package import.
func indexChild(digest, osName, arch string) string {
	return fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":100,"platform":{"os":%q,"architecture":%q}}`, digest, osName, arch)
}

// attestChild renders a BuildKit attestation child descriptor.
func attestChild(digest string) string {
	return fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":50,"platform":{"os":"unknown","architecture":"unknown"},"annotations":{%q:%q}}`, digest, annotationReferenceType, referenceTypeAttestation)
}

// indexBody renders an OCI image index with the given child descriptors.
func indexBody(children ...string) string {
	return fmt.Sprintf(`{"mediaType":%q,"manifests":[%s]}`, ociIndexMediaType, strings.Join(children, ","))
}

// directBody renders a direct manifest whose config + layers sum to size with
// the given layer count (config and each layer = size/(layers+1)).
func directBody(size int64, layers int) string {
	per := size / int64(layers+1)
	descriptors := make([]string, 0, layers)
	for i := 0; i < layers; i++ {
		descriptors = append(descriptors, fmt.Sprintf(`{"digest":"sha256:%064x","size":%d}`, i, per))
	}
	return fmt.Sprintf(`{"config":{"digest":"sha256:cfg","size":%d},"layers":[%s]}`, per, strings.Join(descriptors, ","))
}

// indexTestHandler serves an index at the v0-21-4 tag and its children by
// digest; children absent from the map 404.
func indexTestHandler(index, indexDigest string, children map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const tagPath = "/v2/dagger-cache/manifests/v0-21-4"
		if r.URL.Path == tagPath {
			w.Header().Set("Docker-Content-Digest", indexDigest)
			_, _ = w.Write([]byte(index))
			return
		}
		digest := strings.TrimPrefix(r.URL.Path, "/v2/dagger-cache/manifests/")
		body, ok := children[digest]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		_, _ = w.Write([]byte(body))
	}
}

// TestRegistryManifestSizeIndex covers index / manifest-list resolution: the
// returned digest must stay the top-level index digest (prune unlinks the tag)
// while size/layers come from a representative child.
func TestRegistryManifestSizeIndex(t *testing.T) {
	amd64 := digestRepeat("a")
	arm64 := digestRepeat("b")
	attest := digestRepeat("c")
	nested := digestRepeat("d")
	nested2 := digestRepeat("3")
	grand := digestRepeat("f")
	indexDig := digestRepeat("e")

	amd64Body := directBody(300, 2)
	arm64Body := directBody(330, 2)
	grandBody := directBody(500, 4)

	tests := []struct {
		name        string
		index       string
		indexDigest string
		children    map[string]string
		wantDigest  string
		wantSize    int64
		wantLayers  int64
	}{
		{
			name:        "amd64-preferred",
			index:       indexBody(indexChild(amd64, "linux", "amd64"), indexChild(arm64, "linux", "arm64")),
			indexDigest: indexDig,
			children:    map[string]string{amd64: amd64Body, arm64: arm64Body},
			wantDigest:  indexDig,
			wantSize:    300,
			wantLayers:  2,
		},
		{
			name:        "arm64-fallback",
			index:       indexBody(indexChild(arm64, "linux", "arm64")),
			indexDigest: indexDig,
			children:    map[string]string{arm64: arm64Body},
			wantDigest:  indexDig,
			wantSize:    330,
			wantLayers:  2,
		},
		{
			name:        "attestation-and-unknown-skipped",
			index:       indexBody(attestChild(attest), indexChild(arm64, "unknown", "unknown"), indexChild(amd64, "linux", "amd64")),
			indexDigest: indexDig,
			children:    map[string]string{amd64: amd64Body},
			wantDigest:  indexDig,
			wantSize:    300,
			wantLayers:  2,
		},
		{
			name:        "child-404-unknown",
			index:       indexBody(indexChild(amd64, "linux", "amd64")),
			indexDigest: indexDig,
			children:    map[string]string{},
			wantDigest:  indexDig,
			wantSize:    -1,
			wantLayers:  -1,
		},
		{
			name:        "empty-index-unknown",
			index:       indexBody(),
			indexDigest: indexDig,
			children:    map[string]string{},
			wantDigest:  indexDig,
			wantSize:    -1,
			wantLayers:  -1,
		},
		{
			name:        "all-attestation-unknown",
			index:       indexBody(attestChild(attest)),
			indexDigest: indexDig,
			children:    map[string]string{},
			wantDigest:  indexDig,
			wantSize:    -1,
			wantLayers:  -1,
		},
		{
			name:        "nested-index-resolves-grandchild",
			index:       indexBody(indexChild(nested, "linux", "amd64")),
			indexDigest: indexDig,
			children: map[string]string{
				nested: indexBody(indexChild(grand, "linux", "amd64")),
				grand:  grandBody,
			},
			wantDigest: indexDig,
			wantSize:   500,
			wantLayers: 4,
		},
		{
			name:        "nested-past-depth-cap-unknown",
			index:       indexBody(indexChild(nested, "linux", "amd64")),
			indexDigest: indexDig,
			children: map[string]string{
				nested:  indexBody(indexChild(nested2, "linux", "amd64")),
				nested2: indexBody(indexChild(grand, "linux", "amd64")),
			},
			wantDigest: indexDig,
			wantSize:   -1,
			wantLayers: -1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, indexTestHandler(tc.index, tc.indexDigest, tc.children))
			digest, size, layers, err := c.ManifestSize(context.Background(), "dagger-cache", "v0-21-4")
			if err != nil {
				t.Fatalf("ManifestSize: %v", err)
			}
			if digest != tc.wantDigest {
				t.Errorf("digest = %q, want %q", digest, tc.wantDigest)
			}
			if size != tc.wantSize {
				t.Errorf("size = %d, want %d", size, tc.wantSize)
			}
			if layers != tc.wantLayers {
				t.Errorf("layers = %d, want %d", layers, tc.wantLayers)
			}
		})
	}
}

// TestManifestSizeIndexRejectsMalformedChildDigest proves an index child with a
// hostile (non-sha256) digest is never interpolated into a request: only the
// top-level tag fetch happens, and the result is unknown (-1/-1) with the valid
// top-level digest (CWE-20/CWE-918).
func TestManifestSizeIndexRejectsMalformedChildDigest(t *testing.T) {
	var requests []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		w.Header().Set("Docker-Content-Digest", digestRepeat("e"))
		_, _ = w.Write([]byte(`{"mediaType":"` + ociIndexMediaType + `","manifests":[{"digest":"../../v2/_catalog","platform":{"os":"linux","architecture":"amd64"}}]}`))
	})
	digest, size, layers, err := c.ManifestSize(context.Background(), "dagger-cache", "v0-21-4")
	if err != nil {
		t.Fatalf("ManifestSize: %v", err)
	}
	if size != -1 || layers != -1 {
		t.Fatalf("size/layers = %d/%d, want -1/-1", size, layers)
	}
	if !validDigest(digest) {
		t.Fatalf("digest = %q, want valid top-level digest", digest)
	}
	if len(requests) != 1 || requests[0] != "/v2/dagger-cache/manifests/v0-21-4" {
		t.Fatalf("requests = %v, want only the top-level tag fetch", requests)
	}
}

func TestRegistryDeleteManifest(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr error
	}{
		{"accepted", http.StatusAccepted, nil},
		{"ok", http.StatusOK, nil},
		{"no-content", http.StatusNoContent, nil},
		{"disabled-405", http.StatusMethodNotAllowed, domain.ErrRegistryDeleteDisabled},
		{"disabled-403", http.StatusForbidden, domain.ErrRegistryDeleteDisabled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dgst := digestRepeat("a")
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete {
					t.Errorf("method = %q", r.Method)
				}
				if r.URL.Path != "/v2/dagger-cache/manifests/"+dgst {
					t.Errorf("path = %q", r.URL.Path)
				}
				w.WriteHeader(tc.status)
			})
			err := c.DeleteManifest(context.Background(), "dagger-cache", dgst)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestRegistryPing(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	})
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	fail := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	if err := fail.Ping(context.Background()); !errors.Is(err, ErrRegistryUnreachable) {
		t.Fatalf("ping err = %v, want ErrRegistryUnreachable", err)
	}
}

func TestRegistryHost(t *testing.T) {
	c := NewDistributionClient("localhost:5000")
	if c.Host() != "localhost:5000" {
		t.Fatalf("Host = %q", c.Host())
	}
	if got := c.baseURL(); got != "http://localhost:5000" {
		t.Fatalf("baseURL = %q", got)
	}
}

func TestDistributionClientWithAuthSendsBasic(t *testing.T) {
	tests := []struct {
		name     string
		username string
		password string
		wantAuth string
	}{
		{"both", "user", "pass", "Basic dXNlcjpwYXNz"},
		{"username-only", "user", "", "Basic dXNlcjo="},
		{"empty-creds", "", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			c := NewDistributionClientWithAuth(ts.Listener.Addr().String(), tc.username, tc.password)
			if err := c.Ping(context.Background()); err != nil {
				t.Fatalf("Ping: %v", err)
			}
			if gotAuth != tc.wantAuth {
				t.Fatalf("Authorization = %q, want %q", gotAuth, tc.wantAuth)
			}
		})
	}
}

func TestDeleteManifestInvalidDigest(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %q", r.URL.Path)
	})
	if err := c.DeleteManifest(context.Background(), "dagger-cache", "../../v2/_catalog"); err == nil {
		t.Fatal("expected error for invalid digest")
	}
}

func TestManifestSizeRejectsMalformedDigestHeader(t *testing.T) {
	// A compromised registry returning a non-sha256 digest header must not
	// propagate it: the client falls back to computing the digest from the
	// body (CWE-20/CWE-918).
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", "../../v2/_catalog")
		_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg","size":1},"layers":[]}`))
	})
	dgst, _, _, err := c.ManifestSize(context.Background(), "dagger-cache", "v0-21-4")
	if err != nil {
		t.Fatalf("ManifestSize: %v", err)
	}
	if !validDigest(dgst) {
		t.Fatalf("digest = %q, want sha256:<hex> computed from body", dgst)
	}
}

func TestCatalogRejectsOversizedBody(t *testing.T) {
	// A registry returning a body larger than maxRegistryBody must fail
	// instead of exhausting memory (CWE-400/CWE-770).
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"repositories":["`))
		_, _ = w.Write(make([]byte, maxRegistryBody+1))
		_, _ = w.Write([]byte(`"]}`))
	})
	if _, err := c.Catalog(context.Background()); err == nil {
		t.Fatal("expected error for oversized catalog body")
	}
}

func TestDistributionClientWithTimeout(t *testing.T) {
	// The 10s default truncates large transfers; the caller can raise the
	// total per-request timeout.
	c := NewDistributionClient("reg:5000").WithTimeout(5 * time.Minute)
	if c.httpClient.Timeout != 5*time.Minute {
		t.Fatalf("timeout = %v, want 5m", c.httpClient.Timeout)
	}
}

// TestDistributionClientPathEscaping verifies that repository/tag/digest
// values taken from the prune request body are validated and path-escaped
// before they are interpolated into the wire URL (CWE-22/CWE-918): they cannot
// traverse out of /v2/ via "..", steer the host via an absolute URL, or inject
// a query/fragment. Repository separators are preserved (each segment is
// escaped independently) so nested repos such as "library/alpine" reach the
// registry as a literal path instead of "library%2Falpine".
func TestDistributionClientPathEscaping(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	var gotPaths []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.EscapedPath())
		if r.URL.RawQuery != "" {
			t.Errorf("rawQuery = %q, want empty (metacharacters must be escaped into the path)", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"config":{"digest":"sha256:cfg","size":1},"layers":[]}`))
	})

	// Tags: nested repos keep their separators; hostile repos are rejected.
	tagsCases := []struct {
		name     string
		repo     string
		wantPath string
		wantErr  bool
	}{
		{"nested", "library/alpine", "/v2/library/alpine/tags/list", false},
		{"deeply-nested", "team/project/image", "/v2/team/project/image/tags/list", false},
		{"query-fragment", "a?b#c", "/v2/a%3Fb%23c/tags/list", false},
		{"traversal", "../../v2/_catalog", "", true},
		{"empty-segment", "a//b", "", true},
		{"dot-segment", "a/./b", "", true},
		{"absolute-url", "http://evil.com:5000/x", "", true},
		{"empty", "", "", true},
	}
	for _, tc := range tagsCases {
		before := len(gotPaths)
		_, err := c.Tags(context.Background(), tc.repo)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: Tags(%q) = nil error, want rejection", tc.name, tc.repo)
			}
			if len(gotPaths) != before {
				t.Errorf("%s: rejected repo must not issue a request, got %q", tc.name, gotPaths[before:])
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: Tags: %v", tc.name, err)
		}
		if got := gotPaths[len(gotPaths)-1]; got != tc.wantPath {
			t.Errorf("%s: wire path = %q, want %q", tc.name, got, tc.wantPath)
		}
	}

	// ManifestSize: nested repo + an escapable-but-hostile tag.
	if _, _, _, err := c.ManifestSize(context.Background(), "library/alpine", "v1?x#y"); err != nil {
		t.Fatalf("ManifestSize: %v", err)
	}
	if got := gotPaths[len(gotPaths)-1]; got != "/v2/library/alpine/manifests/v1%3Fx%23y" {
		t.Errorf("manifest wire path = %q", got)
	}
	// A tag containing "/" is not a single segment and must be rejected.
	if _, _, _, err := c.ManifestSize(context.Background(), "library/alpine", "v1/evil"); err == nil {
		t.Error("ManifestSize accepted a tag containing '/'")
	}

	// DeleteManifest: nested repo, valid digest (colon survives escaping).
	if err := c.DeleteManifest(context.Background(), "library/alpine", digest); err != nil {
		t.Fatalf("DeleteManifest: %v", err)
	}
	if got := gotPaths[len(gotPaths)-1]; got != "/v2/library/alpine/manifests/"+digest {
		t.Errorf("delete wire path = %q, want /v2/library/alpine/manifests/%s", got, digest)
	}
}

// TestDistributionClientNestedRepository serves only the literal nested path:
// the old whole-string escaping turned "library/alpine" into
// "library%2Falpine" and 404ed, so this is a regression test for the slash
// case against a server that does not unescape.
func TestDistributionClientNestedRepository(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/v2/library/alpine/tags/list" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"library/alpine","tags":["3.20","latest"]}`))
	})

	got, err := c.Tags(context.Background(), "library/alpine")
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(got) != 2 || got[0] != "3.20" || got[1] != "latest" {
		t.Fatalf("got %v", got)
	}
}

// TestDistributionClientRejectsRedirects proves a hostile/poisoned mirror
// cannot pivot the client to another host with a 3xx (CWE-918/CWE-601). Every
// call must surface ErrRegistryUnreachable and the redirect target must never
// be contacted — a followed 307 would replay the DELETE against that host.
func TestDistributionClientRejectsRedirects(t *testing.T) {
	var pivotHit bool
	pivot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pivotHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer pivot.Close()

	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, pivot.URL, http.StatusTemporaryRedirect)
	})

	if err := c.Ping(context.Background()); !errors.Is(err, ErrRegistryUnreachable) {
		t.Errorf("Ping err = %v, want ErrRegistryUnreachable", err)
	}
	if _, err := c.Catalog(context.Background()); !errors.Is(err, ErrRegistryUnreachable) {
		t.Errorf("Catalog err = %v, want ErrRegistryUnreachable", err)
	}
	if _, err := c.Tags(context.Background(), "library/alpine"); !errors.Is(err, ErrRegistryUnreachable) {
		t.Errorf("Tags err = %v, want ErrRegistryUnreachable", err)
	}
	if _, _, _, err := c.ManifestSize(context.Background(), "library/alpine", "3.20"); !errors.Is(err, ErrRegistryUnreachable) {
		t.Errorf("ManifestSize err = %v, want ErrRegistryUnreachable", err)
	}
	if err := c.DeleteManifest(context.Background(), "library/alpine", digestRepeat("a")); !errors.Is(err, ErrRegistryUnreachable) {
		t.Errorf("DeleteManifest err = %v, want ErrRegistryUnreachable", err)
	}
	if pivotHit {
		t.Fatal("redirect target was contacted: SSRF pivot was not blocked")
	}
}

func TestNewDistributionClientForMirrorScheme(t *testing.T) {
	tests := []struct {
		name string
		m    domain.ImageCacheMirror
		want string
	}{
		{name: "TLS mirror dials https", m: domain.ImageCacheMirror{InternalAddr: "mirror.svc:5000", TLS: true}, want: "https://mirror.svc:5000"},
		{name: "plaintext mirror dials http", m: domain.ImageCacheMirror{InternalAddr: "mirror.svc:5000", TLS: false}, want: "http://mirror.svc:5000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewDistributionClientForMirror(tt.m, nil)
			dc, ok := c.(*DistributionClient)
			if !ok {
				t.Fatalf("client type = %T, want *DistributionClient", c)
			}
			if got := dc.baseURL(); got != tt.want {
				t.Errorf("baseURL = %q, want %q", got, tt.want)
			}
			if got := dc.Host(); got != tt.m.InternalAddr {
				t.Errorf("Host = %q, want %q", got, tt.m.InternalAddr)
			}
		})
	}
}

// TestNewDistributionClientForMirrorTransport proves the TLS transport is a
// DefaultTransport clone (proxy support + idle-connection timeout preserved so
// pooled connections are not leaked after each admin operation) carrying a
// fresh TLS config, and that the plaintext client keeps the shared default
// transport.
func TestNewDistributionClientForMirrorTransport(t *testing.T) {
	pool := x509.NewCertPool()

	t.Run("TLS mirror transport is a sane DefaultTransport clone", func(t *testing.T) {
		c := NewDistributionClientForMirror(domain.ImageCacheMirror{InternalAddr: "mirror.svc:5000", TLS: true}, pool)
		dc := c.(*DistributionClient)
		tr, ok := dc.httpClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("transport type = %T, want *http.Transport", dc.httpClient.Transport)
		}
		if tr.IdleConnTimeout != 90*time.Second {
			t.Errorf("IdleConnTimeout = %v, want the DefaultTransport 90s (0 would leak idle connections)", tr.IdleConnTimeout)
		}
		if tr.Proxy == nil {
			t.Error("Proxy = nil, want ProxyFromEnvironment (inherited from DefaultTransport)")
		}
		if tr.TLSClientConfig == nil {
			t.Fatal("TLSClientConfig = nil, want a fresh config")
		}
		if tr.TLSClientConfig == http.DefaultTransport.(*http.Transport).TLSClientConfig {
			t.Error("TLSClientConfig must be a fresh config, not the shared DefaultTransport one")
		}
		if tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Errorf("TLS MinVersion = %v, want TLS 1.2", tr.TLSClientConfig.MinVersion)
		}
		if tr.TLSClientConfig.InsecureSkipVerify {
			t.Error("InsecureSkipVerify = true, want certificate verification")
		}
	})

	t.Run("plaintext mirror keeps the default transport", func(t *testing.T) {
		c := NewDistributionClientForMirror(domain.ImageCacheMirror{InternalAddr: "mirror.svc:5000"}, nil)
		dc := c.(*DistributionClient)
		if dc.httpClient.Transport != nil {
			t.Errorf("plaintext Transport = %T, want nil (http.DefaultTransport)", dc.httpClient.Transport)
		}
	})
}

func TestDistributionClientMirrorHTTPS(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)

	pemCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pemCert, 0o600); err != nil {
		t.Fatalf("write CA bundle: %v", err)
	}
	pool, err := LoadCertPool(caPath)
	if err != nil {
		t.Fatalf("LoadCertPool: %v", err)
	}
	if pool == nil {
		t.Fatal("LoadCertPool = nil pool, want populated pool")
	}

	m := domain.ImageCacheMirror{
		InternalAddr: strings.TrimPrefix(ts.URL, "https://"),
		TLS:          true,
	}
	verified := NewDistributionClientForMirror(m, pool)
	if err := verified.Ping(context.Background()); err != nil {
		t.Errorf("Ping with mirror CA: %v", err)
	}

	// Without the mirror CA the system trust pool must reject the self-signed
	// mirror certificate.
	if err := NewDistributionClientForMirror(m, nil).Ping(context.Background()); !errors.Is(err, ErrRegistryUnreachable) {
		t.Errorf("Ping without mirror CA: %v, want ErrRegistryUnreachable", err)
	}
}

func TestLoadCertPool(t *testing.T) {
	t.Run("empty path returns nil pool and nil error", func(t *testing.T) {
		pool, err := LoadCertPool("")
		if err != nil || pool != nil {
			t.Errorf("LoadCertPool(%q) = (%v, %v), want (nil, nil)", "", pool, err)
		}
	})

	t.Run("nonexistent path errors", func(t *testing.T) {
		if _, err := LoadCertPool(filepath.Join(t.TempDir(), "missing.pem")); err == nil {
			t.Error("LoadCertPool(nonexistent) = nil error, want error")
		}
	})

	t.Run("file without certificates errors", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "garbage.pem")
		if err := os.WriteFile(path, []byte("not a certificate"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		if _, err := LoadCertPool(path); err == nil {
			t.Error("LoadCertPool(garbage) = nil error, want error")
		}
	})
}

// manifestCreatedHandler serves a manifest for repo:tag plus the config blob,
// routing on the request path like the real registry would.
func manifestCreatedHandler(t *testing.T, manifestBody string, manifestStatus int, blobBody string, blobStatus int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifests/v1"):
			w.WriteHeader(manifestStatus)
			if manifestStatus == http.StatusOK {
				w.Header().Set("Docker-Content-Digest", digestRepeat("a"))
				_, _ = w.Write([]byte(manifestBody))
			}
		case strings.Contains(r.URL.Path, "/blobs/"):
			w.WriteHeader(blobStatus)
			if blobStatus == http.StatusOK {
				_, _ = w.Write([]byte(blobBody))
			}
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestDistributionClientManifestCreated(t *testing.T) {
	configDigest := digestRepeat("c")
	manifestWithConfig := fmt.Sprintf(`{"config":{"digest":%q,"size":10},"layers":[{"digest":%q,"size":20}]}`, configDigest, digestRepeat("d"))
	created := "2026-01-02T03:04:05Z"
	wantTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	tests := []struct {
		name           string
		manifestBody   string
		manifestStatus int
		blobBody       string
		blobStatus     int
		want           time.Time
		wantErr        error
	}{
		{
			name:           "ok",
			manifestBody:   manifestWithConfig,
			manifestStatus: http.StatusOK,
			blobBody:       fmt.Sprintf(`{"created":%q}`, created),
			blobStatus:     http.StatusOK,
			want:           wantTime,
		},
		{
			name:           "no-created-field",
			manifestBody:   manifestWithConfig,
			manifestStatus: http.StatusOK,
			blobBody:       `{"architecture":"amd64"}`,
			blobStatus:     http.StatusOK,
			want:           time.Time{},
		},
		{
			name:           "unparseable-created",
			manifestBody:   manifestWithConfig,
			manifestStatus: http.StatusOK,
			blobBody:       `{"created":"not-a-timestamp"}`,
			blobStatus:     http.StatusOK,
			want:           time.Time{},
		},
		{
			name:           "invalid-config-json",
			manifestBody:   manifestWithConfig,
			manifestStatus: http.StatusOK,
			blobBody:       `{not json`,
			blobStatus:     http.StatusOK,
			want:           time.Time{},
		},
		{
			name:           "manifest-not-found",
			manifestStatus: http.StatusNotFound,
			wantErr:        ErrManifestNotFound,
		},
		{
			name:           "blob-not-found",
			manifestBody:   manifestWithConfig,
			manifestStatus: http.StatusOK,
			blobStatus:     http.StatusNotFound,
			wantErr:        ErrManifestNotFound,
		},
		{
			name:           "blob-server-error",
			manifestBody:   manifestWithConfig,
			manifestStatus: http.StatusOK,
			blobStatus:     http.StatusInternalServerError,
			wantErr:        ErrRegistryUnreachable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, manifestCreatedHandler(t, tc.manifestBody, tc.manifestStatus, tc.blobBody, tc.blobStatus))
			got, err := c.ManifestCreated(context.Background(), "dagger-cache", "v1")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if !got.Equal(tc.want) {
				t.Fatalf("created = %v, want %v", got, tc.want)
			}
		})
	}
}

// registryRoute is one canned registry response, keyed in a routeHandler's map
// by "manifests/<ref>" or "blobs/<digest>".
type registryRoute struct {
	status int
	body   string
}

// routeHandler serves canned responses for the declared paths and fails the
// test on any other path, so an unexpected extra registry call cannot pass
// silently. calls reports the requested keys in order.
func routeHandler(t *testing.T, routes map[string]registryRoute) (handler http.HandlerFunc, calls func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	handler = func(w http.ResponseWriter, r *http.Request) {
		key := ""
		if idx := strings.LastIndex(r.URL.Path, "/manifests/"); idx >= 0 {
			key = "manifests/" + r.URL.Path[idx+len("/manifests/"):]
		} else if idx := strings.LastIndex(r.URL.Path, "/blobs/"); idx >= 0 {
			key = "blobs/" + r.URL.Path[idx+len("/blobs/"):]
		}
		mu.Lock()
		seen = append(seen, key)
		mu.Unlock()

		route, ok := routes[key]
		if !ok {
			t.Errorf("unexpected registry request %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(route.status)
		if route.status == http.StatusOK {
			_, _ = w.Write([]byte(route.body))
		}
	}
	return handler, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// TestDistributionClientManifestCreatedIndex covers the image-index /
// manifest-list resolution order: the OCI created annotation first, then a
// representative child manifest (linux/amd64 preferred, attestations and
// "unknown" platforms skipped), then the child's config blob, bounded by
// maxIndexDepth. Anything unresolvable reports unknown age without an error.
func TestDistributionClientManifestCreatedIndex(t *testing.T) {
	const created = "2026-01-02T03:04:05Z"
	wantTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const otherCreated = "2025-12-01T00:00:00Z"
	otherTime := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)

	amd64, arm64 := digestRepeat("a"), digestRepeat("b")
	attest, nested, deep := digestRepeat("c"), digestRepeat("d"), digestRepeat("e")
	leafConfig, arm64Config := digestRepeat("f"), digestRepeat("1")

	childEntry := func(dg, os, arch string) string {
		return fmt.Sprintf(`{"digest":%q,"size":10,"platform":{"os":%q,"architecture":%q}}`, dg, os, arch)
	}
	attestEntry := fmt.Sprintf(
		`{"digest":%q,"size":10,"platform":{"os":"unknown","architecture":"unknown"},"annotations":{%q:%q}}`,
		attest, annotationReferenceType, referenceTypeAttestation)
	directManifest := func(cfg string) string {
		return fmt.Sprintf(`{"config":{"digest":%q,"size":10},"layers":[{"digest":%q,"size":20}]}`, cfg, digestRepeat("9"))
	}
	// index renders an image index; an empty mediaType renders the structural
	// fallback shape registries emit when they omit mediaType.
	index := func(mediaType, annotation string, entries ...string) string {
		mt, ann := "", ""
		if mediaType != "" {
			mt = fmt.Sprintf(`"mediaType":%q,`, mediaType)
		}
		if annotation != "" {
			ann = fmt.Sprintf(`"annotations":{%q:%q},`, annotationOCICreated, annotation)
		}
		return fmt.Sprintf(`{%s%s"manifests":[%s]}`, mt, ann, strings.Join(entries, ","))
	}
	configBody := func(created string) string {
		return fmt.Sprintf(`{"created":%q}`, created)
	}
	ok := func(body string) registryRoute { return registryRoute{status: http.StatusOK, body: body} }

	tests := []struct {
		name   string
		routes map[string]registryRoute
		want   time.Time
		// wantCalls pins the registry calls made (nil = don't care), proving
		// the annotation short-circuits the child walk.
		wantCalls []string
	}{
		{
			name: "annotation-wins-over-child",
			routes: map[string]registryRoute{
				"manifests/v1": ok(index(ociIndexMediaType, created, childEntry(amd64, "linux", "amd64"))),
			},
			want:      wantTime,
			wantCalls: []string{"manifests/v1"},
		},
		{
			name: "invalid-annotation-falls-back-to-child",
			routes: map[string]registryRoute{
				"manifests/v1":        ok(index(ociIndexMediaType, "not-a-timestamp", childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64:  ok(directManifest(leafConfig)),
				"blobs/" + leafConfig: ok(configBody(created)),
			},
			want:      wantTime,
			wantCalls: []string{"manifests/v1", "manifests/" + amd64, "blobs/" + leafConfig},
		},
		{
			name: "child-config-created",
			routes: map[string]registryRoute{
				"manifests/v1":        ok(index(ociIndexMediaType, "", childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64:  ok(directManifest(leafConfig)),
				"blobs/" + leafConfig: ok(configBody(created)),
			},
			want: wantTime,
		},
		{
			name: "structural-index-without-media-type",
			routes: map[string]registryRoute{
				"manifests/v1":        ok(index("", "", childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64:  ok(directManifest(leafConfig)),
				"blobs/" + leafConfig: ok(configBody(created)),
			},
			want: wantTime,
		},
		{
			name: "prefers-linux-amd64-and-skips-attestation",
			routes: map[string]registryRoute{
				"manifests/v1": ok(index(ociIndexMediaType, "",
					attestEntry, childEntry(arm64, "linux", "arm64"), childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64:  ok(directManifest(leafConfig)),
				"blobs/" + leafConfig: ok(configBody(created)),
			},
			want:      wantTime,
			wantCalls: []string{"manifests/v1", "manifests/" + amd64, "blobs/" + leafConfig},
		},
		{
			name: "falls-back-to-first-usable-child",
			routes: map[string]registryRoute{
				"manifests/v1": ok(index(ociIndexMediaType, "",
					attestEntry, childEntry(attest, "linux", "unknown"), childEntry(arm64, "linux", "arm64"))),
				"manifests/" + arm64:   ok(directManifest(arm64Config)),
				"blobs/" + arm64Config: ok(configBody(otherCreated)),
			},
			want: otherTime,
		},
		{
			name: "child-not-found-is-unknown",
			routes: map[string]registryRoute{
				"manifests/v1":       ok(index(ociIndexMediaType, "", childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64: {status: http.StatusNotFound},
			},
			want: time.Time{},
		},
		{
			name: "child-blob-not-found-is-unknown",
			routes: map[string]registryRoute{
				"manifests/v1":        ok(index(ociIndexMediaType, "", childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64:  ok(directManifest(leafConfig)),
				"blobs/" + leafConfig: {status: http.StatusNotFound},
			},
			want: time.Time{},
		},
		{
			name: "child-config-without-created-is-unknown",
			routes: map[string]registryRoute{
				"manifests/v1":        ok(index(ociIndexMediaType, "", childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64:  ok(directManifest(leafConfig)),
				"blobs/" + leafConfig: ok(`{"architecture":"amd64"}`),
			},
			want: time.Time{},
		},
		{
			name: "only-attestation-children-is-unknown",
			routes: map[string]registryRoute{
				"manifests/v1": ok(index(ociIndexMediaType, "", attestEntry)),
			},
			want: time.Time{},
		},
		{
			name: "nested-index-resolves-child-config",
			routes: map[string]registryRoute{
				"manifests/v1":        ok(index(ociIndexMediaType, "", childEntry(nested, "linux", "arm64"))),
				"manifests/" + nested: ok(index("", "", childEntry(amd64, "linux", "amd64"))),
				"manifests/" + amd64:  ok(directManifest(leafConfig)),
				"blobs/" + leafConfig: ok(configBody(created)),
			},
			want: wantTime,
		},
		{
			name: "nested-depth-exceeded-is-unknown",
			routes: map[string]registryRoute{
				"manifests/v1":        ok(index(ociIndexMediaType, "", childEntry(nested, "linux", "arm64"))),
				"manifests/" + nested: ok(index(ociIndexMediaType, "", childEntry(deep, "linux", "arm64"))),
				"manifests/" + deep:   ok(index(ociIndexMediaType, "", childEntry(amd64, "linux", "amd64"))),
			},
			want: time.Time{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, calls := routeHandler(t, tc.routes)
			c := testClient(t, handler)
			got, err := c.ManifestCreated(context.Background(), "dagger-cache", "v1")
			if err != nil {
				t.Fatalf("ManifestCreated: %v", err)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("created = %v, want %v", got, tc.want)
			}
			if tc.wantCalls != nil {
				if got := calls(); !slices.Equal(got, tc.wantCalls) {
					t.Fatalf("registry calls = %v, want %v", got, tc.wantCalls)
				}
			}
		})
	}
}
