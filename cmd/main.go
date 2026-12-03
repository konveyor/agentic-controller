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

package main

import (
	"cmp"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
	"github.com/konveyor/agentic-controller/internal/controller"
	"github.com/konveyor/agentic-controller/internal/diagnostics"
	"github.com/konveyor/agentic-controller/internal/recordingapi"
	"github.com/konveyor/agentic-controller/recording"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(konveyoriov1alpha1.AddToScheme(scheme))
	utilruntime.Must(sandboxv1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// Include metrics authentication in the manager role because sync-operator.sh
// exports role.yaml, not Kustomize's separate metrics_auth_role.yaml.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// nolint:gocyclo
func main() {
	var metricsAddr string
	var pprofAddr string
	var memoryLogInterval time.Duration
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var agentRunTTL time.Duration
	var agentRunStartupDeadline time.Duration
	var recordingSink, recordingSinkSecret, recordingBindAddr string
	var recordingTTL, recordingReapInterval time.Duration
	var recordingSalvage bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&pprofAddr, "pprof-bind-address", "0",
		"Loopback IP and port for runtime profiling, e.g. 127.0.0.1:6060. 0 disables profiling.")
	flag.DurationVar(&memoryLogInterval, "memory-log-interval", 30*time.Second,
		"Interval between controller memory samples in logs. 0 disables sampling.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.DurationVar(&agentRunTTL, "agentrun-ttl", 0,
		"Default lifetime of a finished AgentRun or AgentWorkflowRun before it is "+
			"garbage-collected (e.g. 24h). 0 disables the default, keeping runs "+
			"until deleted. A run's own spec.ttlSecondsAfterFinished overrides this. "+
			"Applies to already-finished runs too: enabling it reaps any run whose "+
			"completion is already older than the TTL on the next reconcile.")
	flag.DurationVar(&agentRunStartupDeadline, "agentrun-startup-deadline", 0,
		"Default deadline for an AgentRun's pod to reach a running state before "+
			"the run is failed with StartupDeadlineExceeded (e.g. 10m). 0 disables "+
			"the default. Fatal pod errors (ImagePullBackOff, CrashLoopBackOff, "+
			"InvalidImageName, CreateContainerConfigError) fail runs immediately "+
			"regardless. A run's own spec.startupDeadlineSeconds overrides this.")
	flag.StringVar(&recordingSink, "recording-sink", "",
		"Where AgentRun transcripts and logs are recorded (ADR 0024): \"s3\" for an "+
			"S3-compatible store, or empty to record nothing. \"hub\" is reserved for "+
			"the Konveyor Hub bucket, which needs Hub-side APIs that do not exist yet.")
	flag.StringVar(&recordingSinkSecret, "recording-sink-secret", "",
		"Secret holding the sink's endpoint and credentials, as <name> in the "+
			"controller's namespace or <namespace>/<name>. Keys: endpoint, bucket, "+
			"region, prefix, insecure, accessKeyID, secretAccessKey, and optionally "+
			"writerAccessKeyID/writerSecretAccessKey, a narrower credential handed to runs.")
	flag.DurationVar(&recordingTTL, "recording-ttl", controller.DefaultRecordingTTL,
		"Default retention of a done recording, independent of the AgentRun's own "+
			"lifetime. A run's spec.recording.ttlSeconds overrides it.")
	flag.BoolVar(&recordingSalvage, "recording-salvage", true,
		"For a recorded run whose harness died without finalizing, append the pod "+
			"log's unrecorded tail to the recording. Salvaged content is not redacted.")
	flag.StringVar(&recordingBindAddr, "recording-bind-address", ":8444",
		"Address of the in-cluster recording read listener (served only when a "+
			"sink is configured). 0 disables it.")
	flag.DurationVar(&recordingReapInterval, "recording-reap-interval", controller.DefaultRecordingReapInterval,
		"How often the reaper walks the sink for expired recordings.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	if err := diagnostics.ValidatePprofAddress(pprofAddr); err != nil {
		setupLog.Error(err, "Invalid profiling configuration")
		os.Exit(1)
	}
	if memoryLogInterval < 0 {
		setupLog.Error(fmt.Errorf("interval must not be negative"), "Invalid memory log interval")
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cache.Options{ByObject: controller.SandboxPodCacheOptions()},
		Metrics:                metricsServerOptions,
		PprofBindAddress:       pprofAddr,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "9d9b2ab4.konveyor.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	// The loader and the enumeration Job run this image, set by kustomize to
	// match the manager's own. The controller cannot read its own image
	// without `pods get`, which it does not have.
	// Refuse to start rather than warn. The loader init container is on every
	// AgentRun pod, so an empty image is rejected by the API server for every
	// run, with or without skills, and the reason lands on the Sandbox rather
	// than anywhere an operator is looking.
	skillLoaderImage := os.Getenv("SKILL_LOADER_IMAGE")
	if skillLoaderImage == "" {
		setupLog.Error(nil, "SKILL_LOADER_IMAGE is required: it is the image carrying "+
			"/skill-loader, normally the controller's own. config/default sets it from "+
			"the manager's image; a custom overlay has to do the same.")
		os.Exit(1)
	}

	if err := (&controller.SkillCardReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		// Best-effort registry existence check behind the Resolvable condition,
		// so a well-formed ref to a missing artifact is flagged at reconcile
		// rather than surfacing only as ImagePullBackOff at run time.
		Resolver: controller.NewRegistryImageResolver(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "SkillCard")
		os.Exit(1)
	}
	if err := (&controller.SkillCollectionReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		// Both run the controller's own image. ENUMERATION_IMAGE stays as an
		// override for anyone who needs the Job to differ.
		EnumerationImage: cmp.Or(os.Getenv("ENUMERATION_IMAGE"), skillLoaderImage),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "SkillCollection")
		os.Exit(1)
	}
	if err := (&controller.GatewayReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		// The verification Job runs the agent image, which is a different
		// image from the manager's own, so nothing can derive it the way
		// SKILL_LOADER_IMAGE tracks the controller build. Optional: empty
		// falls back to controller.DefaultVerificationImage. Set it to
		// reach a mirror, a private registry, or a locally built arm64
		// agent image.
		VerificationImage: os.Getenv("VERIFICATION_IMAGE"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "Gateway")
		os.Exit(1)
	}
	if err := (&controller.AgentReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "Agent")
		os.Exit(1)
	}
	// Run artifact recording (ADR 0024). Off unless a sink is named.
	var sinks *controller.SinkProvider
	var podLogs controller.PodLogs
	switch recording.SinkType(recordingSink) {
	case recording.SinkNone:
	case recording.SinkS3:
		ref, err := secretRef(recordingSinkSecret)
		if err != nil {
			setupLog.Error(err, "Invalid --recording-sink-secret")
			os.Exit(1)
		}
		sinks = controller.NewSinkProvider(recording.SinkS3, ref, mgr.GetAPIReader())
		clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
		if err != nil {
			setupLog.Error(err, "Failed to build the clientset for pod logs")
			os.Exit(1)
		}
		podLogs = controller.ClientsetPodLogs{Clientset: clientset}
		setupLog.Info("Recording AgentRuns", "sink", recordingSink, "secret", ref.String(), "ttl", recordingTTL.String())
	case recording.SinkHub:
		setupLog.Error(nil, "--recording-sink=hub is not available yet: the Hub sink needs Hub-side "+
			"append, read and storage-scoped delete APIs (ADR 0024 §5, §8). Use s3, or leave it empty.")
		os.Exit(1)
	default:
		setupLog.Error(nil, "Unknown --recording-sink", "value", recordingSink)
		os.Exit(1)
	}

	agentRunReconciler := &controller.AgentRunReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		SkillLoaderImage: skillLoaderImage,
		Recording:        sinks,
		RecordingTTL:     recordingTTL,
		RecordingSalvage: recordingSalvage,
		PodLogs:          podLogs,
	}
	if agentRunTTL > 0 {
		agentRunReconciler.DefaultTTLAfterFinished = &agentRunTTL
	}
	if agentRunStartupDeadline > 0 {
		agentRunReconciler.DefaultStartupDeadline = &agentRunStartupDeadline
	}
	if err := agentRunReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "AgentRun")
		os.Exit(1)
	}
	if err := (&controller.AgentWorkflowReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "AgentWorkflow")
		os.Exit(1)
	}
	workflowRunReconciler := &controller.AgentWorkflowRunReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("agentworkflowrun-controller"),
	}
	if agentRunTTL > 0 {
		workflowRunReconciler.DefaultTTLAfterFinished = &agentRunTTL
	}
	if err := workflowRunReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "AgentWorkflowRun")
		os.Exit(1)
	}
	if memoryLogInterval > 0 {
		sampler := diagnostics.MemorySampler{Interval: memoryLogInterval, Log: ctrl.Log.WithName("diagnostics")}
		// Non-leader runnables start after cache synchronization; capture the
		// baseline now so a startup OOM still leaves a memory sample.
		sampler.Capture()
		if err := mgr.Add(sampler); err != nil {
			setupLog.Error(err, "Failed to set up memory sampling")
			os.Exit(1)
		}
	}
	if sinks.Configured() {
		if err := mgr.Add(&controller.RecordingReaper{
			Sinks:    sinks,
			Reader:   mgr.GetAPIReader(),
			Interval: recordingReapInterval,
			Log:      ctrl.Log.WithName("recording-reaper"),
		}); err != nil {
			setupLog.Error(err, "Failed to set up the recording reaper")
			os.Exit(1)
		}
		if recordingBindAddr != "0" {
			// Beside the metrics server and behind the same filter: in-cluster,
			// authenticated, no browser-facing surface (ADR 0024 §7).
			srv := &recordingapi.Server{
				BindAddress: recordingBindAddr,
				Sinks:       sinks,
				Client:      mgr.GetClient(),
				PodLogs:     podLogs,
				CertDir:     metricsCertPath,
				CertName:    metricsCertName,
				KeyName:     metricsCertKey,
				TLSOpts:     tlsOpts,
				Log:         ctrl.Log.WithName("recording-api"),
			}
			// Always authenticated and over TLS, whatever --metrics-secure
			// says: this serves transcripts and logs from every namespace.
			filter, err := filters.WithAuthenticationAndAuthorization(mgr.GetConfig(), mgr.GetHTTPClient())
			if err != nil {
				setupLog.Error(err, "Failed to build the recording listener's auth filter")
				os.Exit(1)
			}
			srv.Filter = filter
			if err := mgr.Add(srv); err != nil {
				setupLog.Error(err, "Failed to set up the recording read listener")
				os.Exit(1)
			}
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// serviceAccountNamespaceFile names the controller's own namespace.
const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// secretRef parses --recording-sink-secret: <namespace>/<name>, or <name>
// in the controller's own namespace (POD_NAMESPACE, else the service
// account's).
func secretRef(v string) (types.NamespacedName, error) {
	if v == "" {
		return types.NamespacedName{}, fmt.Errorf("a sink needs --recording-sink-secret")
	}
	if ns, name, ok := strings.Cut(v, "/"); ok {
		return types.NamespacedName{Namespace: ns, Name: name}, nil
	}
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		b, err := os.ReadFile(serviceAccountNamespaceFile)
		if err != nil {
			return types.NamespacedName{}, fmt.Errorf(
				"cannot determine the controller's namespace; use <namespace>/<name>: %w", err)
		}
		ns = strings.TrimSpace(string(b))
	}
	return types.NamespacedName{Namespace: ns, Name: v}, nil
}
