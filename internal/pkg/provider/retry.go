// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"go.uber.org/zap"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

const retryAnnotation = "vsphere.infra.sidero.dev/provision-retry"

// Image transfers in progress are normal polling, not failed operations.
type importProgress string

func (e importProgress) Error() string { return string(e) }

func withBackoff(step provision.Step[*resources.Machine]) provision.Step[*resources.Machine] {
	return provision.NewStep(step.Name(), func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
		err := step.Run(ctx, logger, pctx)
		return retryWithBackoff(pctx.State, step.Name(), err)
	})
}

// Omni persists the machine on a requeue, so retries survive provider restarts
// without keeping a process-wide map of failed requests.
func retryWithBackoff(machine *resources.Machine, step string, err error) error {
	annotations := machine.Metadata().Annotations()
	retry, ok := errors.AsType[*controller.RequeueError](err)
	_, polling := errors.AsType[importProgress](err)
	if !ok || retry.Err() == nil || retry.Interval() <= 0 || polling {
		annotations.Delete(retryAnnotation)
		return err
	}
	const limit = 5 * time.Minute
	delay := min(limit, retry.Interval())
	raw, _ := annotations.Get(retryAnnotation)
	previous, value, _ := strings.Cut(raw, "/")
	if previous == step {
		if last, parseErr := time.ParseDuration(value); parseErr == nil && last > 0 && last <= limit {
			delay = min(limit, max(delay, last*2))
		}
	}
	annotations.Set(retryAnnotation, step+"/"+delay.String())
	return provision.NewRetryError(retry.Err(), delay)
}
