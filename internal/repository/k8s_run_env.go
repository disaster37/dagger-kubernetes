package repository

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// runEnvStringData builds the env Secret payload for one run pod: the runtime
// credentials, the clone token, the caller-resolved secrets and the silent
// flag. Empty values are omitted rather than written as blank keys, because a
// fork run receives no clone token at all (its public head repo is cloned
// unauthenticated), so the key must be absent, not empty (SEC-003).
func runEnvStringData(token, runToken, cloneToken string, secrets map[string]string, silent bool) map[string]string {
	credentials := map[string]string{
		"DAGGER_CLOUD_TOKEN":      token,
		"DAGGER_KUBERNETES_TOKEN": token,
		"DAGGER_RUN_TOKEN":        runToken,
		"GIT_CLONE_TOKEN":         cloneToken,
	}
	stringData := make(map[string]string, len(credentials)+len(secrets)+1)
	for name, value := range credentials {
		if value != "" {
			stringData[name] = value
		}
	}
	for k, v := range secrets {
		stringData[k] = v
	}
	if silent {
		stringData["DAGGER_SILENT"] = "1"
	}
	return stringData
}

// ensureRunEnvSecret creates the run env Secret, updating it in place when an
// earlier attempt already created it (an idempotent replay is not an error).
func ensureRunEnvSecret(ctx context.Context, cs kubernetes.Interface, secret *corev1.Secret) error {
	_, err := cs.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create %s: %w", secret.Name, err)
	}
	existing, err := cs.CoreV1().Secrets(secret.Namespace).Get(ctx, secret.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get %s: %w", secret.Name, err)
	}
	existing.StringData = secret.StringData
	if _, err := cs.CoreV1().Secrets(secret.Namespace).Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update %s: %w", secret.Name, err)
	}
	return nil
}

// deleteRunJobAndSecret removes the Job and its env Secret so a rerun starts
// from a clean slate (TTLSecondsAfterFinished may have left the Job in place,
// and the Secret must be recreated so a fresh run token takes effect).
func deleteRunJobAndSecret(ctx context.Context, cs kubernetes.Interface, namespace, jobName, secretName, kind string) error {
	propagation := metav1.DeletePropagationBackground
	if err := cs.BatchV1().Jobs(namespace).Delete(ctx, jobName, metav1.DeleteOptions{PropagationPolicy: &propagation}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete rerun %s job: %w", kind, err)
	}
	if err := cs.CoreV1().Secrets(namespace).Delete(ctx, secretName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete rerun %s env secret: %w", kind, err)
	}
	return nil
}

// mountMintingCA projects the internal Minting CA into the run pod so the
// runner can verify the supervisor's internal listener certificate. Only the
// public ca.crt key is projected, never the signing key.
func mountMintingCA(job *batchv1.Job, caSecret string) {
	if caSecret == "" || job == nil {
		return
	}
	pod := &job.Spec.Template.Spec
	pod.Volumes = []corev1.Volume{{
		Name: "minting-ca",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: caSecret,
			Items:      []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
		}},
	}}
	pod.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name: "minting-ca", MountPath: "/etc/dagger-kubernetes/ca", ReadOnly: true,
	}}
	// Keep the system CA bundle (for `git clone https://…`) and add the
	// mounted Minting CA (for internal supervisor control/data TLS).
	// SSL_CERT_FILE would REPLACE the system bundle.
	pod.Containers[0].Env = append(pod.Containers[0].Env,
		corev1.EnvVar{Name: "SSL_CERT_DIR", Value: "/etc/ssl/certs:/etc/dagger-kubernetes/ca"})
}
