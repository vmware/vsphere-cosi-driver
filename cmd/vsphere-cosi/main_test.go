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
	"testing"

	"k8s.io/client-go/rest"
)

func TestConfigureKubernetesClient(t *testing.T) {
	config := &rest.Config{QPS: 5, Burst: 10}
	configureKubernetesClient(config)
	if config.QPS != kubernetesClientQPS {
		t.Fatalf("QPS = %v, want %v", config.QPS, kubernetesClientQPS)
	}
	if config.Burst != kubernetesClientBurst {
		t.Fatalf("burst = %d, want %d", config.Burst, kubernetesClientBurst)
	}
}
