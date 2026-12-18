#!/usr/bin/env bash
# Install Konveyor, so the rule e2e has a Hub the harness can resolve from.
#
# This clones tackle2-operator and runs its Helm chart rather than applying
# manifests of our own. Hub's deployment, its RBAC and the tackle.konveyor.io
# CRDs are the operator's to define, and a copy here would be a second
# definition to drift.
#
# Environment:
#   OPERATOR_REF    tackle2-operator commit to install (pinned below)
#   HUB_IMAGE       tackle2-hub image the operator deploys (pinned below)
#   KONVEYOR_NS     namespace to install into (default konveyor-tackle)
#   AUTH_REQUIRED   "true" to install with Hub authentication on (default false)
#   TIMEOUT         how long to wait for Hub (default 600s)

set -euo pipefail

# Pinned rather than tracking main, so an unrelated operator change cannot
# break this repo's CI. Bump it deliberately.
OPERATOR_REF="${OPERATOR_REF:-82efe82827189cea69520a9f5d31c170882b802f}"
# The chart deploys tackle2-hub:latest unless told otherwise, so pinning the
# operator alone does not pin Hub: a Hub change can still break this repo's CI
# (tackle2-hub#1190 did, by requiring a CRD the pinned operator lacked). Pin the
# image too, and bump the two together. Pin a release tag, not a digest of a
# main build: quay drops a build within days of its last tag moving off it, and
# main builds are only ever tagged latest. The digest stops the tag moving.
HUB_IMAGE="${HUB_IMAGE:-quay.io/konveyor/tackle2-hub:v0.11.1@sha256:12198ef0fe894c113cb85e4fd58212756f59395e66c699e8b392e8746eb76224}"
KONVEYOR_NS="${KONVEYOR_NS:-konveyor-tackle}"
AUTH_REQUIRED="${AUTH_REQUIRED:-false}"
TIMEOUT="${TIMEOUT:-600s}"

if kubectl -n "${KONVEYOR_NS}" get deployment tackle-hub >/dev/null 2>&1; then
    echo "Konveyor already installed in ${KONVEYOR_NS}"
else
    echo "=== Installing Konveyor from tackle2-operator ${OPERATOR_REF:0:12} ==="
    OPERATOR_DIR=$(mktemp -d)
    trap 'rm -rf "${OPERATOR_DIR}"' EXIT

    git init -q "${OPERATOR_DIR}"
    git -C "${OPERATOR_DIR}" remote add origin https://github.com/konveyor/tackle2-operator.git
    git -C "${OPERATOR_DIR}" fetch -q --depth 1 origin "${OPERATOR_REF}"
    git -C "${OPERATOR_DIR}" checkout -q FETCH_HEAD

    # The chart also ships a synced copy of this repo's konveyor.io CRDs and of
    # the controller's cluster RBAC, under the same names. setup-e2e.sh has
    # already installed the ones under test, and Helm refuses to adopt objects
    # it did not create, so drop the chart's copies.
    rm -f "${OPERATOR_DIR}"/helm/templates/crds/konveyor.io_*.yaml \
        "${OPERATOR_DIR}"/helm/templates/rbac/agentic_*.yaml

    kubectl create namespace "${KONVEYOR_NS}" --dry-run=client -o yaml | kubectl apply -f -
    helm upgrade --install konveyor "${OPERATOR_DIR}/helm" \
        --namespace "${KONVEYOR_NS}" \
        --set images.tackle_hub="${HUB_IMAGE}" \
        --wait --timeout "${TIMEOUT}"

    # The operator reconciles this into Hub and its database. Auth defaults to
    # off because the e2e only resolves an application and tests no tokens;
    # AUTH_REQUIRED=true turns on Hub's built-in OIDC (seeded login admin/admin).
    kubectl -n "${KONVEYOR_NS}" apply -f - <<EOF
apiVersion: tackle.konveyor.io/v1alpha1
kind: Tackle
metadata:
  name: tackle
spec:
  feature_auth_required: "${AUTH_REQUIRED}"
EOF
fi

echo "=== Waiting for Hub ==="
# The Deployment does not exist until the operator has reconciled the CR, so
# wait for it to appear before waiting on its condition.
for _ in $(seq 1 120); do
    kubectl -n "${KONVEYOR_NS}" get deployment tackle-hub >/dev/null 2>&1 && break
    sleep 5
done
kubectl -n "${KONVEYOR_NS}" rollout status deployment/tackle-hub --timeout="${TIMEOUT}"

# Hub serves the agentic API (/hub/agentic/*) by reading konveyor.io resources
# from its own namespace. The operator grants its ServiceAccount access to them
# since konveyor/operator#614 (v0.11.0-alpha.4), but the commit pinned above
# predates that, so grant it here. Without the Role every agentic page in the
# UI 500s with "... is forbidden ... in the namespace ${KONVEYOR_NS}". The
# manifests default to konveyor-tackle; substitute the target namespace (RBAC
# requires it on the ServiceAccount subject, so a plain -n is not enough).
echo "=== Granting Hub access to agentic resources in ${KONVEYOR_NS} ==="
kubectl kustomize "$(dirname "$0")/../config/hub-rbac" \
    | sed "s/konveyor-tackle/${KONVEYOR_NS}/g" \
    | kubectl apply -f -

echo "Hub is at http://tackle-hub.${KONVEYOR_NS}.svc:8080"
