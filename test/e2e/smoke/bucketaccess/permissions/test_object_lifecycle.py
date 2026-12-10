"""Multipart upload, copy, presigned URLs and tags work through issued keys; read-only keys cannot write."""

import pytest

from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.modes import ALL_RO, ALL_RW
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique
from smoke.bucketaccess.support.workload import DENIED, run_probe

pytestmark = [pytest.mark.bucketaccess, pytest.mark.permissions]

SUCCEEDS = (
    "create_multipart", "upload_part_1", "upload_part_2", "complete_multipart", "get_assembled",
    "presigned_get_rw", "presigned_get_ro", "copy_rw", "put_object_tags", "put_bucket_tags",
)
HOLDS = ("presigned_get_size_ok", "object_tags_roundtrip", "bucket_tags_roundtrip")
REFUSED_FOR_READ_ONLY = ("presigned_put_ro_denied", "copy_ro_denied", "complete_ro_denied", "ro_cannot_retag")


@pytest.fixture(scope="module")
def lifecycle_steps(env):
    """Run the probe's lifecycle workload once, with a read-write and a read-only key: {step: outcome}."""
    secret_rw, secret_ro = unique("pytest-cosi-lc", 2)
    with temporary_claim(env) as (claim, bucket):
        with bucket_access(env, [(claim, secret_rw, ALL_RW)]), bucket_access(env, [(claim, secret_ro, ALL_RO)]):
            keys = {"rw": read_credentials(env, secret_rw), "ro": read_credentials(env, secret_ro)}
            return run_probe(env, "lifecycle", keys, {"rw": "rw", "ro": "ro", "bucket": bucket})


@pytest.mark.parametrize("step", SUCCEEDS)
def test_read_write_key_step_succeeds(lifecycle_steps, step):
    assert lifecycle_steps[step] == 200, lifecycle_steps


@pytest.mark.parametrize("step", HOLDS)
def test_round_trips_hold(lifecycle_steps, step):
    assert lifecycle_steps[step] is True, lifecycle_steps


@pytest.mark.parametrize("step", REFUSED_FOR_READ_ONLY)
def test_read_only_key_cannot_write(lifecycle_steps, step):
    assert lifecycle_steps[step] == DENIED, lifecycle_steps
