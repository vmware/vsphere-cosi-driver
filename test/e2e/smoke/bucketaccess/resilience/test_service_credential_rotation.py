"""The driver follows the svc-cosi credential: a bad one blocks provisioning, a restored one recovers it."""

import base64
import time

import pytest

from smoke.bucketaccess.support.k8s import get_custom, wait_ready
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique

pytestmark = [pytest.mark.bucketaccess, pytest.mark.resilience]

BLOCKED_CHECK_SECONDS = 25  # how long a claim must stay unready while the credential is wrong
RECOVERY_TIMEOUT = 600


def test_restored_credential_recovers_without_a_restart(env, core_v1):
    name, namespace = env.smoke.service_secret, env.smoke.system_namespace
    original = core_v1.read_namespaced_secret(name, namespace).data
    broken = dict(original, secret=base64.b64encode(b"not-the-real-secret-key").decode())
    (secret,) = unique("pytest-cosi-ro")
    try:
        core_v1.patch_namespaced_secret(name, namespace, {"data": broken})
        with temporary_claim(env, wait=False) as (claim, _):
            time.sleep(BLOCKED_CHECK_SECONDS)
            status = get_custom(env.custom_objects, "bucketclaims", claim, env.namespace).get("status", {})
            assert status.get("readyToUse") is not True, "a claim became ready with a wrong service credential"
            core_v1.patch_namespaced_secret(name, namespace, {"data": original})
            wait_ready(env.custom_objects, "bucketclaims", claim, env.namespace, f"BucketClaim {claim}",
                       RECOVERY_TIMEOUT)
            with bucket_access(env, [(claim, secret, DATA_RW)]):
                pass  # the access provisions too
    finally:
        core_v1.patch_namespaced_secret(name, namespace, {"data": original})
