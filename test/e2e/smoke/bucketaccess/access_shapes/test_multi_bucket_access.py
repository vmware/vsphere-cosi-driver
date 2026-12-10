"""One BucketAccess over several claims applies each bucket's own modes and reaches no other bucket."""

from contextlib import ExitStack

import pytest

from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.modes import DATA_RO, DATA_RW
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique
from smoke.bucketaccess.support.workload import (
    DENIED, delete_object, get_object, list_objects, put_object, run_probe, statuses,
)

pytestmark = [pytest.mark.bucketaccess, pytest.mark.access_shapes]


def test_each_bucket_gets_its_own_modes(env, multi_access_class):
    """Bucket A read-only, bucket B read-write, bucket C not listed: one key, three outcomes."""
    secret_a, secret_b = unique("pytest-cosi-mb", 2)
    with temporary_claim(env) as (claim_a, bucket_a), temporary_claim(env) as (claim_b, bucket_b), \
            temporary_claim(env) as (_, bucket_c):
        with bucket_access(env, [(claim_a, secret_a, DATA_RO), (claim_b, secret_b, DATA_RW)],
                           access_class=multi_access_class):
            keys = {"a": read_credentials(env, secret_a), "b": read_credentials(env, secret_b)}
            assert keys["a"]["AWS_ACCESS_KEY_ID"] == keys["b"]["AWS_ACCESS_KEY_ID"], \
                "one BucketAccess must use one credential across its buckets"
            calls = [put_object("seed", "b", bucket_b)]
            for bucket in (bucket_a, bucket_b, bucket_c):
                calls += [put_object(f"{bucket}:put", "a", bucket), get_object(f"{bucket}:get", "a", bucket),
                          list_objects(f"{bucket}:list", "a", bucket)]
            calls.append(delete_object("cleanup", "b", bucket_b))
            got = statuses(run_probe(env, "exec", keys, calls))

    assert got[f"{bucket_a}:put"] == DENIED
    assert DENIED not in (got[f"{bucket_a}:get"], got[f"{bucket_a}:list"])
    assert DENIED not in (got[f"{bucket_b}:put"], got[f"{bucket_b}:get"], got[f"{bucket_b}:list"])
    assert {got[f"{bucket_c}:{op}"] for op in ("put", "get", "list")} == {DENIED}


@pytest.mark.parametrize("count", [3, 8])
def test_policy_covers_every_listed_bucket_and_only_those(env, multi_access_class, count):
    secrets = unique("pytest-cosi-mn", count)
    with ExitStack() as stack:
        claims = [stack.enter_context(temporary_claim(env)) for _ in range(count)]
        _, outsider = stack.enter_context(temporary_claim(env))
        stack.enter_context(bucket_access(
            env, [(claim, secret, DATA_RW) for (claim, _), secret in zip(claims, secrets)],
            access_class=multi_access_class, timeout=env.smoke.timeout * 2))
        keys = {"k": read_credentials(env, secrets[0])}
        calls = [put_object(f"in:{bucket}", "k", bucket) for _, bucket in claims]
        calls.append(put_object("out", "k", outsider))
        calls += [delete_object(f"clean:{bucket}", "k", bucket) for _, bucket in claims]
        got = statuses(run_probe(env, "exec", keys, calls))

    assert all(got[f"in:{bucket}"] != DENIED for _, bucket in claims), got
    assert got["out"] == DENIED
