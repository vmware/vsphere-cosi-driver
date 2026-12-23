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

package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

// iamAnswer returns an IAM query-API response body for the given result element.
func iamAnswer(action, result string) string {
	return `<` + action + `Response xmlns="https://iam.amazonaws.com/doc/2010-05-08/">` +
		`<` + action + `Result>` + result + `</` + action + `Result></` + action + `Response>`
}

// TestGetUserPolicyRejectsUnreadableDocuments checks the responses that cannot be turned
// into a policy. Callers treat ErrInvalidDocument as "differs" and rewrite the policy.
func TestGetUserPolicyRejectsUnreadableDocuments(t *testing.T) {
	tests := []struct {
		name   string
		result string
	}{
		{
			name:   "document missing",
			result: `<UserName>ba-user</UserName><PolicyName>cosi</PolicyName>`,
		},
		{
			name:   "document is not percent-encoded",
			result: `<UserName>ba-user</UserName><PolicyName>cosi</PolicyName><PolicyDocument>%zz</PolicyDocument>`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := iamAnswer("GetUserPolicy", tc.result)
			be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/xml")
				_, _ = io.WriteString(w, body)
			}))
			defer closeServer()

			document, err := be.GetUserPolicy(context.Background(), "ba-user", "cosi")
			if !errors.Is(err, ErrInvalidDocument) {
				t.Fatalf("GetUserPolicy error = %v, want ErrInvalidDocument", err)
			}
			if document != "" {
				t.Fatalf("GetUserPolicy returned %q alongside the error", document)
			}
		})
	}
}

// TestCreateAccessKeyWithoutKeyMaterialFails checks that a CreateAccessKey answer that
// lacks either half of the key pair is an error, and never a partial credential.
func TestCreateAccessKeyWithoutKeyMaterialFails(t *testing.T) {
	tests := []struct {
		name   string
		result string
	}{
		{name: "no key", result: ``},
		{
			name:   "key id without secret",
			result: `<AccessKey><AccessKeyId>TESTKEYONLYID00000001</AccessKeyId><Status>Active</Status><UserName>ba-user</UserName></AccessKey>`,
		},
		{
			name:   "secret without key id",
			result: `<AccessKey><SecretAccessKey>secret-only</SecretAccessKey><Status>Active</Status><UserName>ba-user</UserName></AccessKey>`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := iamAnswer("CreateAccessKey", tc.result)
			be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/xml")
				_, _ = io.WriteString(w, body)
			}))
			defer closeServer()

			credential, err := be.CreateAccessKey(context.Background(), "ba-user")
			if err == nil {
				t.Fatal("CreateAccessKey succeeded without a complete key pair")
			}
			if credential != (store.Credential{}) {
				t.Fatalf("CreateAccessKey returned %+v alongside the error", credential)
			}
		})
	}
}
