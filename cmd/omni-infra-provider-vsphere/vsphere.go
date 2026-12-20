// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"

	"github.com/vmware/govmomi"
	"go.yaml.in/yaml/v4"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/config"
)

// loadConfig reads and validates the vSphere provider config file.
func loadConfig(path string) (config.Config, error) {
	var cfg config.Config

	if path == "" {
		return cfg, errors.New("config-file flag is not set")
	}

	f, err := os.Open(path)
	if err != nil {
		return cfg, fmt.Errorf("failed to open vSphere config file %q: %w", path, err)
	}

	defer f.Close() //nolint:errcheck // read-only

	if err = yaml.NewDecoder(f).Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("failed to read vSphere config file %q: %w", path, err)
	}

	if err = cfg.Validate(); err != nil {
		return cfg, fmt.Errorf("invalid vSphere configuration: %w", err)
	}

	if err = cfg.LoadPassword(); err != nil {
		return cfg, err
	}

	return cfg, nil
}

// connectVSphere logs in to vCenter and checks the session. The returned
// credentials are needed for re-login and for vAPI REST sessions.
func connectVSphere(ctx context.Context, cfg config.Config) (*govmomi.Client, *url.Userinfo, error) {
	u, err := url.Parse(cfg.VSphere.URI)
	if err != nil {
		return nil, nil, fmt.Errorf("bad vSphere connection URI %q: %w", cfg.VSphere.URI, err)
	}

	userinfo := url.UserPassword(cfg.VSphere.User, cfg.VSphere.Password)
	u.User = userinfo

	client, err := govmomi.NewClient(ctx, u, cfg.VSphere.InsecureSkipVerify)
	if err != nil {
		return nil, nil, fmt.Errorf("error connecting to vSphere: %w", err)
	}

	if _, err = client.SessionManager.UserSession(ctx); err != nil {
		client.Logout(context.WithoutCancel(ctx)) //nolint:errcheck // already failing

		return nil, nil, fmt.Errorf("failed to authenticate with vSphere (check username/password): %w", err)
	}

	return client, userinfo, nil
}
