"""Opt-in scale check: many BucketAccess objects on one bucket (COSI_SMOKE_SCALE=<count>)."""

import os
import time
import uuid

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.k8s import COSI_GROUP, COSI_VERSION, get_custom, wait_custom_deleted
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.resources import access_body, temporary_claim
from smoke.bucketaccess.support.workload import DENIED, delete_object, put_object, run_probe, statuses

pytestmark = [
    pytest.mark.bucketaccess, pytest.mark.lifecycle,
    pytest.mark.skipif(not os.environ.get("COSI_SMOKE_SCALE"),
                       reason="set COSI_SMOKE_SCALE=<accesses> to run the scale scenario"),
]

SECONDS_PER_ACCESS = 20


def test_many_accesses_on_one_bucket_all_become_ready(env):
    count = int(os.environ["COSI_SMOKE_SCALE"])
    timeout = max(env.smoke.timeout, SECONDS_PER_ACCESS * count)
    names = [f"pytest-cosi-scale-{uuid.uuid4().hex[:8]}" for _ in range(count)]
    secrets = {name: f"{name}-secret" for name in names}
    with temporary_claim(env) as (claim, bucket):
        try:
            started = time.monotonic()
            for name in names:
                env.custom_objects.create_namespaced_custom_object(
                    COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses",
                    access_body(env, name, [(claim, secrets[name], DATA_RW)]))

            def all_ready():
                pending = [name for name in names
                           if not get_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
                           .get("status", {}).get("readyToUse")]
                return not pending, f"{len(pending)} of {count} not ready"

            e2e_wait.until(all_ready, f"{count} accesses", timeout=timeout, interval=10)
            print(f"{count} accesses ready in {time.monotonic() - started:.0f}s")

            sample = [names[0], names[count // 2], names[-1]]
            keys = {name: read_credentials(env, secrets[name]) for name in sample}
            keys_work = statuses(run_probe(env, "exec", keys, [
                put_object(name, name, bucket, key=f"scale-{i}") for i, name in enumerate(sample)]))
            run_probe(env, "exec", keys, [
                delete_object(f"clean-{i}", name, bucket, key=f"scale-{i}") for i, name in enumerate(sample)])
            assert all(status != DENIED for status in keys_work.values()), keys_work
        finally:
            for name in names:
                try:
                    env.custom_objects.delete_namespaced_custom_object(
                        COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", name)
                except ApiException as exc:
                    if exc.status != 404:
                        raise
            for name in names:
                wait_custom_deleted(env.custom_objects, "bucketaccesses", name, env.namespace, name, timeout)
