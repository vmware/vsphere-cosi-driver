# ObjectStoreAccessPolicy tests

| File | What it proves |
| --- | --- |
| `test_objectstore_access_policy.py` | The policy allows the claim namespace |
| `test_access_policy_enforcement.py` | The policy exists and is used: a claim and an access succeed when it allows the store, and are refused with `PermissionDenied` when it excludes the store or is missing. A refused claim becomes ready once the policy is restored, a refused access is granted after restore, and an existing access can still be revoked with the policy gone |
