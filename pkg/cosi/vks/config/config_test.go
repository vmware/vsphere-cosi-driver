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

package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

const testUID = "dbed97f6-3291-4a28-a0cc-7c3f0203478b"

// testCA returns a self-signed CA certificate in PEM form.
func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestIsCanonicalUID(t *testing.T) {
	tests := []struct {
		name string
		uid  types.UID
		want bool
	}{
		{"canonical", testUID, true},
		{"upper case", types.UID(strings.ToUpper(testUID)), false},
		{"empty", "", false},
		{"one character short", types.UID(testUID[:len(testUID)-1]), false},
		{"no hyphens", types.UID(strings.ReplaceAll(testUID, "-", "")), false},
		{"surrounding space", " " + testUID, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsCanonicalUID(tt.uid); got != tt.want {
				t.Errorf("IsCanonicalUID(%q) = %v, want %v", tt.uid, got, tt.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	ca := testCA(t)
	goodConf := "[GC]\nendpoint = \"10.0.0.1\"\nport = \"6443\"\ntanzukubernetescluster-uid = \"" + testUID + "\"\n"
	goodFiles := map[string]string{"token": "tok\n", "ca.crt": ca, "namespace": "  sv-ns \n"}

	tests := []struct {
		name        string
		files       map[string]string // overrides for token, ca.crt, namespace: "-" removes the file, "<dir>" makes a directory
		conf        string            // "" means goodConf, "-" no config file, "<empty>" an empty file, "<dir>" a directory
		wantErr     error
		wantField   Field
		wantPathErr bool   // the error must wrap an *fs.PathError
		wantMsg     string // substring of the error text
		wantHost    string
		wantNS      string
	}{
		{name: "quoted IPv4 endpoint and whitespace-padded namespace", wantHost: "https://10.0.0.1:6443", wantNS: "sv-ns"},
		{name: "IPv6 endpoint", conf: "[gc]\nENDPOINT=fd00::1\nport=443\ntanzukubernetescluster-uid=" + testUID + "\n",
			wantHost: "https://[fd00::1]:443", wantNS: "sv-ns"},
		{name: "comments and other sections ignored",
			conf:     "# c\n[Other]\nendpoint=bad\n[GC]\n; c\nendpoint=h\nport=1\ntanzukubernetescluster-uid=" + testUID + "\n[Other]\nendpoint=bad\nport=2",
			wantHost: "https://h:1", wantNS: "sv-ns"},
		{name: "token missing", files: map[string]string{"token": "-"}, wantErr: ErrMissing, wantField: FieldToken},
		{name: "token empty", files: map[string]string{"token": " \n"}, wantErr: ErrEmpty, wantField: FieldToken},
		{name: "ca missing", files: map[string]string{"ca.crt": "-"}, wantErr: ErrMissing, wantField: FieldCA},
		{name: "ca empty", files: map[string]string{"ca.crt": ""}, wantErr: ErrEmpty, wantField: FieldCA},
		{name: "ca not PEM", files: map[string]string{"ca.crt": "junk"}, wantErr: ErrInvalid, wantField: FieldCA},
		{name: "namespace missing", files: map[string]string{"namespace": "-"}, wantErr: ErrMissing, wantField: FieldNamespace},
		{name: "namespace empty", files: map[string]string{"namespace": "\n"}, wantErr: ErrEmpty, wantField: FieldNamespace},
		{name: "namespace invalid", files: map[string]string{"namespace": "Bad_NS"}, wantErr: ErrInvalid, wantField: FieldNamespace, wantMsg: `namespace file is invalid: "Bad_NS"`},
		{name: "config file missing", conf: "-", wantErr: ErrMissing, wantField: FieldConfig},
		{name: "config file empty", conf: "<empty>", wantErr: ErrEmpty, wantField: FieldConfig, wantMsg: "config file is empty"},
		{name: "config file whitespace", conf: " \n\t\n", wantErr: ErrEmpty, wantField: FieldConfig},
		{name: "config line over scanner limit", conf: "[GC]\nendpoint=" + strings.Repeat("a", 70000) + "\n", wantErr: ErrInvalid, wantField: FieldConfig},
		{name: "token is a directory", files: map[string]string{"token": "<dir>"}, wantErr: ErrUnreadable, wantField: FieldToken, wantPathErr: true},
		{name: "endpoint whitespace only after unquoting", conf: "[GC]\nendpoint=\" \"\nport=1\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrEmpty, wantField: FieldEndpoint},
		{name: "endpoint with inline comment", conf: "[GC]\nendpoint=h ; sv\nport=1\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrInvalid, wantField: FieldEndpoint},
		{name: "uppercase DNS endpoint", conf: "[GC]\nendpoint=Supervisor.Corp.Example\nport=1\ntanzukubernetescluster-uid=" + testUID, wantHost: "https://Supervisor.Corp.Example:1", wantNS: "sv-ns"},
		{name: "trailing-dot DNS endpoint", conf: "[GC]\nendpoint=supervisor.corp.example.\nport=1\ntanzukubernetescluster-uid=" + testUID, wantHost: "https://supervisor.corp.example.:1", wantNS: "sv-ns"},
		{name: "endpoint with two trailing dots", conf: "[GC]\nendpoint=h..\nport=1\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrInvalid, wantField: FieldEndpoint},
		{name: "port with plus sign", conf: "[GC]\nendpoint=h\nport=+443\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrInvalid, wantField: FieldPort},
		{name: "port zero", conf: "[GC]\nendpoint=h\nport=0\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrInvalid, wantField: FieldPort},
		{name: "endpoint missing", conf: "[GC]\nport=1\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrMissing, wantField: FieldEndpoint},
		{name: "endpoint empty", conf: "[GC]\nendpoint=\nport=1\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrEmpty, wantField: FieldEndpoint},
		{name: "endpoint outside GC section", conf: "endpoint=h\n[GC]\nport=1\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrMissing, wantField: FieldEndpoint},
		{name: "port missing", conf: "[GC]\nendpoint=h\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrMissing, wantField: FieldPort},
		{name: "port empty", conf: "[GC]\nendpoint=h\nport=\"\"\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrEmpty, wantField: FieldPort},
		{name: "port not numeric", conf: "[GC]\nendpoint=h\nport=https\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrInvalid, wantField: FieldPort},
		{name: "port one over maximum", conf: "[GC]\nendpoint=h\nport=65536\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrInvalid, wantField: FieldPort},
		{name: "port at maximum", conf: "[GC]\nendpoint=h\nport=65535\ntanzukubernetescluster-uid=" + testUID, wantHost: "https://h:65535", wantNS: "sv-ns"},
		{name: "namespace is a subdomain but not a label", files: map[string]string{"namespace": "sv.ns"}, wantErr: ErrInvalid, wantField: FieldNamespace},
		{name: "namespace 64 characters", files: map[string]string{"namespace": strings.Repeat("a", 64)}, wantErr: ErrInvalid, wantField: FieldNamespace},
		{name: "ca.crt is a directory", files: map[string]string{"ca.crt": "<dir>"}, wantErr: ErrUnreadable, wantField: FieldCA, wantPathErr: true},
		{name: "namespace is a directory", files: map[string]string{"namespace": "<dir>"}, wantErr: ErrUnreadable, wantField: FieldNamespace, wantPathErr: true},
		{name: "config file is a directory", conf: "<dir>", wantErr: ErrUnreadable, wantField: FieldConfig, wantPathErr: true},
		{name: "GC line without equals sign is ignored", conf: "[GC]\nendpoint\nport=1\ntanzukubernetescluster-uid=" + testUID, wantErr: ErrMissing, wantField: FieldEndpoint},
		{name: "uid missing", conf: "[GC]\nendpoint=h\nport=1\n", wantErr: ErrMissing, wantField: FieldUID},
		{name: "uid empty", conf: "[GC]\nendpoint=h\nport=1\ntanzukubernetescluster-uid=\n", wantErr: ErrEmpty, wantField: FieldUID},
		{name: "uid malformed", conf: "[GC]\nendpoint=h\nport=1\ntanzukubernetescluster-uid=not-a-uid\n", wantErr: ErrInvalid, wantField: FieldUID},
		{name: "uid uppercase", conf: "[GC]\nendpoint=h\nport=1\ntanzukubernetescluster-uid=DBED97F6-3291-4A28-A0CC-7C3F0203478B\n", wantErr: ErrInvalid, wantField: FieldUID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup
			dir := t.TempDir()
			for name, content := range goodFiles {
				if o, ok := tt.files[name]; ok {
					content = o
				}
				if content == "-" {
					continue
				}
				if content == "<dir>" {
					if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			conf := tt.conf
			switch conf {
			case "":
				conf = goodConf
			case "<empty>":
				conf = ""
			}
			confPath := filepath.Join(t.TempDir(), "pvcosi.conf")
			if conf == "<dir>" {
				if err := os.Mkdir(confPath, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if conf != "-" {
				if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// Act
			got, err := Load(dir, confPath)

			// Validate
			if tt.wantErr != nil {
				var le *Error
				if !errors.Is(err, tt.wantErr) || !errors.As(err, &le) || le.Field != tt.wantField {
					t.Fatalf("Load error = %v, want %v for %q", err, tt.wantErr, tt.wantField)
				}
				if got != nil {
					t.Fatalf("Load returned config %+v with error", got)
				}
				var pe *fs.PathError
				if tt.wantPathErr && !errors.As(err, &pe) {
					t.Errorf("Load error = %v, want it to wrap an *fs.PathError", err)
				}
				if !strings.Contains(err.Error(), tt.wantMsg) {
					t.Errorf("Load error text = %q, want substring %q", err.Error(), tt.wantMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got.Rest.Host != tt.wantHost {
				t.Errorf("Host = %q, want %q", got.Rest.Host, tt.wantHost)
			}
			if got.Rest.BearerTokenFile != filepath.Join(dir, "token") || got.Rest.BearerToken != "" {
				t.Errorf("BearerTokenFile = %q, BearerToken = %q; want file path and no token value",
					got.Rest.BearerTokenFile, got.Rest.BearerToken)
			}
			if got.Rest.CAFile != filepath.Join(dir, "ca.crt") {
				t.Errorf("CAFile = %q", got.Rest.CAFile)
			}
			want := ClusterIdentity{Namespace: tt.wantNS, UID: types.UID(testUID)}
			if got.Cluster != want {
				t.Errorf("Cluster = %+v, want %+v", got.Cluster, want)
			}
		})
	}
}
