"""Rules of the Terraform module that nobody should loosen by accident."""

import pathlib
import re
import unittest

MAIN = (pathlib.Path(__file__).parent / "main.tf").read_text()


def block(kind, name):
    return re.search(rf'^resource "{kind}" "{name}" {{\n(.*?)^}}', MAIN, re.M | re.S).group(1)


class Module(unittest.TestCase):
    def test_attempt_vms_have_no_account(self):
        self.assertNotIn("service_account", block("google_compute_instance_template", "vm"))

    def test_the_runner_cannot_use_an_account(self):
        users = re.findall(r'^resource "\w+" "(\w+)" {\n(?:(?!^}).*\n)*?.*serviceAccountUser', MAIN, re.M)
        self.assertEqual(users, ["starter"])

    def test_nothing_is_open_to_the_internet(self):
        rules = re.findall(r'^resource "google_compute_firewall" "\w+" {\n(.*?)^}', MAIN, re.M | re.S)
        incoming = [r for r in rules if "INGRESS" in r]
        self.assertEqual(len(incoming), 1)
        self.assertIn("source_tags", incoming[0])
        self.assertNotIn("source_ranges", incoming[0])

    def test_changes_to_vms_are_limited_to_names(self):
        for name in ("runner_vms", "runner_leave", "starter_vms"):
            self.assertIn("resource.name.startsWith", block("google_project_iam_member", name))
        verbs = re.findall(r'"compute\.\w+\.(\w+)"', block("google_project_iam_custom_role", "look"))
        self.assertTrue(verbs)
        self.assertLessEqual(set(verbs), {"get", "list", "useReadOnly"})

    def test_no_broad_roles(self):
        allowed = {"roles/secretmanager.secretAccessor", "roles/secretmanager.viewer",
                   "roles/storage.objectUser", "roles/iam.serviceAccountUser"}
        self.assertLessEqual(set(re.findall(r'"(roles/[^"]+)"', MAIN)), allowed)

    def test_runners_end(self):
        runner = block("google_compute_instance_template", "runner")
        self.assertIn("max_run_duration", runner)
        self.assertRegex(runner, r'instance_termination_action *= "DELETE"')


if __name__ == "__main__":
    unittest.main()
