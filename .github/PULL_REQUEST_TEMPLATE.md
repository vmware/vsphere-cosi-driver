## Summary

<!-- What the code does now, in one or two sentences. -->

## Issue / Jira

<!-- Fixes #<number> for a GitHub issue. Team members add the Jira key as a bare key, with no link. Write None if there is none. -->

## Why this PR

<!-- The problem or request behind the change, and why it matters now. -->

## Testing

<!-- Commands you ran and their results. The license header check reads tracked files only, so git add new .go files first. -->

- [ ] `make check` passes
- [ ] `go test -race -count=1 ./...` passes
- [ ] `make generate` was run and its diff reviewed, if API types changed
- [ ] `make test-e2e-unit` passes, if the e2e suite changed
- [ ] `make test-e2e` was run against a cluster, if driver behavior changed. Name the cluster. On kind, MinIO stands in for the object store.

## Unit tests

- [ ] New code paths, including error returns, have tests
- [ ] Data-driven cases use table tests with named `t.Run` subtests
- [ ] Tests assert results and gRPC codes; errors use `errors.Is` or `status.Code`
- [ ] No network or fixed sleeps; fakes are hand-written in the package's test files
- [ ] Bug fixes include a test that fails without the fix
- [ ] Changed packages keep their statement coverage (`go test -cover ./...`)

## Important notes

<!-- Where to start reading, risks, behavior or compatibility changes (driver name, exit codes, RBAC, CRDs, manifests), upgrade or rollback steps, known limitations and follow-up work. Write None if there are none. -->

## Checklist

- [ ] No secrets, credentials, or kubeconfig content in the diff
- [ ] No internal links or hostnames. A bare Jira key is fine; a link is not.
- [ ] Each commit is one logical change
