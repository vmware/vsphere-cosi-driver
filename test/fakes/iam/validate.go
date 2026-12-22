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

package iamfake

import (
	"encoding/json"
	"regexp"
	"strings"
)

// nameRE is the character set IAM allows in user and policy names.
var nameRE = regexp.MustCompile(`^[\w+=,.@-]+$`)

func validateUserName(name string) *apiError {
	if len(name) < 1 || len(name) > 64 || !nameRE.MatchString(name) {
		return errf("ValidationError",
			"Value '%s' at 'userName' failed to satisfy constraint: must be 1-64 characters from [\\w+=,.@-]", name)
	}
	return nil
}

func validatePolicyName(name string) *apiError {
	if len(name) < 1 || len(name) > 128 || !nameRE.MatchString(name) {
		return errf("ValidationError",
			"Value '%s' at 'policyName' failed to satisfy constraint: must be 1-128 characters from [\\w+=,.@-]", name)
	}
	return nil
}

func validatePath(path string) *apiError {
	if len(path) < 1 || len(path) > 512 || !strings.HasPrefix(path, "/") ||
		!strings.HasSuffix(path, "/") || strings.ContainsAny(path, " \t\r\n") {
		return errf("ValidationError",
			"Value '%s' at 'path' failed to satisfy constraint: must start and end with '/' and be at most 512 characters", path)
	}
	return nil
}

// validatePolicyDocument applies the checks IAM makes to an inline user policy: the
// size quota first, then JSON syntax and the presence of a Statement.
func (s *Server) validatePolicyDocument(doc string) *apiError {
	if len(doc) > s.policyMaxBytes {
		return errf("LimitExceeded", "Cannot exceed quota for PolicySize: %d", s.policyMaxBytes)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		return errf("MalformedPolicyDocument", "Syntax errors in policy.")
	}
	if _, ok := parsed["Statement"]; !ok {
		return errf("MalformedPolicyDocument", "Policy document must contain a Statement.")
	}
	return nil
}
