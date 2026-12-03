/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command minio-iam-shim serves the AWS IAM calls the vSphere COSI driver makes, backed by
// MinIO users, canned policies and service accounts. It is test infrastructure for the
// kind testbed; see README.md for what it can and cannot prove.
package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/minio/madmin-go/v3"
)

func main() {
	if err := run(); err != nil {
		slog.Error("minio-iam-shim failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	endpoint := envOr("MINIO_ENDPOINT", "http://127.0.0.1:9000")
	listen := envOr("LISTEN_ADDRESS", ":9100")
	rootUser, rootPassword := os.Getenv("MINIO_ROOT_USER"), os.Getenv("MINIO_ROOT_PASSWORD")
	if rootUser == "" || rootPassword == "" {
		return fmt.Errorf("MINIO_ROOT_USER and MINIO_ROOT_PASSWORD are required")
	}

	admin, err := newAdmin(endpoint, rootUser, rootPassword)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              listen,
		Handler:           newShim(admin, rootUser),
		ReadHeaderTimeout: 10 * time.Second,
	}
	slog.Info("serving IAM", "listen", listen, "minio", endpoint)
	return server.ListenAndServe()
}

func newAdmin(endpoint, rootUser, rootPassword string) (*madmin.AdminClient, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("MINIO_ENDPOINT %q is not an http or https URL", endpoint)
	}
	return madmin.New(parsed.Host, rootUser, rootPassword, parsed.Scheme == "https")
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
