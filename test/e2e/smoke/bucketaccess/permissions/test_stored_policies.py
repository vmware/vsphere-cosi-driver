"""The inline policy stored for each of the 63 users grants only what its modes allow.

The data-plane checks prove what a key can and cannot do. Some refused calls (ACL, versioning)
return 405 because the object store does not implement the API, which looks the same as a denial.
Reading the stored policy closes that gap: those actions must not be in any policy at all.
"""

import pytest

from smoke.bucketaccess.support import oracle

pytestmark = [pytest.mark.bucketaccess, pytest.mark.permissions]

NEVER_IN_A_POLICY = {
    "s3:GetBucketAcl", "s3:PutBucketAcl", "s3:PutBucketVersioning", "s3:GetBucketVersioning",
    "s3:GetBucketPolicy", "s3:PutBucketPolicy", "s3:DeleteBucketPolicy", "s3:DeleteBucket",
    "s3:ListAllMyBuckets", "s3:GetBucketLocation", "s3:ListBucketMultipartUploads",
    "s3:PutBucketObjectLockConfiguration", "s3:PutObjectAcl", "s3:DeleteBucketTagging",
}
COMBINATIONS = [oracle.combo_id(*c) for c in oracle.combinations() if c != (oracle.UNSET,) * 3]


def _as_list(value):
    return [value] if isinstance(value, str) else list(value)


def _statements(policy):
    return policy.get("Statement", [])


@pytest.mark.parametrize("cid", COMBINATIONS)
def test_policy_is_scoped_to_the_bucket_and_has_no_forbidden_action(cid, matrix_policies, bucket_claim):
    policy = matrix_policies.get(cid)
    assert policy and _statements(policy), f"{cid}: no stored policy was read back"
    bucket = bucket_claim["status"]["boundBucketName"]
    actions = {a for s in _statements(policy) for a in _as_list(s["Action"])}
    resources = {r for s in _statements(policy) for r in _as_list(s["Resource"])}

    assert all(s["Effect"] == "Allow" for s in _statements(policy)), f"{cid}: only Allow statements are expected"
    assert not {a for a in actions if a == "*" or a.endswith(":*")}, f"{cid}: wildcard action {actions}"
    assert not {a for a in actions if not a.startswith("s3:")}, f"{cid}: non-S3 action {actions}"
    assert not actions & NEVER_IN_A_POLICY, f"{cid}: forbidden actions {sorted(actions & NEVER_IN_A_POLICY)}"
    assert resources, f"{cid}: no resources"
    assert all(r in (f"arn:aws:s3:::{bucket}", f"arn:aws:s3:::{bucket}/*") for r in resources), \
        f"{cid}: resources outside the claim's bucket {bucket}: {sorted(resources)}"


def test_read_only_data_policy_has_no_write_action(matrix_policies):
    actions = {a for s in _statements(matrix_policies[oracle.combo_id(oracle.READ, oracle.UNSET, oracle.UNSET)])
               for a in _as_list(s["Action"])}
    assert not {a for a in actions if a.startswith(("s3:Put", "s3:Delete", "s3:Abort", "s3:Create"))}, actions
