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
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
)

// errorStatus is the HTTP status IAM returns for each error code.
var errorStatus = map[string]int{
	"AccessDenied":               http.StatusForbidden,
	"DeleteConflict":             http.StatusConflict,
	"EntityAlreadyExists":        http.StatusConflict,
	"IncompleteSignature":        http.StatusForbidden,
	"InvalidAction":              http.StatusBadRequest,
	"InvalidClientTokenId":       http.StatusForbidden,
	"InvalidInput":               http.StatusBadRequest,
	"LimitExceeded":              http.StatusConflict,
	"MalformedPolicyDocument":    http.StatusBadRequest,
	"MissingAuthenticationToken": http.StatusForbidden,
	"NoSuchEntity":               http.StatusNotFound,
	"RequestTimeTooSkewed":       http.StatusForbidden,
	"ServiceFailure":             http.StatusInternalServerError,
	"ServiceUnavailable":         http.StatusServiceUnavailable,
	"SignatureDoesNotMatch":      http.StatusForbidden,
	"Throttling":                 http.StatusBadRequest,
	"ValidationError":            http.StatusBadRequest,
}

// apiError is an IAM error: the code, the HTTP status IAM uses for it and a message.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

// errf builds an IAM error. A code the table does not know is returned as 400.
func errf(code, format string, args ...any) *apiError {
	status, ok := errorStatus[code]
	if !ok {
		status = http.StatusBadRequest
	}
	return &apiError{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// responseEnvelope wraps a successful response. The root element is named after the
// action, as in IAM, for example CreateUserResponse.
type responseEnvelope struct {
	XMLName  xml.Name
	Xmlns    string           `xml:"xmlns,attr"`
	Result   any              `xml:",omitempty"`
	Metadata responseMetadata `xml:"ResponseMetadata"`
}

type responseMetadata struct {
	RequestID string `xml:"RequestId"`
}

type errorEnvelope struct {
	XMLName   xml.Name  `xml:"ErrorResponse"`
	Xmlns     string    `xml:"xmlns,attr"`
	Error     errorBody `xml:"Error"`
	RequestID string    `xml:"RequestId"`
}

type errorBody struct {
	Type    string `xml:"Type"`
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func writeXML(w http.ResponseWriter, status int, v any) {
	payload, err := xml.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, xml.Header+string(payload))
}

func writeError(w http.ResponseWriter, requestID string, e *apiError) {
	kind := "Sender"
	if e.Status >= http.StatusInternalServerError {
		kind = "Receiver"
	}
	writeXML(w, e.Status, errorEnvelope{
		Xmlns:     apiNamespace,
		Error:     errorBody{Type: kind, Code: e.Code, Message: e.Message},
		RequestID: requestID,
	})
}
