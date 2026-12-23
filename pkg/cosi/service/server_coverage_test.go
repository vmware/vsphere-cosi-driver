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

package service

import (
	"os"
	"path/filepath"
	"testing"
)

// TestListenRejectsEndpointsItCannotBind covers a socket path that cannot be cleared or bound.
// The driver must return an error and must not touch what it cannot own.
func TestListenRejectsEndpointsItCannotBind(t *testing.T) {
	t.Run("socket path is a non-empty directory", func(t *testing.T) {
		occupied := filepath.Join(t.TempDir(), "cosi.sock")
		if err := os.MkdirAll(occupied, 0o755); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(occupied, "keep")
		if err := os.WriteFile(keep, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}

		listener, err := listen("unix://" + occupied)
		if err == nil {
			_ = listener.Close()
			t.Fatal("listen replaced a non-empty directory")
		}
		if _, statErr := os.Stat(keep); statErr != nil {
			t.Fatalf("the directory was modified: %v", statErr)
		}
	})

	t.Run("socket directory does not exist", func(t *testing.T) {
		endpoint := "unix://" + filepath.Join(t.TempDir(), "missing", "cosi.sock")
		listener, err := listen(endpoint)
		if err == nil {
			_ = listener.Close()
			t.Fatal("listen succeeded without a socket directory")
		}
	})
}
