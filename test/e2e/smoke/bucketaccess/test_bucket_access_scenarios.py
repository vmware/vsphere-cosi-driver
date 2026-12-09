"""BucketAccess scenarios beyond the mode matrix, each driven by a real S3 workload.

Every test creates its own objects and removes them. See README.md for the coverage map.
"""

import os
import time
import uuid

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess import access_matrix as matrix
from smoke.bucketaccess.helpers import (
    DENIED, access, claim, delete_access, read_creds, req, run_probe, secret_names, service_creds,
    statuses, restart_cosi_controller, restart_driver, wait_secret,
)
from smoke.conftest import (
    COSI_GROUP, COSI_VERSION, POLICY_GROUP, POLICY_NAME, POLICY_PLURAL, POLICY_VERSION,
    _delete_custom, _get_custom, _wait_custom_deleted,
)

RW = {"objectData": "ReadWrite"}
RO = {"objectData": "ReadOnly"}
WO = {"objectData": "WriteOnly"}
ALL_RW = {"objectData": "ReadWrite", "objectMetadata": "ReadWrite", "bucketMetadata": "ReadWrite"}
ALL_RO = {"objectData": "ReadOnly", "objectMetadata": "ReadOnly", "bucketMetadata": "ReadOnly"}
OBJECT = "scenario-object"


@pytest.fixture(scope="module")
def multi_access_class(custom_objects, smoke, service_secret):
    """A BucketAccessClass that allows one BucketAccess to span several claims."""
    name = f"pytest-cosi-bac-multi-{uuid.uuid4().hex[:8]}"
    custom_objects.create_cluster_custom_object(COSI_GROUP, COSI_VERSION, "bucketaccessclasses", {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketAccessClass",
        "metadata": {"name": name},
        "spec": {
            "authenticationType": "Key", "driverName": smoke.driver_name,
            "multiBucketAccess": "MultipleBuckets", "parameters": {"objectStore": smoke.objectstore_ref},
        },
    })
    try:
        yield name
    finally:
        _delete_custom(custom_objects, "bucketaccessclasses", name)
        _wait_custom_deleted(custom_objects, "bucketaccessclasses", name, None, f"BucketAccessClass {name}", smoke.timeout)


def _put_get_list(who, bucket):
    return [
        req(f"{who}:{bucket}:put", who, "PUT", f"/{bucket}/{OBJECT}", body="x"),
        req(f"{who}:{bucket}:get", who, "GET", f"/{bucket}/{OBJECT}"),
        req(f"{who}:{bucket}:list", who, "GET", f"/{bucket}", [("list-type", "2")]),
    ]


# --- multi-bucket ---------------------------------------------------------------------

def test_multi_bucket_access_applies_each_buckets_own_modes(scenario_env, multi_access_class):
    """One BucketAccess over two claims: bucket A read-only, bucket B read-write, bucket C not granted."""
    env = scenario_env
    sa, sb = secret_names("pytest-cosi-mb", 2)
    with claim(env) as (ca, bucket_a), claim(env) as (cb, bucket_b), claim(env) as (_, bucket_c):
        with access(env, [(ca, sa, RO), (cb, sb, RW)], access_class=multi_access_class):
            creds = {"a": read_creds(env, sa), "b": read_creds(env, sb)}
            assert creds["a"]["AWS_ACCESS_KEY_ID"] == creds["b"]["AWS_ACCESS_KEY_ID"], \
                "one BucketAccess must use one credential across its buckets"
            seed = [req("seed", "b", "PUT", f"/{bucket_b}/{OBJECT}", body="x")]
            ops = seed + _put_get_list("a", bucket_a) + _put_get_list("a", bucket_b) + _put_get_list("a", bucket_c)
            ops.append(req("cleanup", "b", "DELETE", f"/{bucket_b}/{OBJECT}"))
            got = statuses(run_probe(env, "exec", creds, ops))
    # Bucket A: read-only. Bucket B: read-write. Bucket C: nothing.
    assert got[f"a:{bucket_a}:put"] == DENIED
    assert got[f"a:{bucket_a}:get"] != DENIED and got[f"a:{bucket_a}:list"] != DENIED
    assert got[f"a:{bucket_b}:put"] != DENIED and got[f"a:{bucket_b}:get"] != DENIED
    assert got[f"a:{bucket_b}:list"] != DENIED
    assert {got[f"a:{bucket_c}:{op}"] for op in ("put", "get", "list")} == {DENIED}


@pytest.mark.parametrize("count", [3, 8])
def test_multi_bucket_access_over_many_buckets(scenario_env, multi_access_class, count):
    """The merged policy covers every listed bucket, and only those."""
    env = scenario_env
    secrets = secret_names("pytest-cosi-mn", count)
    from contextlib import ExitStack
    with ExitStack() as stack:
        claims = [stack.enter_context(claim(env)) for _ in range(count)]
        _, outsider = stack.enter_context(claim(env))
        entries = [(c, s, RW) for (c, _), s in zip(claims, secrets)]
        stack.enter_context(access(env, entries, access_class=multi_access_class, timeout=env.smoke.timeout * 2))
        creds = {"k": read_creds(env, secrets[0])}
        ops = []
        for _, bucket in claims:
            ops += [req(f"in:{bucket}", "k", "PUT", f"/{bucket}/{OBJECT}", body="x")]
        ops += [req("out", "k", "PUT", f"/{outsider}/{OBJECT}", body="x")]
        ops += [req(f"clean:{bucket}", "k", "DELETE", f"/{bucket}/{OBJECT}") for _, bucket in claims]
        got = statuses(run_probe(env, "exec", creds, ops))
    assert all(got[f"in:{bucket}"] != DENIED for _, bucket in claims), got
    assert got["out"] == DENIED


def test_single_bucket_class_refuses_an_access_over_two_claims(scenario_env):
    """SingleBucket (the default) allows one claim per BucketAccess; the COSI controller refuses more."""
    env = scenario_env
    s1, s2 = secret_names("pytest-cosi-sb", 2)
    with claim(env) as (c1, _), claim(env) as (c2, _):
        try:
            with access(env, [(c1, s1, RW), (c2, s2, RW)], wait=False) as (name, _):
                time.sleep(20)
                obj = _get_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
                assert obj.get("status", {}).get("readyToUse") is not True
                for secret in (s1, s2):
                    with pytest.raises(ApiException) as missing:
                        env.core_v1.read_namespaced_secret(secret, env.namespace)
                    assert missing.value.status == 404
        except ApiException as exc:
            assert exc.status in (400, 422)  # refused at admission is also correct


# --- revoke, repeat grant, repair ------------------------------------------------------

def test_revoking_one_access_leaves_the_others_and_the_bucket_working(scenario_env):
    env = scenario_env
    sx, sy, sz = secret_names("pytest-cosi-rv", 3)
    with claim(env) as (c, bucket):
        with access(env, [(c, sx, RW)]) as (name_x, _), access(env, [(c, sy, RO)]), access(env, [(c, sz, RW)]):
            creds = {"x": read_creds(env, sx), "y": read_creds(env, sy), "z": read_creds(env, sz)}
            before = statuses(run_probe(env, "exec", creds, [
                req("x-put", "x", "PUT", f"/{bucket}/{OBJECT}", body="x"),
                req("y-get", "y", "GET", f"/{bucket}/{OBJECT}"),
            ]))
            delete_access(env, name_x, [sx])
            after = statuses(run_probe(env, "exec", creds, [
                req("x-put", "x", "PUT", f"/{bucket}/{OBJECT}", body="x"),
                req("x-get", "x", "GET", f"/{bucket}/{OBJECT}"),
                req("y-get", "y", "GET", f"/{bucket}/{OBJECT}"),
                req("y-put", "y", "PUT", f"/{bucket}/{OBJECT}", body="x"),
                req("cleanup", "z", "DELETE", f"/{bucket}/{OBJECT}"),
            ]))
    assert before["x-put"] == 200 and before["y-get"] == 200
    assert after["x-put"] == DENIED and after["x-get"] == DENIED, "a revoked key must stop working"
    assert after["y-get"] == 200, "another access on the same bucket must keep working"
    assert after["y-put"] == DENIED


def test_driver_restart_keeps_keys_and_permissions(scenario_env):
    """Repeat grants after a restart do not rotate keys or change what a key may do."""
    env = scenario_env
    s_rw, s_ro, s_wo = secret_names("pytest-cosi-rg", 3)
    with claim(env) as (c, bucket):
        with access(env, [(c, s_rw, RW)]), access(env, [(c, s_ro, RO)]), access(env, [(c, s_wo, WO)]):
            def probe(creds):
                return statuses(run_probe(env, "exec", creds, [
                    req("rw-put", "rw", "PUT", f"/{bucket}/{OBJECT}", body="x"),
                    req("ro-get", "ro", "GET", f"/{bucket}/{OBJECT}"),
                    req("ro-put", "ro", "PUT", f"/{bucket}/{OBJECT}", body="x"),
                    req("wo-put", "wo", "PUT", f"/{bucket}/{OBJECT}", body="x"),
                    req("wo-get", "wo", "GET", f"/{bucket}/{OBJECT}"),
                    req("cleanup", "rw", "DELETE", f"/{bucket}/{OBJECT}"),
                ]))
            first_creds = {"rw": read_creds(env, s_rw), "ro": read_creds(env, s_ro), "wo": read_creds(env, s_wo)}
            before = probe(first_creds)
            restart_driver(env)
            time.sleep(30)  # let the sidecar re-reconcile the existing accesses
            second_creds = {"rw": read_creds(env, s_rw), "ro": read_creds(env, s_ro), "wo": read_creds(env, s_wo)}
            after = probe(second_creds)
    assert first_creds == second_creds, "a repeat grant must keep the issued keys"
    assert before == after
    assert before["rw-put"] != DENIED and before["ro-get"] != DENIED and before["wo-put"] != DENIED
    assert before["ro-put"] == DENIED and before["wo-get"] == DENIED


def test_driver_repairs_a_weakened_policy_after_restart(scenario_env):
    """If a user's inline policy is changed behind the driver's back, the next grant restores it."""
    env = scenario_env
    (secret,) = secret_names("pytest-cosi-rp")
    weak = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject"],"Resource":"*"}]}'
    with claim(env) as (c, bucket):
        with access(env, [(c, secret, RW)]) as (_, uid):
            creds = {"k": read_creds(env, secret), "svc": service_creds(env)}
            user = f"ba-{uid}"
            weakened = statuses(run_probe(env, "exec", creds, [
                {"id": "weaken", "creds": "svc", "service": "iam", "action": "PutUserPolicy",
                 "params": [["UserName", user], ["PolicyName", "cosi-access"], ["PolicyDocument", weak]]},
                {"sleep": 10},
                req("put-after-weaken", "k", "PUT", f"/{bucket}/{OBJECT}", body="x"),
            ]))
            restart_driver(env)
            time.sleep(30)
            repaired = statuses(run_probe(env, "exec", creds, [
                req("put-after-repair", "k", "PUT", f"/{bucket}/{OBJECT}", body="x"),
                req("cleanup", "k", "DELETE", f"/{bucket}/{OBJECT}"),
            ]))
    assert weakened["weaken"] == 200
    assert weakened["put-after-weaken"] == DENIED, "the weakened policy should block writes"
    assert repaired["put-after-repair"] != DENIED, "the driver should have restored the policy"


# --- OSAP, service credential, bucket delete ------------------------------------------

def test_namespace_whose_policy_excludes_the_store_gets_no_bucket(scenario_env, custom_objects, objectstore_access_policy):
    """With the ObjectStoreAccessPolicy pointing elsewhere, a claim is refused; restoring it recovers."""
    env = scenario_env
    namespace, original = env.namespace, objectstore_access_policy["spec"]["allowedObjectStore"]

    def set_policy(stores):
        custom_objects.patch_namespaced_custom_object(
            POLICY_GROUP, POLICY_VERSION, namespace, POLICY_PLURAL, POLICY_NAME,
            {"spec": {"allowedObjectStore": stores}})

    set_policy([{"name": "some-other-store", "namespace": "some-other-namespace"}])
    try:
        with claim(env, wait=False) as (name, _):
            def refused():
                for bucket in custom_objects.list_cluster_custom_object(COSI_GROUP, COSI_VERSION, "buckets")["items"]:
                    ref = bucket.get("spec", {}).get("bucketClaimRef", {})
                    if ref.get("name") == name:
                        error = (bucket.get("status") or {}).get("error") or {}
                        return "PermissionDenied" in str(error), f"bucket error is {error}"
                return False, "Bucket not created yet"
            e2e_wait.until(refused, "PermissionDenied on the claim's Bucket", timeout=env.smoke.timeout)
            claim_status = _get_custom(custom_objects, "bucketclaims", name, namespace).get("status", {})
            assert claim_status.get("readyToUse") is not True
            set_policy(original)  # deleting the claim must not need the policy, but restore it for the next test
    finally:
        set_policy(original)


def test_driver_picks_up_a_rotated_service_credential(scenario_env, core_v1):
    """A bad svc-cosi credential blocks provisioning; restoring it recovers without a restart."""
    env = scenario_env
    name, namespace = env.smoke.service_secret, env.smoke.system_namespace
    original = core_v1.read_namespaced_secret(name, namespace).data
    secret_key = "secret"
    import base64
    broken = dict(original)
    broken[secret_key] = base64.b64encode(b"not-the-real-secret-key").decode()
    (secret,) = secret_names("pytest-cosi-ro")
    try:
        core_v1.patch_namespaced_secret(name, namespace, {"data": broken})
        with claim(env, wait=False) as (c, _):
            time.sleep(25)
            assert _get_custom(env.custom_objects, "bucketclaims", c, env.namespace).get("status", {}).get("readyToUse") is not True
            core_v1.patch_namespaced_secret(name, namespace, {"data": original})
            from smoke.conftest import _wait_ready
            _wait_ready(env.custom_objects, "bucketclaims", c, env.namespace, f"BucketClaim {c}", 600)
            with access(env, [(c, secret, RW)]):
                pass
    finally:
        core_v1.patch_namespaced_secret(name, namespace, {"data": original})


def test_deleting_a_claim_waits_for_its_accesses_then_removes_everything(scenario_env):
    env = scenario_env
    (secret,) = secret_names("pytest-cosi-bd")
    with claim(env) as (c, bucket):
        with access(env, [(c, secret, RW)]) as (name, _):
            creds = {"k": read_creds(env, secret)}
            put = lambda: statuses(run_probe(env, "exec", creds, [req("put", "k", "PUT", f"/{bucket}/{OBJECT}", body="x")]))["put"]
            assert put() == 200
            _delete_custom(env.custom_objects, "bucketclaims", c, env.namespace)
            time.sleep(20)
            claim_obj = _get_custom(env.custom_objects, "bucketclaims", c, env.namespace)
            assert claim_obj["metadata"].get("deletionTimestamp"), "claim should be terminating"
            assert put() == 200, "the bucket and key must survive until the access is gone"
            run_probe(env, "exec", creds, [req("cleanup", "k", "DELETE", f"/{bucket}/{OBJECT}")])  # driver never deletes objects
            delete_access(env, name, [secret])
            try:
                _wait_custom_deleted(env.custom_objects, "bucketclaims", c, env.namespace, f"BucketClaim {c}", 120)
            except TimeoutError:
                # Observed: the COSI controller does not re-reconcile a terminating claim when the
                # BucketAccess reference annotation is removed, so the claim waits until the
                # controller restarts. Recover so the rest of the run is clean, then report it.
                restart_cosi_controller(env)
                _wait_custom_deleted(env.custom_objects, "bucketclaims", c, env.namespace, f"BucketClaim {c}", env.smoke.timeout * 3)
                pytest.xfail("upstream COSI controller leaves a claim terminating after its BucketAccess is deleted (needs a restart)")
            _wait_custom_deleted(env.custom_objects, "buckets", bucket, None, f"Bucket {bucket}", env.smoke.timeout * 3)
            assert put() in (DENIED, 404), "the key must not work once the access and bucket are gone"


# --- object lifecycle -------------------------------------------------------------------

def test_object_lifecycle_through_keys(scenario_env):
    """Multipart upload, copy, presigned URLs and non-trivial tags work end to end; read-only keys cannot write."""
    env = scenario_env
    s_rw, s_ro = secret_names("pytest-cosi-lc", 2)
    with claim(env) as (c, bucket):
        with access(env, [(c, s_rw, ALL_RW)]), access(env, [(c, s_ro, ALL_RO)]):
            creds = {"rw": read_creds(env, s_rw), "ro": read_creds(env, s_ro)}
            steps = run_probe(env, "lifecycle", creds, {"rw": "rw", "ro": "ro", "bucket": bucket})
    expected_ok = {
        "create_multipart", "upload_part_1", "upload_part_2", "complete_multipart", "get_assembled",
        "presigned_get_rw", "presigned_get_ro", "copy_rw", "put_object_tags", "put_bucket_tags",
    }
    for step in expected_ok:
        assert steps[step] == 200, f"{step}: {steps}"
    for step in ("presigned_get_size_ok", "object_tags_roundtrip", "bucket_tags_roundtrip"):
        assert steps[step] is True, f"{step}: {steps}"
    for step in ("presigned_put_ro_denied", "copy_ro_denied", "complete_ro_denied", "ro_cannot_retag"):
        assert steps[step] == DENIED, f"{step}: {steps}"


# --- scale (opt in) ---------------------------------------------------------------------

@pytest.mark.skipif(not os.environ.get("COSI_SMOKE_SCALE"), reason="set COSI_SMOKE_SCALE=<accesses> to run the scale scenario")
def test_many_accesses_on_one_bucket(scenario_env):
    """N accesses on one bucket: all become ready and a sample of keys works."""
    env = scenario_env
    count = int(os.environ["COSI_SMOKE_SCALE"])
    from smoke.bucketaccess.helpers import access_body
    names = [(f"pytest-cosi-scale-{uuid.uuid4().hex[:8]}", ) for _ in range(count)]
    secrets = {n[0]: f"{n[0]}-secret" for n in names}
    with claim(env) as (c, bucket):
        try:
            started = time.monotonic()
            for (n,) in names:
                env.custom_objects.create_namespaced_custom_object(
                    COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", access_body(env, n, [(c, secrets[n], RW)]))

            def ready():
                pending = [n for (n,) in names if not _get_custom(env.custom_objects, "bucketaccesses", n, env.namespace)
                           .get("status", {}).get("readyToUse")]
                return not pending, f"{len(pending)} of {count} not ready"
            e2e_wait.until(ready, f"{count} accesses", timeout=max(env.smoke.timeout, 20 * count), interval=10)
            print(f"{count} accesses ready in {time.monotonic() - started:.0f}s")
            sample = [names[0][0], names[count // 2][0], names[-1][0]]
            creds = {n: read_creds(env, secrets[n]) for n in sample}
            got = statuses(run_probe(env, "exec", creds, [
                req(n, n, "PUT", f"/{bucket}/{OBJECT}-{i}", body="x") for i, n in enumerate(sample)]))
            assert all(code != DENIED for code in got.values()), got
            run_probe(env, "exec", creds, [
                req(f"clean-{i}", n, "DELETE", f"/{bucket}/{OBJECT}-{i}") for i, n in enumerate(sample)])
        finally:
            for (n,) in names:
                try:
                    env.custom_objects.delete_namespaced_custom_object(
                        COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", n)
                except ApiException as exc:
                    if exc.status != 404:
                        raise
            for (n,) in names:
                _wait_custom_deleted(env.custom_objects, "bucketaccesses", n, env.namespace, n, max(env.smoke.timeout, 20 * count))
