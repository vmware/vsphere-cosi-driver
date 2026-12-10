"""Each of the 63 access-mode combinations does exactly what its modes grant: nothing more, nothing less."""

import pytest

from smoke.bucketaccess.support import oracle
from smoke.bucketaccess.support.oracle import is_refused

pytestmark = [pytest.mark.bucketaccess, pytest.mark.permissions]

COMBINATIONS = [c for c in oracle.combinations() if c != (oracle.UNSET,) * 3]


def _label(combo):
    data, object_metadata, bucket_metadata = (oracle.MODE_NAMES[mode] or "unset" for mode in combo)
    return f"{oracle.combo_id(*combo)}-data:{data}-objmeta:{object_metadata}-bucketmeta:{bucket_metadata}"


@pytest.mark.parametrize("combo", COMBINATIONS, ids=[_label(c) for c in COMBINATIONS])
def test_key_can_do_exactly_what_its_access_modes_grant(combo, matrix_results):
    cid = oracle.combo_id(*combo)
    assert cid in matrix_results, f"{cid}: no probe result (BucketAccess missing from the probe pod)"
    observed = matrix_results[cid]
    assert set(observed) == set(oracle.ALL_OPS), f"{cid}: probe skipped {set(oracle.ALL_OPS) - set(observed)}"

    authorized = {op for op, status in observed.items() if not is_refused(status)}
    expected = oracle.expected_allowed(*combo)
    wrongly_refused = sorted(expected - authorized)
    wrongly_allowed = sorted(authorized - expected)
    assert not wrongly_refused and not wrongly_allowed, (
        f"{cid} ({oracle.access_modes(*combo)}): "
        f"granted but refused: {wrongly_refused}; not granted but allowed: {wrongly_allowed}; "
        f"HTTP status: { {op: observed[op] for op in wrongly_refused + wrongly_allowed} }"
    )


def test_granted_operations_never_fail_with_a_server_error(matrix_results):
    """A granted call succeeds or finds nothing (404); it must not fail on the server."""
    failures = {
        (cid, op): status
        for cid, operations in matrix_results.items()
        for op, status in operations.items()
        if op in oracle.expected_allowed(*cid) and status >= 500 and not is_refused(status)
    }
    assert not failures, f"granted operations returned server errors: {failures}"
