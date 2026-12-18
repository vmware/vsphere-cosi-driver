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

	"go.uber.org/zap"
	"k8s.io/client-go/rest"
)

func TestNewLoggerSupportsDebugLevel(t *testing.T) {
	t.Setenv("VSPHERE_COSI_LOG_LEVEL", "debug")
	log, err := newLogger()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Sync() }()
	if !log.Desugar().Core().Enabled(zap.DebugLevel) {
		t.Fatal("debug logging is not enabled")
	}
}

func TestConfigureKubernetesClient(t *testing.T) {
	options, err := parseDriverOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	config := &rest.Config{QPS: 5, Burst: 10}
	configureKubernetesClient(config, options)
	if config.QPS != float32(kubernetesClientQPS) {
		t.Fatalf("QPS = %v, want %v", config.QPS, kubernetesClientQPS)
	}
	if config.Burst != kubernetesClientBurst {
		t.Fatalf("burst = %d, want %d", config.Burst, kubernetesClientBurst)
	}
}

func TestParseDriverOptionsOverridesKubernetesClientLimits(t *testing.T) {
	options, err := parseDriverOptions([]string{
		"--kubernetes-client-qps=12.5",
		"--kubernetes-client-burst=24",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.kubernetesClientQPS != 12.5 {
		t.Fatalf("QPS = %v, want 12.5", options.kubernetesClientQPS)
	}
	if options.kubernetesClientBurst != 24 {
		t.Fatalf("burst = %d, want 24", options.kubernetesClientBurst)
	}

	config := &rest.Config{}
	configureKubernetesClient(config, options)
	if config.QPS != 12.5 || config.Burst != 24 {
		t.Fatalf("configured Kubernetes client = QPS %v, burst %d; want 12.5 and 24", config.QPS, config.Burst)
	}
}

func TestParseDriverOptionsRejectsInvalidKubernetesClientLimits(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "zero qps", args: []string{"--kubernetes-client-qps=0"}},
		{name: "negative qps", args: []string{"--kubernetes-client-qps=-1"}},
		{name: "underflow qps", args: []string{"--kubernetes-client-qps=1e-50"}},
		{name: "not-a-number qps", args: []string{"--kubernetes-client-qps=NaN"}},
		{name: "zero burst", args: []string{"--kubernetes-client-burst=0"}},
		{name: "negative burst", args: []string{"--kubernetes-client-burst=-1"}},
		{name: "unexpected argument", args: []string{"unexpected"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseDriverOptions(test.args); err == nil {
				t.Fatal("expected invalid client settings to be rejected")
			}
		})
	}
}
