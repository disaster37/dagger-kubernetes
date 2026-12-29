package helm_test

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// duplicateKeyAllowlist holds the only literal duplicate YAML keys allowed
// under deploy/helm: a duplicate inside a vendored third-party chart archive
// that the parent chart never enables. The archive is upstream-owned, so
// patching it is out of scope — the parent's own values files must stay clean.
// Entries are "<archive>/<path-in-archive>: <dotted key path>".
var duplicateKeyAllowlist = map[string]bool{
	"openldap-2.0.4/openldap/charts/ltb-passwd/values.yaml: ingress": true,
}

// TestValuesNoDuplicateKeys proves the chart's own values files define every key
// exactly once, so a duplicated key cannot silently override its twin (YAML
// keeps the last occurrence, which makes a copy-paste bug invisible in review).
// Vendored dependency archives are scanned too; any duplicate there must be
// listed in duplicateKeyAllowlist.
func TestValuesNoDuplicateKeys(t *testing.T) {
	dir := chartPath(t)

	files, err := filepath.Glob(filepath.Join(dir, "values*.yaml"))
	if err != nil {
		t.Fatalf("glob values files: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("no values*.yaml found in %s", dir)
	}
	sort.Strings(files)
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, dup := range duplicateKeys(t, raw) {
			t.Errorf("%s: duplicate key %q", filepath.Base(file), dup)
		}
	}

	archives, err := filepath.Glob(filepath.Join(dir, "charts", "*.tgz"))
	if err != nil {
		t.Fatalf("glob chart archives: %v", err)
	}
	for _, archive := range archives {
		for _, dup := range archiveDuplicateKeys(t, archive) {
			if duplicateKeyAllowlist[dup] {
				continue
			}
			t.Errorf("%s: duplicate key %q (add it to duplicateKeyAllowlist only if the archive is vendored third-party)", filepath.Base(archive), dup)
		}
	}
}

// archiveDuplicateKeys scans every values*.yaml inside a dependency archive and
// returns "<archive-base>/<path-in-archive>: <key>" for each duplicate key.
func archiveDuplicateKeys(t *testing.T, archive string) []string {
	t.Helper()
	file, err := os.Open(archive)
	if err != nil {
		t.Fatalf("open %s: %v", archive, err)
	}
	defer func() { _ = file.Close() }()

	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("gunzip %s: %v", archive, err)
	}
	defer func() { _ = gz.Close() }()

	base := strings.TrimSuffix(filepath.Base(archive), ".tgz")
	var dups []string
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return dups
		}
		if err != nil {
			t.Fatalf("read %s: %v", archive, err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		name := header.Name
		if !strings.HasSuffix(name, ".yaml") || !strings.HasPrefix(filepath.Base(name), "values") {
			continue
		}
		raw, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("read %s from %s: %v", name, archive, err)
		}
		for _, dup := range duplicateKeys(t, raw) {
			dups = append(dups, fmt.Sprintf("%s/%s: %s", base, name, dup))
		}
	}
}

// duplicateKeys returns the dotted key path of every duplicated mapping key in
// a YAML document, recursively. Anchors/aliases are ignored (a *yaml.AliasNode
// is a reference, not a redefinition).
func duplicateKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode YAML: %v", err)
	}
	var dups []string
	walkForDuplicateKeys(&doc, "", &dups)
	return dups
}

func walkForDuplicateKeys(node *yaml.Node, prefix string, dups *[]string) {
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			walkForDuplicateKeys(child, prefix, dups)
		}
	case yaml.MappingNode:
		seen := make(map[string]bool, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i].Value
			path := key
			if prefix != "" {
				path = fmt.Sprintf("%s.%s", prefix, key)
			}
			if seen[key] {
				*dups = append(*dups, path)
			}
			seen[key] = true
			walkForDuplicateKeys(node.Content[i+1], path, dups)
		}
	case yaml.SequenceNode:
		for _, child := range node.Content {
			walkForDuplicateKeys(child, prefix, dups)
		}
	}
}
