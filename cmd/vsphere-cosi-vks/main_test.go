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

import "testing"

func TestParseOptions(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    string
		wantErr bool
	}{
		{name: "default address", want: defaultHealthProbeBindAddress},
		{name: "custom address", args: []string{"--health-probe-bind-address=127.0.0.1:9000"}, want: "127.0.0.1:9000"},
		{name: "empty address", args: []string{"--health-probe-bind-address="}, wantErr: true},
		{name: "unexpected argument", args: []string{"extra"}, wantErr: true},
		{name: "unknown flag", args: []string{"--unknown"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOptions(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseOptions(%q) error = %v, wantErr %v", tc.args, err, tc.wantErr)
			}
			if err == nil && got.healthProbeBindAddress != tc.want {
				t.Fatalf("parseOptions(%q) address = %q, want %q", tc.args, got.healthProbeBindAddress, tc.want)
			}
		})
	}
}
