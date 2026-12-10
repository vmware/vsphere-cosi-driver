"""The bytes a key writes are the bytes another key reads, and each mode sees only its own view."""

import uuid

import pytest

from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.modes import DATA_RO, DATA_RW, DATA_WO
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique
from smoke.bucketaccess.support.workload import (
    DENIED, bodies, delete_object, get_object, list_objects, put_object, run_probe, statuses,
)

pytestmark = [pytest.mark.bucketaccess, pytest.mark.permissions]


def test_content_round_trips_between_keys_and_modes_see_their_own_view(env):
    secret_rw, secret_ro, secret_wo = unique("pytest-cosi-rt", 3)
    payload = f"hello-{uuid.uuid4().hex}"
    replacement = "second-version"
    key = "round-trip/object.txt"
    with temporary_claim(env) as (claim, bucket):
        with bucket_access(env, [(claim, secret_rw, DATA_RW)]), \
                bucket_access(env, [(claim, secret_ro, DATA_RO)]), \
                bucket_access(env, [(claim, secret_wo, DATA_WO)]):
            keys = {"rw": read_credentials(env, secret_rw), "ro": read_credentials(env, secret_ro),
                    "wo": read_credentials(env, secret_wo)}
            result = run_probe(env, "exec", keys, [
                put_object("rw-put", "rw", bucket, key, payload),
                get_object("rw-get", "rw", bucket, key),
                get_object("ro-get", "ro", bucket, key),
                get_object("ro-range", "ro", bucket, key, headers={"range": "bytes=0-4"}),
                list_objects("ro-list", "ro", bucket),
                get_object("wo-get", "wo", bucket, key),
                put_object("wo-overwrite", "wo", bucket, key, replacement),
                get_object("ro-get-after-overwrite", "ro", bucket, key),
                delete_object("rw-delete", "rw", bucket, key),
                get_object("rw-get-after-delete", "rw", bucket, key),
            ])
    got, body = statuses(result), bodies(result)
    assert got["rw-put"] == 200 and body["rw-get"] == payload, "a key reads back exactly what was written"
    assert body["ro-get"] == payload, "another key sees the same bytes"
    assert got["ro-range"] == 206 and body["ro-range"] == payload[:5], "a ranged read returns the range"
    assert key in body["ro-list"], "the listing contains the key"
    assert got["wo-get"] == DENIED, "a write-only key cannot read back"
    assert got["wo-overwrite"] == 200 and body["ro-get-after-overwrite"] == replacement, "a write-only key can overwrite"
    assert got["rw-delete"] in (200, 204) and got["rw-get-after-delete"] == 404, "a delete removes the object"
