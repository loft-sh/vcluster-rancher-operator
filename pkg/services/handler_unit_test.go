package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/loft-sh/vcluster-rancher-operator/pkg/unstructured"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1unstructured "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testNamespace   = "c-m-abcde"
	testSecretName  = "crt-token-default-token"
	testToken       = "exampletokenexampletokenexampletokenexampletoken1234567"
	testManifestURL = "https://rancher.example.com/v3/import/{token}_c-m-abcde.yaml"
)

// registrationTokenObject builds a cluster registration token with the given status fields.
func registrationTokenObject(status map[string]any) v1unstructured.Unstructured {
	obj := v1unstructured.Unstructured{Object: map[string]any{"status": status}}
	obj.SetName("default-token")
	obj.SetNamespace(testNamespace)
	return obj
}

// handlerWithSecrets builds a handler whose local client serves the given secrets.
func handlerWithSecrets(t *testing.T, secrets ...*corev1.Secret) *Handler {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, secret := range secrets {
		builder = builder.WithObjects(secret)
	}

	return &Handler{
		Ctx:                     context.Background(),
		LocalUnstructuredClient: unstructured.Client{Client: builder.Build()},
	}
}

func tokenSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testNamespace},
		Data:       data,
	}
}

func TestResolveImportURLFromStatusToken(t *testing.T) {
	handler := handlerWithSecrets(t)

	token := registrationTokenObject(map[string]any{
		"token":       testToken,
		"manifestUrl": testManifestURL,
	})

	command, err := handler.resolveImportURL(token)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if strings.Contains(command, tokenPlaceholder) {
		t.Errorf("command still contains %q: %s", tokenPlaceholder, command)
	}

	if !strings.Contains(command, testToken) {
		t.Errorf("command does not contain the token: %s", command)
	}
}

func TestResolveImportURLFromTokenSecret(t *testing.T) {
	handler := handlerWithSecrets(t, tokenSecret(map[string][]byte{"token": []byte(testToken)}))

	// rancher 2.13.8, 2.14.4 and later leave status.token empty and reference a secret instead
	token := registrationTokenObject(map[string]any{
		"token":           "",
		"tokenSecretName": testSecretName,
		"manifestUrl":     testManifestURL,
	})

	command, err := handler.resolveImportURL(token)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := strings.ReplaceAll(testManifestURL, tokenPlaceholder, testToken)
	if command != expected {
		t.Errorf("got %q, want %q", command, expected)
	}
}

func TestResolveImportURLWithoutPlaceholder(t *testing.T) {
	handler := handlerWithSecrets(t)

	command := strings.ReplaceAll(testManifestURL, tokenPlaceholder, testToken)
	token := registrationTokenObject(map[string]any{"manifestUrl": command})

	// no token lookup should be needed, the url is already complete
	got, err := handler.resolveImportURL(token)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got != command {
		t.Errorf("got %q, want %q", got, command)
	}
}

func TestResolveImportURLPending(t *testing.T) {
	tests := []struct {
		name    string
		status  map[string]any
		secrets []*corev1.Secret
	}{
		{
			name:   "no manifest url",
			status: map[string]any{"token": testToken},
		},
		{
			name:   "no token and no token secret name",
			status: map[string]any{"manifestUrl": testManifestURL},
		},
		{
			name:   "token secret does not exist yet",
			status: map[string]any{"tokenSecretName": testSecretName, "manifestUrl": testManifestURL},
		},
		{
			name:    "token secret has no token key",
			status:  map[string]any{"tokenSecretName": testSecretName, "manifestUrl": testManifestURL},
			secrets: []*corev1.Secret{tokenSecret(map[string][]byte{"expiresAt": []byte("2026-10-31T04:52:45Z")})},
		},
		{
			name:    "token secret has a blank token",
			status:  map[string]any{"tokenSecretName": testSecretName, "manifestUrl": testManifestURL},
			secrets: []*corev1.Secret{tokenSecret(map[string][]byte{"token": []byte("  \n")})},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := handlerWithSecrets(t, tt.secrets...)

			command, err := handler.resolveImportURL(registrationTokenObject(tt.status))
			if !errors.Is(err, ErrRancherResourcesPending) {
				t.Errorf("got error %v, want ErrRancherResourcesPending", err)
			}

			if command != "" {
				t.Errorf("got command %q, want empty", command)
			}
		})
	}
}

func TestRegistrationTokenTrimsWhitespace(t *testing.T) {
	handler := handlerWithSecrets(t, tokenSecret(map[string][]byte{"token": []byte(testToken + "\n")}))

	token := registrationTokenObject(map[string]any{"tokenSecretName": testSecretName})

	got, err := handler.registrationToken(token)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got != testToken {
		t.Errorf("got %q, want %q", got, testToken)
	}
}

func TestDecodeRegistrationTokenRejectsInvalidBase64(t *testing.T) {
	const invalid = "not-base64!!"

	// the fake client stores secret data as bytes, so an invalid encoding is injected directly
	if _, err := base64.StdEncoding.DecodeString(invalid); err == nil {
		t.Fatal("expected the test fixture to be invalid base64")
	}

	secret := v1unstructured.Unstructured{Object: map[string]any{
		"data": map[string]any{"token": invalid},
	}}

	_, err := decodeRegistrationToken(secret, testSecretName)
	if err == nil {
		t.Fatal("expected an error for invalid base64, got none")
	}

	if errors.Is(err, ErrRancherResourcesPending) {
		t.Error("invalid base64 should not be reported as pending, it will never resolve")
	}
}

func TestAgentInstallScript(t *testing.T) {
	script := agentInstallScript("10.43.0.10")

	for _, want := range []string{
		"set -o pipefail",
		"sed 's/localhost:8443/10.43.0.10:443/g'",
		`curl --insecure -fL --show-error "$IMPORT_URL"`,
		"kubectl --kubeconfig /tmp/vcluster-kc.yaml apply -f -",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script does not contain %q:\n%s", want, script)
		}
	}

	// the silent curl flags must be gone, they hide http errors from the job log
	if strings.Contains(script, "-sfL") {
		t.Errorf("script still uses silent curl flags:\n%s", script)
	}

	// the import url embeds the registration token, so it must come from the environment
	if strings.Contains(script, "/v3/import/") || strings.Contains(script, tokenPlaceholder) {
		t.Errorf("script embeds the import url:\n%s", script)
	}
}

// agentInstallHandler builds a handler whose cluster clients start empty. The typed client and the
// unstructured client are separate fakes, so secrets live in the first and jobs in the second.
func agentInstallHandler(t *testing.T) (*Handler, *k8sfake.Clientset, client.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add batchv1 to scheme: %v", err)
	}

	clusterClient := k8sfake.NewSimpleClientset()
	jobClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	return &Handler{
		Ctx:                       context.Background(),
		ClusterClient:             clusterClient,
		ClusterUnstructuredClient: unstructured.Client{Client: jobClient},
	}, clusterClient, jobClient
}

func agentInstallService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "my-vcluster", Namespace: testNamespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.43.0.10"},
	}
}

func TestEnsureAgentDeployedKeepsTokenOutOfJob(t *testing.T) {
	handler, clusterClient, jobClient := agentInstallHandler(t)
	token := registrationTokenObject(map[string]any{"token": testToken, "manifestUrl": testManifestURL})

	if err := handler.ensureAgentDeployed(logr.Discard(), agentInstallService(), token, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	jobs := &batchv1.JobList{}
	if err := jobClient.List(context.Background(), jobs); err != nil {
		t.Fatalf("failed to list jobs: %v", err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("got %d jobs, want 1", len(jobs.Items))
	}
	job := jobs.Items[0]

	spec, err := json.Marshal(job.Spec)
	if err != nil {
		t.Fatalf("failed to marshal job spec: %v", err)
	}
	if strings.Contains(string(spec), testToken) {
		t.Errorf("job spec contains the registration token:\n%s", spec)
	}

	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != agentInstallJobDeadlineSeconds {
		t.Errorf("got active deadline %v, want %d", job.Spec.ActiveDeadlineSeconds, agentInstallJobDeadlineSeconds)
	}

	env := job.Spec.Template.Spec.Containers[0].Env
	if len(env) != 1 || env[0].Name != importURLEnvVar || env[0].ValueFrom == nil || env[0].ValueFrom.SecretKeyRef == nil {
		t.Fatalf("job does not read %s from a secret: %+v", importURLEnvVar, env)
	}
	secretRef := env[0].ValueFrom.SecretKeyRef

	secret, err := clusterClient.CoreV1().Secrets(testNamespace).Get(context.Background(), secretRef.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get import url secret %q referenced by the job: %v", secretRef.Name, err)
	}

	wantURL := strings.ReplaceAll(testManifestURL, tokenPlaceholder, testToken)
	if got := secret.StringData[secretRef.Key]; got != wantURL {
		t.Errorf("secret key %q holds %q, want %q", secretRef.Key, got, wantURL)
	}

	wantOwner := metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0] != wantOwner {
		t.Errorf("got owner references %+v, want [%+v]", secret.OwnerReferences, wantOwner)
	}
}

func TestEnsureAgentDeployedDeletesJobWhenSecretCreationFails(t *testing.T) {
	handler, clusterClient, jobClient := agentInstallHandler(t)
	clusterClient.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("secret create failed")
	})
	token := registrationTokenObject(map[string]any{"token": testToken, "manifestUrl": testManifestURL})

	err := handler.ensureAgentDeployed(logr.Discard(), agentInstallService(), token, false)
	if err == nil || !strings.Contains(err.Error(), "secret create failed") {
		t.Fatalf("got error %v, want the secret creation error", err)
	}

	jobs := &batchv1.JobList{}
	if err := jobClient.List(context.Background(), jobs); err != nil {
		t.Fatalf("failed to list jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Errorf("got %d jobs after the secret could not be created, want 0", len(jobs.Items))
	}
}

func TestJobFailed(t *testing.T) {
	tests := []struct {
		name   string
		status batchv1.JobStatus
		want   bool
	}{
		{name: "active", status: batchv1.JobStatus{Active: 1}, want: false},
		{name: "failed pod", status: batchv1.JobStatus{Failed: 1}, want: true},
		{
			name: "deadline exceeded",
			status: batchv1.JobStatus{Active: 1, Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonDeadlineExceeded},
			}},
			want: true,
		},
		{
			name: "failed condition not true",
			status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobFailed, Status: corev1.ConditionFalse},
			}},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobFailed(batchv1.Job{Status: tt.status}); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
