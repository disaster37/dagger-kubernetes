package repository

import (
	"context"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// K8sWorkflowRunner executes workflow call: jobs as batch/v1 Jobs.
type K8sWorkflowRunner struct {
	clientset          kubernetes.Interface
	namespace          string
	image              string
	timeout            time.Duration
	serverURL          string
	internalControlURL string
	caSecret           string
	imagePullSecrets   []string
	silent             bool
}

var _ domain.WorkflowJobRunner = (*K8sWorkflowRunner)(nil)

// NewK8sWorkflowRunner returns a K8sWorkflowRunner.
func NewK8sWorkflowRunner(clientset kubernetes.Interface, namespace, image string, timeout time.Duration, serverURL, internalControlURL, caSecret string) *K8sWorkflowRunner {
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	return &K8sWorkflowRunner{
		clientset:          clientset,
		namespace:          resolvePodNamespace(namespace),
		image:              image,
		timeout:            timeout,
		serverURL:          serverURL,
		internalControlURL: internalControlURL,
		caSecret:           caSecret,
	}
}

// WithImagePullSecrets attaches the given image pull secrets to every Job pod.
func (r *K8sWorkflowRunner) WithImagePullSecrets(secrets []string) *K8sWorkflowRunner {
	r.imagePullSecrets = secrets
	return r
}

// WithSilent runs the workflow-runner CLI with --silent (workflows.silent). The
// flag travels in the Job Secret so nested SDK sessions inherit DAGGER_SILENT.
func (r *K8sWorkflowRunner) WithSilent(silent bool) *K8sWorkflowRunner {
	r.silent = silent
	return r
}

// controlURL returns the in-cluster supervisor URL when configured, so jobs
// dial the internal control service (and its Minting-CA-signed cert) rather
// than the public ingress.
func (r *K8sWorkflowRunner) controlURL() string {
	if r.internalControlURL != "" {
		return r.internalControlURL
	}
	return r.serverURL
}

// RunCall creates a workflow Job and returns immediately (outputs are captured
// by the job's logs in a full deployment; the leader records success).
func (r *K8sWorkflowRunner) RunCall(ctx context.Context, spec *domain.WorkflowCallSpec) (map[string]string, error) {
	if r.clientset == nil {
		return nil, fmt.Errorf("workflow runner: no kubernetes client")
	}
	name := fmt.Sprintf("workflow-%s-%s", refHash(spec.RunID), refHash(spec.JobName))
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = r.timeout
	}
	labels := map[string]string{
		// K8s label values are capped at 63 chars; the run ID
		// (<projectID>-<slug>-<n>) can exceed that for long workflow names. The
		// label is never used as a selector, so hash it like the Job name.
		"dagger-kubernetes.io/workflow-run": refHash(spec.RunID),
		"dagger-kubernetes.io/workflow-job": refHash(spec.JobName),
	}
	secretName := fmt.Sprintf("workflow-env-%s-%s", refHash(spec.RunID), refHash(spec.JobName))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: r.namespace, Labels: labels},
		StringData: runEnvStringData(spec.Token, spec.RunToken, spec.CloneToken, spec.Secrets, r.silent),
	}
	// A rerun replaces the terminal Job and refreshes the env Secret so the
	// current run token takes effect; a first dispatch creates both.
	if _, err := r.clientset.BatchV1().Jobs(r.namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
		if err := deleteRunJobAndSecret(ctx, r.clientset, r.namespace, name, secretName, "workflow"); err != nil {
			return nil, err
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get workflow job: %w", err)
	}
	if err := ensureRunEnvSecret(ctx, r.clientset, secret); err != nil {
		return nil, err
	}
	args := make([]string, 0, 21+len(spec.Flags))
	args = append(args,
		"workflow-runner",
		"--run-id", spec.RunID,
		"--org", spec.OrgID,
		"--project", spec.ProjectID,
		"--job", spec.JobName,
		"--call", spec.Call,
		"--repo", spec.Repo,
		"--sha", spec.SHA,
		"--ref", spec.Ref,
		"--server", r.controlURL(),
	)
	if spec.CloneURL != "" {
		args = append(args, "--clone-url", spec.CloneURL)
	}
	args = append(args, spec.Flags...)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			ActiveDeadlineSeconds:   int64Ptr(int64(timeout.Seconds())),
			BackoffLimit:            int32Ptr(0),
			TTLSecondsAfterFinished: int32Ptr(3600),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: boolPtr(false),
					ImagePullSecrets:             imagePullSecrets(r.imagePullSecrets),
					Containers: []corev1.Container{{
						Name:    "workflow-job",
						Image:   r.image,
						Command: []string{"/usr/local/bin/dagger-kubernetes-ci"},
						Args:    args,
						EnvFrom: []corev1.EnvFromSource{{
							SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secretName}},
						}},
					}},
				},
			},
		},
	}
	mountMintingCA(job, r.caSecret)
	created, err := r.clientset.BatchV1().Jobs(r.namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("create workflow job: %w", err)
	}
	secret.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Name:       created.Name,
		UID:        created.UID,
	}}
	if _, err := r.clientset.CoreV1().Secrets(r.namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return nil, fmt.Errorf("own workflow env secret: %w", err)
	}
	return map[string]string{}, nil
}
