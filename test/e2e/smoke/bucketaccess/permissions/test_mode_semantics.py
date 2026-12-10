"""The meaning of individual modes, asserted directly across the matrix results."""

import pytest

from smoke.bucketaccess.support import oracle
from smoke.bucketaccess.support.oracle import is_refused

pytestmark = [pytest.mark.bucketaccess, pytest.mark.permissions]

WRITE_OPS = {"PutObject", "DeleteObject", "CreateMultipartUpload", "UploadPart", "AbortMultipartUpload"}
READ_OPS = {"GetObject", "ListObjectsV2", "HeadBucket"}
TAG_OPS = {"GetObjectTagging", "PutObjectTagging", "DeleteObjectTagging",
           "GetBucketTagging", "PutBucketTagging", "DeleteBucketTagging"}


def _data_only(mode):
    return oracle.combo_id(mode, oracle.UNSET, oracle.UNSET)


def _authorized(results, cid, operations):
    return {op for op in operations if not is_refused(results[cid][op])}


def test_read_only_data_cannot_write(matrix_results):
    cid = _data_only(oracle.READ)
    assert _authorized(matrix_results, cid, WRITE_OPS) == set()
    assert _authorized(matrix_results, cid, {"GetObject"}) == {"GetObject"}


def test_write_only_data_cannot_read(matrix_results):
    cid = _data_only(oracle.WRITE)
    assert _authorized(matrix_results, cid, READ_OPS) == set()
    assert _authorized(matrix_results, cid, {"PutObject"}) == {"PutObject"}


def test_categories_left_unset_grant_nothing(matrix_results):
    """A category missing from accessModes does not default to ReadOnly."""
    assert _authorized(matrix_results, _data_only(oracle.READWRITE), TAG_OPS) == set()


def test_delete_bucket_tagging_follows_put_bucket_tagging(matrix_results):
    """The object store has no DeleteBucketTagging action: PutBucketTagging authorizes the delete."""
    for cid, operations in matrix_results.items():
        assert is_refused(operations["DeleteBucketTagging"]) == is_refused(operations["PutBucketTagging"]), cid
