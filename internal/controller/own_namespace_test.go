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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	konveyoriov1alpha1 "github.com/konveyor/agentic-controller/api/v1alpha1"
)

const (
	ownNS   = "controller-home"
	otherNS = "somewhere-else"

	managerRoleName = "manager-role"
	kindClusterRole = "ClusterRole"

	// ownNSFixture names every object these tests create but the orphan Pod.
	ownNSFixture = "fixture"

	// orphan names a Pod left behind by an AgentRun that no longer exists.
	orphan = "orphan"
)

func TestCacheOptions(t *testing.T) {
	for _, tc := range []struct {
		name, namespace string
		want            map[string]cache.Config
	}{
		{"unset serves every namespace", "", nil},
		{"set serves that one", ownNS, map[string]cache.Config{ownNS: {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			opts := CacheOptions(tc.namespace)
			g.Expect(opts.DefaultNamespaces).To(Equal(tc.want))
			// An entry naming namespaces of its own would not take the default.
			g.Expect(opts.ByObject).NotTo(BeEmpty())
			for obj, byObject := range opts.ByObject {
				g.Expect(byObject.Namespaces).To(BeNil(), "%T", obj)
			}
		})
	}
}

// The controllers run here as a user holding exactly what config/rbac/role.yaml
// grants, against an API server that enforces it. That covers what the cache
// options alone cannot: that nothing reaches outside the namespace another way.
func TestControllersUnderManagerRoles(t *testing.T) {
	g := NewWithT(t)
	s := ownNamespaceScheme(t)

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), sandboxCRDPath()},
		ErrorIfCRDPathMissing: true,
	}
	adminCfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stopping envtest: %v", err)
		}
	})
	admin, err := client.New(adminCfg, client.Options{Scheme: s})
	g.Expect(err).NotTo(HaveOccurred())
	userConfig := func(name string) *rest.Config {
		user, err := env.AddUser(envtest.User{Name: name}, nil)
		g.Expect(err).NotTo(HaveOccurred())
		return user.Config()
	}

	for _, ns := range []string{ownNS, otherNS} {
		g.Expect(admin.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	}
	const limitedUser, widenedUser = "limited", "widened"
	grantManagerRoles(t, admin, limitedUser)
	widenManagerRole(t, admin, widenedUser)
	limited, widened := userConfig(limitedUser), userConfig(widenedUser)

	// Why the two have to agree, and what reports it when they do not. Only the
	// cache is started: a manager in this state waits for it forever, and
	// cancelling its context does not stop it.
	t.Run("a Role is not enough for every namespace, and readiness says so", func(t *testing.T) {
		g := NewWithT(t)
		readiness := func(namespace string) func() error {
			opts := CacheOptions(namespace)
			opts.Scheme = s
			c, err := cache.New(limited, opts)
			g.Expect(err).NotTo(HaveOccurred())
			_, err = c.GetInformer(t.Context(), &konveyoriov1alpha1.AgentRun{}, cache.BlockUntilSynced(false))
			g.Expect(err).NotTo(HaveOccurred())
			check := func() error { return checkReady(t, c) }
			g.Expect(check()).NotTo(Succeed(), "not started yet")
			go c.Start(t.Context()) //nolint:errcheck
			return check
		}
		g.Eventually(readiness(ownNS)).WithTimeout(10 * time.Second).Should(Succeed())
		g.Consistently(readiness("")).WithTimeout(3 * time.Second).ShouldNot(Succeed())
	})

	// Created first, so they have had at least as long to be picked up as
	// everything the next subtest waits for.
	createFixtures(t, admin, otherNS)

	t.Run("a Role is enough for its own namespace", func(t *testing.T) {
		mgr := newManagerAs(t, limited, ownNS)
		startManager(t, mgr)
		createFixtures(t, admin, ownNS)
		expectServed(t, admin, ownNS)
		expectIgnored(t, admin, otherNS)
		// By now every watch the controllers use is running.
		NewWithT(t).Expect(checkReady(t, mgr.GetCache())).To(Succeed())
	})

	// A second replica, or the new pod of a rolling update, which Kubernetes
	// only lets replace the old one once it is ready.
	t.Run("a standby is ready without the lease", func(t *testing.T) {
		g := NewWithT(t)
		withLease := func(o *ctrl.Options) {
			o.LeaderElection = true
			o.LeaderElectionID = "standby-test"
			o.LeaderElectionNamespace = ownNS
			// The lease is granted by leader_election_role.yaml, not role.yaml.
			o.LeaderElectionConfig = adminCfg
		}
		leader := newManagerAs(t, limited, ownNS, withLease)
		startManager(t, leader)
		g.Eventually(leader.Elected()).WithTimeout(20 * time.Second).Should(BeClosed())

		standby := newManagerAs(t, limited, ownNS, withLease)
		startManager(t, standby)
		g.Eventually(func() error { return checkReady(t, standby.GetCache()) }).
			WithTimeout(10 * time.Second).Should(Succeed())
		g.Expect(standby.Elected()).NotTo(BeClosed())
	})

	// The other setting, as config/all-namespaces applies it. The objects are
	// the ones ignored above.
	t.Run("the widened Role is enough for every namespace", func(t *testing.T) {
		startManager(t, newManagerAs(t, widened, ""))
		expectServed(t, admin, otherNS)
	})
}

// checkReady runs the readiness check cmd/main.go registers.
func checkReady(t *testing.T, c cache.Cache) error {
	t.Helper()
	return CachesSynced(c)(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
}

// startManager runs mgr until the test ends.
func startManager(t *testing.T, mgr ctrl.Manager) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("manager stopped with: %v", err)
		}
	})
}

func ownNamespaceScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, konveyoriov1alpha1.AddToScheme, sandboxv1beta1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// newManagerAs builds the manager cmd/main.go does, with every controller.
func newManagerAs(t *testing.T, cfg *rest.Config, namespace string, with ...func(*ctrl.Options)) ctrl.Manager {
	t.Helper()
	g := NewWithT(t)
	opts := ctrl.Options{
		Scheme:  ownNamespaceScheme(t),
		Cache:   CacheOptions(namespace),
		Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{
			// The suite registers the same controllers in this process.
			SkipNameValidation: ptr.To(true),
			CacheSyncTimeout:   5 * time.Second,
		},
	}
	for _, apply := range with {
		apply(&opts)
	}
	mgr, err := ctrl.NewManager(cfg, opts)
	g.Expect(err).NotTo(HaveOccurred())

	c, s := mgr.GetClient(), mgr.GetScheme()
	for _, r := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&SkillCardReconciler{Client: c, Scheme: s},
		&SkillCollectionReconciler{Client: c, Scheme: s, EnumerationImage: testAgentImage},
		&GatewayReconciler{Client: c, Scheme: s},
		&AgentReconciler{Client: c, Scheme: s},
		&AgentRunReconciler{Client: c, Scheme: s, SkillLoaderImage: testAgentImage},
		&AgentWorkflowReconciler{Client: c, Scheme: s},
		&AgentWorkflowRunReconciler{Client: c, Scheme: s, Recorder: mgr.GetEventRecorder("agentworkflowrun-controller")},
	} {
		g.Expect(r.SetupWithManager(mgr)).To(Succeed())
	}
	return mgr
}

// grantManagerRoles applies config/rbac/role.yaml and binds both halves to user.
// The Role goes into ownNS, the way kustomize and the operator place it.
func grantManagerRoles(t *testing.T, admin client.Client, user string) {
	t.Helper()
	g := NewWithT(t)
	subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}

	clusterRole, role := readManagerRoles(t)
	role.Namespace = ownNS
	for _, obj := range []client.Object{
		clusterRole,
		role,
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: managerRoleName},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: managerRoleName},
			Subjects:   subjects,
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: managerRoleName, Namespace: ownNS},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindRole, Name: managerRoleName},
			Subjects:   subjects,
		},
	} {
		g.Expect(admin.Create(t.Context(), obj)).To(Succeed())
	}
}

func readManagerRoles(t *testing.T) (*rbacv1.ClusterRole, *rbacv1.Role) {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck

	var clusterRole *rbacv1.ClusterRole
	var role *rbacv1.Role
	decoder := k8syaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		// Both kinds carry the same fields this test reads.
		var doc rbacv1.Role
		if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		switch doc.Kind {
		case kindClusterRole:
			clusterRole = &rbacv1.ClusterRole{ObjectMeta: doc.ObjectMeta, Rules: doc.Rules}
		case kindRole:
			role = &doc
		}
	}
	if clusterRole == nil || role == nil {
		t.Fatal("config/rbac/role.yaml should hold a ClusterRole and a Role")
	}
	return clusterRole, role
}

// widenManagerRole grants user the Role's rules in every namespace, the way
// config/all-namespaces does. It needs grantManagerRoles to have run.
func widenManagerRole(t *testing.T, admin client.Client, user string) {
	t.Helper()
	g := NewWithT(t)
	_, role := readManagerRoles(t)
	const name = "manager-all-namespaces-role"
	g.Expect(admin.Create(t.Context(), &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: role.Rules,
	})).To(Succeed())
	g.Expect(admin.Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindClusterRole, Name: name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
	})).To(Succeed())
}

// A marker that loses its namespace= would put the rule back in the ClusterRole
// and, through hack/sync-operator.sh, back in the operator. Add to this list only
// a kind that is itself cluster-scoped.
func TestClusterRoleHoldsOnlyClusterScopedKinds(t *testing.T) {
	g := NewWithT(t)
	clusterRole, role := readManagerRoles(t)
	var resources []string
	for _, rule := range clusterRole.Rules {
		resources = append(resources, rule.Resources...)
	}
	g.Expect(resources).To(ConsistOf("tokenreviews", "subjectaccessreviews"))
	g.Expect(role.Rules).NotTo(BeEmpty())
}

// createFixtures creates one of everything the controllers act on in ns, all
// named ownNSFixture but the orphan. Bedrock is not probed, so the Gateway is
// Ready without a verification Job having to run.
func createFixtures(t *testing.T, admin client.Client, ns string) {
	t.Helper()
	secret, gateway := newBedrockGatewayFixture(ownNSFixture, ownNSFixture)
	for _, obj := range []client.Object{
		secret,
		gateway,
		&konveyoriov1alpha1.SkillCard{Spec: konveyoriov1alpha1.SkillCardSpec{Image: testSkillImage}},
		&konveyoriov1alpha1.SkillCollection{Spec: konveyoriov1alpha1.SkillCollectionSpec{Image: testSkillImage}},
		&konveyoriov1alpha1.Agent{Spec: konveyoriov1alpha1.AgentSpec{Image: testAgentImage}},
		&konveyoriov1alpha1.AgentRun{
			Spec: konveyoriov1alpha1.AgentRunSpec{AgentRef: ownNSFixture, Gateway: ownNSFixture},
		},
		&konveyoriov1alpha1.AgentWorkflow{Spec: konveyoriov1alpha1.AgentWorkflowSpec{
			Stages: []konveyoriov1alpha1.AgentWorkflowStage{{
				Name: ownNSFixture, AgentRef: ownNSFixture, Instructions: "Do it.",
			}},
		}},
		&konveyoriov1alpha1.AgentWorkflowRun{
			Spec: konveyoriov1alpha1.AgentWorkflowRunSpec{WorkflowRef: ownNSFixture, Gateway: ownNSFixture},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: orphan, Labels: map[string]string{
				labelManagedBy: managedByLabel,
				labelAgentRun:  orphan,
			}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: testAgentImage}}},
		},
	} {
		obj.SetNamespace(ns)
		if obj.GetName() == "" {
			obj.SetName(ownNSFixture)
		}
		if err := admin.Create(t.Context(), obj); err != nil {
			t.Fatalf("creating %T: %v", obj, err)
		}
	}
}

// expectServed waits for every controller to have acted on the fixtures in ns.
func expectServed(t *testing.T, admin client.Client, ns string) {
	t.Helper()
	get := func(g Gomega, name string, obj client.Object) {
		g.Expect(admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: name}, obj)).To(Succeed(), "%T", obj)
	}
	NewWithT(t).Eventually(func(g Gomega) {
		g.Expect(fixtureReasons(g, t, admin, ns)).To(And(
			HaveLen(5),
			HaveKeyWithValue("Gateway", reasonVerificationSkipped),
			HaveKeyWithValue("SkillCollection", "Enumerating"),
		))

		// The credential Secret and the Sandbox.
		var run konveyoriov1alpha1.AgentRun
		get(g, ownNSFixture, &run)
		g.Expect(run.Status.SandboxName).NotTo(BeEmpty(), "conditions: %v", run.Status.Conditions)
		g.Expect(run.Status.SecretKeyRef).NotTo(BeNil())
		var secret corev1.Secret
		get(g, run.Status.SecretKeyRef.Name, &secret)
		g.Expect(secret.Data).To(HaveKey("secret-key"))

		// The stage's own AgentRun.
		var workflowRun konveyoriov1alpha1.AgentWorkflowRun
		get(g, ownNSFixture, &workflowRun)
		g.Expect(workflowRun.Status.Stages).To(HaveLen(1), "conditions: %v", workflowRun.Status.Conditions)
		get(g, workflowRun.Status.Stages[0].AgentRunName, &konveyoriov1alpha1.AgentRun{})

		// The enumerator's identity. Creating a Role is also subject to the API
		// server's escalation check, so this fails if the manager ever stops
		// holding what that Role grants.
		for _, obj := range []client.Object{&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{}} {
			get(g, defaultEnumerationServiceAccount, obj)
		}

		g.Expect(apierrors.IsNotFound(admin.Get(t.Context(),
			client.ObjectKey{Namespace: ns, Name: orphan}, &corev1.Pod{}))).To(BeTrue(), "the orphan should be swept")
	}).WithTimeout(30 * time.Second).Should(Succeed())
}

// expectIgnored checks that nothing in ns was given a status, created or swept.
func expectIgnored(t *testing.T, admin client.Client, ns string) {
	t.Helper()
	g := NewWithT(t)
	g.Expect(fixtureReasons(g, t, admin, ns)).To(BeEmpty())

	var runs konveyoriov1alpha1.AgentRunList
	g.Expect(admin.List(t.Context(), &runs, client.InNamespace(ns))).To(Succeed())
	g.Expect(runs.Items).To(HaveLen(1), "the workflow run should not have started a stage")
	g.Expect(runs.Items[0].Status).To(BeZero())
	var workflowRun konveyoriov1alpha1.AgentWorkflowRun
	g.Expect(admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: ownNSFixture}, &workflowRun)).To(Succeed())
	g.Expect(workflowRun.Status).To(BeZero())

	var secrets corev1.SecretList
	g.Expect(admin.List(t.Context(), &secrets, client.InNamespace(ns))).To(Succeed())
	g.Expect(secrets.Items).To(HaveLen(1), "only the Gateway's credential")
	var roles rbacv1.RoleList
	g.Expect(admin.List(t.Context(), &roles, client.InNamespace(ns))).To(Succeed())
	g.Expect(roles.Items).To(BeEmpty())
	g.Expect(admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: orphan}, &corev1.Pod{})).To(Succeed())
}

// fixtureReasons returns the Ready reason of each fixture in ns that has one.
// The run kinds report a phase rather than Ready, so they are not among them.
func fixtureReasons(g Gomega, t *testing.T, admin client.Client, ns string) map[string]string {
	var gateway konveyoriov1alpha1.Gateway
	var card konveyoriov1alpha1.SkillCard
	var collection konveyoriov1alpha1.SkillCollection
	var agent konveyoriov1alpha1.Agent
	var workflow konveyoriov1alpha1.AgentWorkflow
	for _, obj := range []client.Object{&gateway, &card, &collection, &agent, &workflow} {
		g.Expect(admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: ownNSFixture}, obj)).To(Succeed(), "%T", obj)
	}
	reasons := map[string]string{}
	for kind, conditions := range map[string][]metav1.Condition{
		"Gateway":         gateway.Status.Conditions,
		"SkillCard":       card.Status.Conditions,
		"SkillCollection": collection.Status.Conditions,
		"Agent":           agent.Status.Conditions,
		"AgentWorkflow":   workflow.Status.Conditions,
	} {
		if ready := meta.FindStatusCondition(conditions, ConditionTypeReady); ready != nil {
			reasons[kind] = ready.Reason
		}
	}
	return reasons
}
