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
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/tracing"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/fileshares/armfileshares"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/fileshares/armfileshares/fake"
	"github.com/stretchr/testify/require"
)

type listPager = azfake.PagerResponder[armfileshares.FileShareSnapshotsClientListByFileShareResponse]

func newListClient(t *testing.T, list func(resourceGroupName, resourceName string) listPager) Interface {
	t.Helper()
	client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
			NewListByFileSharePager: func(resourceGroupName string, resourceName string, _ *armfileshares.FileShareSnapshotsClientListByFileShareOptions) listPager {
				return list(resourceGroupName, resourceName)
			},
		})},
	})
	require.NoError(t, err)
	return client
}

// page returns a page with a "value" array, which is empty when there are no names.
func page(names ...string) armfileshares.FileShareSnapshotsClientListByFileShareResponse {
	items := []*armfileshares.FileShareSnapshot{}
	for _, name := range names {
		items = append(items, &armfileshares.FileShareSnapshot{Name: to.Ptr(name)})
	}
	return armfileshares.FileShareSnapshotsClientListByFileShareResponse{
		FileShareSnapshotListResult: armfileshares.FileShareSnapshotListResult{Value: items},
	}
}

func names(snapshots []*armfileshares.FileShareSnapshot) []string {
	var result []string
	for _, snapshot := range snapshots {
		result = append(result, *snapshot.Name)
	}
	return result
}

func TestListReturnsEveryPageInOrder(t *testing.T) {
	var gotGroup, gotShare string
	client := newListClient(t, func(resourceGroupName, resourceName string) (resp listPager) {
		gotGroup, gotShare = resourceGroupName, resourceName
		// An empty page that has a next link is not the end: the snapshots are on the pages after it.
		resp.AddPage(http.StatusOK, page(), nil)
		resp.AddPage(http.StatusOK, page("a", "b"), nil)
		resp.AddPage(http.StatusOK, page("c"), nil)
		resp.AddPage(http.StatusOK, page("d", "e"), nil)
		return resp
	})

	snapshots, err := client.List(context.Background(), "rg", "share")

	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c", "d", "e"}, names(snapshots), "a list that stops at the first page loses snapshots")
	require.Equal(t, "rg", gotGroup)
	require.Equal(t, "share", gotShare, "the file share is the parent of the snapshots")
}

func TestListOfAFileShareWithNoSnapshotsIsEmpty(t *testing.T) {
	client := newListClient(t, func(_, _ string) (resp listPager) {
		resp.AddPage(http.StatusOK, page(), nil)
		return resp
	})

	snapshots, err := client.List(context.Background(), "rg", "share")

	require.NoError(t, err)
	require.Empty(t, snapshots)
}

// A caller that blocks a delete on the list must not take a partial list for the whole list, so a failed page returns
// the error and no snapshots.
func TestListReturnsTheErrorOfALaterPageAndNoSnapshots(t *testing.T) {
	client := newListClient(t, func(_, _ string) (resp listPager) {
		resp.AddPage(http.StatusOK, page("a", "b"), nil)
		resp.AddError(&azcore.ResponseError{ErrorCode: "ServerBusy", StatusCode: http.StatusServiceUnavailable})
		return resp
	})

	snapshots, err := client.List(context.Background(), "rg", "share")

	require.Nil(t, snapshots)
	var respErr *azcore.ResponseError
	require.ErrorAs(t, err, &respErr)
	require.Equal(t, "ServerBusy", respErr.ErrorCode)
}

// The SDK does not check that a response has its required "value", so a reply with none decodes to an empty list. A
// caller that blocks a delete on the list must not take it for a file share with no snapshots. A "value" that is an
// empty array is the answer for a file share with no snapshots.
func TestListReturnsAnErrorForAPageWithNoValue(t *testing.T) {
	noValue := armfileshares.FileShareSnapshotsClientListByFileShareResponse{}
	tests := map[string]func() (resp listPager){
		"the only page": func() (resp listPager) {
			resp.AddPage(http.StatusOK, noValue, nil)
			return resp
		},
		"a later page": func() (resp listPager) {
			resp.AddPage(http.StatusOK, page("a"), nil)
			resp.AddPage(http.StatusOK, noValue, nil)
			return resp
		},
	}
	for name, pages := range tests {
		t.Run(name, func(t *testing.T) {
			client := newListClient(t, func(_, _ string) listPager { return pages() })

			snapshots, err := client.List(context.Background(), "rg", "share")

			require.Nil(t, snapshots)
			require.ErrorContains(t, err, `the list of snapshots of file share "share" returned a page with no value`)
		})
	}
}

// The list ends with the request: a caller that is told to stop must not wait for the remaining pages, and must not
// take what it has for the whole list.
func TestListStopsWhenTheRequestIsCanceled(t *testing.T) {
	client := newListClient(t, func(_, _ string) (resp listPager) {
		resp.AddPage(http.StatusOK, page("a"), nil)
		resp.AddPage(http.StatusOK, page("b"), nil)
		return resp
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	snapshots, err := client.List(ctx, "rg", "share")

	require.Nil(t, snapshots)
	require.ErrorIs(t, err, context.Canceled)
}

type recordedSpan struct {
	ended       bool
	status      tracing.SpanStatus
	description string
}

// recordSpans returns a tracing provider that records every span by name.
func recordSpans(spans map[string]*recordedSpan) tracing.Provider {
	return tracing.NewProvider(func(string, string) tracing.Tracer {
		return tracing.NewTracer(func(ctx context.Context, name string, _ *tracing.SpanOptions) (context.Context, tracing.Span) {
			span := &recordedSpan{}
			spans[name] = span
			return ctx, tracing.NewSpan(tracing.SpanImpl{
				End:           func() { span.ended = true },
				SetAttributes: func(...tracing.Attribute) {},
				AddEvent:      func(string, ...tracing.Attribute) {},
				SetStatus: func(status tracing.SpanStatus, description string) {
					span.status, span.description = status, description
				},
			})
		}, nil)
	}, nil)
}

// The span of the list ends with the error of the page that failed, and with no status when every page succeeds.
func TestListSpanRecordsTheOutcome(t *testing.T) {
	tests := map[string]struct {
		pages      func() listPager
		wantStatus tracing.SpanStatus
	}{
		"a page fails": {
			pages: func() (resp listPager) {
				resp.AddPage(http.StatusOK, page("a"), nil)
				resp.AddResponseError(http.StatusServiceUnavailable, "ServerBusy")
				return resp
			},
			wantStatus: tracing.SpanStatusError,
		},
		"every page succeeds": {
			pages: func() (resp listPager) {
				resp.AddPage(http.StatusOK, page("a"), nil)
				return resp
			},
			wantStatus: tracing.SpanStatusUnset,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spans := map[string]*recordedSpan{}
			client, err := New("00000000-0000-0000-0000-000000000000", &azfake.TokenCredential{}, &arm.ClientOptions{
				ClientOptions: azcore.ClientOptions{
					TracingProvider: recordSpans(spans),
					Transport: fake.NewFileShareSnapshotsServerTransport(&fake.FileShareSnapshotsServer{
						NewListByFileSharePager: func(string, string, *armfileshares.FileShareSnapshotsClientListByFileShareOptions) listPager {
							return test.pages()
						},
					}),
				},
			})
			require.NoError(t, err)

			_, _ = client.List(context.Background(), "rg", "share")

			span := spans[ListOperationName]
			require.NotNil(t, span, "the list starts a span of its own")
			require.True(t, span.ended)
			require.Equal(t, test.wantStatus, span.status)
		})
	}
}

func TestListReturnsTheErrorOfAMissingFileShare(t *testing.T) {
	client := newListClient(t, func(_, _ string) (resp listPager) {
		resp.AddResponseError(http.StatusNotFound, "ParentResourceNotFound")
		return resp
	})

	snapshots, err := client.List(context.Background(), "rg", "share")

	require.Nil(t, snapshots)
	var respErr *azcore.ResponseError
	require.ErrorAs(t, err, &respErr)
	require.Equal(t, http.StatusNotFound, respErr.StatusCode)
	require.Equal(t, "ParentResourceNotFound", respErr.ErrorCode)
}
