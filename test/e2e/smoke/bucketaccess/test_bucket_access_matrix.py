"""Every BucketAccess mode combination, exercised with a real S3 workload.

63 BucketAccess objects (all (objectData, objectMetadata, bucketMetadata) combinations
that grant at least one mode) are created against one claim. A pod then runs each key
through every operation in `access_matrix.ALL_OPS` and the results are compared with the
independent oracle: operations the combination grants must be authorized, every other
operation (including non-compliant reads and writes, bucket administration, and another
bucket in the account) must be refused: 403 for a policy denial, or 405/501 for the three
APIs this VBOSS does not implement (Get/PutBucketAcl, PutBucketVersioning).
"""

import uuid

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess import access_matrix as matrix
from smoke.conftest import COSI_GROUP, COSI_VERSION

COMBOS = [c for c in matrix.combinations() if c != (matrix.UNSET,) * 3]


def _label(combo):
    names = [matrix.MODE_NAMES[m] or "unset" for m in combo]
    return f"{matrix.combo_id(*combo)}-data:{names[0]}-objmeta:{names[1]}-bucketmeta:{names[2]}"


@pytest.mark.parametrize("combo", COMBOS, ids=[_label(c) for c in COMBOS])
def test_key_can_do_exactly_what_its_access_modes_grant(combo, matrix_accesses, matrix_results):
    cid = matrix.combo_id(*combo)
    assert cid in matrix_results, f"{cid}: no probe result (BucketAccess missing from the probe pod)"
    status = matrix_results[cid]
    assert set(status) == set(matrix.ALL_OPS), f"{cid}: probe skipped {set(matrix.ALL_OPS) - set(status)}"

    authorized = {op for op, code in status.items() if not matrix.is_refused(code)}
    expected = matrix.expected_allowed(*combo)
    wrongly_denied = sorted(expected - authorized)
    wrongly_allowed = sorted(authorized - expected)
    detail = {op: status[op] for op in wrongly_denied + wrongly_allowed}
    assert not wrongly_denied and not wrongly_allowed, (
        f"{cid} ({matrix.access_modes(*combo)}): "
        f"granted but refused: {wrongly_denied}; not granted but allowed: {wrongly_allowed}; "
        f"HTTP status: {detail}"
    )


def test_granted_operations_do_not_fail_for_other_reasons(matrix_results):
    """A granted call must succeed or find nothing (404), never fail with a server error."""
    failures = {
        (cid, op): code
        for cid, ops in matrix_results.items()
        for op, code in ops.items()
        if op in matrix.expected_allowed(*cid) and code >= 500 and not matrix.is_refused(code)
    }
    assert not failures, f"granted operations returned server errors: {failures}"


def test_no_combination_reaches_another_bucket(matrix_results):
    leaks = {
        cid: [op for op in matrix.OTHER_BUCKET_OPS if not matrix.is_refused(ops[op])]
        for cid, ops in matrix_results.items()
    }
    assert not any(leaks.values()), f"keys reached another bucket in the account: {leaks}"


def test_no_combination_can_administer_the_bucket(matrix_results):
    leaks = {
        cid: [op for op in matrix.NEVER_ALLOWED_OPS if not matrix.is_refused(ops[op])]
        for cid, ops in matrix_results.items()
    }
    assert not any(leaks.values()), f"keys performed administrative operations: {leaks}"


def test_read_only_keys_cannot_write_and_write_only_keys_cannot_read(matrix_results):
    writes = {"PutObject", "DeleteObject", "CreateMultipartUpload", "UploadPart", "AbortMultipartUpload"}
    reads = {"GetObject", "ListObjectsV2", "HeadBucket"}
    read_only = matrix.combo_id(matrix.READ, matrix.UNSET, matrix.UNSET)
    write_only = matrix.combo_id(matrix.WRITE, matrix.UNSET, matrix.UNSET)
    assert {op for op in writes if not matrix.is_refused(matrix_results[read_only][op])} == set()
    assert {op for op in reads if not matrix.is_refused(matrix_results[write_only][op])} == set()
    assert not matrix.is_refused(matrix_results[read_only]["GetObject"])
    assert not matrix.is_refused(matrix_results[write_only]["PutObject"])


def test_unset_categories_grant_nothing(matrix_results):
    """A category left out of accessModes does not default to ReadOnly."""
    only_data = matrix.combo_id(matrix.READWRITE, matrix.UNSET, matrix.UNSET)
    tag_ops = {"GetObjectTagging", "PutObjectTagging", "DeleteObjectTagging",
               "GetBucketTagging", "PutBucketTagging", "DeleteBucketTagging"}
    assert {op for op in tag_ops if not matrix.is_refused(matrix_results[only_data][op])} == set()


def test_delete_bucket_tagging_follows_put_bucket_tagging(matrix_results):
    """VBOSS has no DeleteBucketTagging action: PutBucketTagging authorizes the delete."""
    for cid, ops in matrix_results.items():
        assert matrix.is_refused(ops["DeleteBucketTagging"]) == matrix.is_refused(ops["PutBucketTagging"]), cid


def test_access_without_any_mode_is_refused(custom_objects, core_v1, smoke, target_namespace,
                                            bucket_claim, bucket_access_class):
    """An empty accessModes either fails at the API or never becomes ready; no key is issued."""
    name = f"pytest-cosi-mx-none-{uuid.uuid4().hex[:8]}"
    secret_name = f"{name}-secret"
    body = {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
        "kind": "BucketAccess",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {
            "bucketAccessClassName": bucket_access_class["metadata"]["name"],
            "protocol": "S3",
            "bucketClaims": [{
                "bucketClaimName": bucket_claim["metadata"]["name"],
                "accessSecretName": secret_name,
                "accessModes": {},
            }],
        },
    }
    try:
        custom_objects.create_namespaced_custom_object(
            COSI_GROUP, COSI_VERSION, target_namespace, "bucketaccesses", body
        )
    except ApiException as exc:
        assert exc.status in (400, 422)
        return
    try:
        def settled():
            obj = custom_objects.get_namespaced_custom_object(
                COSI_GROUP, COSI_VERSION, target_namespace, "bucketaccesses", name)
            status = obj.get("status", {})
            assert status.get("readyToUse") is not True, "BucketAccess without modes became ready"
            return bool(status.get("error")), "no error reported yet"

        e2e_wait.until(settled, "an error on the BucketAccess without modes", timeout=min(smoke.timeout, 90))
        with pytest.raises(ApiException) as missing:
            core_v1.read_namespaced_secret(secret_name, target_namespace)
        assert missing.value.status == 404
    finally:
        try:
            custom_objects.delete_namespaced_custom_object(
                COSI_GROUP, COSI_VERSION, target_namespace, "bucketaccesses", name)
        except ApiException as exc:
            if exc.status != 404:
                raise
