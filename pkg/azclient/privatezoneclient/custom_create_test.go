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

package privatezoneclient

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/privatedns/armprivatedns"
	"github.com/stretchr/testify/require"
)

const (
	testSubscription = "00000000-0000-0000-0000-000000000000"
	testZoneName     = "privatelink.file.core.windows.net"
	testZonePath     = "/subscriptions/" + testSubscription + "/resourceGroups/rg/providers/Microsoft.Network/privateDnsZones/" + testZoneName
	testOperation    = "/operations/create-1"
)

// exchange is a request that the client must send, and the response that the test gives it.
type exchange struct {
	method, path string
	status       int
	header       http.Header
	body         string
}

// scriptedTransport answers the requests of the real SDK pipeline with the exchanges in order, so the tests see the
// status codes, headers, and bodies that the service sends. It keeps the header and the body of the first PUT.
type scriptedTransport struct {
	t         *testing.T
	exchanges []exchange
	putHeader http.Header
	putBody   string
}

func (s *scriptedTransport) Do(req *http.Request) (*http.Response, error) {
	require.NotEmpty(s.t, s.exchanges, "unexpected request %s %s", req.Method, req.URL.Path)
	next := s.exchanges[0]
	s.exchanges = s.exchanges[1:]
	require.Equal(s.t, next.method, req.Method)
	require.Equal(s.t, next.path, req.URL.Path)
	if req.Method == http.MethodPut && s.putHeader == nil {
		body, err := io.ReadAll(req.Body)
		require.NoError(s.t, err)
		s.putHeader, s.putBody = req.Header.Clone(), string(body)
	}
	header := http.Header{"Content-Type": {"application/json"}}
	for name, values := range next.header {
		for _, value := range values {
			header.Add(name, value)
		}
	}
	return &http.Response{Request: req, StatusCode: next.status, Header: header, Body: io.NopCloser(strings.NewReader(next.body))}, nil
}

func newTestClient(t *testing.T, transport *scriptedTransport) Interface {
	client, err := New(testSubscription, &azfake.TokenCredential{}, &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: transport}})
	require.NoError(t, err)
	return client
}

// accepted is the response to the PUT of a create that the service runs as a long-running operation.
var accepted = exchange{
	method: http.MethodPut, path: testZonePath, status: http.StatusAccepted,
	header: http.Header{"Azure-AsyncOperation": {"https://management.azure.com" + testOperation}},
	body:   `{"properties":{"provisioningState":"Creating"}}`,
}

func TestCreateSendsIfNoneMatch(t *testing.T) {
	transport := &scriptedTransport{t: t, exchanges: []exchange{
		accepted,
		{method: http.MethodGet, path: testOperation, status: http.StatusOK, body: `{"status":"Succeeded"}`},
		{method: http.MethodGet, path: testZonePath, status: http.StatusOK, body: `{"name":"` + testZoneName + `","etag":"etag-of-the-service","location":"global"}`},
	}}

	zone, err := newTestClient(t, transport).Create(context.Background(), "rg", testZoneName, armprivatedns.PrivateZone{Location: to.Ptr("global")})

	require.NoError(t, err)
	require.Empty(t, transport.exchanges)
	require.Equal(t, "*", transport.putHeader.Get("If-None-Match"))
	require.Empty(t, transport.putHeader.Values("If-Match"))
	require.JSONEq(t, `{"location":"global"}`, transport.putBody)
	require.Equal(t, to.Ptr("etag-of-the-service"), zone.Etag)
}

// The status codes and codes are the ones that the service sent in the live checks.
func TestCreateReturnsTheError(t *testing.T) {
	tests := map[string]struct {
		exchanges  []exchange
		statusCode int
		errorCode  string
	}{
		// The PUT is accepted, and the failure comes in the status of the operation, which has the status 200.
		"the zone exists, so the operation fails": {
			exchanges: []exchange{
				accepted,
				{method: http.MethodGet, path: testOperation, status: http.StatusOK,
					body: `{"status":"Failed","error":{"code":"PreconditionFailed","message":"The Zone ` + testZoneName + ` exists already and hence cannot be created again."}}`},
			},
			statusCode: http.StatusOK,
			errorCode:  "PreconditionFailed",
		},
		"another request creates the zone, so the request fails": {
			exchanges: []exchange{
				{method: http.MethodPut, path: testZonePath, status: http.StatusConflict,
					body: `{"error":{"code":"ConflictingConcurrentWriteNotAllowed","message":"Another operation is pending for requested object."}}`},
			},
			statusCode: http.StatusConflict,
			errorCode:  "ConflictingConcurrentWriteNotAllowed",
		},
		// The client reads the zone when the operation succeeds, and the read can miss a zone that was just created.
		"the operation succeeds, and the read of the zone returns 404": {
			exchanges: []exchange{
				accepted,
				{method: http.MethodGet, path: testOperation, status: http.StatusOK, body: `{"status":"Succeeded"}`},
				{method: http.MethodGet, path: testZonePath, status: http.StatusNotFound,
					body: `{"error":{"code":"ResourceNotFound","message":"The Resource was not found."}}`},
			},
			statusCode: http.StatusNotFound,
			errorCode:  "ResourceNotFound",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			transport := &scriptedTransport{t: t, exchanges: test.exchanges}

			zone, err := newTestClient(t, transport).Create(context.Background(), "rg", testZoneName, armprivatedns.PrivateZone{})

			var respErr *azcore.ResponseError
			require.ErrorAs(t, err, &respErr)
			require.Equal(t, test.statusCode, respErr.StatusCode)
			require.Equal(t, test.errorCode, respErr.ErrorCode)
			require.Nil(t, zone)
			require.Empty(t, transport.exchanges)
		})
	}
}
