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

# Build and image workflow

This repository has two image-build paths:

| Path | Command | Use |
| --- | --- | --- |
| Development | `make dev-image` | Fast local iteration and testbed deployment. Go builds on the host; Docker only assembles the Photon runtime image. |
| Release | `make images` | Reproducible release image. Docker runs the Go builder stage from `images/driver/Dockerfile`. |

## Development image

The development path keeps Go's compiler and module caches on the host. It produces a Linux
binary in `.build/bin/`, then copies that binary into a cached Photon image. No `go.mod` or
`go.sum` files are sent to the development Docker build, and no Go modules are downloaded in
that build.

```bash
# Build vsphere-cosi:dev for linux/amd64.
make dev-image

# Choose an image name and tag.
make dev-image DEV_IMAGE=vsphere-cosi:local

# Show every BuildKit step explicitly.
BUILDX_PROGRESS=plain make dev-image
```

The target prints the host-build phase, image assembly settings, cache mode, and the resulting
image ID. The default values are:

```text
GOOS=linux
GOARCH=amd64
BASE_IMAGE=photon:5.0
DEV_IMAGE=vsphere-cosi:dev
```

`dev-image` requires `GOOS=linux`. Set `GOARCH` to match the runtime or testbed architecture:

```bash
make dev-image GOOS=linux GOARCH=arm64 DEV_IMAGE=vsphere-cosi:arm64-dev
```

The binary and image must use the same architecture. On macOS, Docker Desktop/buildx can build
and run an `amd64` image through emulation when the host is `arm64`.

## Local kind deployment

`make local-dev` uses `hack/deploy-kind-cluster.sh`. The script detects the kind node
architecture and invokes `make dev-image` with the matching `GOARCH`; it then loads the image
into kind. Re-running the command rebuilds the image only when the tracked driver inputs or
image-build files have changed.

```bash
make local-dev
make local-dev ARGS="-c another-context"
make local-dev-teardown
```

## Release image

Release images use the multi-stage Dockerfile and compile inside the pinned Go builder image:

```bash
make images
```

The resulting image is tagged as `vsphere-cosi-linux-amd64:<version>`. The release path is
separate from `make dev-image`; do not use a development image as a release artifact.

## Cache and cleanup

The host Go cache is used automatically by `go build`. Docker reuses the Photon base layer and
the runtime assembly layer when the binary is unchanged.

```bash
# Remove locally built binaries.
make clean

# Inspect the local development image.
docker image inspect vsphere-cosi:dev

# Remove a development image when needed.
docker image rm vsphere-cosi:dev
```

If Docker cannot build, verify that Docker Desktop is running and that buildx is available:

```bash
docker version
docker buildx version
```
