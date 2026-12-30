package helm_test

import (
	"strings"
	"testing"
)

func TestS3CredentialsExplicitValuesMode(t *testing.T) {
	docs := render(t,
		"--set", "minio.rootUser=explicit-user",
		"--set", "minio.rootPassword=explicit-pass",
		"--set", "imageCache.enabled=true",
	)

	secret := findByKindName(t, docs, "Secret", "engine-s3-auth")
	stringData, _ := secret["stringData"].(map[string]any)
	if got := stringData["accessKey"]; got != "explicit-user" {
		t.Errorf("engine-s3-auth accessKey = %#v, want explicit-user", got)
	}
	if got := stringData["secretKey"]; got != "explicit-pass" {
		t.Errorf("engine-s3-auth secretKey = %#v, want explicit-pass", got)
	}

	supervisor := findSupervisorStatefulSet(t, docs)
	accessRef := s3EnvSecretRef(t, supervisor, "", "DAGGER_KUBERNETES_CACHE_S3_ACCESS_KEY")
	assertS3SecretRef(t, accessRef, "engine-s3-auth", "accessKey")
	assertS3SecretRefOptional(t, accessRef, true)
	secretRef := s3EnvSecretRef(t, supervisor, "", "DAGGER_KUBERNETES_CACHE_S3_SECRET_KEY")
	assertS3SecretRef(t, secretRef, "engine-s3-auth", "secretKey")
	assertS3SecretRefOptional(t, secretRef, true)

	zot := findS3ContainerWorkload(t, docs, "zot")
	zotAccessRef := s3EnvSecretRef(t, zot, "zot", "AWS_ACCESS_KEY_ID")
	assertS3SecretRef(t, zotAccessRef, "engine-s3-auth", "accessKey")
	assertS3SecretRefOptional(t, zotAccessRef, true)
	zotSecretRef := s3EnvSecretRef(t, zot, "zot", "AWS_SECRET_ACCESS_KEY")
	assertS3SecretRef(t, zotSecretRef, "engine-s3-auth", "secretKey")
	assertS3SecretRefOptional(t, zotSecretRef, true)

	rotatedDocs := render(t,
		"--set", "minio.rootUser=explicit-user",
		"--set", "minio.rootPassword=rotated-pass",
		"--set", "imageCache.enabled=true",
	)
	rotatedZot := findS3ContainerWorkload(t, rotatedDocs, "zot")
	if s3PodAnnotation(t, zot) == s3PodAnnotation(t, rotatedZot) {
		t.Fatal("rotating explicit S3 credentials must change the Zot checksum/s3-credentials annotation")
	}

	if supervisorChecksumSecret(t, render(t)) == supervisorChecksumSecret(t, docs) {
		t.Fatal("changing explicit MinIO root credentials must change checksum/secret")
	}
}

func TestS3CredentialsExistingSecretMode(t *testing.T) {
	args := []string{
		"--set", "minio.existingSecret=shared-minio",
		"--set", "minio.rootUser=ignored-user",
		"--set", "minio.rootPassword=ignored-pass",
		"--set", "imageCache.enabled=true",
	}
	docs := render(t, args...)
	raw := renderRaw(t, args...)

	for _, doc := range docs {
		if doc["kind"] == "Secret" && nested(doc, "metadata", "name") == "engine-s3-auth" {
			t.Fatal("engine-s3-auth must not be rendered when minio.existingSecret is set")
		}
	}
	for _, forbidden := range []string{"ignored-user", "ignored-pass", "minioadmin"} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("existingSecret render contains ignored or default credential %q", forbidden)
		}
	}

	minio := findS3ContainerWorkload(t, docs, "minio")
	assertS3SecretRef(t, s3EnvSecretRef(t, minio, "minio", "MINIO_ROOT_USER"), "shared-minio", "rootUser")
	assertS3SecretRef(t, s3EnvSecretRef(t, minio, "minio", "MINIO_ROOT_PASSWORD"), "shared-minio", "rootPassword")

	supervisor := findSupervisorStatefulSet(t, docs)
	accessRef := s3EnvSecretRef(t, supervisor, "", "DAGGER_KUBERNETES_CACHE_S3_ACCESS_KEY")
	assertS3SecretRef(t, accessRef, "shared-minio", "rootUser")
	assertS3SecretRefOptional(t, accessRef, false)
	secretRef := s3EnvSecretRef(t, supervisor, "", "DAGGER_KUBERNETES_CACHE_S3_SECRET_KEY")
	assertS3SecretRef(t, secretRef, "shared-minio", "rootPassword")
	assertS3SecretRefOptional(t, secretRef, false)

	zot := findS3ContainerWorkload(t, docs, "zot")
	zotAccessRef := s3EnvSecretRef(t, zot, "zot", "AWS_ACCESS_KEY_ID")
	assertS3SecretRef(t, zotAccessRef, "shared-minio", "rootUser")
	assertS3SecretRefOptional(t, zotAccessRef, false)
	zotSecretRef := s3EnvSecretRef(t, zot, "zot", "AWS_SECRET_ACCESS_KEY")
	assertS3SecretRef(t, zotSecretRef, "shared-minio", "rootPassword")
	assertS3SecretRefOptional(t, zotSecretRef, false)

	withoutIgnoredDocs := render(t,
		"--set", "minio.existingSecret=shared-minio",
		"--set", "imageCache.enabled=true",
	)
	if supervisorChecksumSecret(t, withoutIgnoredDocs) != supervisorChecksumSecret(t, docs) {
		t.Fatal("rootUser/rootPassword must be ignored for checksum/secret when existingSecret is set")
	}
	withoutIgnoredZot := findS3ContainerWorkload(t, withoutIgnoredDocs, "zot")
	if s3PodAnnotation(t, withoutIgnoredZot) != s3PodAnnotation(t, zot) {
		t.Fatal("rootUser/rootPassword must not change the Zot S3 checksum when existingSecret is set")
	}
}

func TestS3CredentialsModeSwitchRollsConsumers(t *testing.T) {
	explicitDocs := render(t, "--set", "imageCache.enabled=true")
	existingDocs := render(t,
		"--set", "minio.existingSecret=shared-minio",
		"--set", "imageCache.enabled=true",
	)
	if supervisorChecksumSecret(t, explicitDocs) == supervisorChecksumSecret(t, existingDocs) {
		t.Fatal("switching S3 credential modes must change the supervisor checksum/secret")
	}
	explicitZot := findS3ContainerWorkload(t, explicitDocs, "zot")
	existingZot := findS3ContainerWorkload(t, existingDocs, "zot")
	if s3PodAnnotation(t, explicitZot) == s3PodAnnotation(t, existingZot) {
		t.Fatal("switching S3 credential modes must change the Zot checksum/s3-credentials")
	}
}

func TestS3CredentialsExistingSecretRequiresMinIO(t *testing.T) {
	out := renderErr(t,
		"--set", "minio.enabled=false",
		"--set", "minio.existingSecret=shared-minio",
	)
	if !strings.Contains(out, "minio.existingSecret requires minio.enabled=true") {
		t.Fatalf("render error does not explain the disabled-MinIO conflict:\n%s", out)
	}
}

func findS3ContainerWorkload(t *testing.T, docs []map[string]any, containerName string) map[string]any {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] != "Deployment" {
			continue
		}
		containers, _ := nested(doc, "spec", "template", "spec", "containers").([]any)
		for _, raw := range containers {
			container, _ := raw.(map[string]any)
			if container["name"] == containerName {
				return doc
			}
		}
	}
	t.Fatalf("Deployment with container %q not rendered", containerName)
	return nil
}

func s3EnvSecretRef(t *testing.T, workload map[string]any, containerName, envName string) map[string]any {
	t.Helper()
	containers, _ := nested(workload, "spec", "template", "spec", "containers").([]any)
	for _, rawContainer := range containers {
		container, _ := rawContainer.(map[string]any)
		if containerName != "" && container["name"] != containerName {
			continue
		}
		env, _ := container["env"].([]any)
		for _, rawEnv := range env {
			entry, _ := rawEnv.(map[string]any)
			if entry["name"] != envName {
				continue
			}
			ref, _ := nested(entry, "valueFrom", "secretKeyRef").(map[string]any)
			if ref == nil {
				t.Fatalf("env %s has no secretKeyRef", envName)
			}
			return ref
		}
	}
	t.Fatalf("env %s not rendered in container %q", envName, containerName)
	return nil
}

func s3PodAnnotation(t *testing.T, workload map[string]any) string {
	t.Helper()
	annotations, _ := nested(workload, "spec", "template", "metadata", "annotations").(map[string]any)
	value, _ := annotations["checksum/s3-credentials"].(string)
	if value == "" {
		t.Fatal("pod annotation checksum/s3-credentials is missing")
	}
	return value
}

func assertS3SecretRef(t *testing.T, ref map[string]any, wantName, wantKey string) {
	t.Helper()
	if got := ref["name"]; got != wantName {
		t.Errorf("secretKeyRef name = %#v, want %q", got, wantName)
	}
	if got := ref["key"]; got != wantKey {
		t.Errorf("secretKeyRef key = %#v, want %q", got, wantKey)
	}
}

func assertS3SecretRefOptional(t *testing.T, ref map[string]any, want bool) {
	t.Helper()
	got, ok := ref["optional"].(bool)
	if !ok {
		t.Fatalf("secretKeyRef optional = %#v, want %t", ref["optional"], want)
	}
	if got != want {
		t.Errorf("secretKeyRef optional = %t, want %t", got, want)
	}
}
