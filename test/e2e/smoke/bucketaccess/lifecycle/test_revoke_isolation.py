"""Revoking one BucketAccess stops its key and leaves every other access on the bucket working."""

import pytest

from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.modes import DATA_RO, DATA_RW
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, delete_bucket_access, unique
from smoke.bucketaccess.support.workload import (
    DENIED, delete_object, get_object, put_object, run_probe, statuses,
)

pytestmark = [pytest.mark.bucketaccess, pytest.mark.lifecycle]


def test_revoked_key_stops_and_the_others_keep_working(env):
    secret_x, secret_y, secret_z = unique("pytest-cosi-rv", 3)
    with temporary_claim(env) as (claim, bucket):
        # z is a third read-write access kept alive so the probe can clean up the object afterwards.
        with bucket_access(env, [(claim, secret_x, DATA_RW)]) as (access_x, _), \
                bucket_access(env, [(claim, secret_y, DATA_RO)]), \
                bucket_access(env, [(claim, secret_z, DATA_RW)]):
            keys = {name: read_credentials(env, secret)
                    for name, secret in (("x", secret_x), ("y", secret_y), ("z", secret_z))}
            before = statuses(run_probe(env, "exec", keys, [
                put_object("x-put", "x", bucket), get_object("y-get", "y", bucket)]))
            delete_bucket_access(env, access_x, [secret_x])
            after = statuses(run_probe(env, "exec", keys, [
                put_object("x-put", "x", bucket), get_object("x-get", "x", bucket),
                get_object("y-get", "y", bucket), put_object("y-put", "y", bucket),
                delete_object("cleanup", "z", bucket)]))

    assert before == {"x-put": 200, "y-get": 200}
    assert after["x-put"] == DENIED and after["x-get"] == DENIED, "a revoked key must stop working"
    assert after["y-get"] == 200, "another access on the same bucket must keep working"
    assert after["y-put"] == DENIED, "a read-only access stays read-only"
