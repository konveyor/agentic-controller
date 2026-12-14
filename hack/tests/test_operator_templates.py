"""Check that a value in config/operator/*.yaml.j2 only fills its own fields.

The operator renders these templates with Ansible. Here plain Jinja does it, with
Ansible's settings and the few filters the templates use.
"""

import json
from pathlib import Path
import unittest

from jinja2 import Environment, FileSystemLoader, StrictUndefined, meta
import yaml


TEMPLATES = Path(__file__).resolve().parents[2] / "config/operator"

# From roles/tackle/defaults/main.yml in the operator, with its lookups resolved.
DEFAULTS = {
    "app_name": "tackle",
    "app_namespace": "konveyor-tackle",
    "openshift_cluster": False,
    "agentic_component_name": "agentic-controller",
    "agentic_fqin": "quay.io/konveyor/agentic-controller:latest",
    "agentic_verification_image": "",
    "agentic_container_limits_cpu": "500m",
    "agentic_container_limits_memory": "400Mi",
    "agentic_container_requests_cpu": "10m",
    "agentic_container_requests_memory": "64Mi",
    "agentic_metrics_enabled": True,
    "agentic_metrics_bind_address": ":8443",
    "agentic_memory_log_interval": "30s",
    "agentic_pprof_bind_address": "0",
}


def labels(path, suffix=""):
    return {
        f"{path}.app.kubernetes.io/name": "{agentic_component_name}" + suffix,
        f"{path}.app.kubernetes.io/component": "{agentic_component_name}",
        f"{path}.app.kubernetes.io/part-of": "{app_name}",
    }


def metadata(suffix):
    return {
        "metadata.name": "{agentic_component_name}" + suffix,
        "metadata.namespace": "{app_namespace}",
        **labels("metadata.labels", "-metrics"),
    }


POD = "spec.template.spec"
MANAGER = f"{POD}.containers.0"

# Every field that takes a value, and the string it must hold.
FIELDS = {
    "configmap-metrics-ca.yaml.j2": metadata("-metrics-ca"),
    "deployment.yaml.j2": {
        "metadata.name": "{agentic_component_name}",
        "metadata.namespace": "{app_namespace}",
        **labels("metadata.labels"),
        **labels("spec.selector.matchLabels"),
        **labels("spec.template.metadata.labels"),
        f"{POD}.serviceAccountName": "{agentic_component_name}",
        f"{POD}.volumes.0.secret.secretName": "{agentic_component_name}-metrics-tls",
        f"{MANAGER}.image": "{agentic_fqin}",
        f"{MANAGER}.args.2": "--metrics-bind-address={agentic_metrics_bind_address}",
        f"{MANAGER}.args.4": "--pprof-bind-address={agentic_pprof_bind_address}",
        f"{MANAGER}.args.5": "--memory-log-interval={agentic_memory_log_interval}",
        f"{MANAGER}.env.0.value": "{agentic_fqin}",
        f"{MANAGER}.env.1.value": "{agentic_verification_image}",
        f"{MANAGER}.resources.limits.cpu": "{agentic_container_limits_cpu}",
        f"{MANAGER}.resources.limits.memory": "{agentic_container_limits_memory}",
        f"{MANAGER}.resources.requests.cpu": "{agentic_container_requests_cpu}",
        f"{MANAGER}.resources.requests.memory": "{agentic_container_requests_memory}",
    },
    "secret-metrics-token.yaml.j2": metadata("-metrics-token"),
    "service-metrics.yaml.j2": {
        **metadata("-metrics"),
        **labels("spec.selector"),
        "metadata.annotations.service.beta.openshift.io/serving-cert-secret-name":
            "{agentic_component_name}-metrics-tls",
    },
    "servicemonitor-metrics.yaml.j2": {
        **metadata("-metrics"),
        **labels("spec.selector.matchLabels", "-metrics"),
        "spec.endpoints.0.authorization.credentials.name": "{agentic_component_name}-metrics-token",
        "spec.endpoints.0.tlsConfig.serverName":
            "{agentic_component_name}-metrics.{app_namespace}.svc",
        "spec.endpoints.0.tlsConfig.ca.configMap.name": "{agentic_component_name}-metrics-ca",
    },
}

# One for a quoted scalar, one for a bare scalar or a comment, and one that YAML
# would read as a number.
VALUES = ('x"\nextra: "y', "x\nextra: y", 123)

ENV = Environment(loader=FileSystemLoader(TEMPLATES), trim_blocks=True, undefined=StrictUndefined)
ENV.filters["to_json"] = json.dumps
ENV.filters["bool"] = lambda value: str(value).lower() in ("true", "yes", "on", "1")


def render(template, **values):
    """Return the one object a template renders, as a flat {path: value}."""
    text = ENV.get_template(template).render({**DEFAULTS, **values})
    return dict(leaves(yaml.safe_load(text)))


def leaves(node, path=""):
    if isinstance(node, (dict, list)):
        for key, value in node.items() if isinstance(node, dict) else enumerate(node):
            yield from leaves(value, f"{path}.{key}" if path else str(key))
    else:
        yield path, node


def expected(template, **values):
    return {path: text.format(**{**DEFAULTS, **values}) for path, text in FIELDS[template].items()}


class OperatorTemplateTest(unittest.TestCase):
    maxDiff = None

    def test_every_template_is_checked(self):
        self.assertEqual(set(FIELDS), {path.name for path in TEMPLATES.glob("*.j2")})

    def test_defaults_fill_every_field(self):
        for template in FIELDS:
            with self.subTest(template):
                rendered = render(template)
                self.assertEqual(rendered, {**rendered, **expected(template)})

    def test_value_changes_only_its_own_fields(self):
        for template in FIELDS:
            defaults = render(template)
            source = ENV.parse((TEMPLATES / template).read_text())
            for name in sorted(meta.find_undeclared_variables(source)):
                for value in VALUES:
                    with self.subTest(template, name=name, value=value):
                        self.assertEqual(render(template, **{name: value}),
                                         {**defaults, **expected(template, **{name: value})})

    def test_null_verification_image_is_empty(self):
        # Empty keeps the controller's built-in image; "None" would be an image name.
        rendered = render("deployment.yaml.j2", agentic_verification_image=None)
        self.assertEqual(rendered[f"{MANAGER}.env.1.value"], "")

    def test_certificate_is_required_only_for_openshift_metrics(self):
        for openshift in (True, False):
            for metrics in (True, False):
                with self.subTest(openshift=openshift, metrics=metrics):
                    rendered = render("deployment.yaml.j2", openshift_cluster=openshift,
                                      agentic_metrics_enabled=metrics)
                    self.assertIs(rendered[f"{POD}.volumes.0.secret.optional"],
                                  not (openshift and metrics))


if __name__ == "__main__":
    unittest.main()
