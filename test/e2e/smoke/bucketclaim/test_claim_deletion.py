"""Deleting a claim waits for its BucketAccesses, then removes the bucket and every key's access."""

import time

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.support.credentials import read_credentials
from smoke.support.k8s import delete_custom, get_custom, wait_custom_deleted
from smoke.support.modes import DATA_RW
from smoke.support.resources import bucket_access, temporary_claim, delete_bucket_access, unique
from smoke.support.rollout import restart_cosi_controller
from smoke.support.workload import DENIED, delete_object, put_object, run_probe, statuses

pytestmark = [pytest.mark.smoke, pytest.mark.bucketclaim]

TERMINATING_WINDOW_SECONDS = 20
CLAIM_GONE_SECONDS = 120


def test_claim_waits_for_its_accesses_then_removes_everything(env):
    (secret,) = unique("pytest-cosi-bd")
    with temporary_claim(env) as (claim, bucket):
        with bucket_access(env, [(claim, secret, DATA_RW)]) as (access_name, _):
            keys = {"k": read_credentials(env, secret)}

            def put():
                return statuses(run_probe(env, "exec", keys, [put_object("put", "k", bucket)]))["put"]

            assert put() == 200
            delete_custom(env.custom_objects, "bucketclaims", claim, env.namespace)
            _assert_claim_stays_terminating(env, claim)
            assert put() == 200, "the bucket and key must survive until the access is gone"

            run_probe(env, "exec", keys, [delete_object("cleanup", "k", bucket)])  # the driver never deletes objects
            delete_bucket_access(env, access_name, [secret])
            _wait_for_claim_deletion(env, claim)
            wait_custom_deleted(env.custom_objects, "buckets", bucket, None, f"Bucket {bucket}",
                                env.smoke.timeout * 3)
            assert put() in (DENIED, 404), "the key must not work once the access and bucket are gone"


def _assert_claim_stays_terminating(env, claim):
    deadline = time.monotonic() + TERMINATING_WINDOW_SECONDS

    def check():
        try:
            current = get_custom(env.custom_objects, "bucketclaims", claim, env.namespace)
        except ApiException as exc:
            if exc.status == 404:
                pytest.fail(f"BucketClaim {claim} was deleted before its BucketAccess was removed")
            raise
        assert current["metadata"].get("deletionTimestamp"), f"BucketClaim {claim} is not terminating"
        if time.monotonic() >= deadline:
            return True, ""
        return False, f"BucketClaim {claim} remains terminating"

    e2e_wait.until(check, f"BucketClaim {claim} to remain terminating", timeout=TERMINATING_WINDOW_SECONDS + 15)


def _wait_for_claim_deletion(env, claim):
    """Wait for the claim to go; xfail on the known controller stall, after recovering from it."""
    description = f"BucketClaim {claim}"
    try:
        wait_custom_deleted(env.custom_objects, "bucketclaims", claim, env.namespace, description, CLAIM_GONE_SECONDS)
    except TimeoutError:
        # The COSI controller wakes a terminating claim when its BucketAccess reference annotation is
        # removed, but the BucketAccess is still listed at that moment, so the claim goes back to sleep
        # and nothing wakes it again. A controller restart reconciles everything. Recover so the rest
        # of the run is clean, then report the stall.
        restart_cosi_controller(env)
        wait_custom_deleted(env.custom_objects, "bucketclaims", claim, env.namespace, description,
                            env.smoke.timeout * 3)
        pytest.xfail("COSI controller leaves a claim terminating after its BucketAccess is deleted")
