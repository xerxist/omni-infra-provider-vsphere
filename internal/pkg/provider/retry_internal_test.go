// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"errors"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/siderolabs/omni/client/pkg/infra/provision"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

func TestRetryWithBackoff(t *testing.T) {
	m := resources.NewMachine("ns", "vm")
	cause := errors.New("read-only datastore")
	check := func(step string, want time.Duration) {
		t.Helper()
		err := retryWithBackoff(m, step, provision.NewRetryError(cause, 10*time.Second))
		retry, ok := errors.AsType[*controller.RequeueError](err)
		if !ok || retry.Interval() != want || !errors.Is(err, cause) {
			t.Fatalf("expected %s and original cause, got %v", want, err)
		}
	}
	for _, seconds := range []time.Duration{10, 20, 40, 80, 160, 300, 300} {
		check("createVM", seconds*time.Second)
	}
	check("powerOnVM", 10*time.Second)
	check("powerOnVM", 20*time.Second)
	if err := retryWithBackoff(m, "powerOnVM", nil); err != nil {
		t.Fatal(err)
	}
	check("powerOnVM", 10*time.Second)
	poll := provision.NewRetryError(importProgress("transferring"), 30*time.Second)
	if retryWithBackoff(m, "powerOnVM", poll) != poll {
		t.Fatal("normal polling was delayed")
	}
	if retryWithBackoff(m, "createVM", cause) != cause {
		t.Fatal("non-retry error changed")
	}
}
