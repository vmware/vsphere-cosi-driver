"""The namespace's ObjectStoreAccessPolicy decides which store a claim may use.

The driver reads the policy named `default` in the claim's namespace when it creates a
bucket and when it grants access to one. It does not read it again to revoke access.
Every test restores the policy before it deletes a claim, because claim and bucket deletion
belong to the bucket provisioning tests.
"""

import time
from contextlib import ExitStack

import pytest

import e2e_wait
from smoke.bucketaccess.support.k8s import (
    COSI_GROUP, COSI_VERSION, POLICY_GROUP, POLICY_NAME, POLICY_PLURAL, POLICY_VERSION, get_custom,
    wait_custom_deleted, wait_ready,
)
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.policy import allowed_stores, get_policy, policy_absent
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique

pytestmark = [pytest.mark.bucketaccess, pytest.mark.isolation]

OTHER_STORE = [{"name": "some-other-store", "namespace": "some-other-namespace"}]
REFUSAL_WINDOW = 12  # seconds a refused access is watched to confirm it never becomes ready


# --- helpers -----------------------------------------------------------------------------------

def _bucket_error(env, claim_name):
    """The error recorded on the Bucket created for a claim, or None if there is no Bucket yet."""
    for bucket in env.custom_objects.list_cluster_custom_object(COSI_GROUP, COSI_VERSION, "buckets")["items"]:
        if bucket.get("spec", {}).get("bucketClaimRef", {}).get("name") == claim_name:
            return (bucket.get("status") or {}).get("error") or {}
    return None


def _wait_claim_refused(env, claim_name, expected_text):
    def refused():
        error = _bucket_error(env, claim_name)
        if error is None:
            return False, "Bucket not created yet"
        return "PermissionDenied" in str(error) and expected_text in str(error), f"bucket error is {error}"

    e2e_wait.until(refused, f"PermissionDenied ({expected_text}) on the claim's Bucket", timeout=env.smoke.timeout)
    status = get_custom(env.custom_objects, "bucketclaims", claim_name, env.namespace).get("status", {})
    assert status.get("readyToUse") is not True


def _assert_access_stays_unready(env, access_name):
    deadline = time.monotonic() + REFUSAL_WINDOW

    def remains_unready():
        status = get_custom(env.custom_objects, "bucketaccesses", access_name, env.namespace).get("status", {})
        assert status.get("accessGranted") is not True and status.get("readyToUse") is not True, (
            f"BucketAccess {access_name} was granted although the policy does not allow the store: {status}")
        if time.monotonic() >= deadline:
            return True, ""
        return False, f"BucketAccess {access_name} remains unready"

    e2e_wait.until(remains_unready, f"BucketAccess {access_name} to remain unready",
                   timeout=REFUSAL_WINDOW + 15, interval=2)


def _wait_access_ready(env, access_name):
    wait_ready(env.custom_objects, "bucketaccesses", access_name, env.namespace,
               f"BucketAccess {access_name}", env.smoke.timeout * 2)


@pytest.fixture(scope="module")
def ready_claim(env, objectstore_access_policy):
    """One claim provisioned under the allowing policy, shared by the tests that only need a bucket."""
    with temporary_claim(env) as (claim_name, bucket):
        yield claim_name, bucket


# --- the policy exists and is used ------------------------------------------------------------

def test_policy_exists_and_lists_the_store_under_test(env, objectstore_access_policy):
    policy = get_policy(env)
    allowed = policy["spec"]["allowedObjectStore"]
    assert {"name": env.smoke.objectstore_name, "namespace": env.smoke.objectstore_namespace} in allowed


def test_claim_is_provisioned_when_the_policy_allows_the_store(env, ready_claim):
    claim_name, bucket = ready_claim
    assert bucket, f"BucketClaim {claim_name} is ready but has no bound Bucket"
    assert _bucket_error(env, claim_name) in (None, {})


def test_access_is_granted_when_the_policy_allows_the_store(env, ready_claim):
    claim_name, _ = ready_claim
    [secret] = unique("pytest-cosi-osap-ok")
    with bucket_access(env, [(claim_name, secret, DATA_RW)]):
        pass  # bucket_access waits for readiness and for the credential Secret


# --- the policy is absent or does not allow the store -----------------------------------------

def test_claim_is_refused_when_the_policy_excludes_the_store(env, objectstore_access_policy):
    with ExitStack() as claim_scope:  # the claim is deleted after the policy is restored
        with allowed_stores(env, OTHER_STORE):
            claim_name, _ = claim_scope.enter_context(temporary_claim(env, wait=False))
            _wait_claim_refused(env, claim_name, "is not allowed")


def test_claim_is_refused_when_the_policy_is_missing(env, objectstore_access_policy):
    with ExitStack() as claim_scope:
        with policy_absent(env):
            claim_name, _ = claim_scope.enter_context(temporary_claim(env, wait=False))
            _wait_claim_refused(env, claim_name, "is missing")


def test_claim_is_provisioned_once_the_missing_policy_is_restored(env, objectstore_access_policy):
    with ExitStack() as claim_scope:
        with policy_absent(env):
            claim_name, _ = claim_scope.enter_context(temporary_claim(env, wait=False))
            _wait_claim_refused(env, claim_name, "is missing")
        wait_ready(env.custom_objects, "bucketclaims", claim_name, env.namespace,
                   f"BucketClaim {claim_name}", env.smoke.timeout * 3)


def test_access_is_refused_when_the_policy_no_longer_allows_the_store(env, ready_claim):
    claim_name, _ = ready_claim
    [secret] = unique("pytest-cosi-osap-no")
    with allowed_stores(env, OTHER_STORE):
        with bucket_access(env, [(claim_name, secret, DATA_RW)], wait=False) as (access_name, _):
            _assert_access_stays_unready(env, access_name)


def test_access_is_refused_when_the_policy_is_missing(env, ready_claim):
    claim_name, _ = ready_claim
    [secret] = unique("pytest-cosi-osap-gone")
    with policy_absent(env):
        with bucket_access(env, [(claim_name, secret, DATA_RW)], wait=False) as (access_name, _):
            _assert_access_stays_unready(env, access_name)


def test_refused_access_is_granted_after_the_policy_is_restored(env, ready_claim):
    claim_name, _ = ready_claim
    [secret] = unique("pytest-cosi-osap-retry")
    with allowed_stores(env, OTHER_STORE):
        with bucket_access(env, [(claim_name, secret, DATA_RW)], wait=False) as (access_name, _):
            _assert_access_stays_unready(env, access_name)
            env.custom_objects.patch_namespaced_custom_object(  # restore inside the block, then expect a grant
                POLICY_GROUP, POLICY_VERSION, env.namespace, POLICY_PLURAL, POLICY_NAME,
                {"spec": {"allowedObjectStore": [{
                    "name": env.smoke.objectstore_name, "namespace": env.smoke.objectstore_namespace}]}})
            _wait_access_ready(env, access_name)


# --- removing the policy later does not strand existing resources -----------------------------

def test_existing_access_can_be_revoked_after_the_policy_is_removed(env, ready_claim):
    claim_name, _ = ready_claim
    [secret] = unique("pytest-cosi-osap-revoke")
    with bucket_access(env, [(claim_name, secret, DATA_RW)]) as (access_name, _):
        with policy_absent(env):
            env.custom_objects.delete_namespaced_custom_object(
                COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", access_name)
            wait_custom_deleted(env.custom_objects, "bucketaccesses", access_name, env.namespace,
                                f"BucketAccess {access_name}", env.smoke.timeout * 2)
