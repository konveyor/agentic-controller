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
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// OwnNamespace is the one namespace in which the controller may use Secrets,
// ServiceAccounts, Roles and RoleBindings. Empty means every namespace.
//
// Granted cluster-wide, those four turn "can run a pod next to the controller"
// into cluster-admin: anyone who can edit the controller's namespace can mint
// its ServiceAccount token. Where the controller shares a namespace with the
// workloads it serves, as it does under the operator, they are therefore granted
// by a namespaced Role, and everything that touches them has to stay inside that
// namespace too.
//
// The controller's other kinds are not limited. A Gateway or SkillCollection
// elsewhere is still seen, and says why it cannot proceed.
type OwnNamespace string

// excludes reports whether ns is outside what the controller may use.
func (o OwnNamespace) excludes(ns string) bool {
	return o != "" && string(o) != ns
}

// CacheOptions is the manager's per-kind cache configuration.
//
// Limiting the cache is what makes a namespaced Role enough. An informer for
// every namespace lists cluster-wide, which such a Role forbids, and a
// controller watching that kind then never syncs and takes the manager down.
func CacheOptions(own OwnNamespace) map[client.Object]cache.ByObject {
	byObject := SandboxPodCacheOptions()
	if own == "" {
		return byObject
	}
	for _, obj := range []client.Object{
		&corev1.Secret{},
		&corev1.ServiceAccount{},
		&rbacv1.Role{},
		&rbacv1.RoleBinding{},
	} {
		byObject[obj] = cache.ByObject{
			Namespaces: map[string]cache.Config{string(own): {}},
		}
	}
	return byObject
}
