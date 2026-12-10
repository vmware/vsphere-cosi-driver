"""A SingleBucket class (the default) allows one claim per BucketAccess; the COSI controller refuses more."""

import time

import pytest
from kubernetes.client.rest import ApiException

from smoke.bucketaccess.support.k8s import get_custom
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique

pytestmark = [pytest.mark.bucketaccess, pytest.mark.access_shapes]


def test_access_over_two_claims_is_refused_and_issues_no_key(env):
    secret_1, secret_2 = unique("pytest-cosi-sb", 2)
    with temporary_claim(env) as (claim_1, _), temporary_claim(env) as (claim_2, _):
        try:
            with bucket_access(env, [(claim_1, secret_1, DATA_RW), (claim_2, secret_2, DATA_RW)],
                               wait=False) as (name, _):
                time.sleep(10)  # give the controller time to act; it must not provision anything
                access = get_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
                assert access.get("status", {}).get("readyToUse") is not True
                for secret in (secret_1, secret_2):
                    with pytest.raises(ApiException) as missing:
                        env.core_v1.read_namespaced_secret(secret, env.namespace)
                    assert missing.value.status == 404, f"Secret {secret} must not exist"
        except ApiException as exc:
            assert exc.status in (400, 422), "refusing at admission is also correct; any other error is not"
