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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/store"
)

func newTestBackend(t *testing.T, handler http.Handler) (*awsBackend, func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	backend, err := NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   "access",
		SecretKey:   "secret",
		IAMEndpoint: server.URL,
		S3Endpoint:  server.URL,
		Region:      "us-east-1",
	})
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	return backend.(*awsBackend), server.Close
}

func TestCreateBucketUsesRegionConstraint(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		body = string(data)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	be, err := NewObjectStoreBackend(&store.ServiceConfig{
		AccessKey:   "access",
		SecretKey:   "secret",
		IAMEndpoint: server.URL,
		S3Endpoint:  server.URL,
		Region:      "eu-west-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.CreateBucket(context.Background(), "reports"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "<LocationConstraint>eu-west-1</LocationConstraint>") {
		t.Fatalf("CreateBucket body does not contain the region constraint: %q", body)
	}
}

func TestCreateBucketAcceptsGenericAlreadyExistsWhenOwned(t *testing.T) {
	be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `<Error><Code>BucketAlreadyExists</Code></Error>`)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer closeServer()

	if err := be.CreateBucket(context.Background(), "reports"); err != nil {
		t.Fatalf("same-owner generic conflict should be idempotent: %v", err)
	}
}

func TestBucketExistsAcceptsHTTPNotFoundWithoutErrorCode(t *testing.T) {
	be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer closeServer()

	exists, err := be.BucketExists(context.Background(), "reports")
	if err != nil {
		t.Fatalf("HTTP 404 should mean the bucket is absent: %v", err)
	}
	if exists {
		t.Fatal("BucketExists returned true for HTTP 404")
	}
}

func TestGetUserPolicyDecodesDocument(t *testing.T) {
	be, closeServer := newTestBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if got := r.FormValue("Action"); got != "GetUserPolicy" {
			http.Error(w, "unexpected action "+got, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<GetUserPolicyResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><GetUserPolicyResult><PolicyDocument>%7B%22Statement%22%3A%5B%5D%7D</PolicyDocument></GetUserPolicyResult></GetUserPolicyResponse>`)
	}))
	defer closeServer()

	document, err := be.GetUserPolicy(context.Background(), "ba-user", "policy")
	if err != nil {
		t.Fatal(err)
	}
	if document != `{"Statement":[]}` {
		t.Fatalf("document = %q, want decoded JSON", document)
	}
}
