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
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// CacheOptions is the manager's cache configuration. namespace is the one
// namespace the controller serves; empty means every namespace.
//
// The cache is the only place this has to be decided. Every reconcile starts
// from a watch, and a reconciler works only in the namespace of the object it
// was given, so what the cache leaves out is never acted on.
//
// It also has to agree with the RBAC. The manager's rules are in a namespaced
// Role (config/rbac/role.yaml), and an informer for every namespace lists
// cluster-wide, which a Role cannot permit. The manager then waits for its cache
// forever: it logs "Failed to watch ... forbidden" and reconciles nothing, while
// its health probes still pass. Serving every namespace therefore takes
// config/all-namespaces as well as an empty namespace here.
func CacheOptions(namespace string) cache.Options {
	// Entries here that name no namespaces of their own take the default ones.
	opts := cache.Options{ByObject: SandboxPodCacheOptions()}
	if namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	}
	return opts
}
