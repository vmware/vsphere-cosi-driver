"""Many BucketAccess objects created, restarted over and deleted at once all end up correct."""

import time

import pytest

import e2e_wait
from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.k8s import (
    COSI_GROUP, COSI_VERSION, delete_custom, get_custom, wait_custom_deleted, wait_secret_deleted,
)
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.resources import access_body, temporary_claim
from smoke.bucketaccess.support.rollout import restart_driver
from smoke.bucketaccess.support.workload import DENIED, delete_object, put_object, run_probe, statuses

pytestmark = [pytest.mark.bucketaccess, pytest.mark.lifecycle]

COUNT = 10
SECONDS_PER_ACCESS = 40


def test_concurrent_create_restart_and_delete(env):
    names = [f"pytest-cosi-cc-{index}-{int(time.time()) % 100000}" for index in range(COUNT)]
    secrets = {name: f"{name}-secret" for name in names}
    timeout = max(env.smoke.timeout, SECONDS_PER_ACCESS * COUNT)
    with temporary_claim(env) as (claim, bucket):
        try:
            for name in names:  # all at once, no waiting in between
                env.custom_objects.create_namespaced_custom_object(
                    COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses",
                    access_body(env, name, [(claim, secrets[name], DATA_RW)]))
            restart_driver(env)  # restart while the sidecar is still working through them

            def all_ready():
                pending = [n for n in names
                           if not get_custom(env.custom_objects, "bucketaccesses", n, env.namespace)
                           .get("status", {}).get("readyToUse")]
                return not pending, f"{len(pending)} of {COUNT} not ready"

            e2e_wait.until(all_ready, f"{COUNT} concurrent accesses", timeout=timeout, interval=10)
            keys = {name: read_credentials(env, secrets[name]) for name in names}
            assert len({k["AWS_ACCESS_KEY_ID"] for k in keys.values()}) == COUNT, "every access has its own key"

            result = statuses(run_probe(env, "exec", keys, [
                put_object(f"put-{n}", n, bucket, key=f"cc-{n}") for n in names]))
            run_probe(env, "exec", keys, [delete_object(f"del-{n}", n, bucket, key=f"cc-{n}") for n in names])
            assert all(result[f"put-{n}"] != DENIED for n in names), result
        finally:
            for name in names:
                delete_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
            for name in names:
                wait_custom_deleted(env.custom_objects, "bucketaccesses", name, env.namespace, name, timeout)
                wait_secret_deleted(env.core_v1, secrets[name], env.namespace, secrets[name], env.smoke.timeout)
