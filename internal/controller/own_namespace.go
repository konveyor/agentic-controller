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
	"net/http"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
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
// forever: it logs "Failed to watch ... forbidden", reconciles nothing and does
// not exit, and only CachesSynced tells it from a working one. Serving every
// namespace therefore takes config/all-namespaces as well as an empty namespace
// here.
func CacheOptions(namespace string) cache.Options {
	// Entries here that name no namespaces of their own take the default ones.
	opts := cache.Options{ByObject: SandboxPodCacheOptions()}
	if namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	}
	return opts
}

// cacheSyncCheckTimeout bounds one readiness check. It has to stay under the
// kubelet's probe timeout, which is one second unless the manifest sets it.
const cacheSyncCheckTimeout = 500 * time.Millisecond

// CachesSynced is a readiness check that fails while any running watch has yet
// to finish its first list, as one the RBAC forbids never does.
//
// It does not wait for leadership. A standby starts the manager's caches too,
// and the watches it has not started are not counted, so it is ready as soon as
// those caches are. A rolling update depends on that: the old pod keeps the
// lease until the new one is ready.
//
// This belongs on readiness only. Restarting the pod would not grant it
// anything, so as a liveness check it would only add a crash loop.
func CachesSynced(c cache.Cache) healthz.Checker {
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), cacheSyncCheckTimeout)
		defer cancel()
		if !c.WaitForCacheSync(ctx) {
			return errors.New("caches have not synced")
		}
		return nil
	}
}
