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
	"bufio"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
)

const (
	// DefaultProviderCredsDir holds the token, ca.crt and namespace files that VKS mounts into the pod.
	DefaultProviderCredsDir = "/etc/cloud/pvcosi-provider"
	// DefaultConfigPath is the INI file carrying the [GC] section.
	DefaultConfigPath = "/etc/cloud/pvcosi-config/pvcosi.conf"

	tokenFileName     = "token"
	caFileName        = "ca.crt"
	namespaceFileName = "namespace"
	gcSection         = "gc"
)

var (
	// ErrMissing means the file or key is absent.
	ErrMissing = errors.New("missing")
	// ErrEmpty means the file or key is present but holds no value.
	ErrEmpty = errors.New("empty")
	// ErrUnreadable means a read failure other than absence; the OS error is preserved.
	ErrUnreadable = errors.New("unreadable")
	// ErrInvalid means the value is present but malformed.
	ErrInvalid = errors.New("invalid")
)

// Field names the input a load error is about.
type Field string

const (
	FieldToken     Field = "token file"
	FieldCA        Field = "ca.crt file"
	FieldNamespace Field = "namespace file"
	FieldConfig    Field = "config file"
	FieldEndpoint  Field = "[GC] endpoint"
	FieldPort      Field = "[GC] port"
	FieldUID       Field = "[GC] tanzukubernetescluster-uid"
)

// Error is a load failure for one Field. errors.Is matches its Reason, one of ErrMissing, ErrEmpty,
// ErrUnreadable and ErrInvalid, and errors.As finds the *Error to read Field from.
type Error struct {
	Field  Field
	Reason error
	Detail error
}

func (e *Error) Error() string {
	if e.Detail != nil {
		return fmt.Sprintf("%s is %v: %v", e.Field, e.Reason, e.Detail)
	}
	return fmt.Sprintf("%s is %v", e.Field, e.Reason)
}

func (e *Error) Unwrap() []error { return []error{e.Reason, e.Detail} }

var canonicalUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsCanonicalUID reports whether uid is a lowercase canonical UUID.
func IsCanonicalUID(uid types.UID) bool {
	return canonicalUID.MatchString(string(uid))
}

// Config is everything pvCOSI needs to reach the Supervisor.
type Config struct {
	// Rest authenticates with BearerTokenFile, so rotated tokens are re-read.
	Rest    *rest.Config
	Cluster ClusterIdentity
}

// Load reads the provider-creds directory credsDir and the INI file configPath. Use DefaultProviderCredsDir and
// DefaultConfigPath in production.
func Load(credsDir, configPath string) (*Config, error) {
	tokenPath := filepath.Join(credsDir, tokenFileName)
	if _, err := readTrimmed(FieldToken, tokenPath); err != nil {
		return nil, err
	}
	caPath := filepath.Join(credsDir, caFileName)
	ca, err := readTrimmed(FieldCA, caPath)
	if err != nil {
		return nil, err
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(ca)) {
		return nil, &Error{Field: FieldCA, Reason: ErrInvalid, Detail: errors.New("no PEM certificate found")}
	}
	namespace, err := readTrimmed(FieldNamespace, filepath.Join(credsDir, namespaceFileName))
	if err != nil {
		return nil, err
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return nil, &Error{Field: FieldNamespace, Reason: ErrInvalid,
			Detail: fmt.Errorf("%q: %s", namespace, strings.Join(errs, "; "))}
	}

	raw, err := readTrimmed(FieldConfig, configPath)
	if err != nil {
		return nil, err
	}
	gc, err := parseGC(raw)
	if err != nil {
		return nil, err
	}
	endpoint, err := requireKey(FieldEndpoint, gc, "endpoint")
	if err != nil {
		return nil, err
	}
	if net.ParseIP(endpoint) == nil &&
		len(validation.IsDNS1123Subdomain(strings.ToLower(strings.TrimSuffix(endpoint, ".")))) > 0 {
		return nil, &Error{Field: FieldEndpoint, Reason: ErrInvalid,
			Detail: fmt.Errorf("%q is not an IP address or DNS name", endpoint)}
	}
	port, err := requireKey(FieldPort, gc, "port")
	if err != nil {
		return nil, err
	}
	if n, perr := strconv.Atoi(port); perr != nil || !digitsOnly(port) || n < 1 || n > 65535 {
		return nil, &Error{Field: FieldPort, Reason: ErrInvalid, Detail: fmt.Errorf("%q is not a TCP port", port)}
	}
	uid, err := requireKey(FieldUID, gc, "tanzukubernetescluster-uid")
	if err != nil {
		return nil, err
	}
	cluster := ClusterIdentity{Namespace: namespace, UID: types.UID(uid)}
	if err := validateClusterUID(cluster.UID); err != nil {
		return nil, err
	}

	return &Config{
		Rest: &rest.Config{
			Host:            "https://" + net.JoinHostPort(endpoint, port),
			TLSClientConfig: rest.TLSClientConfig{CAFile: caPath},
			BearerTokenFile: tokenPath,
		},
		Cluster: cluster,
	}, nil
}

func validateClusterUID(uid types.UID) error {
	if !IsCanonicalUID(uid) {
		return &Error{Field: FieldUID, Reason: ErrInvalid,
			Detail: fmt.Errorf("%q is not a lowercase canonical UUID", uid)}
	}
	return nil
}

func readTrimmed(field Field, path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fileError(field, err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", &Error{Field: field, Reason: ErrEmpty}
	}
	return s, nil
}

func fileError(field Field, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return &Error{Field: field, Reason: ErrMissing, Detail: err}
	}
	return &Error{Field: field, Reason: ErrUnreadable, Detail: err}
}

func digitsOnly(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func requireKey(field Field, gc map[string]string, key string) (string, error) {
	v, ok := gc[key]
	if !ok {
		return "", &Error{Field: field, Reason: ErrMissing}
	}
	if v == "" {
		return "", &Error{Field: field, Reason: ErrEmpty}
	}
	return v, nil
}

// parseGC returns the lowercased keys of the [GC] section. Section and key names are case-insensitive, values may
// be double-quoted, and lines starting with # or ; are comments. Inline comments are not supported: they stay in the
// value and fail that key's validation.
func parseGC(data string) (map[string]string, error) {
	out := map[string]string{}
	inGC := false
	sc := bufio.NewScanner(strings.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && line[len(line)-1] == ']' {
			inGC = strings.EqualFold(strings.TrimSpace(line[1:len(line)-1]), gcSection)
			continue
		}
		if !inGC {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = strings.TrimSpace(v[1 : len(v)-1])
		}
		out[strings.ToLower(strings.TrimSpace(k))] = v
	}
	if err := sc.Err(); err != nil {
		return nil, &Error{Field: FieldConfig, Reason: ErrInvalid, Detail: err}
	}
	return out, nil
}
