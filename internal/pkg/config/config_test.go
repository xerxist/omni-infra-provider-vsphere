// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/config"
)

func TestValidate(t *testing.T) {
	base := config.VSphereConfig{URI: "https://vc/sdk", User: "provider@vsphere.local"}

	for _, tc := range []struct {
		name     string
		password string
		file     string
		wantErr  bool
	}{
		{"inline password", "secret", "", false},
		{"password file", "", "/run/secrets/vsphere", false},
		{"neither", "", "", true},
		{"both", "secret", "/run/secrets/vsphere", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.Config{VSphere: base}
			c.VSphere.Password, c.VSphere.PasswordFile = tc.password, tc.file

			if err := c.Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}

	if err := (&config.Config{VSphere: config.VSphereConfig{User: "u", Password: "p"}}).Validate(); err == nil {
		t.Error("missing uri accepted")
	}

	if err := (&config.Config{VSphere: config.VSphereConfig{URI: "https://vc/sdk", Password: "p"}}).Validate(); err == nil {
		t.Error("missing user accepted")
	}

	withImport := func(library string) error {
		return (&config.Config{VSphere: config.VSphereConfig{
			URI: "https://vc/sdk", User: "u", Password: "p",
			ImageImport: &config.ImageImportConfig{ContentLibrary: library},
		}}).Validate()
	}

	if err := withImport("talos-images"); err != nil {
		t.Errorf("image import with a library rejected: %v", err)
	}

	if err := withImport(" "); err == nil {
		t.Error("image import without a library accepted")
	}
}

func TestLoadPassword(t *testing.T) {
	dir := t.TempDir()

	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	c := config.Config{VSphere: config.VSphereConfig{PasswordFile: write("pw", "s3cret pass\r\n")}}
	if err := c.LoadPassword(); err != nil || c.VSphere.Password != "s3cret pass" {
		t.Fatalf("LoadPassword() = %v, password %q", err, c.VSphere.Password)
	}

	inline := config.Config{VSphere: config.VSphereConfig{Password: "inline"}}
	if err := inline.LoadPassword(); err != nil || inline.VSphere.Password != "inline" {
		t.Fatalf("LoadPassword() changed an inline password: %v %q", err, inline.VSphere.Password)
	}

	empty := config.Config{VSphere: config.VSphereConfig{PasswordFile: write("empty", "\n")}}
	if err := empty.LoadPassword(); err == nil {
		t.Error("empty password file accepted")
	}

	missing := config.Config{VSphere: config.VSphereConfig{PasswordFile: filepath.Join(dir, "absent")}}
	if err := missing.LoadPassword(); err == nil {
		t.Error("missing password file accepted")
	}
}

func TestDeletesUnusedImages(t *testing.T) {
	no, yes := false, true

	for _, tc := range []struct {
		name    string
		setting *bool
		want    bool
	}{
		{"default", nil, true},
		{"on", &yes, true},
		{"off", &no, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := config.ImageImportConfig{ContentLibrary: "talos", DeleteUnusedImages: tc.setting}
			if got := c.DeletesUnusedImages(); got != tc.want {
				t.Errorf("DeletesUnusedImages() = %v, want %v", got, tc.want)
			}
		})
	}
}
