"""A driver restart re-grants existing accesses: keys stay, permissions stay, and weakened policies are repaired."""

import time

import pytest

from smoke.bucketaccess.support.credentials import read_credentials, read_service_credentials
from smoke.bucketaccess.support.modes import DATA_RO, DATA_RW, DATA_WO
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique
from smoke.bucketaccess.support.rollout import restart_driver
from smoke.bucketaccess.support.workload import (
    DENIED, delete_object, get_object, put_object, request, run_probe, statuses,
)

pytestmark = [pytest.mark.bucketaccess, pytest.mark.scenario]

SIDECAR_SETTLE_SECONDS = 30  # let the sidecar re-reconcile the existing accesses after a restart
WEAKENED_POLICY = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject"],"Resource":"*"}]}'


def test_restart_keeps_keys_and_permissions(env):
    secret_rw, secret_ro, secret_wo = unique("pytest-cosi-rg", 3)
    with temporary_claim(env) as (claim, bucket):
        with bucket_access(env, [(claim, secret_rw, DATA_RW)]), bucket_access(env, [(claim, secret_ro, DATA_RO)]), \
                bucket_access(env, [(claim, secret_wo, DATA_WO)]):
            def read_keys():
                return {"rw": read_credentials(env, secret_rw), "ro": read_credentials(env, secret_ro),
                        "wo": read_credentials(env, secret_wo)}

            def what_each_key_can_do(keys):
                return statuses(run_probe(env, "exec", keys, [
                    put_object("rw-put", "rw", bucket), get_object("ro-get", "ro", bucket),
                    put_object("ro-put", "ro", bucket), put_object("wo-put", "wo", bucket),
                    get_object("wo-get", "wo", bucket), delete_object("cleanup", "rw", bucket)]))

            keys_before = read_keys()
            before = what_each_key_can_do(keys_before)
            restart_driver(env)
            time.sleep(SIDECAR_SETTLE_SECONDS)
            keys_after = read_keys()
            after = what_each_key_can_do(keys_after)

    assert keys_before == keys_after, "a repeat grant must keep the issued keys"
    assert before == after
    assert DENIED not in (before["rw-put"], before["ro-get"], before["wo-put"])
    assert before["ro-put"] == DENIED and before["wo-get"] == DENIED


def test_restart_repairs_a_weakened_policy(env):
    """If a user's inline policy changes behind the driver's back, the next grant restores it."""
    (secret,) = unique("pytest-cosi-rp")
    with temporary_claim(env) as (claim, bucket):
        with bucket_access(env, [(claim, secret, DATA_RW)]) as (_, uid):
            keys = {"k": read_credentials(env, secret), "svc": read_service_credentials(env)}
            weaken = {"id": "weaken", "creds": "svc", "service": "iam", "action": "PutUserPolicy",
                      "params": [["UserName", f"ba-{uid}"], ["PolicyName", "cosi-access"],
                                 ["PolicyDocument", WEAKENED_POLICY]]}
            weakened = statuses(run_probe(env, "exec", keys, [
                weaken, {"sleep": 10}, put_object("put-after-weaken", "k", bucket)]))
            restart_driver(env)
            time.sleep(SIDECAR_SETTLE_SECONDS)
            repaired = statuses(run_probe(env, "exec", keys, [
                put_object("put-after-repair", "k", bucket), delete_object("cleanup", "k", bucket)]))

    assert weakened["weaken"] == 200
    assert weakened["put-after-weaken"] == DENIED, "the weakened policy should block writes"
    assert repaired["put-after-repair"] != DENIED, "the driver should have restored the policy"
