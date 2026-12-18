"""Check what the operator sync renders, and that it preserves sync history.

The history tests run the workflow's Bash steps against local Git.
"""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[2]
WORKFLOW = yaml.safe_load((ROOT / ".github/workflows/sync-operator.yml").read_text())
STEPS = {step["name"]: step["run"] for step in WORKFLOW["jobs"]["sync"]["steps"] if "run" in step}
SYNC_BRANCH = "sync/agentic-controller"
SYNC_FILES = ("helm/templates/crds/test.yaml", "helm/templates/rbac/test.yaml",
              "roles/tackle/templates/agentic/test.yaml.j2", "bundle/test.yaml")


class OperatorSyncTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.env = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1",
                        GIT_AUTHOR_NAME="Test Author", GIT_AUTHOR_EMAIL="test@example.com",
                        GIT_COMMITTER_NAME="Test Author", GIT_COMMITTER_EMAIL="test@example.com",
                        BASE="main", HEAD=SYNC_BRANCH, SRC_SHA="a" * 40,
                        GITHUB_OUTPUT=str(self.root / "output"))
        self.remote = self.root / "remote.git"
        self.git(self.root, "init", "--bare", "--initial-branch=main", str(self.remote))
        self.operator = self.clone("operator")
        for name in SYNC_FILES:
            self.stage(self.operator, str(Path(name).parent / ".gitkeep"), "")
        self.commit(self.operator, "shared.txt", "initial\n")
        self.git(self.operator, "push", "origin", "main")
        self.step("Prepare operator sync branch", self.operator)
        self.assertTrue(self.render(self.operator, "first render\n"))
        self.step("Push sync commit", self.operator)

    def git(self, checkout, *args):
        result = subprocess.run(["git", *args], cwd=checkout, env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        self.assertEqual(result.returncode, 0, f"git {' '.join(args)}\n{result.stdout}")
        return result.stdout.strip()

    def clone(self, name):
        checkout = self.root / name
        self.git(self.root, "clone", str(self.remote), str(checkout))
        return checkout

    def stage(self, checkout, name, contents):
        (checkout / name).parent.mkdir(parents=True, exist_ok=True)
        (checkout / name).write_text(contents)
        self.git(checkout, "add", name)

    def render(self, checkout, contents):
        for name in SYNC_FILES:
            (checkout / name).write_text(contents)
        output = Path(self.env["GITHUB_OUTPUT"])
        output.write_text("")
        self.step("Stage and detect config changes", checkout)
        return output.read_text().strip() == "changed=true"

    def commit(self, checkout, name, contents):
        self.stage(checkout, name, contents)
        self.git(checkout, "commit", "-s", "-m", f"Update {name}")
        return self.git(checkout, "rev-parse", "HEAD")

    def step(self, name, checkout, success=True):
        result = subprocess.run(["bash", "-c", STEPS[name]], cwd=checkout, env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        self.assertEqual(result.returncode == 0, success, result.stdout)

    def test_sync_preserves_manual_and_base_commits(self):
        manual = self.commit(self.operator, "integration.txt", "manual integration\n")
        self.git(self.operator, "push", "origin", SYNC_BRANCH)
        base = self.clone("base")
        base_commit = self.commit(base, "base.txt", "operator update\n")
        self.git(base, "push", "origin", "main")

        sync = self.clone("sync")
        self.step("Prepare operator sync branch", sync)
        self.assertTrue(self.render(sync, "second render\n"))
        self.step("Push sync commit", sync)

        self.assertEqual((sync / "integration.txt").read_text(), "manual integration\n")
        self.assertEqual((sync / "base.txt").read_text(), "operator update\n")
        for commit in (manual, base_commit):
            self.git(self.remote, "merge-base", "--is-ancestor", commit, SYNC_BRANCH)

    def test_no_manifest_change_leaves_base_merge_local(self):
        previous = self.git(self.remote, "rev-parse", SYNC_BRANCH)
        base = self.clone("base")
        base_commit = self.commit(base, "base.txt", "operator update\n")
        self.git(base, "push", "origin", "main")

        sync = self.clone("sync")
        self.step("Prepare operator sync branch", sync)
        self.git(sync, "merge-base", "--is-ancestor", base_commit, "HEAD")
        self.assertFalse(self.render(sync, "first render\n"))
        self.assertEqual(self.git(self.remote, "rev-parse", SYNC_BRANCH), previous)

    def test_concurrent_push_preserves_remote_commit(self):
        sync = self.clone("sync")
        self.step("Prepare operator sync branch", sync)
        manual = self.commit(self.operator, "integration.txt", "concurrent fix\n")
        self.git(self.operator, "push", "origin", SYNC_BRANCH)

        self.assertTrue(self.render(sync, "second render\n"))
        self.step("Push sync commit", sync, success=False)
        self.assertEqual(self.git(self.remote, "rev-parse", SYNC_BRANCH), manual)

    def test_merge_conflict_leaves_remote_unchanged(self):
        manual = self.commit(self.operator, "shared.txt", "integration change\n")
        self.git(self.operator, "push", "origin", SYNC_BRANCH)
        base = self.clone("base")
        self.commit(base, "shared.txt", "conflicting base change\n")
        self.git(base, "push", "origin", "main")

        self.step("Prepare operator sync branch", self.clone("sync"), success=False)
        self.assertEqual(self.git(self.remote, "rev-parse", SYNC_BRANCH), manual)


class OperatorRenderTest(unittest.TestCase):
    """Run hack/sync-operator.sh into an empty operator checkout."""

    # Cluster-scoped kinds, which no Role can grant. Everything else belongs in
    # the operand's namespace.
    CLUSTER_SCOPED = {"tokenreviews", "subjectaccessreviews"}

    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temp.cleanup)
        cls.operator = Path(temp.name)
        for name in ("helm", "roles/tackle"):
            (cls.operator / name).mkdir(parents=True)
        subprocess.run(["bash", str(ROOT / "hack/sync-operator.sh"), str(cls.operator)],
                       check=True, stdout=subprocess.DEVNULL)

    def rbac(self, name):
        # safe_load rejects a file holding more than one document.
        return yaml.safe_load((self.operator / "helm/templates/rbac" / name).read_text())

    def test_each_file_holds_the_renamed_object(self):
        for name, kind, object_name in (
            ("agentic_cluster_role.yaml", "ClusterRole", "agentic-controller-manager-role"),
            ("agentic_role.yaml", "Role", "agentic-controller-role"),
            ("agentic_role_binding.yaml", "RoleBinding", "agentic-controller-rolebinding"),
            ("agentic_leader_election_role.yaml", "Role", "agentic-controller-leader-election-role"),
            ("agentic_metrics_reader_role.yaml", "ClusterRole", "agentic-controller-metrics-reader"),
        ):
            with self.subTest(name):
                obj = self.rbac(name)
                self.assertEqual(obj["kind"], kind)
                # Nothing else: a namespace would pin the install namespace.
                self.assertEqual(obj["metadata"], {"name": object_name})

    def test_rules_match_the_source(self):
        source = {obj["kind"]: obj["rules"] for obj in
                  yaml.safe_load_all((ROOT / "config/rbac/role.yaml").read_text())}
        self.assertEqual(self.rbac("agentic_cluster_role.yaml")["rules"], source["ClusterRole"])
        self.assertEqual(self.rbac("agentic_role.yaml")["rules"], source["Role"])

    def test_cluster_roles_hold_only_cluster_scoped_kinds(self):
        for path in (self.operator / "helm/templates/rbac").glob("*.yaml"):
            obj = yaml.safe_load(path.read_text())
            if obj["kind"] != "ClusterRole":
                continue
            with self.subTest(path.name):
                granted = {r for rule in obj["rules"] for r in rule.get("resources", [])}
                self.assertLessEqual(granted, self.CLUSTER_SCOPED)

    def test_binding_connects_the_role_to_the_operand_account(self):
        binding = self.rbac("agentic_role_binding.yaml")
        self.assertEqual(binding["roleRef"]["kind"], "Role")
        self.assertEqual(binding["roleRef"]["name"], self.rbac("agentic_role.yaml")["metadata"]["name"])
        self.assertEqual(binding["subjects"], [{"kind": "ServiceAccount", "name": "agentic-controller"}])

    def test_deployment_limits_the_controller_to_its_namespace(self):
        # Without it the Role above is not enough and the pod never gets ready.
        template = (self.operator / "roles/tackle/templates/agentic/deployment.yaml.j2").read_text()
        self.assertRegex(template, r"- name: POD_NAMESPACE\n\s+valueFrom:\n\s+fieldRef:\n"
                                   r"\s+fieldPath: metadata\.namespace\n")


if __name__ == "__main__":
    unittest.main()
