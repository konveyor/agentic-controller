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
	"os"
	"path/filepath"
	"slices"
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

	// ownNSFixture names every object these tests create but the orphan Pod.
	ownNSFixture = "fixture"
)

func TestCacheOptions(t *testing.T) {
	// Keyed by type, because the cache options are keyed by pointer.
	namespacesByKind := func(own OwnNamespace) map[string][]string {
		s := ownNamespaceScheme(t)
		got := map[string][]string{}
		for obj, opts := range CacheOptions(own) {
			gvks, _, err := s.ObjectKinds(obj)
			if err != nil {
				t.Fatal(err)
			}
			namespaces := []string{}
			for ns := range opts.Namespaces {
				namespaces = append(namespaces, ns)
			}
			got[gvks[0].Kind] = namespaces
		}
		return got
	}

	t.Run("unset leaves every kind in every namespace", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(namespacesByKind("")).To(Equal(map[string][]string{"Pod": {}}))
	})
	t.Run("set limits the namespaced kinds and nothing else", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(namespacesByKind(ownNS)).To(Equal(map[string][]string{
			"Pod":              {},
			"Secret":           {ownNS},
			kindServiceAccount: {ownNS},
			kindRole:           {ownNS},
			"RoleBinding":      {ownNS},
		}))
	})
}

// The controllers run here as a user holding exactly what config/rbac/role.yaml
// grants, against an API server that enforces it. That covers what the cache
// options alone cannot: that nothing reaches for these kinds another way.
func TestControllersUnderNamespacedRole(t *testing.T) {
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

	for _, ns := range []string{ownNS, otherNS} {
		g.Expect(admin.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	}
	const user = "agentic-controller"
	grantManagerRoles(t, admin, user)
	controllerUser, err := env.AddUser(envtest.User{Name: user}, nil)
	g.Expect(err).NotTo(HaveOccurred())
	cfg := controllerUser.Config()

	// Why the cache has to be limited: the same user and grants as below, and
	// only the cache differs. The error names whichever controller gave up
	// first, not the kind that was forbidden, because each one waits for the
	// whole cache.
	t.Run("a cluster-wide cache cannot start", func(t *testing.T) {
		g := NewWithT(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		err := newManagerAs(t, cfg, "").Start(ctx)
		g.Expect(err).To(MatchError(ContainSubstring("timed out waiting for cache to be synced")))
		g.Expect(ctx.Err()).NotTo(HaveOccurred(), "the manager should give up by itself")
	})

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	mgr := newManagerAs(t, cfg, ownNS)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("manager stopped with: %v", err)
		}
	})

	t.Run("an AgentRun gets its Secret", func(t *testing.T) {
		g := NewWithT(t)
		createGateway(t, admin, ownNS)
		g.Eventually(readyReason).WithArguments(t, admin, ownNS, &konveyoriov1alpha1.Gateway{}).
			WithTimeout(20 * time.Second).Should(Equal(reasonVerificationSkipped))

		g.Expect(admin.Create(t.Context(), &konveyoriov1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: ownNSFixture, Namespace: ownNS},
			Spec:       konveyoriov1alpha1.AgentSpec{Image: testAgentImage},
		})).To(Succeed())
		g.Expect(admin.Create(t.Context(), &konveyoriov1alpha1.AgentRun{
			ObjectMeta: metav1.ObjectMeta{Name: ownNSFixture, Namespace: ownNS},
			Spec:       konveyoriov1alpha1.AgentRunSpec{AgentRef: ownNSFixture, Gateway: ownNSFixture},
		})).To(Succeed())

		g.Eventually(func(g Gomega) {
			var run konveyoriov1alpha1.AgentRun
			g.Expect(admin.Get(t.Context(), client.ObjectKey{Namespace: ownNS, Name: ownNSFixture}, &run)).To(Succeed())
			g.Expect(run.Status.SandboxName).NotTo(BeEmpty(), "conditions: %v", run.Status.Conditions)
			g.Expect(run.Status.SecretKeyRef).NotTo(BeNil())
			var secret corev1.Secret
			g.Expect(admin.Get(t.Context(),
				client.ObjectKey{Namespace: ownNS, Name: run.Status.SecretKeyRef.Name}, &secret)).To(Succeed())
			g.Expect(secret.Data).To(HaveKey("secret-key"))
		}).WithTimeout(20 * time.Second).Should(Succeed())
	})

	// Creating a Role is also subject to the API server's escalation check, so
	// this fails if the ClusterRole ever stops covering what the Role grants.
	t.Run("a SkillCollection gets its enumerator identity", func(t *testing.T) {
		g := NewWithT(t)
		createCollection(t, admin, ownNS)
		g.Eventually(readyReason).WithArguments(t, admin, ownNS, &konveyoriov1alpha1.SkillCollection{}).
			WithTimeout(20 * time.Second).Should(Equal("Enumerating"))
		for _, obj := range []client.Object{&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{}} {
			g.Expect(admin.Get(t.Context(),
				client.ObjectKey{Namespace: ownNS, Name: defaultEnumerationServiceAccount}, obj)).To(Succeed())
		}
	})

	t.Run("elsewhere a Gateway says it cannot be served", func(t *testing.T) {
		g := NewWithT(t)
		createGateway(t, admin, otherNS)
		g.Eventually(readyReason).WithArguments(t, admin, otherNS, &konveyoriov1alpha1.Gateway{}).
			WithTimeout(20 * time.Second).Should(Equal(reasonNamespaceNotPermitted))
	})

	t.Run("elsewhere a SkillCollection says it cannot be served", func(t *testing.T) {
		g := NewWithT(t)
		createCollection(t, admin, otherNS)
		g.Eventually(readyReason).WithArguments(t, admin, otherNS, &konveyoriov1alpha1.SkillCollection{}).
			WithTimeout(20 * time.Second).Should(Equal(reasonEnumerationFailed))
	})

	// Pods are swept after Secrets, so one that goes away shows the sweep got
	// past a kind it may not list here.
	t.Run("elsewhere the orphan sweep still finishes", func(t *testing.T) {
		g := NewWithT(t)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "orphan", Namespace: otherNS, Labels: map[string]string{
				labelManagedBy: managedByLabel,
				labelAgentRun:  "orphan",
			}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainerName, Image: testAgentImage}}},
		}
		g.Expect(admin.Create(t.Context(), pod)).To(Succeed())
		g.Eventually(func() bool {
			return apierrors.IsNotFound(admin.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{}))
		}).WithTimeout(20 * time.Second).Should(BeTrue())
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

// newManagerAs builds the manager cmd/main.go does, for every controller that
// touches a kind OwnNamespace limits.
func newManagerAs(t *testing.T, cfg *rest.Config, own OwnNamespace) ctrl.Manager {
	t.Helper()
	g := NewWithT(t)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  ownNamespaceScheme(t),
		Cache:   cache.Options{ByObject: CacheOptions(own)},
		Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{
			// The suite registers the same controllers in this process.
			SkipNameValidation: ptr.To(true),
			CacheSyncTimeout:   5 * time.Second,
		},
	})
	g.Expect(err).NotTo(HaveOccurred())

	c, s := mgr.GetClient(), mgr.GetScheme()
	for _, r := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&SkillCollectionReconciler{Client: c, Scheme: s, EnumerationImage: testAgentImage, OwnNamespace: own},
		&GatewayReconciler{Client: c, Scheme: s, OwnNamespace: own},
		&AgentReconciler{Client: c, Scheme: s},
		&AgentRunReconciler{Client: c, Scheme: s, SkillLoaderImage: testAgentImage, OwnNamespace: own},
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
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: managerRoleName},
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
		case "ClusterRole":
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

// A marker that loses its namespace= would put the rule back in the ClusterRole
// and, through hack/sync-operator.sh, back in the operator.
func TestClusterRoleLeavesOutNamespacedKinds(t *testing.T) {
	clusterRole, role := readManagerRoles(t)
	for _, resource := range []string{"secrets", "serviceaccounts", "roles", "rolebindings"} {
		grants := func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.Resources, resource) || slices.Contains(rule.Resources, "*")
		}
		if slices.ContainsFunc(clusterRole.Rules, grants) {
			t.Errorf("%s must be granted by the namespaced Role, not cluster-wide", resource)
		}
		if !slices.ContainsFunc(role.Rules, grants) {
			t.Errorf("%s is missing from the namespaced Role", resource)
		}
	}
}

// createGateway creates a Gateway named ownNSFixture with its credential. Bedrock is
// not probed, so it is Ready without a verification Job having to run.
func createGateway(t *testing.T, admin client.Client, ns string) {
	t.Helper()
	secret, gateway := newBedrockGatewayFixture(ownNSFixture, ownNSFixture)
	for _, obj := range []client.Object{secret, gateway} {
		obj.SetNamespace(ns)
		if err := admin.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
}

func createCollection(t *testing.T, admin client.Client, ns string) {
	t.Helper()
	if err := admin.Create(t.Context(), &konveyoriov1alpha1.SkillCollection{
		ObjectMeta: metav1.ObjectMeta{Name: ownNSFixture, Namespace: ns},
		Spec:       konveyoriov1alpha1.SkillCollectionSpec{Image: testSkillImage},
	}); err != nil {
		t.Fatal(err)
	}
}

// readyReason returns the Ready reason of the object named ownNSFixture in ns.
func readyReason(t *testing.T, admin client.Client, ns string, obj client.Object) string {
	t.Helper()
	if err := admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: ownNSFixture}, obj); err != nil {
		t.Fatal(err)
	}
	var conditions []metav1.Condition
	switch o := obj.(type) {
	case *konveyoriov1alpha1.Gateway:
		conditions = o.Status.Conditions
	case *konveyoriov1alpha1.SkillCollection:
		conditions = o.Status.Conditions
	}
	if ready := meta.FindStatusCondition(conditions, ConditionTypeReady); ready != nil {
		return ready.Reason
	}
	return ""
}
