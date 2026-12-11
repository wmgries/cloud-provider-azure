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

package filesharesrpsnapshotclient

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/fileshares/armfileshares"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/fileshares/armfileshares/fake"
	"github.com/stretchr/testify/require"
)

type countingFastPollTransport struct {
	inner    policy.Transporter
	requests atomic.Int32
	puts     atomic.Int32
}

func (t *countingFastPollTransport) Do(req *http.Request) (*http.Response, error) {
	t.requests.Add(1)
	if req.Method == http.MethodPut {
		t.puts.Add(1)
	}
	resp, err := t.inner.Do(req)
	if resp != nil {
		resp.Header.Set("x-ms-retry-after-ms", "1")
	}
	return resp, err
}

// failedOperation answers a write with one in-progress response, then a failed operation. The error exists only in
// the status poll, so a write that does not wait, or that drops the error, returns nil.
func failedOperation[T any]() (resp azfake.PollerResponder[T], errResp azfake.ErrorResponder) {
	resp.AddNonTerminalResponse(http.StatusAccepted, nil)
	resp.SetTerminalError(http.StatusConflict, "OperationFailed")
	return resp, errResp
}

// The recorded create spec replays by method and URL, so it passes when the body is empty. The driver sends the
// metadata of a snapshot in the body, and a client that drops it loses the metadata without an error. This test reads
// the body that the service receives.
func TestCreateOrUpdateSendsTheSnapshot(t *testing.T) {
	var received armfileshares.FileShareSnapshot
	var gotResourceGroup, gotShare, gotName string
	client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
			BeginCreateOrUpdateFileShareSnapshot: func(_ context.Context, resourceGroupName, resourceName, snapshotName string, body armfileshares.FileShareSnapshot, _ *armfileshares.FileShareSnapshotsClientBeginCreateOrUpdateFileShareSnapshotOptions) (resp azfake.PollerResponder[armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse], errResp azfake.ErrorResponder) {
				received = body
				gotResourceGroup, gotShare, gotName = resourceGroupName, resourceName, snapshotName
				resp.AddNonTerminalResponse(http.StatusAccepted, nil)
				resp.SetTerminalResponse(http.StatusOK, armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse{}, nil)
				return resp, errResp
			},
		})},
	})
	require.NoError(t, err)
	snapshot := armfileshares.FileShareSnapshot{
		Properties: &armfileshares.FileShareSnapshotProperties{Metadata: map[string]*string{"owner": to.Ptr("test")}},
	}

	_, err = client.CreateOrUpdate(context.Background(), "rg", "share", "snapshot", snapshot)

	require.NoError(t, err)
	require.Equal(t, "rg", gotResourceGroup)
	require.Equal(t, "share", gotShare)
	require.Equal(t, "snapshot", gotName)
	require.Equal(t, snapshot, received)
}

func TestWritesReturnTheOperationError(t *testing.T) {
	client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
			BeginCreateOrUpdateFileShareSnapshot: func(context.Context, string, string, string, armfileshares.FileShareSnapshot, *armfileshares.FileShareSnapshotsClientBeginCreateOrUpdateFileShareSnapshotOptions) (azfake.PollerResponder[armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse], azfake.ErrorResponder) {
				return failedOperation[armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse]()
			},
			BeginDeleteFileShareSnapshot: func(context.Context, string, string, string, *armfileshares.FileShareSnapshotsClientBeginDeleteFileShareSnapshotOptions) (azfake.PollerResponder[armfileshares.FileShareSnapshotsClientDeleteFileShareSnapshotResponse], azfake.ErrorResponder) {
				return failedOperation[armfileshares.FileShareSnapshotsClientDeleteFileShareSnapshotResponse]()
			},
		})},
	})
	require.NoError(t, err)
	writes := map[string]func(context.Context) error{
		"CreateOrUpdate": func(ctx context.Context) error {
			_, err := client.CreateOrUpdate(ctx, "rg", "share", "snapshot", armfileshares.FileShareSnapshot{})
			return err
		},
		"Delete": func(ctx context.Context) error {
			return client.Delete(ctx, "rg", "share", "snapshot")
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

func TestBeginAndResumeCreateOrUpdate(t *testing.T) {
	t.Run("202 returns resumeToken without polling and ResumeCreateOrUpdate polls to completion", func(t *testing.T) {
		var received armfileshares.FileShareSnapshot
		var gotRG, gotShare, gotName string
		transport := &countingFastPollTransport{
			inner: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
				BeginCreateOrUpdateFileShareSnapshot: func(_ context.Context, rg, share, name string, body armfileshares.FileShareSnapshot, _ *armfileshares.FileShareSnapshotsClientBeginCreateOrUpdateFileShareSnapshotOptions) (resp azfake.PollerResponder[armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse], errResp azfake.ErrorResponder) {
					gotRG, gotShare, gotName, received = rg, share, name, body
					resp.AddNonTerminalResponse(http.StatusAccepted, nil)
					resp.SetTerminalResponse(http.StatusOK, armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse{
						FileShareSnapshot: armfileshares.FileShareSnapshot{Name: to.Ptr("snap-1")},
					}, nil)
					return resp, errResp
				},
			}),
		}
		client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
			ClientOptions: azcore.ClientOptions{Transport: transport},
		})
		require.NoError(t, err)

		snapshot := armfileshares.FileShareSnapshot{
			Properties: &armfileshares.FileShareSnapshotProperties{Metadata: map[string]*string{"k": to.Ptr("v")}},
		}
		res, token, err := client.BeginCreateOrUpdate(context.Background(), "rg", "share", "snap-1", snapshot)
		require.NoError(t, err)
		require.Nil(t, res)
		require.NotEmpty(t, token)
		require.Equal(t, int32(1), transport.requests.Load(), "BeginCreateOrUpdate must not poll")
		require.Equal(t, "rg", gotRG)
		require.Equal(t, "share", gotShare)
		require.Equal(t, "snap-1", gotName)
		require.Equal(t, snapshot, received)

		// Resume on a fresh Client (simulating a different controller replica or process).
		client2, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
			ClientOptions: azcore.ClientOptions{Transport: transport},
		})
		require.NoError(t, err)

		resumed, err := client2.ResumeCreateOrUpdate(context.Background(), "rg", token)
		require.NoError(t, err)
		require.NotNil(t, resumed)
		require.Equal(t, to.Ptr("snap-1"), resumed.Name)
		require.Equal(t, int32(1), transport.puts.Load(), "ResumeCreateOrUpdate must not issue a new PUT")
		require.Equal(t, int32(2), transport.requests.Load())
	})

	t.Run("immediate completion returns snapshot with empty resumeToken", func(t *testing.T) {
		transport := &countingFastPollTransport{
			inner: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
				BeginCreateOrUpdateFileShareSnapshot: func(context.Context, string, string, string, armfileshares.FileShareSnapshot, *armfileshares.FileShareSnapshotsClientBeginCreateOrUpdateFileShareSnapshotOptions) (resp azfake.PollerResponder[armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse], errResp azfake.ErrorResponder) {
					resp.SetTerminalResponse(http.StatusAccepted, armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse{
						FileShareSnapshot: armfileshares.FileShareSnapshot{Name: to.Ptr("snap-sync")},
					}, nil)
					return resp, errResp
				},
			}),
		}
		client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
			ClientOptions: azcore.ClientOptions{Transport: transport},
		})
		require.NoError(t, err)

		res, token, err := client.BeginCreateOrUpdate(context.Background(), "rg", "share", "snap-sync", armfileshares.FileShareSnapshot{})
		require.NoError(t, err)
		require.Empty(t, token)
		require.NotNil(t, res)
		require.Equal(t, to.Ptr("snap-sync"), res.Name)
		require.Equal(t, int32(1), transport.requests.Load())
	})

	t.Run("initial PUT 403/409 returns ResponseError and empty token", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			code   string
		}{
			{"forbidden", http.StatusForbidden, "AuthorizationFailed"},
			{"conflict", http.StatusConflict, "Conflict"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				transport := &countingFastPollTransport{
					inner: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
						BeginCreateOrUpdateFileShareSnapshot: func(context.Context, string, string, string, armfileshares.FileShareSnapshot, *armfileshares.FileShareSnapshotsClientBeginCreateOrUpdateFileShareSnapshotOptions) (resp azfake.PollerResponder[armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse], errResp azfake.ErrorResponder) {
							errResp.SetResponseError(tc.status, tc.code)
							return resp, errResp
						},
					}),
				}
				client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
					ClientOptions: azcore.ClientOptions{Transport: transport},
				})
				require.NoError(t, err)

				res, token, err := client.BeginCreateOrUpdate(context.Background(), "rg", "share", "snap-1", armfileshares.FileShareSnapshot{})
				require.Nil(t, res)
				require.Empty(t, token)
				var respErr *azcore.ResponseError
				require.ErrorAs(t, err, &respErr)
				require.Equal(t, tc.status, respErr.StatusCode)
				require.Equal(t, tc.code, respErr.ErrorCode)
			})
		}
	})

	t.Run("ResumeCreateOrUpdate surfaces poll 403 and OperationFailed errors", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			code   string
		}{
			{"poll 403", http.StatusForbidden, "AuthorizationFailed"},
			{"operation failed", http.StatusConflict, "OperationFailed"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				transport := &countingFastPollTransport{
					inner: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
						BeginCreateOrUpdateFileShareSnapshot: func(context.Context, string, string, string, armfileshares.FileShareSnapshot, *armfileshares.FileShareSnapshotsClientBeginCreateOrUpdateFileShareSnapshotOptions) (resp azfake.PollerResponder[armfileshares.FileShareSnapshotsClientCreateOrUpdateFileShareSnapshotResponse], errResp azfake.ErrorResponder) {
							resp.AddNonTerminalResponse(http.StatusAccepted, nil)
							resp.SetTerminalError(tc.status, tc.code)
							return resp, errResp
						},
					}),
				}
				client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
					ClientOptions: azcore.ClientOptions{Transport: transport},
				})
				require.NoError(t, err)

				_, token, err := client.BeginCreateOrUpdate(context.Background(), "rg", "share", "snap-1", armfileshares.FileShareSnapshot{})
				require.NoError(t, err)
				require.NotEmpty(t, token)

				res, err := client.ResumeCreateOrUpdate(context.Background(), "rg", token)
				require.Nil(t, res)
				var respErr *azcore.ResponseError
				require.ErrorAs(t, err, &respErr)
				require.Equal(t, tc.status, respErr.StatusCode)
				require.Equal(t, tc.code, respErr.ErrorCode)
			})
		}
	})

	t.Run("ResumeCreateOrUpdate rejects empty or invalid token without issuing PUT", func(t *testing.T) {
		transport := &countingFastPollTransport{
			inner: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{}),
		}
		client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
			ClientOptions: azcore.ClientOptions{Transport: transport},
		})
		require.NoError(t, err)

		res, err := client.ResumeCreateOrUpdate(context.Background(), "rg", "")
		require.ErrorContains(t, err, "resumeToken cannot be empty")
		require.Nil(t, res)

		res, err = client.ResumeCreateOrUpdate(context.Background(), "rg", "not-a-valid-token")
		require.Error(t, err)
		var respErr *azcore.ResponseError
		require.NotErrorAs(t, err, &respErr)
		require.Nil(t, res)
		require.Equal(t, int32(0), transport.requests.Load())
	})
}
