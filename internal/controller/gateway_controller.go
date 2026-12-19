/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"slices"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
)

const (
	// gatewayCredentialSecretIndexField indexes Gateways by the Secret their
	// credentialRef names, so a Secret event can be mapped back to the
	// Gateways that depend on it.
	gatewayCredentialSecretIndexField = ".spec.credentialRef.secretName"

	// verificationJobPrefix is the prefix for verification Job names.
	verificationJobPrefix = "gw-verify-"

	// verificationHTTPCodePattern requires a 2xx status from the probe.
	verificationHTTPCodePattern = "^2"

	// anthropicAPIVersion is sent as the anthropic-version header when
	// probing native Anthropic endpoints, which reject Authorization: Bearer.
	anthropicAPIVersion = "2023-06-01"

	// endpointModelsProbe is the models endpoint the connectivity probe
	// requests. Only providers with an OpenAI-compatible surface are probed
	// at all; the rest skip verification (see providersWithoutModelsProbe).
	endpointModelsProbe = "$LLM_ENDPOINT/v1/models"

	// Provider identifiers in normalized form (see normalizeProvider), kept
	// in sync with the harness providerEnv switch.
	providerAnthropic  = "anthropic"
	providerOpenAI     = "openai"
	providerXAI        = "xai"
	providerGCPVertex  = "gcp_vertex_ai"
	providerAWSBedrock = "aws_bedrock"

	// verificationDeadline bounds one verification Job. The probe caps curl at
	// 10s; the deadline covers image pull and, crucially, turns a pod that is
	// never admitted (restricted Pod Security, an unpullable image) into a
	// Failed Job instead of leaving the Gateway stuck on Verifying.
	verificationDeadline = int64(120)

	// verifyContainerName is the name of the verification Job's container,
	// whose termination message carries the probe diagnostic.
	verifyContainerName = "verify"

	// componentGatewayVerification is the app.kubernetes.io/component value on
	// verification Jobs, and part of the selector that finds them again.
	componentGatewayVerification = "gateway-verification"

	// Ready-condition reasons for connectivity verification outcomes.
	reasonConnectionVerified   = "ConnectionVerified"
	reasonConnectionFailed     = "ConnectionFailed"
	reasonAuthenticationFailed = "AuthenticationFailed"
	reasonEndpointUnreachable  = "EndpointUnreachable"

	// reasonVerifying is the Ready-condition reason while a verification Job
	// is outstanding.
	reasonVerifying = "Verifying"

	// reasonVerificationSkipped marks a Gateway the controller deliberately
	// did not probe because its provider exposes no OpenAI-compatible surface
	// (see providersWithoutModelsProbe). Ready is True so the Gateway is
	// usable; ConnectionVerified stays false so status does not claim a check
	// that never ran.
	reasonVerificationSkipped = "VerificationSkipped"
)

// GatewayReconciler reconciles a Gateway object.
type GatewayReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// apiReader reads verification pods directly from the API server,
	// bypassing the cache. Two reasons the cache can't serve this read: the
	// manager's Pod cache is restricted to sandbox pods (see
	// SandboxPodCacheOptions), so verification pods are never cached; and even
	// if they were, the probe's termination message is written moments before
	// its Job flips to Complete/Failed, so the cached pod could still lack the
	// terminated container status. Set from mgr.GetAPIReader() in
	// SetupWithManager.
	apiReader client.Reader

	// lastProbe remembers when this controller last saw a probe finish for
	// each Gateway (types.NamespacedName to time.Time), so the reprobe wait
	// does not rely only on status.lastProbeTime.
	lastProbe sync.Map

	// VerificationImage runs the connectivity verification Job, which needs
	// only sh, curl and grep. cmd/main.go sets it to the controller's own
	// image (SKILL_LOADER_IMAGE) unless VERIFICATION_IMAGE overrides it, so an
	// install verifies with an image it already ships, tags and mirrors. There
	// is no default: a hard-coded tag here would be the same image on every
	// release branch.
	VerificationImage string
}

// +kubebuilder:rbac:groups=konveyor.io,resources=gateways,namespace=system,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=konveyor.io,resources=gateways/status,namespace=system,verbs=get;update;patch
// +kubebuilder:rbac:groups=konveyor.io,resources=gateways/finalizers,namespace=system,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,namespace=system,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=secrets,namespace=system,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,namespace=system,verbs=get;list;watch

// Reconcile handles Gateway reconciliation.
//
// The controller verifies gateway connectivity by:
//  1. Checking that the referenced credential Secret exists
//  2. Creating a verification Job that tests the endpoint using the
//     agent base image
//  3. Updating status based on the Job result
func (r *GatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var gateway konveyoriov1alpha1.Gateway
	if err := r.Get(ctx, req.NamespacedName, &gateway); err != nil {
		if errors.IsNotFound(err) {
			r.lastProbe.Delete(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	logger.V(1).Info("Reconciling Gateway", "name", gateway.Name)

	original := gateway.DeepCopy()
	gateway.Status.ObservedGeneration = gateway.Generation

	// Step 1: Check the credential Secret exists.
	secretKey := types.NamespacedName{
		Namespace: gateway.Namespace,
		Name:      gateway.Spec.CredentialRef.SecretName,
	}
	var secret corev1.Secret
	if err := r.Get(ctx, secretKey, &secret); err != nil {
		if errors.IsNotFound(err) {
			gateway.Status.ConnectionVerified = false
			meta.SetStatusCondition(&gateway.Status.Conditions, metav1.Condition{
				Type:               ConditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: gateway.Generation,
				Reason:             "CredentialSecretNotFound",
				Message:            fmt.Sprintf("Secret %q not found", gateway.Spec.CredentialRef.SecretName),
			})
			return r.patchStatus(ctx, &gateway, original)
		}
		return ctrl.Result{}, err
	}

	// Check the expected key exists in the Secret. A keyless credentialRef
	// means the whole Secret is the credential (multi-variable, e.g. AWS
	// SigV4) - then it just must not be empty.
	if gateway.Spec.CredentialRef.Key != "" {
		if _, ok := secret.Data[gateway.Spec.CredentialRef.Key]; !ok {
			gateway.Status.ConnectionVerified = false
			meta.SetStatusCondition(&gateway.Status.Conditions, metav1.Condition{
				Type:               ConditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: gateway.Generation,
				Reason:             "CredentialKeyNotFound",
				Message: fmt.Sprintf("Key %q not found in Secret %q",
					gateway.Spec.CredentialRef.Key, gateway.Spec.CredentialRef.SecretName),
			})
			return r.patchStatus(ctx, &gateway, original)
		}
	} else if len(secret.Data) == 0 {
		gateway.Status.ConnectionVerified = false
		meta.SetStatusCondition(&gateway.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: gateway.Generation,
			Reason:             "CredentialSecretEmpty",
			Message: fmt.Sprintf("Secret %q has no data keys",
				gateway.Spec.CredentialRef.SecretName),
		})
		return r.patchStatus(ctx, &gateway, original)
	}

	credHash := credentialHash(gateway.Spec.CredentialRef, &secret)

	// settled: the Ready condition already speaks for this generation against
	// the credential currently in the Secret. A spec change (new generation)
	// or a credential rotation (new hash) makes it stale.
	readyCond := meta.FindStatusCondition(gateway.Status.Conditions, ConditionTypeReady)
	settled := readyCond != nil &&
		readyCond.ObservedGeneration == gateway.Generation &&
		gateway.Status.VerifiedCredentialHash == credHash

	// Step 2: A provider with no OpenAI-compatible surface is not probed at
	// all - the Job could only ever fail. This is decided ahead of the
	// terminal early return below on purpose: a controller from before the
	// skip parks such a Gateway at ConnectionFailed, which is terminal, and
	// the early return would then keep that stale verdict for good (#227).
	// Drop any Job left behind by a previous provider value and settle the
	// Gateway as skipped.
	if !hasModelsProbe(gateway.Spec.Provider) {
		if settled && readyCond.Reason == reasonVerificationSkipped {
			return ctrl.Result{}, nil
		}
		if err := r.deleteVerificationJobs(ctx, &gateway, ""); err != nil {
			return ctrl.Result{}, err
		}
		// Ready, so the Gateway is usable and Agents referencing it can go
		// Ready - but not verified, because nothing was checked.
		gateway.Status.ConnectionVerified = false
		gateway.Status.VerifiedCredentialHash = credHash
		meta.SetStatusCondition(&gateway.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: gateway.Generation,
			Reason:             reasonVerificationSkipped,
			Message: fmt.Sprintf(
				"Provider %q has no OpenAI-compatible /v1/models to probe; "+
					"endpoint and credentials are unverified",
				gateway.Spec.Provider),
		})
		return r.patchStatus(ctx, &gateway, original)
	}

	// Step 2b: If already verified (or failed) for the current generation and
	// the credential it was verified against, skip re-verification. An
	// unreachable endpoint is the exception: it says nothing about the
	// Gateway itself, only that the service was not answering when probed
	// (typically because it was applied alongside the Gateway and had not
	// rolled out yet), so it is probed again once the retry interval has
	// passed (#246).
	if settled && isTerminalReadyReason(readyCond.Reason) {
		if readyCond.Reason != reasonEndpointUnreachable {
			return ctrl.Result{}, nil
		}
		if wait := r.reprobeWait(&gateway, readyCond); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}

	// Clean up verification Jobs from prior generations and prior credentials.
	// If a Gateway spec changes or its credential rotates while verification is
	// queued/running, the old Job is orphaned because completion events
	// reconcile under the new name.
	currentJobName := verificationJobName(&gateway, credHash)
	if err := r.deleteVerificationJobs(ctx, &gateway, currentJobName); err != nil {
		return ctrl.Result{}, err
	}

	// Step 3: Check for an existing verification Job.
	// Include generation in name to avoid collisions when re-verifying.
	jobName := currentJobName
	jobKey := types.NamespacedName{Namespace: gateway.Namespace, Name: jobName}
	var job batchv1.Job
	if err := r.Get(ctx, jobKey, &job); err != nil {
		if errors.IsNotFound(err) {
			// No verification Job exists - create one.
			if err := r.createVerificationJob(ctx, &gateway, jobName); err != nil {
				logger.Error(err, "Failed to create verification Job")
				return ctrl.Result{}, err
			}
			gateway.Status.ConnectionVerified = false
			meta.SetStatusCondition(&gateway.Status.Conditions, metav1.Condition{
				Type:               ConditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: gateway.Generation,
				Reason:             reasonVerifying,
				Message:            "Connectivity verification in progress",
			})
			return r.patchStatus(ctx, &gateway, original)
		}
		return ctrl.Result{}, err
	}

	// Step 3: Check the Job status.
	if isJobComplete(&job) {
		succeeded := isJobSucceeded(&job)

		// Read the probe's diagnostic from the pod's termination message
		// before deleting the Job, so the failure cause (HTTP code or
		// transport error) survives on status. Falls back to a generic
		// message when no diagnostic is available.
		diag := r.verificationDiagnostic(ctx, gateway.Namespace, jobName, job.UID)
		reason, message := gatewayVerifyReason(diag, gateway.Spec.Endpoint, jobName, succeeded)

		status := metav1.ConditionFalse
		if succeeded {
			status = metav1.ConditionTrue
		}
		gateway.Status.ConnectionVerified = succeeded
		// Stamp the credential this outcome describes. Step 2 reads it back to
		// decide whether the settled result still applies.
		gateway.Status.VerifiedCredentialHash = credHash
		meta.SetStatusCondition(&gateway.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeReady,
			Status:             status,
			ObservedGeneration: gateway.Generation,
			Reason:             reason,
			Message:            message,
		})
		// The reprobe wait in step 2b is measured from here, not from the
		// Ready condition: a retried probe that stays False is not a
		// transition, so lastTransitionTime must keep the time the Gateway
		// first went down.
		probed := metav1.Now()
		gateway.Status.LastProbeTime = &probed

		r.lastProbe.Store(req.NamespacedName, probed.Time)

		// Clean up the completed Job.
		if err := r.Delete(ctx, &job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			logger.Error(err, "Failed to delete verification Job")
		}

		// A retryable outcome asks to be reconciled again on its own, so
		// the next probe does not depend on lastProbeTime having been
		// persisted (an older CRD prunes the field).
		res, err := r.patchStatus(ctx, &gateway, original)
		if err == nil && reason == reasonEndpointUnreachable {
			res.RequeueAfter = reprobeInterval(gateway.Status.Conditions)
		}
		return res, err
	}

	// Job still running.
	gateway.Status.ConnectionVerified = false
	meta.SetStatusCondition(&gateway.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: gateway.Generation,
		Reason:             reasonVerifying,
		Message:            "Connectivity verification in progress",
	})

	return r.patchStatus(ctx, &gateway, original)
}

// gatewayReverifyInterval is the shortest time a Gateway stays at
// EndpointUnreachable before the controller probes it again. Short enough
// that a service which was still rolling out when the Gateway was applied is
// picked up without anyone touching the Gateway.
const gatewayReverifyInterval = time.Minute

// gatewayReverifyMaxInterval caps the backoff, so a Gateway whose endpoint is
// really gone costs at most one short-lived Job every half hour.
const gatewayReverifyMaxInterval = 30 * time.Minute

// reprobeInterval is the wait before the next probe of an unreachable
// Gateway: half the time it has been down, between gatewayReverifyInterval
// and gatewayReverifyMaxInterval. The down time is read from the Ready
// condition's lastTransitionTime, which only moves on a real status change.
func reprobeInterval(conditions []metav1.Condition) time.Duration {
	interval := gatewayReverifyInterval
	if ready := meta.FindStatusCondition(conditions, ConditionTypeReady); ready != nil {
		interval = max(interval, time.Since(ready.LastTransitionTime.Time)/2)
	}
	return min(interval, gatewayReverifyMaxInterval)
}

// reprobeWait returns how much longer an unreachable Gateway has to wait
// before it is probed again, or zero when it is due. The wait runs from the
// later of the persisted lastProbeTime and the time this controller last saw
// a probe finish, so it holds even when the field was pruned by an older CRD.
// Without either it falls back to the transition time.
func (r *GatewayReconciler) reprobeWait(gateway *konveyoriov1alpha1.Gateway, ready *metav1.Condition) time.Duration {
	probedAt := ready.LastTransitionTime.Time
	if gateway.Status.LastProbeTime != nil {
		probedAt = gateway.Status.LastProbeTime.Time
	}
	if v, ok := r.lastProbe.Load(client.ObjectKeyFromObject(gateway)); ok {
		if seen := v.(time.Time); seen.After(probedAt) {
			probedAt = seen
		}
	}
	return reprobeInterval(gateway.Status.Conditions) - time.Since(probedAt)
}

// knownProviders is the set of provider identifiers (normalized form) the
// controller and harness recognize. Providers outside this set still verify
// with the OpenAI-compatible default, but the mismatch is logged — mirroring
// the fallthrough warning in providerEnv (harness/internal/goose/lifecycle.go).
var knownProviders = map[string]bool{
	providerAnthropic:  true,
	providerOpenAI:     true,
	providerXAI:        true,
	providerGCPVertex:  true,
	providerAWSBedrock: true,
}

// providersWithoutModelsProbe are the providers whose native API the
// verification probe cannot speak. Both reach their service through a cloud
// SDK rather than an HTTP endpoint guarded by a bearer token: there is no
// /v1/models to GET, and the credential is a SigV4 triple or an ADC service
// account rather than a single key, so credentialRef is keyless and the probe
// pod is handed no credential at all (includeAuth is false). Probing them can
// only ever produce a non-2xx - Bedrock answers 404 - which under the ^2 check
// parks the Gateway at ConnectionFailed permanently and holds every
// referencing Agent at DependenciesNotReady.
//
// These Gateways are marked Ready without a probe, carrying
// reasonVerificationSkipped and ConnectionVerified false, so status says
// plainly that nothing was checked. A provider-aware probe (SigV4
// ListFoundationModels, a Vertex token check) is the real fix and is not this.
//
// Kept in lockstep with the harness providerEnv switch
// (harness/internal/goose/lifecycle.go), where these same two providers are
// the ones that take neither an API key nor an endpoint.
var providersWithoutModelsProbe = map[string]bool{
	providerAWSBedrock: true,
	providerGCPVertex:  true,
}

// hasModelsProbe reports whether the provider exposes an OpenAI-compatible
// /v1/models the verification Job can meaningfully GET.
func hasModelsProbe(provider string) bool {
	return !providersWithoutModelsProbe[normalizeProvider(provider)]
}

// normalizeProvider lowercases and converts hyphens to underscores so provider
// matching stays in lockstep with the harness (providerEnv in
// harness/internal/goose/lifecycle.go), which keys off the same normalization.
func normalizeProvider(provider string) string {
	return strings.ReplaceAll(strings.ToLower(provider), "-", "_")
}

// gatewayVerificationCurlCommand builds the shell command used by the
// verification Job. Anthropic's native API requires x-api-key +
// anthropic-version, so it gets a dedicated auth header; every other provider
// uses the OpenAI-compatible default (Authorization: Bearer against
// /v1/models). When includeAuth is false the auth header is omitted so keyless
// gateways are probed for reachability without an empty credential.
//
// The command captures curl's HTTP code and exit status and writes a compact
// diagnostic to the pod's termination message (/dev/termination-log) so the
// controller can surface the failure cause on the Gateway status:
//   - "ok code=<n>"        a 2xx response (exit 0)
//   - "auth code=<n>"      HTTP 401/403 - bad or missing credential
//   - "http code=<n>"      any other non-2xx response
//   - "unreachable rc=<n>" curl transport error (DNS, refused, timeout, ...)
//
// The endpoint and key stay in env vars ($LLM_ENDPOINT, $LLM_API_KEY) and are
// never interpolated into the command string, keeping the probe injection-safe.
func gatewayVerificationCurlCommand(provider string, includeAuth bool) string {
	curl := "curl -sk --max-time 10 -o /dev/null -w '%{http_code}'"
	if includeAuth {
		curl += gatewayVerificationAuthHeader(provider)
	}
	curl += ` "` + endpointModelsProbe + `"`

	// Classify 401/403 as an authentication failure only when the probe
	// actually sent a credential. A keyless credentialRef (empty key, e.g.
	// AWS SigV4) sends no Authorization header, so a 401/403 there is just
	// another non-2xx and must not tell the user to check an API key that
	// isn't in the secret.
	authArm := ""
	if includeAuth {
		authArm = `
401|403) echo "auth code=$code" > /dev/termination-log ;;`
	}

	return "code=$(" + curl + `); rc=$?
if [ "$rc" -ne 0 ]; then echo "unreachable rc=$rc" > /dev/termination-log; exit 1; fi
if echo "$code" | grep -qE '` + verificationHTTPCodePattern + `'; then echo "ok code=$code" > /dev/termination-log; exit 0; fi
case "$code" in` + authArm + `
*) echo "http code=$code" > /dev/termination-log ;;
esac
exit 1`
}

// gatewayVerificationAuthHeader returns the provider-specific auth header
// snippet (curl -H flags). Only Anthropic deviates from the OpenAI-compatible
// default (Authorization: Bearer) today, because its native API rejects
// Bearer; add new deviating providers as cases here.
func gatewayVerificationAuthHeader(provider string) string {
	switch normalizeProvider(provider) {
	case providerAnthropic:
		return ` -H "x-api-key: $LLM_API_KEY" -H "anthropic-version: ` + anthropicAPIVersion + `"`
	default:
		return ` -H "Authorization: Bearer $LLM_API_KEY"`
	}
}

// deleteVerificationJobs deletes this Gateway's verification Jobs except the
// one named keep. Pass an empty keep to delete all of them.
func (r *GatewayReconciler) deleteVerificationJobs(
	ctx context.Context,
	gateway *konveyoriov1alpha1.Gateway,
	keep string,
) error {
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs,
		client.InNamespace(gateway.Namespace),
		// Scoped to this controller's verification Jobs: the loop below deletes
		// what it finds, so the Gateway label alone is too broad a net.
		client.MatchingLabels{
			labelManagedBy: managedByLabel,
			labelComponent: componentGatewayVerification,
			labelGateway:   gatewayLabelValue(gateway),
		},
	); err != nil {
		return err
	}
	for i := range jobs.Items {
		if jobs.Items[i].Name == keep {
			continue
		}
		if err := r.Delete(ctx, &jobs.Items[i],
			client.PropagationPolicy(metav1.DeletePropagationBackground),
		); client.IgnoreNotFound(err) != nil {
			log.FromContext(ctx).V(1).Info("Failed to delete stale verification Job",
				"job", jobs.Items[i].Name)
		}
	}
	return nil
}

// createVerificationJob creates a Job that verifies connectivity to the
// gateway endpoint using VerificationImage.
func (r *GatewayReconciler) createVerificationJob(
	ctx context.Context,
	gateway *konveyoriov1alpha1.Gateway,
	jobName string,
) error {
	image := r.VerificationImage
	if image == "" {
		return fmt.Errorf("no verification image configured: set SKILL_LOADER_IMAGE " +
			"(or VERIFICATION_IMAGE) on the controller to an image with sh, curl and grep")
	}

	// The verification Job runs a simple curl against the endpoint, so the
	// image needs sh, curl and grep; the controller's UBI minimal image has
	// all three. Only 2xx counts as success so
	// 401/403 (invalid or missing API key) fail verification instead of
	// marking ConnectionVerified. Keyless credentialRef (empty key,
	// e.g. AWS SigV4) omits the auth header entirely - an empty
	// credential would 401 under the ^2 check.
	includeAuth := gateway.Spec.CredentialRef.Key != ""
	if !knownProviders[normalizeProvider(gateway.Spec.Provider)] {
		log.FromContext(ctx).Info(
			"unrecognized gateway provider; verifying with default "+
				"Authorization: Bearer against /v1/models",
			"provider", gateway.Spec.Provider,
		)
	}
	env := []corev1.EnvVar{{Name: "LLM_ENDPOINT", Value: gateway.Spec.Endpoint}}
	if includeAuth {
		env = append(env, corev1.EnvVar{
			Name: "LLM_API_KEY",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: gateway.Spec.CredentialRef.SecretName,
					},
					Key: gateway.Spec.CredentialRef.Key,
				},
			},
		})
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: gateway.Namespace,
			Labels: map[string]string{
				labelManagedBy: managedByLabel,
				labelComponent: componentGatewayVerification,
				labelGateway:   gatewayLabelValue(gateway),
			},
		},
		Spec: batchv1.JobSpec{
			// One shot; a bad endpoint or credential will not fix itself on retry.
			BackoffLimit: ptr.To(int32(0)),
			// A pod that is never admitted (restricted Pod Security, an
			// unpullable image) leaves the Job neither Complete nor Failed. The
			// deadline turns that into a Failed Job so the Gateway does not sit
			// on Verifying forever.
			ActiveDeadlineSeconds: ptr.To(verificationDeadline),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					// Admissible under the restricted Pod Security Standards,
					// matching the enumeration Job and the manager's own pod.
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{
						{
							Name:            verifyContainerName,
							Image:           image,
							ImagePullPolicy: corev1.PullIfNotPresent,
							// The probe only reads; it writes solely to
							// /dev/null and /dev/termination-log, both on the
							// writable /dev mount, so a read-only root is fine.
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: ptr.To(false),
								ReadOnlyRootFilesystem:   ptr.To(true),
								Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
							},
							Command: []string{
								"sh", "-c",
								// Use env vars to avoid shell injection.
								gatewayVerificationCurlCommand(gateway.Spec.Provider, includeAuth),
							},
							Env: env,
						},
					},
				},
			},
		},
	}

	// Set owner reference so the Job is cleaned up with the gateway.
	if err := ctrl.SetControllerReference(gateway, job, r.Scheme); err != nil {
		return fmt.Errorf("setting owner reference: %w", err)
	}

	return r.Create(ctx, job)
}

// patchStatus patches the Gateway status and returns a reconcile result.
func (r *GatewayReconciler) patchStatus(
	ctx context.Context,
	gateway *konveyoriov1alpha1.Gateway,
	original *konveyoriov1alpha1.Gateway,
) (ctrl.Result, error) {
	if err := r.Status().Patch(ctx, gateway, client.MergeFrom(original)); err != nil {
		log.FromContext(ctx).Error(err, "Failed to patch Gateway status")
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// isJobComplete returns true if the Job has a Complete or Failed condition.
func isJobComplete(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) &&
			c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// isJobSucceeded returns true if the Job has a Complete condition.
func isJobSucceeded(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// verificationJobName is derived from the Gateway's generation and the hash of
// the credential it points at, so both a spec change and a credential rotation
// start a fresh Job instead of reading the previous generation's answer back
// off a Job that has not finished being deleted yet.
//
// A Job name over 63 characters cannot be a label value, and the Job controller
// stamps the name into batch.kubernetes.io/job-name on every pod it creates, so
// a long Gateway name would otherwise produce a Job whose pods are rejected.
// sanitizeVolumeName bounds it, disambiguating the truncated names with a hash
// of the full one - the same treatment enumerationJobName gets.
func verificationJobName(gateway *konveyoriov1alpha1.Gateway, credHash string) string {
	return sanitizeVolumeName(fmt.Sprintf("%s%s-gen%d-%s",
		verificationJobPrefix, gateway.Name, gateway.Generation,
		shortCredentialHash(credHash)))
}

// gatewayLabelValue is the labelGateway value stamped on a Gateway's
// verification Job. A label value caps at 63 characters, but a Gateway name is a
// DNS subdomain and can run to 253 - passing the raw name through would have the
// API server reject the Job on create, and reject the selector that looks it up.
func gatewayLabelValue(gateway *konveyoriov1alpha1.Gateway) string {
	return sanitizeVolumeName(gateway.Name)
}

// credentialHash digests the credential a credentialRef selects, so the
// controller can tell a rotated credential from an unchanged one. Rotation does
// not bump the Gateway generation, so without this a re-reconcile would find
// the settled Ready condition and skip re-verification.
//
// Only the selected material is hashed: for a keyed credentialRef that is the
// one key's value, so unrelated keys in a shared Secret do not churn
// verification; for a keyless one (multi-variable, e.g. AWS SigV4) the whole
// Secret is the credential, so every key and value counts.
//
// The full digest is what lands in status and what the skip decision compares.
// Only the Job name needs a short form (see verificationJobName), and there is
// no reason to let that naming limit weaken the comparison.
func credentialHash(ref konveyoriov1alpha1.GatewayCredentialRef, secret *corev1.Secret) string {
	h := sha256.New()
	if ref.Key != "" {
		hashCredentialField(h, []byte(ref.Key))
		hashCredentialField(h, secret.Data[ref.Key])
	} else {
		keys := make([]string, 0, len(secret.Data))
		for k := range secret.Data {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			hashCredentialField(h, []byte(k))
			hashCredentialField(h, secret.Data[k])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// shortCredentialHash is the part of a credential digest that goes into the
// verification Job name, which has 63 characters to spend. Collisions here only
// mean two Jobs could share a name; the skip decision compares the full digest.
func shortCredentialHash(credHash string) string {
	if len(credHash) <= 8 {
		return credHash
	}
	return credHash[:8]
}

// hashCredentialField length-prefixes b before hashing it, so that {"ab": "c"} and
// {"a": "bc"} cannot produce the same digest.
func hashCredentialField(h hash.Hash, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	_, _ = h.Write(n[:])
	_, _ = h.Write(b)
}

// isTerminalReadyReason reports whether a Ready-condition reason represents a
// settled verification outcome. The reconciler skips re-verifying a Gateway
// whose current generation already reached one of these against the credential
// currently in the Secret; a spec change (new generation) or a credential
// rotation (new hash) re-triggers verification.
func isTerminalReadyReason(reason string) bool {
	switch reason {
	case reasonConnectionVerified, reasonConnectionFailed, reasonAuthenticationFailed,
		reasonEndpointUnreachable, reasonVerificationSkipped:
		return true
	}
	return false
}

// verificationDiagnostic returns the termination message written by the
// verification Job's pod (see gatewayVerificationCurlCommand), or "" if no
// terminated pod/message is found. It prefers the "verify" container and falls
// back to any other terminated container carrying a message. Pods are pinned to
// the Job by controller UID so a stray pod carrying the same job-name label
// cannot win. Reads are uncached (see the apiReader field).
func (r *GatewayReconciler) verificationDiagnostic(ctx context.Context, namespace, jobName string, jobUID types.UID) string {
	var pods corev1.PodList
	if err := r.apiReader.List(ctx, &pods,
		client.InNamespace(namespace),
		client.MatchingLabels{
			batchv1.JobNameLabel:       jobName,
			batchv1.ControllerUidLabel: string(jobUID),
		},
	); err != nil {
		// An RBAC gap or API error looks the same as "the probe wrote
		// nothing" to the caller (both yield the generic terminal message), so
		// surface it here rather than letting it vanish.
		log.FromContext(ctx).Error(err, "Failed to list verification pods for diagnostic", "job", jobName)
		return ""
	}

	var fallback string
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			if cs.State.Terminated == nil {
				continue
			}
			msg := strings.TrimSpace(cs.State.Terminated.Message)
			if msg == "" {
				continue
			}
			if cs.Name == verifyContainerName {
				return msg
			}
			fallback = msg
		}
	}
	return fallback
}

// gatewayVerifyReason maps a probe diagnostic line to a Ready-condition reason
// and a human-readable message. succeeded is the Job's own Complete/Failed
// outcome and takes precedence for the status; the diagnostic only enriches the
// message and refines the failure reason. When diag is empty or unrecognized it
// falls back to the historical generic messages.
func gatewayVerifyReason(diag, endpoint, jobName string, succeeded bool) (reason, message string) {
	fields := strings.Fields(diag)
	code := diagValue(fields, "code")

	if succeeded {
		// Only quote the code when the probe reported success ("ok code=<n>");
		// a mismatched or empty diagnostic must not produce "reachable (HTTP 401)".
		if len(fields) > 0 && fields[0] == "ok" && code != "" {
			return reasonConnectionVerified, fmt.Sprintf("Endpoint %s is reachable (HTTP %s)", endpoint, code)
		}
		return reasonConnectionVerified, fmt.Sprintf("Endpoint %s is reachable", endpoint)
	}

	if len(fields) > 0 {
		switch fields[0] {
		case "auth":
			if code != "" {
				return reasonAuthenticationFailed, fmt.Sprintf(
					"Endpoint %s/v1/models returned HTTP %s - check the credential secret's API key",
					endpoint, code)
			}
		case "http":
			// A 502, 503 or 504 from a Route or ingress means the backend is
			// not answering yet, which clears up on its own like an
			// unreachable endpoint, so it is retried.
			if code == "502" || code == "503" || code == "504" {
				return reasonEndpointUnreachable, fmt.Sprintf(
					"Endpoint %s/v1/models returned HTTP %s - the backend is not ready, will retry",
					endpoint, code)
			}
			if code != "" {
				return reasonConnectionFailed, fmt.Sprintf(
					"Endpoint %s/v1/models returned HTTP %s", endpoint, code)
			}
		case "unreachable":
			return reasonEndpointUnreachable, fmt.Sprintf(
				"Endpoint %s is unreachable (%s)", endpoint, curlErrorPhrase(diagValue(fields, "rc")))
		}
	}

	// A Job that failed without leaving a diagnostic, for example one that
	// timed out, says nothing about the Gateway, so it is retried.
	if len(fields) == 0 {
		return reasonEndpointUnreachable, fmt.Sprintf(
			"Verification Job %q failed without a diagnostic, will retry", jobName)
	}
	return reasonConnectionFailed, fmt.Sprintf("Verification Job %q failed", jobName)
}

// diagValue extracts the value of a "key=value" token from a diagnostic line's
// fields, or "" if absent.
func diagValue(fields []string, key string) string {
	prefix := key + "="
	for _, f := range fields {
		if v, ok := strings.CutPrefix(f, prefix); ok {
			return v
		}
	}
	return ""
}

// curlErrorPhrase turns a curl exit code into a human-readable cause.
func curlErrorPhrase(rc string) string {
	switch rc {
	case "6":
		return "curl exit 6: could not resolve host"
	case "7":
		return "curl exit 7: connection refused"
	case "28":
		return "curl exit 28: timed out"
	case "":
		return "connection error"
	default:
		return "curl exit " + rc + ": transport error"
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *GatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Uncached reader for verification pods; see the apiReader field.
	r.apiReader = mgr.GetAPIReader()

	// Reverse lookup from a credential Secret to the Gateways using it.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(),
		&konveyoriov1alpha1.Gateway{}, gatewayCredentialSecretIndexField,
		func(obj client.Object) []string {
			gateway := obj.(*konveyoriov1alpha1.Gateway)
			if gateway.Spec.CredentialRef.SecretName == "" {
				return nil
			}
			return []string{gateway.Spec.CredentialRef.SecretName}
		},
	); err != nil {
		return fmt.Errorf("indexing %s: %w", gatewayCredentialSecretIndexField, err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&konveyoriov1alpha1.Gateway{}).
		Owns(&batchv1.Job{}).
		// Without this a deleted or rotated credential leaves the Gateway
		// reading Ready until something else happens to it. The Secret is
		// already in the manager cache - Reconcile Gets it through the cached
		// client - so the watch adds no new informer.
		Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findGatewaysForSecret)).
		Named("gateway").
		Complete(r)
}

// findGatewaysForSecret maps a Secret event to the Gateways whose credentialRef
// names it.
func (r *GatewayReconciler) findGatewaysForSecret(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	var gateways konveyoriov1alpha1.GatewayList
	if err := r.List(ctx, &gateways,
		client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{gatewayCredentialSecretIndexField: obj.GetName()},
	); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list Gateways for Secret",
			"secret", obj.GetName(), "namespace", obj.GetNamespace())
		return nil
	}

	requests := make([]reconcile.Request, len(gateways.Items))
	for i, gateway := range gateways.Items {
		requests[i] = reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: gateway.Namespace,
				Name:      gateway.Name,
			},
		}
	}
	return requests
}
