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

package azclient

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

const rpTestSubscriptionID = "00000000-0000-0000-0000-000000000000"

// rpTestCloud is a copy of the public cloud settings. The tests of this package change the maps of cloud.AzurePublic
// when they read a cloud from a file, so a test that depends on the ARM endpoint must not use that shared value.
var rpTestCloud = cloud.Configuration{
	ActiveDirectoryAuthorityHost: "https://login.microsoftonline.com/",
	Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
		cloud.ResourceManager: {Audience: "https://management.core.windows.net/", Endpoint: "https://management.azure.com"},
	},
}

// missingRegistrationTransport answers every request with 409 MissingSubscriptionRegistration, which is what ARM
// returns for a resource provider that the subscription has not registered, and answers a registration request with 403.
type missingRegistrationTransport struct {
	mu       sync.Mutex
	requests []string
}

func (t *missingRegistrationTransport) Do(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.requests = append(t.requests, req.Method+" "+req.URL.Path)
	t.mu.Unlock()

	status, body := http.StatusConflict, `{"error":{"code":"MissingSubscriptionRegistration","message":"The subscription is not registered."}}`
	if req.Method == http.MethodPost {
		status, body = http.StatusForbidden, `{"error":{"code":"AuthorizationFailed","message":"No permission to register."}}`
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (t *missingRegistrationTransport) seen() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.requests...)
}

func expectMissingRegistration(err error) {
	var respErr *azcore.ResponseError
	gomega.Expect(err).To(gomega.HaveOccurred())
	gomega.Expect(err).To(gomega.BeAssignableToTypeOf(respErr))
	gomega.ExpectWithOffset(1, err.(*azcore.ResponseError).ErrorCode).To(gomega.Equal("MissingSubscriptionRegistration"))
}

var _ = ginkgo.Describe("Resource provider registration", func() {
	var transport *missingRegistrationTransport
	var factory ClientFactory

	ginkgo.BeforeEach(func() {
		transport = &missingRegistrationTransport{}
		var err error
		factory, err = NewClientFactory(nil, nil, rpTestCloud, &azfake.TokenCredential{}, func(option *arm.ClientOptions) {
			option.Transport = transport
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("is attempted by a client that keeps the SDK default, so the transport can see it", func(ctx context.Context) {
		client, err := factory.GetFileShareClientForSub(rpTestSubscriptionID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		_, err = client.Get(ctx, "rg", "account", "share", nil)

		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(transport.seen()).To(gomega.ConsistOf(
			gomega.HavePrefix("GET "),
			gomega.And(gomega.HavePrefix("POST "), gomega.HaveSuffix("/providers/Microsoft.Storage/register")),
		))
	})

	ginkgo.It("is not attempted by the file share client of Microsoft.FileShares, which returns the original error", func(ctx context.Context) {
		client, err := factory.GetFileSharesRPClientForSub(rpTestSubscriptionID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		_, err = client.Get(ctx, "rg", "share")

		expectMissingRegistration(err)
		gomega.Expect(transport.seen()).To(gomega.ConsistOf(gomega.HavePrefix("GET ")))
	})

	ginkgo.It("can be turned on again by an option mutator of the caller", func(ctx context.Context) {
		factory, err := NewClientFactory(nil, nil, rpTestCloud, &azfake.TokenCredential{},
			func(option *arm.ClientOptions) { option.Transport = transport },
			func(option *arm.ClientOptions) { option.DisableRPRegistration = false })
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		share, err := factory.GetFileSharesRPClientForSub(rpTestSubscriptionID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		_, err = share.Get(ctx, "rg", "share")
		gomega.Expect(err).To(gomega.HaveOccurred())

		snapshot, err := factory.GetFileSharesRPSnapshotClientForSub(rpTestSubscriptionID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		_, err = snapshot.Get(ctx, "rg", "share", "snapshot")
		gomega.Expect(err).To(gomega.HaveOccurred())

		gomega.Expect(transport.seen()).To(gomega.Equal([]string{
			"GET /subscriptions/" + rpTestSubscriptionID + "/resourceGroups/rg/providers/Microsoft.FileShares/fileShares/share",
			"POST /subscriptions/" + rpTestSubscriptionID + "/providers/Microsoft.FileShares/register",
			"GET /subscriptions/" + rpTestSubscriptionID + "/resourceGroups/rg/providers/Microsoft.FileShares/fileShares/share/fileShareSnapshots/snapshot",
			"POST /subscriptions/" + rpTestSubscriptionID + "/providers/Microsoft.FileShares/register",
		}))
	})

	ginkgo.It("is not attempted by the Microsoft.FileShares snapshot client, which returns the original error", func(ctx context.Context) {
		client, err := factory.GetFileSharesRPSnapshotClientForSub(rpTestSubscriptionID)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		_, err = client.Get(ctx, "rg", "share", "snapshot")

		expectMissingRegistration(err)
		gomega.Expect(transport.seen()).To(gomega.ConsistOf(gomega.HavePrefix("GET ")))
	})
})
