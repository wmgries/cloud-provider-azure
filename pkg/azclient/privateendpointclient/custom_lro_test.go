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

package privateendpointclient

import (
	"context"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	armnetwork "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v9"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v9/fake"
	"github.com/stretchr/testify/require"
)

// fastPolling asks the poller to wait one millisecond between status polls, in place of the 5 seconds of
// PollerWrapper, so that a test with more than one poll does not wait.
type fastPolling struct {
	next interface {
		Do(*http.Request) (*http.Response, error)
	}
}

func (f fastPolling) Do(req *http.Request) (*http.Response, error) {
	resp, err := f.next.Do(req)
	if resp != nil {
		resp.Header.Set("x-ms-retry-after-ms", "1")
	}
	return resp, err
}

// The recorded delete spec replays an accepted delete and a successful status poll, and it passes when Delete returns
// right after the accepted response. The error of a failed operation exists only in the status poll, so a Delete that
// does not wait, or that drops the error, returns nil.
func TestDeleteReturnsTheOperationError(t *testing.T) {
	// The handler runs on the goroutine of the transport. A failed assertion there stops that goroutine and not the
	// request, so the SDK retries until the test times out. The test records the arguments and checks them after the call.
	var gotResourceGroup, gotName string
	client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fastPolling{fake.NewPrivateEndpointsServerTransport(&fake.PrivateEndpointsServer{
			BeginDelete: func(_ context.Context, resourceGroupName, privateEndpointName string, _ *armnetwork.PrivateEndpointsClientBeginDeleteOptions) (resp azfake.PollerResponder[armnetwork.PrivateEndpointsClientDeleteResponse], errResp azfake.ErrorResponder) {
				gotResourceGroup, gotName = resourceGroupName, privateEndpointName
				// The first status poll is still in progress, so a Delete that stops after one poll returns nil.
				resp.AddNonTerminalResponse(http.StatusAccepted, nil)
				resp.AddNonTerminalResponse(http.StatusOK, nil)
				resp.SetTerminalError(http.StatusConflict, "OperationFailed")
				return resp, errResp
			},
		})}},
	})
	require.NoError(t, err)

	err = client.Delete(context.Background(), "rg", "pe")

	var respErr *azcore.ResponseError
	require.ErrorAs(t, err, &respErr)
	require.Equal(t, "OperationFailed", respErr.ErrorCode)
	require.Equal(t, "rg", gotResourceGroup)
	require.Equal(t, "pe", gotName)
}
