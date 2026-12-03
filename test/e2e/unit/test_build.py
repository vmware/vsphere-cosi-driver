"""Checks that the documented development image path stays host-build based."""

import os
import subprocess


ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))


def _read(*parts):
    with open(os.path.join(ROOT, *parts)) as f:
        return f.read()


def test_dev_image_builds_on_host_and_only_assembles_runtime_image():
    result = subprocess.run(
        ["make", "-n", "dev-image", "DEV_IMAGE=test/cosi:unit"],
        cwd=ROOT,
        check=True,
        capture_output=True,
        text=True,
    )
    commands = result.stdout

    assert "GOOS=linux GOARCH=amd64 go build" in commands
    assert "docker buildx build" in commands
    assert "--file images/driver/Dockerfile.dev" in commands
    assert "--build-arg BINARY=vsphere-cosi.linux_amd64" in commands
    assert "--tag test/cosi:unit" in commands
    assert "go.mod" not in commands
    assert "go.sum" not in commands


def test_dev_dockerfile_is_runtime_only():
    dockerfile = _read("images", "driver", "Dockerfile.dev")

    assert "ARG BASE_IMAGE=photon:5.0" in dockerfile
    assert "FROM ${BASE_IMAGE}" in dockerfile
    assert "COPY ${BINARY} /bin/vsphere-cosi" in dockerfile
    assert "RUN go build" not in dockerfile


def test_kind_deployment_reuses_dev_image_target():
    script = _read("hack", "deploy-kind-cluster.sh")

    assert "DRIVER_PATHS=(Makefile" in script
    assert 'make -C "${ROOT}" dev-image' in script


def test_minio_iam_shim_image_builds_on_host_and_only_assembles_runtime_image():
    result = subprocess.run(
        ["make", "-n", "minio-iam-shim-image", "SHIM_IMAGE=test/shim:unit"],
        cwd=ROOT,
        check=True,
        capture_output=True,
        text=True,
    )
    commands = result.stdout

    assert "cd test/minio-iam-shim" in commands
    assert "GOOS=linux GOARCH=amd64" in commands
    assert "go build" in commands
    assert "docker buildx build" in commands
    assert "--file images/minio-iam-shim/Dockerfile.dev" in commands
    assert "--build-arg BINARY=minio-iam-shim.linux_amd64" in commands
    assert "--tag test/shim:unit" in commands


def test_minio_iam_shim_dockerfile_is_runtime_only():
    dockerfile = _read("images", "minio-iam-shim", "Dockerfile.dev")

    assert "ARG BASE_IMAGE=photon:5.0" in dockerfile
    assert "FROM ${BASE_IMAGE}" in dockerfile
    assert "COPY ${BINARY} /bin/minio-iam-shim" in dockerfile
    assert "RUN go build" not in dockerfile


def test_kind_deployment_reuses_minio_iam_shim_image_target():
    script = _read("hack", "deploy-kind-cluster.sh")

    assert "SHIM_PATHS=(Makefile test/minio-iam-shim" in script
    assert 'make -C "${ROOT}" minio-iam-shim-image' in script
