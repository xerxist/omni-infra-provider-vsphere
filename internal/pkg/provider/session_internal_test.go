// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"net/url"
	"sync"
	"testing"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"go.uber.org/zap/zaptest"
)

// TestEnsureSession checks that a valid session is left alone and an ended one is
// re-established once, even when several machines' steps notice at the same time.
//
// Not parallel: govmomi's simulator races on a shared global when two
// simulated vCenters start at the same time.
func TestEnsureSession(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		userinfo := url.UserPassword("user", "pass")
		manager := session.NewManager(client)

		p := NewProvisioner(&govmomi.Client{Client: client, SessionManager: manager}, zaptest.NewLogger(t), userinfo)

		before, err := manager.UserSession(ctx)
		if err != nil || before == nil {
			t.Fatalf("simulator session missing: %v %v", before, err)
		}

		if err = p.ensureSession(ctx); err != nil {
			t.Fatalf("ensureSession() on a valid session failed: %v", err)
		}

		if after, _ := manager.UserSession(ctx); after == nil || after.Key != before.Key {
			t.Fatalf("ensureSession() replaced a valid session: %v -> %v", before, after)
		}

		if err = manager.Logout(ctx); err != nil {
			t.Fatalf("logout failed: %v", err)
		}

		if gone, _ := manager.UserSession(ctx); gone != nil {
			t.Fatalf("session still present after logout: %v", gone)
		}

		var wg sync.WaitGroup

		errs := make(chan error, 5)

		for range 5 {
			wg.Go(func() { errs <- p.ensureSession(ctx) })
		}

		wg.Wait()
		close(errs)

		for err := range errs {
			if err != nil {
				t.Errorf("concurrent ensureSession() failed: %v", err)
			}
		}

		if restored, _ := manager.UserSession(ctx); restored == nil {
			t.Fatal("no session after ensureSession()")
		}
	})
}
