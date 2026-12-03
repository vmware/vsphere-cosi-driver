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

package main

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// requirements returns every module version listed in a go.mod file, by module path.
func requirements(t *testing.T, path string) map[string]string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	versions := map[string]string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(scanner.Text()), "require "))
		if len(fields) >= 2 && strings.Contains(fields[0], ".") && strings.HasPrefix(fields[1], "v") {
			versions[fields[0]] = fields[1]
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return versions
}

// The shim's tests drive the driver's IAM client, so they must build it with the AWS SDK
// the driver ships; otherwise they prove the protocol against a different client.
func TestAWSSDKMatchesDriver(t *testing.T) {
	driver := requirements(t, "../../go.mod")
	shim := requirements(t, "go.mod")

	checked := 0
	for path, want := range driver {
		if !strings.HasPrefix(path, "github.com/aws/") {
			continue
		}
		checked++
		if got := shim[path]; got != want {
			t.Errorf("%s is %q in the shim's go.mod but %s in the driver's; run go get %s@%s",
				path, got, want, path, want)
		}
	}
	if checked == 0 {
		t.Fatal("found no AWS SDK module in the driver's go.mod")
	}
}
