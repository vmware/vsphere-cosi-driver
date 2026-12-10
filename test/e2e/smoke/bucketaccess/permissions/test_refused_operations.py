"""What no key may ever do, whatever its modes: reach another bucket or administer this one."""

import pytest

from smoke.bucketaccess.support import oracle
from smoke.bucketaccess.support.oracle import is_refused

pytestmark = [pytest.mark.bucketaccess, pytest.mark.permissions]


def test_no_combination_reaches_another_bucket(matrix_results):
    leaks = {
        cid: [op for op in oracle.OTHER_BUCKET_OPS if not is_refused(operations[op])]
        for cid, operations in matrix_results.items()
    }
    assert not any(leaks.values()), f"keys reached another bucket in the account: {leaks}"


def test_no_combination_can_administer_the_bucket(matrix_results):
    """Policy, ACL, versioning, location, deleting the bucket and listing all buckets are never granted."""
    leaks = {
        cid: [op for op in oracle.NEVER_ALLOWED_OPS if not is_refused(operations[op])]
        for cid, operations in matrix_results.items()
    }
    assert not any(leaks.values()), f"keys performed administrative operations: {leaks}"
