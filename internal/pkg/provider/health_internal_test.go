// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap/zaptest"
)

// TestHealthCheck runs the check against a healthy simulated vCenter, after its
// session has ended, against a user who sees no datacenters, and after vCenter
// has gone away. The error shown in Omni must never contain the vCenter URL.
//
// Not parallel: govmomi's simulator races on a shared global when two simulated
// vCenters start at the same time.
func TestHealthCheck(t *testing.T) {
	model := simulator.VPX()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}

	defer model.Remove()

	server := model.Service.NewServer()

	ctx := context.Background()
	userinfo := url.UserPassword("user", "pass")

	serverURL := *server.URL
	serverURL.User = userinfo

	client, err := govmomi.NewClient(ctx, &serverURL, true)
	if err != nil {
		t.Fatal(err)
	}

	p := NewProvisioner(client, zaptest.NewLogger(t), userinfo)

	if err = p.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck() on a healthy vCenter = %v", err)
	}

	if err = client.SessionManager.Logout(ctx); err != nil {
		t.Fatal(err)
	}

	if err = p.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck() after the session ended = %v, want a re-login and success", err)
	}

	// A vCenter user without permission on any datacenter sees an empty root folder.
	rootFolder := model.Map().Get(client.ServiceContent.RootFolder).(*simulator.Folder) //nolint:forcetypeassert // the root folder is a Folder
	children := rootFolder.ChildEntity
	rootFolder.ChildEntity = nil

	if err = p.HealthCheck(ctx); err == nil || !strings.Contains(err.Error(), "sees no datacenters") {
		t.Fatalf("HealthCheck() with no visible datacenters = %v", err)
	}

	rootFolder.ChildEntity = children

	server.Close()

	err = p.HealthCheck(ctx)
	if err == nil {
		t.Fatal("HealthCheck() succeeded with vCenter gone")
	}

	if !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("HealthCheck() with vCenter gone = %q, want it reported as unreachable", err)
	}

	if strings.Contains(err.Error(), server.URL.Host) {
		t.Fatalf("HealthCheck() error %q exposes the vCenter address", err)
	}
}

func TestHealthError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"timeout", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "no answer from vCenter within 15s"},
		{"invalid login", soap.WrapVimFault(&types.InvalidLogin{}), "rejected the login"},
		{"not authenticated", soap.WrapVimFault(&types.NotAuthenticated{}), "rejected the login"},
		{"no permission", soap.WrapVimFault(&types.NoPermission{}), "lacks a required permission"},
		{
			"network",
			&url.Error{Op: "Post", URL: "https://vc.example.internal/sdk", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}},
			"vCenter is unreachable",
		},
		{"other", errors.New("ServerFaultCode: something at https://vc.example.internal"), "see the provider log"},
	} {
		got := healthError("check", tc.err).Error()

		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: healthError() = %q, want it to contain %q", tc.name, got, tc.want)
		}

		if strings.Contains(got, "example.internal") {
			t.Errorf("%s: healthError() = %q exposes the vCenter address", tc.name, got)
		}
	}
}
