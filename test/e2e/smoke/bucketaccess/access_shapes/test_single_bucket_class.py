"""A SingleBucket class (the default) allows one claim per BucketAccess; the COSI controller refuses more."""

import time

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess.support.k8s import get_custom
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique

pytestmark = [pytest.mark.bucketaccess, pytest.mark.access_shapes]

NO_PROVISION_WINDOW_SECONDS = 10


def test_access_over_two_claims_is_refused_and_issues_no_key(env):
    secret_1, secret_2 = unique("pytest-cosi-sb", 2)
    with temporary_claim(env) as (claim_1, _), temporary_claim(env) as (claim_2, _):
        try:
            with bucket_access(env, [(claim_1, secret_1, DATA_RW), (claim_2, secret_2, DATA_RW)],
                               wait=False) as (name, _):
                deadline = time.monotonic() + NO_PROVISION_WINDOW_SECONDS

                def remains_refused():
                    access = get_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
                    assert access.get("status", {}).get("readyToUse") is not True, (
                        "a multiple-claim BucketAccess became ready")
                    for secret in (secret_1, secret_2):
                        try:
                            env.core_v1.read_namespaced_secret(secret, env.namespace)
                        except ApiException as exc:
                            if exc.status != 404:
                                raise
                        else:
                            pytest.fail(f"Secret {secret} must not exist")
                    if access.get("status", {}).get("error") or time.monotonic() >= deadline:
                        return True, ""
                    return False, "the refused BucketAccess has not reported an error yet"

                e2e_wait.until(remains_refused, f"BucketAccess {name} to remain refused",
                               timeout=NO_PROVISION_WINDOW_SECONDS + 15, interval=2)
        except ApiException as exc:
            assert exc.status in (400, 422), "refusing at admission is also correct; any other error is not"
