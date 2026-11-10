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

package filesharesrpclient

import (
	"context"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/fileshares/armfileshares"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/fileshares/armfileshares/fake"
	"github.com/stretchr/testify/require"
)

// failedOperation answers a write with one in-progress response, then a failed operation. The error exists only in
// the status poll, so a write that does not wait, or that drops the error, returns nil.
func failedOperation[T any](status int) (resp azfake.PollerResponder[T], errResp azfake.ErrorResponder) {
	resp.AddNonTerminalResponse(status, nil)
	resp.SetTerminalError(http.StatusConflict, "OperationFailed")
	return resp, errResp
}

// The recorded update spec replays by method and URL, so it passes when the body is empty. This test reads the body
// that the service receives.
func TestUpdateSendsTheRequestedPropertiesAndNothingElse(t *testing.T) {
	var received armfileshares.FileShareUpdate
	client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fake.NewServerTransport(&fake.Server{
			BeginUpdate: func(_ context.Context, _, _ string, body armfileshares.FileShareUpdate, _ *armfileshares.ClientBeginUpdateOptions) (resp azfake.PollerResponder[armfileshares.ClientUpdateResponse], errResp azfake.ErrorResponder) {
				received = body
				resp.SetTerminalResponse(http.StatusOK, armfileshares.ClientUpdateResponse{}, nil)
				return resp, errResp
			},
		})},
	})
	require.NoError(t, err)

	_, err = client.Update(context.Background(), "rg", "share", armfileshares.FileShareUpdate{
		Properties: &armfileshares.FileShareUpdateProperties{ProvisionedIOPerSec: to.Ptr[int32](3200)},
	})

	require.NoError(t, err)
	require.Equal(t, armfileshares.FileShareUpdate{
		Properties: &armfileshares.FileShareUpdateProperties{ProvisionedIOPerSec: to.Ptr[int32](3200)},
	}, received)
}

// The recorded create spec replays by method and URL, so it passes when the body is empty. A client that drops the
// body would create a share with the defaults of the service. This test reads the body that the service receives.
func TestCreateOrUpdateSendsTheFileShare(t *testing.T) {
	var received armfileshares.FileShare
	var gotResourceGroup, gotName string
	client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fake.NewServerTransport(&fake.Server{
			BeginCreateOrUpdate: func(_ context.Context, resourceGroupName, resourceName string, body armfileshares.FileShare, _ *armfileshares.ClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[armfileshares.ClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
				received = body
				gotResourceGroup, gotName = resourceGroupName, resourceName
				resp.SetTerminalResponse(http.StatusOK, armfileshares.ClientCreateOrUpdateResponse{}, nil)
				return resp, errResp
			},
		})},
	})
	require.NoError(t, err)
	share := armfileshares.FileShare{
		Location: to.Ptr("eastus2"),
		Tags:     map[string]*string{"owner": to.Ptr("test")},
		Properties: &armfileshares.FileShareProperties{
			MediaTier:             to.Ptr(armfileshares.MediaTierSSD),
			Protocol:              to.Ptr(armfileshares.ProtocolNFS),
			ProvisionedStorageGiB: to.Ptr[int32](100),
		},
	}

	_, err = client.CreateOrUpdate(context.Background(), "rg", "share", share)

	require.NoError(t, err)
	require.Equal(t, "rg", gotResourceGroup)
	require.Equal(t, "share", gotName)
	require.Equal(t, share, received)
}

func TestWritesReturnTheOperationError(t *testing.T) {
	client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fake.NewServerTransport(&fake.Server{
			BeginCreateOrUpdate: func(context.Context, string, string, armfileshares.FileShare, *armfileshares.ClientBeginCreateOrUpdateOptions) (azfake.PollerResponder[armfileshares.ClientCreateOrUpdateResponse], azfake.ErrorResponder) {
				return failedOperation[armfileshares.ClientCreateOrUpdateResponse](http.StatusCreated)
			},
			BeginUpdate: func(context.Context, string, string, armfileshares.FileShareUpdate, *armfileshares.ClientBeginUpdateOptions) (azfake.PollerResponder[armfileshares.ClientUpdateResponse], azfake.ErrorResponder) {
				return failedOperation[armfileshares.ClientUpdateResponse](http.StatusAccepted)
			},
			BeginDelete: func(context.Context, string, string, *armfileshares.ClientBeginDeleteOptions) (azfake.PollerResponder[armfileshares.ClientDeleteResponse], azfake.ErrorResponder) {
				return failedOperation[armfileshares.ClientDeleteResponse](http.StatusAccepted)
			},
		})},
	})
	require.NoError(t, err)
	writes := map[string]func(context.Context) error{
		"CreateOrUpdate": func(ctx context.Context) error {
			_, err := client.CreateOrUpdate(ctx, "rg", "share", armfileshares.FileShare{})
			return err
		},
		"Update": func(ctx context.Context) error {
			_, err := client.Update(ctx, "rg", "share", armfileshares.FileShareUpdate{})
			return err
		},
		"Delete": func(ctx context.Context) error {
			return client.Delete(ctx, "rg", "share")
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			var respErr *azcore.ResponseError
			require.ErrorAs(t, write(context.Background()), &respErr)
			require.Equal(t, "OperationFailed", respErr.ErrorCode)
		})
	}
}
