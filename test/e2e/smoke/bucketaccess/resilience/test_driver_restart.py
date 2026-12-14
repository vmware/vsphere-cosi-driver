"""A driver restart re-grants existing accesses: keys stay, permissions stay, weakened policies are repaired.

One restart serves every test in this module. The fixture prepares the accesses, restarts the
driver once, and records what each key could do before and after; the tests then check one
property each.
"""

from contextlib import ExitStack
from types import SimpleNamespace

import pytest

import e2e_wait
from smoke.bucketaccess.support.credentials import read_credentials, read_service_credentials
from smoke.bucketaccess.support.modes import DATA_RO, DATA_RW, DATA_WO
from smoke.bucketaccess.support.resources import bucket_access, temporary_claim, unique
from smoke.bucketaccess.support.rollout import restart_driver
from smoke.bucketaccess.support.workload import (
    DENIED, delete_object, get_object, put_object, run_probe, statuses,
)

pytestmark = [pytest.mark.bucketaccess, pytest.mark.resilience]

SIDECAR_SETTLE_SECONDS = 45  # the sidecar re-grants every existing access after a restart
WEAKENED_POLICY = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject"],"Resource":"*"}]}'


@pytest.fixture(scope="module")
def restart(env, matrix_accesses, matrix_results, other_bucket):
    """Prepare accesses, restart the driver once, and record before/after observations."""
    names = ("rw", "ro", "wo", "weakened")
    secrets = dict(zip(names, unique("pytest-cosi-rs", len(names))))
    live = [access for access in matrix_accesses if not access.rejected]

    def read_keys():
        keys = {name: read_credentials(env, secrets[name]) for name in names}
        return keys

    def what_each_key_can_do(keys, bucket, extra):
        return statuses(run_probe(env, "exec", keys, [
            put_object("rw-put", "rw", bucket), get_object("ro-get", "ro", bucket),
            put_object("ro-put", "ro", bucket), put_object("wo-put", "wo", bucket),
            get_object("wo-get", "wo", bucket), delete_object("cleanup", "rw", bucket), *extra]))

    with ExitStack() as stack:
        claim, bucket = stack.enter_context(temporary_claim(env))
        stack.enter_context(bucket_access(env, [(claim, secrets["rw"], DATA_RW)]))
        stack.enter_context(bucket_access(env, [(claim, secrets["ro"], DATA_RO)]))
        stack.enter_context(bucket_access(env, [(claim, secrets["wo"], DATA_WO)]))
        _, weakened_uid = stack.enter_context(bucket_access(env, [(claim, secrets["weakened"], DATA_RW)]))

        keys_before = read_keys()
        matrix_keys_before = {access.combo: read_credentials(env, access.secret_name) for access in live}
        before = what_each_key_can_do(keys_before, bucket, [])

        # Weaken one user's inline policy behind the driver's back, then confirm writes are blocked.
        weaken = {"id": "weaken", "creds": "svc", "service": "iam", "action": "PutUserPolicy",
                  "params": [["UserName", f"ba-{weakened_uid}"], ["PolicyName", "cosi-access"],
                             ["PolicyDocument", WEAKENED_POLICY]]}
        weakened = statuses(run_probe(env, "exec", {**keys_before, "svc": read_service_credentials(env)}, [
            weaken, {"sleep": 10}, put_object("put-after-weaken", "weakened", bucket)]))

        restart_driver(env)
        keys_after = read_keys()

        def repair_ready():
            status = statuses(run_probe(env, "exec", keys_after, [
                put_object("repair-wait", "weakened", bucket)]))["repair-wait"]
            if status == 200:
                return True, ""
            return False, f"the repaired policy still returns HTTP {status}"

        e2e_wait.until(repair_ready, "the driver to repair the weakened policy",
                       timeout=SIDECAR_SETTLE_SECONDS, interval=3)
        matrix_keys_after = {access.combo: read_credentials(env, access.secret_name) for access in live}
        after = what_each_key_can_do(keys_after, bucket, [])
        repaired = statuses(run_probe(env, "exec", keys_after, [
            put_object("put-after-repair", "weakened", bucket), delete_object("cleanup", "weakened", bucket)]))
        matrix_after = run_probe(env, "matrix", matrix_keys_after, extra_args=[other_bucket],
                                 timeout=max(env.smoke.timeout, 20 * len(live)))
        yield SimpleNamespace(
            keys_before=keys_before, keys_after=keys_after, before=before, after=after,
            weakened=weakened, repaired=repaired,
            matrix_keys_before=matrix_keys_before, matrix_keys_after=matrix_keys_after,
            matrix_before=matrix_results, matrix_after=matrix_after)


def test_restart_keeps_the_issued_keys(restart):
    assert restart.keys_before == restart.keys_after, "a repeat grant must keep the issued keys"


def test_restart_keeps_what_each_key_can_do(restart):
    assert restart.before == restart.after
    assert DENIED not in (restart.before["rw-put"], restart.before["ro-get"], restart.before["wo-put"])
    assert restart.before["ro-put"] == DENIED and restart.before["wo-get"] == DENIED


def test_restart_repairs_a_weakened_policy(restart):
    """If a user's inline policy changes behind the driver's back, the next grant restores it."""
    assert restart.weakened["weaken"] == 200
    assert restart.weakened["put-after-weaken"] == DENIED, "the weakened policy should block writes"
    assert restart.repaired["put-after-repair"] != DENIED, "the driver should have restored the policy"


def test_restart_keeps_every_key_of_the_63_accesses(restart):
    assert restart.matrix_keys_after == restart.matrix_keys_before, "a repeat grant must keep every issued key"


def test_restart_changes_no_permission_of_the_63_accesses(restart):
    assert restart.matrix_after == restart.matrix_before, "no combination may gain or lose a permission"
