"""Runs the keeper from template.yaml against stand-ins for AWS."""

import datetime
import json
import os
import pathlib
import re
import sys
import textwrap
import time
import types
import unittest
from unittest import mock

TEMPLATE = (pathlib.Path(__file__).parent / "template.yaml").read_text()
SOURCE = textwrap.dedent(re.search(r"ZipFile: \|\n((?: {10}.*\n|\n)+)", TEMPLATE).group(1))


class Cloud:
    def __init__(self):
        self.vms, self.tasks, self.files, self.calls = {}, {}, {}, []
        self.refuse_task = False

    def client(self, name):
        return self

    def get_paginator(self, name):
        return types.SimpleNamespace(paginate=lambda **kw: [getattr(self, name)(**kw)])

    def vm(self, name, expires, state="running", stack="mine"):
        self.vms[name] = {"InstanceId": name, "State": {"Name": state}, "Tags": [
            {"Key": "sandspec-stack", "Value": stack}, {"Key": "simbox-expires", "Value": str(int(expires))}]}

    def task(self, run, age=0, desired="RUNNING", last="RUNNING"):
        created = datetime.datetime.fromtimestamp(time.time() - age, datetime.timezone.utc)
        self.tasks["arn/" + run] = {"taskArn": "arn/" + run, "startedBy": run, "createdAt": created, "desired": desired, "lastStatus": last}

    def describe_instances(self, Filters):
        self.calls.append("vms")
        want = {f["Name"]: f["Values"] for f in Filters}
        found = [v for v in self.vms.values() if v["State"]["Name"] in want["instance-state-name"]
                 and {"Key": "sandspec-stack", "Value": want["tag:sandspec-stack"][0]} in v["Tags"]]
        return {"Reservations": [{"Instances": found}]}

    def terminate_instances(self, InstanceIds):
        for i in InstanceIds:
            del self.vms[i]

    def list_tasks(self, cluster, desiredStatus):
        self.calls.append("tasks")
        return {"taskArns": [a for a, t in self.tasks.items() if t["desired"] == desiredStatus]}

    def describe_tasks(self, cluster, tasks):
        return {"tasks": [self.tasks[a] for a in tasks]}

    def stop_task(self, cluster, task, reason):
        self.tasks[task].update(desired="STOPPED", lastStatus="STOPPED", stoppedReason=reason)

    def put_object(self, Bucket, Key, Body, IfNoneMatch):
        if Key in self.files:
            raise RuntimeError("PreconditionFailed")
        self.files[Key] = Body

    def run_task(self, **kw):
        self.started = kw
        return {"tasks": [], "failures": ["no capacity"]} if self.refuse_task else {"tasks": [{}]}


class Keeper(unittest.TestCase):
    def setUp(self):
        self.cloud = Cloud()
        env = {"STACK": "mine", "CLUSTER": "c", "RUNNER": "r:1", "SUBNET": "s", "GROUP": "g", "BUCKET": "b",
               "REPOSITORIES": "acme/shop,Acme/Other", "MAX_HOURS": "12"}
        for p in (mock.patch.dict(os.environ, env), mock.patch.dict(sys.modules, boto3=self.cloud), mock.patch("builtins.print")):
            p.start()
            self.addCleanup(p.stop)
        self.code = {}
        exec(SOURCE, self.code)
        self.ask = lambda **event: self.code["handler"](event, None)

    def test_start(self):
        job = {"id": "shop-1", "repository": "ACME/shop"}
        self.assertEqual(self.ask(action="start", job=job), {"run": "shop-1"})
        self.assertEqual(json.loads(self.cloud.files["runs/shop-1/job.json"]), job)
        kw = self.cloud.started
        self.assertEqual(kw["startedBy"], "shop-1")
        self.assertEqual(kw["overrides"], {"containerOverrides": [{"name": "runner", "environment": [{"name": "SANDSPEC_RUN", "value": "shop-1"}]}]})
        with self.assertRaisesRegex(RuntimeError, "Precondition"):
            self.ask(action="start", job=job)

    def test_start_refuses(self):
        for job in ({"id": "a", "repository": "evil/shop"}, {"id": "../a", "repository": "acme/shop"}, {"id": "a"}, {"repository": "acme/shop"}):
            with self.assertRaises(ValueError):
                self.ask(action="start", job=job)
        self.assertEqual(self.cloud.files, {})
        self.cloud.refuse_task = True
        with self.assertRaisesRegex(RuntimeError, "no capacity"):
            self.ask(action="start", job={"id": "a", "repository": "acme/shop"})

    def test_clean_without_a_runner(self):
        self.cloud.vm("a", time.time() + 3000)
        self.cloud.vm("other", 0, stack="theirs")
        self.ask()
        self.assertEqual(list(self.cloud.vms), ["other"])
        self.assertEqual(self.cloud.calls, ["vms", "tasks"], "VMs have to be listed before runners")

    def test_clean_beside_a_runner(self):
        self.cloud.task("shop-1")
        self.cloud.vm("young", time.time() + 3000)
        self.cloud.vm("just-over", time.time() - 60)
        self.cloud.vm("old", time.time() - 600)
        self.cloud.vm("off", time.time() - 600, state="stopped")
        self.ask(action="clean")
        self.assertEqual(sorted(self.cloud.vms), ["just-over", "young"])

    def test_clean_stops_old_runners(self):
        self.cloud.task("old", age=13.5 * 3600)
        self.cloud.task("young", age=12.5 * 3600)
        self.ask()
        self.assertEqual([t["desired"] for t in self.cloud.tasks.values()], ["STOPPED", "RUNNING"])

    def test_stop_and_list(self):
        self.cloud.task("a")
        self.cloud.task("b")
        self.assertEqual(self.ask(action="stop", run="a"), {"stopped": 1})
        self.assertEqual(self.ask(action="stop", run="a"), {"stopped": 0})
        self.assertEqual({r["run"]: r["state"] for r in self.ask(action="list")["runs"]}, {"a": "STOPPED", "b": "RUNNING"})

    def test_stack_events(self):
        event = {"ResponseURL": "https://example.com/r", "StackId": "s", "RequestId": "r", "LogicalResourceId": "Cleanup"}
        with mock.patch("urllib.request.urlopen") as sent:
            answer = lambda: json.loads(sent.call_args.args[0].data)
            self.cloud.task("a")
            self.cloud.vm("a", time.time() + 3000)
            for kind in ("Create", "Update"):
                self.ask(RequestType=kind, **event)
                self.assertEqual(answer()["Status"], "SUCCESS")
            self.assertEqual(len(self.cloud.vms), 1)
            self.ask(RequestType="Delete", **event)
            self.assertEqual((answer()["Status"], self.cloud.vms, self.cloud.tasks["arn/a"]["desired"]), ("SUCCESS", {}, "STOPPED"))
            self.cloud.vm("b", 0)
            self.cloud.terminate_instances = mock.Mock(side_effect=RuntimeError("denied"))
            self.ask(RequestType="Delete", **event)
            self.assertEqual((answer()["Status"], answer()["Reason"]), ("FAILED", "denied"))


class Template(unittest.TestCase):
    """Rules that nobody should loosen by accident."""

    def resource(self, name):
        return re.search(rf"^  {name}:\n((?:    .*\n|\n)+)", TEMPLATE, re.M).group(1)

    def test_vms_have_no_role(self):
        self.assertNotIn("IamInstanceProfile", TEMPLATE)
        self.assertNotIn("PassRole", self.resource("RunnerRole"))

    def test_nothing_is_open_to_the_internet(self):
        self.assertNotIn("SecurityGroupIngress", self.resource("RunnerGroup"))
        incoming = self.resource("VmGroup").split("SecurityGroupIngress:")[1].split("SecurityGroupEgress:")[0]
        self.assertEqual(incoming.count("- {"), 1)
        self.assertIn("SourceSecurityGroupId: !Ref RunnerGroup", incoming)
        self.assertNotIn("Cidr", incoming)

    def test_no_permission_is_a_wildcard(self):
        for name in ("StartRole", "RunnerRole", "KeeperRole", "UserPolicy"):
            for action in re.findall(r'Action: (\[.*?\]|"[^"]*"|\S+)', self.resource(name)):
                self.assertNotIn("*", action, name)

    def test_only_listing_and_conditions_go_beyond_the_stack(self):
        for name in ("RunnerRole", "KeeperRole"):
            for statement in re.split(r"\n {14}- ", self.resource(name)):
                if 'Resource: "*"' in statement and "Condition:" not in statement:
                    self.assertRegex(statement, r"Action: ec2:DescribeInstances\n")


if __name__ == "__main__":
    unittest.main()
