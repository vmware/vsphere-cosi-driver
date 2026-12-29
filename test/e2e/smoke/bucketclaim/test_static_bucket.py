"""Static BucketClaims adopt existing S3 buckets and honor the Bucket deletion policy."""

import base64
import uuid
from contextlib import contextmanager

import e2e_wait
import pytest
from kubernetes.client.rest import ApiException

from smoke.support.credentials import read_credentials
from smoke.support.k8s import (
    COSI_GROUP as GROUP,
    COSI_VERSION as VERSION,
    delete_custom,
    get_custom,
    wait_custom_deleted,
    wait_ready,
)
from smoke.support.modes import DATA_RO, DATA_RW, DATA_WO
from smoke.support.resources import bucket_access, wait_for_secret
from smoke.support.workload import (
    bodies,
    empty_bucket,
    get_object,
    put_object,
    request as s3_request,
    run_probe,
    statuses,
)

pytestmark = [pytest.mark.smoke, pytest.mark.bucketclaim]

ADMIN_SECRET_NAME = "vboss-admin-secret"
CLAIM_DELETING_ANNOTATION = "objectstorage.k8.io/bucketclaim-being-deleted"  # sic: upstream key
PROTECTION_FINALIZER = "objectstorage.k8s.io/protection"
MARKER_BODY = "pre-existing static bucket data\n"


class StaticGrantAuthorizationRegression(AssertionError):
    """The current static BucketAccess grant looks up the wrong COSI Bucket name."""


class StaticGrantCollisionRegression(AssertionError):
    """The current authorizer selected a different COSI Bucket with a colliding name."""


class StaticBucketDeleteGuardRegression(AssertionError):
    """The current driver rejects deletion of a static bucket without the bc- prefix."""


def _admin_credentials(env):
    """Read the vBOSS admin key in memory, using the configured S3 endpoint."""
    admin = env.core_v1.read_namespaced_secret(
        ADMIN_SECRET_NAME, env.smoke.objectstore_namespace
    )
    service = env.core_v1.read_namespaced_secret(
        env.smoke.service_secret, env.smoke.system_namespace
    )
    required_admin = {"akey", "secret"}
    required_service = {"s3Endpoint"}
    if not required_admin.issubset(admin.data or {}):
        raise RuntimeError(f"Secret {ADMIN_SECRET_NAME} is missing admin S3 credentials")
    if not required_service.issubset(service.data or {}):
        raise RuntimeError(f"service Secret {env.smoke.service_secret} has no S3 endpoint")

    endpoint = base64.b64decode(service.data["s3Endpoint"]).decode()
    if endpoint.startswith("https://"):
        pytest.skip("the smoke S3 probe does not yet support HTTPS endpoints")
    return {
        "AWS_ACCESS_KEY_ID": base64.b64decode(admin.data["akey"]).decode(),
        "AWS_SECRET_ACCESS_KEY": base64.b64decode(admin.data["secret"]).decode(),
        "AWS_ENDPOINT_URL": endpoint,
    }


def _admin_s3(env, credentials, request_id, method, path, body=""):
    result = run_probe(
        env,
        "exec",
        {"admin": credentials},
        [s3_request(request_id, "admin", method, path, body=body)],
    )
    return statuses(result)[request_id], bodies(result)[request_id]


def _backend_bucket_exists(env, credentials, name):
    status, _ = _admin_s3(env, credentials, "head", "HEAD", f"/{name}")
    if status == 404:
        return False
    if status != 200:
        raise RuntimeError(f"HeadBucket for {name} returned unexpected status {status}")
    return True


def _delete_backend_bucket(env, credentials, name):
    if not _backend_bucket_exists(env, credentials, name):
        return
    status, body = _admin_s3(env, credentials, "delete-bucket", "DELETE", f"/{name}")
    if status not in (200, 204):
        raise RuntimeError(f"DeleteBucket for {name} returned {status}: {body}")


def _static_names(*, managed_backend=True):
    suffix = uuid.uuid4().hex[:10]
    backend_prefix = "bc-pytest-cosi-static" if managed_backend else "pytest-cosi-static"
    return {
        "bucket": f"pytest-cosi-static-bucket-{suffix}",
        "claim": f"pytest-cosi-static-claim-{suffix}",
        # The bc- prefix permits ordinary cleanup through the current driver guard.
        "backend": f"{backend_prefix}-{suffix}",
        "marker": f"pytest-cosi-static-{suffix}.txt",
    }


@contextmanager
def _temporary_static_claim(
    env,
    deletion_policy,
    *,
    seed_marker=False,
    managed_backend=True,
    force_finalize=False,
    create_backend=True,
    wait_for_ready=True,
):
    """Create a real S3 bucket, its static COSI Bucket, and a BucketClaim; clean them up."""
    names = _static_names(managed_backend=managed_backend)
    admin = _admin_credentials(env)
    created_backend = False
    created_bucket = False
    created_claim = False

    if create_backend:
        status, body = _admin_s3(env, admin, "create-bucket", "PUT", f"/{names['backend']}")
        if status not in (200, 204):
            raise RuntimeError(f"CreateBucket for {names['backend']} returned {status}: {body}")
        created_backend = True
    state = {**names, "admin": admin, "_backend_created": created_backend}

    try:
        if seed_marker:
            if not created_backend:
                raise ValueError("seed_marker requires create_backend=True")
            status, body = _admin_s3(
                env,
                admin,
                "put-marker",
                "PUT",
                f"/{names['backend']}/{names['marker']}",
                MARKER_BODY,
            )
            if status != 200:
                raise RuntimeError(f"PutObject returned {status}: {body}")

        bucket_body = {
            "apiVersion": f"{GROUP}/{VERSION}",
            "kind": "Bucket",
            "metadata": {"name": names["bucket"]},
            "spec": {
                "driverName": env.smoke.driver_name,
                "deletionPolicy": deletion_policy,
                "parameters": {"objectStore": env.smoke.objectstore_ref},
                "protocols": ["S3"],
                "bucketClaimRef": {"name": names["claim"], "namespace": env.namespace},
                "existingBucketID": names["backend"],
            },
        }
        env.custom_objects.create_cluster_custom_object(
            GROUP, VERSION, "buckets", bucket_body
        )
        created_bucket = True
        if wait_for_ready:
            wait_ready(
                env.custom_objects,
                "buckets",
                names["bucket"],
                None,
                f"static Bucket {names['bucket']}",
                env.smoke.timeout,
            )

        claim_body = {
            "apiVersion": f"{GROUP}/{VERSION}",
            "kind": "BucketClaim",
            "metadata": {"name": names["claim"], "namespace": env.namespace},
            "spec": {"existingBucketName": names["bucket"], "protocols": ["S3"]},
        }
        env.custom_objects.create_namespaced_custom_object(
            GROUP, VERSION, env.namespace, "bucketclaims", claim_body
        )
        created_claim = True
        if wait_for_ready:
            wait_ready(
                env.custom_objects,
                "bucketclaims",
                names["claim"],
                env.namespace,
                f"static BucketClaim {names['claim']}",
                env.smoke.timeout,
            )
        yield state
    finally:
        # Empty test data before DeleteBucket; the driver deliberately never removes objects.
        if (created_backend or state["_backend_created"]) and _backend_bucket_exists(
            env, admin, names["backend"]
        ):
            empty_bucket(env, admin, names["backend"])

        if created_claim:
            delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)

        if created_bucket and force_finalize:
            # These test-owned non-bc- static IDs are rejected by the current Delete RPC. Remove
            # only this test CR's protection finalizer, then remove its empty backend with admin creds.
            try:
                current = get_custom(env.custom_objects, "buckets", names["bucket"])
            except ApiException as exc:
                if exc.status != 404:
                    raise
                current = None
            if current:
                delete_custom(env.custom_objects, "buckets", names["bucket"])
                env.custom_objects.patch_cluster_custom_object(
                    GROUP,
                    VERSION,
                    "buckets",
                    names["bucket"],
                    {"metadata": {"finalizers": []}},
                )
                wait_custom_deleted(
                    env.custom_objects,
                    "buckets",
                    names["bucket"],
                    None,
                    f"Bucket {names['bucket']}",
                    env.smoke.timeout * 3,
                )

        if created_claim:
            wait_custom_deleted(
                env.custom_objects,
                "bucketclaims",
                names["claim"],
                env.namespace,
                f"BucketClaim {names['claim']}",
                env.smoke.timeout * 3,
            )

        if created_bucket:
            try:
                current = get_custom(env.custom_objects, "buckets", names["bucket"])
            except ApiException as exc:
                if exc.status != 404:
                    raise
                current = None
            if current:
                if current.get("spec", {}).get("deletionPolicy") != "Delete":
                    env.custom_objects.patch_cluster_custom_object(
                        GROUP,
                        VERSION,
                        "buckets",
                        names["bucket"],
                        {"spec": {"deletionPolicy": "Delete"}},
                    )
                delete_custom(env.custom_objects, "buckets", names["bucket"])
                wait_custom_deleted(
                    env.custom_objects,
                    "buckets",
                    names["bucket"],
                    None,
                    f"Bucket {names['bucket']}",
                    env.smoke.timeout * 3,
                )

        if created_backend or state["_backend_created"]:
            _delete_backend_bucket(env, admin, names["backend"])


def _assert_static_provisioned(env, names):
    claim = get_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
    bucket = get_custom(env.custom_objects, "buckets", names["bucket"])

    assert names["bucket"] != names["backend"]
    assert claim["spec"].get("existingBucketName") == names["bucket"]
    assert "bucketClassName" not in claim["spec"]
    assert claim["status"]["readyToUse"] is True
    assert claim["status"]["boundBucketName"] == names["bucket"]
    assert bucket["spec"]["existingBucketID"] == names["backend"]
    assert bucket["spec"]["bucketClaimRef"]["name"] == names["claim"]
    assert bucket["spec"]["bucketClaimRef"]["namespace"] == env.namespace
    assert bucket["spec"]["bucketClaimRef"]["uid"] == claim["metadata"]["uid"]
    assert bucket["status"]["readyToUse"] is True
    assert bucket["status"]["bucketID"] == names["backend"]
    assert "S3" in bucket["status"].get("protocols", [])
    provisioned = next(
        condition
        for condition in bucket["status"].get("conditions", [])
        if condition.get("type") == "Provisioned"
    )
    assert provisioned["status"] == "True"


def _wait_static_access(env, access_name, *, denied_namespace=None):
    """Wait for a grant result and classify the two known static-authorization regressions."""
    def access_is_ready_or_has_result():
        access = get_custom(env.custom_objects, "bucketaccesses", access_name, env.namespace)
        if access.get("status", {}).get("readyToUse") is True:
            return True, ""
        provisioned = next(
            (
                condition
                for condition in access.get("status", {}).get("conditions", [])
                if condition.get("type") == "Provisioned"
            ),
            None,
        )
        if provisioned and provisioned.get("reason") != "Reconciling":
            return True, provisioned.get("message", "BucketAccess provisioning failed")
        return False, "BucketAccess is still reconciling"

    e2e_wait.until(
        access_is_ready_or_has_result,
        f"BucketAccess {access_name} to report readiness or failure",
        timeout=env.smoke.timeout,
    )
    access = get_custom(env.custom_objects, "bucketaccesses", access_name, env.namespace)
    if access.get("status", {}).get("readyToUse") is True:
        return access

    condition = next(
        (
            item
            for item in access.get("status", {}).get("conditions", [])
            if item.get("type") == "Provisioned"
        ),
        {},
    )
    message = condition.get("message", "")
    if denied_namespace and denied_namespace in message and "not allowed" in message:
        raise StaticGrantCollisionRegression(message)
    if "COSI Bucket" in message and "not available for authorization" in message:
        raise StaticGrantAuthorizationRegression(message)
    pytest.fail(f"BucketAccess failed for an unexpected reason: {access.get('status', {})}")


def test_static_bucketclaim_adopts_existing_backend_bucket(env):
    """Static provisioning discovers the supplied backend bucket and preserves its data."""
    # A non-bc- identifier is valid for static lookup; force-finalize only this smoke-owned
    # COSI CR during cleanup because the current driver currently rejects that Delete RPC.
    with _temporary_static_claim(
        env,
        "Retain",
        seed_marker=True,
        managed_backend=False,
        force_finalize=True,
    ) as names:
        _assert_static_provisioned(env, names)
        status, body = _admin_s3(
            env,
            names["admin"],
            "get-marker",
            "GET",
            f"/{names['backend']}/{names['marker']}",
        )
        assert status == 200 and body == MARKER_BODY
        assert _backend_bucket_exists(env, names["admin"], names["backend"])


def test_static_bucket_waits_for_missing_backend_without_creating_it(env):
    """A missing external bucket leaves static resources pending and is never created by COSI."""
    with _temporary_static_claim(
        env,
        "Retain",
        managed_backend=False,
        force_finalize=True,
        create_backend=False,
        wait_for_ready=False,
    ) as names:
        def bucket_reports_missing_backend():
            bucket = get_custom(env.custom_objects, "buckets", names["bucket"])
            condition = next(
                (
                    item
                    for item in bucket.get("status", {}).get("conditions", [])
                    if item.get("type") == "Provisioned"
                ),
                None,
            )
            message = condition.get("message", "") if condition else ""
            return "waiting for backend bucket to exist" in message, message or "Bucket is reconciling"

        e2e_wait.until(
            bucket_reports_missing_backend,
            f"static Bucket {names['bucket']} to report the missing backend bucket",
            timeout=env.smoke.timeout,
        )
        claim = get_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
        assert claim.get("status", {}).get("readyToUse") is not True
        assert not claim.get("status", {}).get("boundBucketName")
        assert not _backend_bucket_exists(env, names["admin"], names["backend"])

        status, body = _admin_s3(
            env,
            names["admin"],
            "create-late-backend",
            "PUT",
            f"/{names['backend']}",
        )
        assert status in (200, 204), f"CreateBucket returned {status}: {body}"
        names["_backend_created"] = True
        wait_ready(
            env.custom_objects,
            "buckets",
            names["bucket"],
            None,
            f"static Bucket {names['bucket']} after backend creation",
            env.smoke.timeout,
        )
        wait_ready(
            env.custom_objects,
            "bucketclaims",
            names["claim"],
            env.namespace,
            f"static BucketClaim {names['claim']} after backend creation",
            env.smoke.timeout,
        )
        _assert_static_provisioned(env, names)


def test_static_retain_keeps_bucket_and_backend_when_bucket_cr_is_deleted(env):
    """Retain preserves the backend on claim deletion and blocks direct Bucket deletion."""
    with _temporary_static_claim(env, "Retain", seed_marker=True) as names:
        _assert_static_provisioned(env, names)

        delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
        wait_custom_deleted(
            env.custom_objects,
            "bucketclaims",
            names["claim"],
            env.namespace,
            f"BucketClaim {names['claim']}",
            env.smoke.timeout * 3,
        )

        retained = get_custom(env.custom_objects, "buckets", names["bucket"])
        assert retained["spec"]["deletionPolicy"] == "Retain"
        assert CLAIM_DELETING_ANNOTATION in retained.get("metadata", {}).get("annotations", {})
        assert PROTECTION_FINALIZER in retained.get("metadata", {}).get("finalizers", [])
        status, body = _admin_s3(
            env,
            names["admin"],
            "get-retained-marker",
            "GET",
            f"/{names['backend']}/{names['marker']}",
        )
        assert status == 200 and body == MARKER_BODY

        # A direct Bucket delete with Retain does not call DriverDeleteBucket. The
        # protection finalizer leaves the CR terminating until an admin changes policy.
        delete_custom(env.custom_objects, "buckets", names["bucket"])

        def bucket_is_terminating():
            current = get_custom(env.custom_objects, "buckets", names["bucket"])
            timestamp = current.get("metadata", {}).get("deletionTimestamp")
            return bool(timestamp), "Bucket deletionTimestamp is not set yet"

        e2e_wait.until(
            bucket_is_terminating,
            f"Bucket {names['bucket']} to enter Retain deletion",
            timeout=env.smoke.timeout,
        )
        terminating = get_custom(env.custom_objects, "buckets", names["bucket"])
        assert PROTECTION_FINALIZER in terminating.get("metadata", {}).get("finalizers", [])
        status, body = _admin_s3(
            env,
            names["admin"],
            "get-marker-after-bucket-delete",
            "GET",
            f"/{names['backend']}/{names['marker']}",
        )
        assert status == 200 and body == MARKER_BODY

        # Clear the marker, then switch to Delete so the smoke test can clean up safely.
        status, body = _admin_s3(
            env,
            names["admin"],
            "delete-retained-marker",
            "DELETE",
            f"/{names['backend']}/{names['marker']}",
        )
        assert status in (200, 204), f"DeleteObject returned {status}: {body}"
        env.custom_objects.patch_cluster_custom_object(
            GROUP,
            VERSION,
            "buckets",
            names["bucket"],
            {"spec": {"deletionPolicy": "Delete"}},
        )
        wait_custom_deleted(
            env.custom_objects,
            "buckets",
            names["bucket"],
            None,
            f"Bucket {names['bucket']}",
            env.smoke.timeout * 3,
        )
        assert not _backend_bucket_exists(env, names["admin"], names["backend"])


def test_static_delete_policy_deletes_backend_after_claim_deletion(env):
    """A static Bucket with Delete policy deletes its empty backend bucket with the claim."""
    with _temporary_static_claim(env, "Delete") as names:
        _assert_static_provisioned(env, names)
        delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
        wait_custom_deleted(
            env.custom_objects,
            "bucketclaims",
            names["claim"],
            env.namespace,
            f"BucketClaim {names['claim']}",
            env.smoke.timeout * 3,
        )
        wait_custom_deleted(
            env.custom_objects,
            "buckets",
            names["bucket"],
            None,
            f"Bucket {names['bucket']}",
            env.smoke.timeout * 3,
        )
        assert not _backend_bucket_exists(env, names["admin"], names["backend"])


def test_static_delete_waits_for_non_empty_backend_bucket_to_be_emptied(env):
    """Delete policy retains a non-empty static bucket until its objects are removed."""
    with _temporary_static_claim(env, "Delete", seed_marker=True) as names:
        _assert_static_provisioned(env, names)
        delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)

        def delete_is_blocked_by_data():
            bucket = get_custom(env.custom_objects, "buckets", names["bucket"])
            condition = next(
                (
                    item
                    for item in bucket.get("status", {}).get("conditions", [])
                    if item.get("type") == "Provisioned"
                ),
                None,
            )
            message = condition.get("message", "") if condition else ""
            return "bucket is not empty" in message.lower(), message or "waiting for delete attempt"

        e2e_wait.until(
            delete_is_blocked_by_data,
            f"static Bucket {names['bucket']} deletion to report non-empty data",
            timeout=env.smoke.timeout,
        )
        blocked = get_custom(env.custom_objects, "buckets", names["bucket"])
        assert blocked.get("metadata", {}).get("deletionTimestamp")
        assert PROTECTION_FINALIZER in blocked.get("metadata", {}).get("finalizers", [])
        status, body = _admin_s3(
            env,
            names["admin"],
            "get-blocked-delete-marker",
            "GET",
            f"/{names['backend']}/{names['marker']}",
        )
        assert status == 200 and body == MARKER_BODY

        status, body = _admin_s3(
            env,
            names["admin"],
            "delete-blocking-marker",
            "DELETE",
            f"/{names['backend']}/{names['marker']}",
        )
        assert status in (200, 204), f"DeleteObject returned {status}: {body}"
        wait_custom_deleted(
            env.custom_objects,
            "buckets",
            names["bucket"],
            None,
            f"Bucket {names['bucket']} after emptying it",
            env.smoke.timeout * 3,
        )
        wait_custom_deleted(
            env.custom_objects,
            "bucketclaims",
            names["claim"],
            env.namespace,
            f"BucketClaim {names['claim']} after bucket deletion",
            env.smoke.timeout * 3,
        )
        assert not _backend_bucket_exists(env, names["admin"], names["backend"])


@pytest.mark.xfail(
    strict=True,
    raises=StaticGrantAuthorizationRegression,
    reason=(
        "CNAS-12796: static access authorization looks up the COSI Bucket by backend bucket ID; "
        "the Kubernetes Bucket name is intentionally different"
    ),
)
def test_static_bucketaccess_can_roundtrip_data(env):
    """A static BucketClaim grants workload credentials that can write and read S3 data."""
    with _temporary_static_claim(
        env,
        "Delete",
        managed_backend=False,
        force_finalize=True,
    ) as names:
        _assert_static_provisioned(env, names)
        secret_name = f"pytest-cosi-static-secret-{uuid.uuid4().hex[:10]}"
        with bucket_access(
            env,
            [(names["claim"], secret_name, DATA_RW)],
            wait=False,
        ) as (access_name, _):
            _wait_static_access(env, access_name)
            wait_for_secret(env, secret_name)
            credentials = read_credentials(env, secret_name)

            put = statuses(
                run_probe(
                    env,
                    "exec",
                    {"user": credentials},
                    [put_object("put", "user", names["backend"], key=names["marker"], body=MARKER_BODY)],
                )
            )["put"]
            assert put == 200, f"PutObject returned {put}"
            result = run_probe(
                env,
                "exec",
                {"user": credentials},
                [get_object("get", "user", names["backend"], key=names["marker"])],
            )
            assert statuses(result)["get"] == 200
            assert bodies(result)["get"] == MARKER_BODY


@pytest.mark.xfail(
    strict=True,
    raises=StaticGrantCollisionRegression,
    reason=(
        "CNAS-12796: a COSI Bucket named after the backend ID can shadow the static Bucket "
        "during grant authorization"
    ),
)
def test_static_bucketaccess_uses_the_static_bucket_on_backend_name_collision(env):
    """A decoy Bucket with the backend ID as its name cannot supply the grant policy context."""
    with _temporary_static_claim(
        env,
        "Retain",
        managed_backend=False,
        force_finalize=True,
    ) as names:
        _assert_static_provisioned(env, names)
        denied_namespace = f"pytest-cosi-static-denied-{uuid.uuid4().hex[:8]}"
        decoy = {
            "apiVersion": f"{GROUP}/{VERSION}",
            "kind": "Bucket",
            "metadata": {"name": names["backend"]},
            "spec": {
                "driverName": "decoy.example.com",
                "deletionPolicy": "Retain",
                "parameters": {"objectStore": env.smoke.objectstore_ref},
                "protocols": ["S3"],
                "bucketClaimRef": {"name": "decoy-claim", "namespace": denied_namespace},
                "existingBucketID": names["backend"],
            },
        }
        env.custom_objects.create_cluster_custom_object(GROUP, VERSION, "buckets", decoy)
        try:
            secret_name = f"pytest-cosi-static-collision-secret-{uuid.uuid4().hex[:8]}"
            with bucket_access(
                env,
                [(names["claim"], secret_name, DATA_RW)],
                wait=False,
            ) as (access_name, _):
                _wait_static_access(env, access_name, denied_namespace=denied_namespace)
                wait_for_secret(env, secret_name)
                credentials = read_credentials(env, secret_name)
                result = run_probe(
                    env,
                    "exec",
                    {"user": credentials},
                    [
                        put_object("put", "user", names["backend"], key="collision-check", body="ok"),
                        get_object("get", "user", names["backend"], key="collision-check"),
                    ],
                )
                assert statuses(result)["put"] == 200
                assert statuses(result)["get"] == 200
                assert bodies(result)["get"] == "ok"
        finally:
            delete_custom(env.custom_objects, "buckets", names["backend"])
            wait_custom_deleted(
                env.custom_objects,
                "buckets",
                names["backend"],
                None,
                f"decoy Bucket {names['backend']}",
                env.smoke.timeout,
            )


@pytest.mark.parametrize(
    ("mode", "expected_get", "expected_put"),
    [
        pytest.param(DATA_RO, 200, 403, id="read-only"),
        pytest.param(DATA_WO, 403, 200, id="write-only"),
    ],
)
@pytest.mark.xfail(
    strict=True,
    raises=StaticGrantAuthorizationRegression,
    reason="CNAS-12796: static BucketAccess grants currently fail authorization by backend ID",
)
def test_static_bucketaccess_modes_and_other_bucket_isolation(
    env, mode, expected_get, expected_put
):
    """Static grants enforce object modes and cannot reach a different backend bucket."""
    with _temporary_static_claim(
        env,
        "Retain",
        seed_marker=True,
        managed_backend=False,
        force_finalize=True,
    ) as names:
        other_backend = f"bc-pytest-cosi-static-other-{uuid.uuid4().hex[:10]}"
        status, body = _admin_s3(
            env,
            names["admin"],
            "create-other-bucket",
            "PUT",
            f"/{other_backend}",
        )
        assert status in (200, 204), f"CreateBucket returned {status}: {body}"
        try:
            secret_name = f"pytest-cosi-static-mode-secret-{uuid.uuid4().hex[:8]}"
            with bucket_access(
                env,
                [(names["claim"], secret_name, mode)],
                wait=False,
            ) as (access_name, _):
                _wait_static_access(env, access_name)
                wait_for_secret(env, secret_name)
                credentials = read_credentials(env, secret_name)
                result = run_probe(
                    env,
                    "exec",
                    {"user": credentials},
                    [
                        get_object("own-get", "user", names["backend"], key=names["marker"]),
                        put_object("own-put", "user", names["backend"], key="mode-check", body="mode"),
                        get_object("other-get", "user", other_backend, key="does-not-exist"),
                        put_object("other-put", "user", other_backend, key="must-not-exist", body="x"),
                    ],
                )
                observed = statuses(result)
                assert observed["own-get"] == expected_get
                assert observed["own-put"] == expected_put
                assert observed["other-get"] == 403
                assert observed["other-put"] == 403
        finally:
            if _backend_bucket_exists(env, names["admin"], other_backend):
                empty_bucket(env, names["admin"], other_backend)
                _delete_backend_bucket(env, names["admin"], other_backend)


@pytest.mark.xfail(
    strict=True,
    raises=StaticBucketDeleteGuardRegression,
    reason=(
        "Static Bucket deletion currently requires a driver-generated bc- bucket ID"
    ),
)
def test_static_non_bc_backend_bucket_can_be_deleted_with_delete_policy(env):
    """Delete policy removes a static bucket whose real backend ID is not driver-generated."""
    with _temporary_static_claim(
        env,
        "Delete",
        managed_backend=False,
        force_finalize=True,
    ) as names:
        _assert_static_provisioned(env, names)
        delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)

        def bucket_delete_reaches_terminal_state():
            try:
                bucket = get_custom(env.custom_objects, "buckets", names["bucket"])
            except ApiException as exc:
                if exc.status == 404:
                    return True, "Bucket deletion completed"
                raise
            provisioned = next(
                (
                    condition
                    for condition in bucket.get("status", {}).get("conditions", [])
                    if condition.get("type") == "Provisioned"
                ),
                None,
            )
            message = provisioned.get("message", "") if provisioned else ""
            expected_failure = "does not start with" in message and "bc-" in message
            terminating = bool(bucket.get("metadata", {}).get("deletionTimestamp"))
            return terminating and expected_failure, message or "waiting for Bucket deletion error"

        e2e_wait.until(
            bucket_delete_reaches_terminal_state,
            f"static Bucket {names['bucket']} deletion to finish or report its driver error",
            timeout=env.smoke.timeout,
        )
        try:
            get_custom(env.custom_objects, "buckets", names["bucket"])
        except ApiException as exc:
            if exc.status != 404:
                raise
            assert not _backend_bucket_exists(env, names["admin"], names["backend"])
            return
        assert _backend_bucket_exists(env, names["admin"], names["backend"])
        bucket = get_custom(env.custom_objects, "buckets", names["bucket"])
        provisioned = next(
            condition
            for condition in bucket.get("status", {}).get("conditions", [])
            if condition.get("type") == "Provisioned"
        )
        raise StaticBucketDeleteGuardRegression(provisioned.get("message", ""))
