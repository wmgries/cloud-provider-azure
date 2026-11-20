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

package recording

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gopkg.in/dnaeon/go-vcr.v3/cassette"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/utils"
)

const (
	testSubscription  = "6f9619ff-8b86-d011-b42d-00c04fc964ff"
	otherSubscription = "0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9"
)

// handle is the handle of a private DNS operation: the base64 of this text, with the ID of the subscription at the end.
func handle(id string) string {
	text := "FrontEndAsyncOperation;UpsertPrivateDnsZone;2c2a4f9e-0b6f-4a39-8a4b-1d1b0f4a7c11_" + id
	return base64.RawURLEncoding.EncodeToString([]byte(text))
}

func TestSubscriptionHider(t *testing.T) {
	url := func(handles ...string) string {
		return "https://management.azure.com/providers/Microsoft.Network/privateDnsOperationStatuses/" + strings.Join(handles, "/") + "?api-version=2024-06-01"
	}
	zero := uuid.Nil.String()
	encode := base64.RawURLEncoding.EncodeToString

	// Raw base64 of 37 bytes ends in a character that has 4 bits that the decoder ignores, so changing the last character
	// from Q to R is a second spelling of the same bytes.
	noncanonical := encode([]byte(testSubscription + "!"))
	require.True(t, strings.HasSuffix(noncanonical, "Q"))
	noncanonical = strings.TrimSuffix(noncanonical, "Q") + "R"

	tests := map[string]struct{ in, want string }{
		"the handle has the subscription": {
			in:   url(handle(testSubscription)),
			want: url(handle(zero)),
		},
		// The first value is 48 characters, and the second has the characters - and _ of the alphabet, an ID in upper case,
		// an ID in the middle, and the ID twice.
		"every value of the string is hidden, whatever its characters and where the ID is": {
			in:   url(encode([]byte(testSubscription)), encode([]byte(">>>???"+strings.ToUpper(testSubscription)+";"+testSubscription+"!"))),
			want: url(encode([]byte(zero)), encode([]byte(">>>???"+zero+";"+zero+"!"))),
		},
		"the handle has another subscription": {
			in:   url(handle(otherSubscription)),
			want: url(handle(otherSubscription)),
		},
		// The bytes are not text, and one of them follows the ID, so only the check of the text keeps the value.
		"a long value that is not text": {
			in:   url(encode(append([]byte(testSubscription), 0xff))),
			want: url(encode(append([]byte(testSubscription), 0xff))),
		},
		// The value decodes to text with the ID, and is not the spelling that an encoder writes, so it is not a handle.
		"a long value that is not canonical base64": {
			in:   url(noncanonical),
			want: url(noncanonical),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.want, newSubscriptionHider(testSubscription)(test.in))
		})
	}

	t.Run("no subscription to hide", func(t *testing.T) {
		in := url(handle(testSubscription))
		require.Equal(t, in, newSubscriptionHider("")(in))
		require.Equal(t, in, newSubscriptionHider(zero)(in))
	})
}

// The recorder calls the hider for the URL, the body, and the headers of the request and of the response, when it saves
// a cassette. The test records one request to a local server that echoes the body and returns the same header values.
func TestRecorderHidesTheSubscriptionInTheCassette(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AZURE_CLOUD", "AZURECLOUD")
	t.Setenv("AZURE_SUBSCRIPTION_ID", testSubscription)
	t.Setenv(utils.AzureTenantID, otherSubscription)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		w.Header()["X-Handle"] = r.Header["X-Handle"]
		_, err = w.Write(body)
		require.NoError(t, err)
	}))
	defer server.Close()

	recorder, _, _, err := NewRecorder()
	require.NoError(t, err)
	require.True(t, recorder.IsNewCassette())

	body := `{"handle":"` + handle(testSubscription) + `"}`
	request, err := http.NewRequest(http.MethodPost, server.URL+"/operations/"+handle(testSubscription), strings.NewReader(body))
	require.NoError(t, err)
	request.Header["X-Handle"] = []string{handle(testSubscription), handle(testSubscription)}
	response, err := recorder.HTTPClient().Do(request) //nolint:gosec // G704: the request goes to the local test server
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.NoError(t, recorder.Stop())

	saved, err := cassette.Load("testdata/AZURECLOUD")
	require.NoError(t, err)
	require.Len(t, saved.Interactions, 1)
	hidden := handle(uuid.Nil.String())
	interaction := saved.Interactions[0]
	require.Equal(t, server.URL+"/operations/"+hidden, interaction.Request.URL)
	require.Equal(t, `{"handle":"`+hidden+`"}`, interaction.Request.Body)
	require.Equal(t, []string{hidden, hidden}, interaction.Request.Headers["X-Handle"])
	require.Equal(t, `{"handle":"`+hidden+`"}`, interaction.Response.Body)
	require.Equal(t, []string{hidden, hidden}, interaction.Response.Headers["X-Handle"])
}
