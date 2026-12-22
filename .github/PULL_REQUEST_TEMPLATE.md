## Summary

<!-- What the code does now, in one or two sentences. -->

## Why this PR

<!-- The problem or request behind the change, and why it matters now. Add "Fixes #<issue>" if it closes an issue. -->

## Testing

<!-- Commands you ran and their results. The license header check reads tracked files only, so git add new .go files first. -->

- [ ] `make check` passes
- [ ] `go test -race -count=1 ./...` passes
- [ ] `make generate` was run and its diff reviewed, if API types changed
- [ ] `make test-e2e-unit` passes, if the e2e suite changed
- [ ] `make test-e2e` was run against a cluster, if driver behavior changed. Name the cluster. On kind, MinIO stands in for the object store.

## Unit tests

- [ ] Each new or changed code path has a test, including each error return
- [ ] Cases that differ only in data are a table with named `t.Run` subtests
- [ ] Tests check returned values, written objects and gRPC codes; errors are matched with `errors.Is` or `status.Code`, never by message text
- [ ] No network and no fixed sleeps; waits are bounded polls that name what they wait for
- [ ] Fakes are hand-written, live in the package's test files, and return the real system's errors
- [ ] A bug fix includes a test that fails without the fix
- [ ] Statement coverage of the changed packages did not drop (`go test -cover ./...`)

## Important notes

<!-- Where to start reading, risks, behavior or compatibility changes (driver name, exit codes, RBAC, CRDs, manifests), upgrade or rollback steps, known limitations and follow-up work. Write None if there are none. -->

## Checklist

- [ ] No secrets, credentials, or kubeconfig content in the diff
- [ ] No internal links, hostnames, or ticket references
- [ ] Each commit is one logical change
