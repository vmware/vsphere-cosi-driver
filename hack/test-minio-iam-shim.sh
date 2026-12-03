#!/bin/bash

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# test-minio-iam-shim.sh [--integration]: runs the MinIO IAM shim's unit tests. With
# --integration, also runs its integration tests against a throwaway MinIO container started
# from the image the kind testbed pins.

set -o errexit
set -o nounset
set -o pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}/test/minio-iam-shim"

go test -race -count=1 ./...

[[ "${1:-}" == "--integration" ]] || exit 0

# Read from the deploy script so the two cannot drift; MINIO_IMAGE overrides both.
pinned="$(sed -n 's/^MINIO_IMAGE="\${MINIO_IMAGE:-\(.*\)}"$/\1/p' "${ROOT}/hack/deploy-kind-cluster.sh")"
image="${MINIO_IMAGE:-${pinned}}"
[[ -n "${image}" ]] || { echo "error: no MinIO image pinned in hack/deploy-kind-cluster.sh" >&2; exit 1; }

# The root pair must match rootUser and rootSecret in the shim's tests.
name="minio-iam-shim-test-$$"
docker run --detach --rm --name "${name}" --publish 127.0.0.1::9000 \
  --env MINIO_ROOT_USER=minioadmin --env MINIO_ROOT_PASSWORD=minioadmin123 \
  "${image}" minio server /data >/dev/null
trap 'docker rm --force "${name}" >/dev/null' EXIT

endpoint="http://$(docker port "${name}" 9000/tcp | head -n 1)"
for _ in $(seq 60); do
  curl --silent --fail "${endpoint}/minio/health/ready" >/dev/null && break
  sleep 1
done
curl --silent --fail "${endpoint}/minio/health/ready" >/dev/null ||
  { echo "error: MinIO at ${endpoint} did not become ready" >&2; exit 1; }

MINIO_IAM_SHIM_TEST_ENDPOINT="${endpoint}" go test -tags integration -count=1 -run Integration ./...
