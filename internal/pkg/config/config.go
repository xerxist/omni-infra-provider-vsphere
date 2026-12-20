// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package config contains configuration types and validation for the vsphere provider.
package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Config describes vsphere provider configuration.
type Config struct {
	VSphere VSphereConfig `yaml:"vsphere"`
}

// VSphereConfig holds the vCenter connection settings.
type VSphereConfig struct {
	URI  string `yaml:"uri"`
	User string `yaml:"user"`
	// Password is the vCenter password, in plain text in the config file.
	// PasswordFile is preferred; exactly one of the two must be set.
	Password string `yaml:"password"`
	// PasswordFile is the path of a file holding the vCenter password, such as a
	// mounted Docker or Kubernetes secret. Trailing line breaks are ignored.
	PasswordFile       string `yaml:"passwordFile"`
	InsecureSkipVerify bool   `yaml:"insecureSkipVerify"`
	// ImageImport enables machine classes with image_import, whose Talos image
	// the provider imports from the Image Factory.
	ImageImport *ImageImportConfig `yaml:"imageImport,omitempty"`
}

// ImageImportConfig says where imported Talos images go.
type ImageImportConfig struct {
	// ContentLibrary is an existing content library. The provider adds one item
	// per Talos version and image.
	ContentLibrary string `yaml:"contentLibrary"`
	// DeleteUnusedImages, when not false, lets the provider delete the items it
	// imported once no machine of this provider uses them. Default true.
	DeleteUnusedImages *bool `yaml:"deleteUnusedImages,omitempty"`
}

// DeletesUnusedImages reports whether unused imported images are deleted; it
// is true unless deleteUnusedImages is set to false.
func (c *ImageImportConfig) DeletesUnusedImages() bool {
	return c.DeleteUnusedImages == nil || *c.DeleteUnusedImages
}

// Validate checks if the configuration is valid.
func (c *Config) Validate() error {
	if c.VSphere.URI == "" {
		return errors.New("vsphere.uri is required")
	}

	if c.VSphere.User == "" {
		return errors.New("vsphere.user is required")
	}

	switch {
	case c.VSphere.Password == "" && c.VSphere.PasswordFile == "":
		return errors.New("vsphere.passwordFile (or vsphere.password) is required")
	case c.VSphere.Password != "" && c.VSphere.PasswordFile != "":
		return errors.New("vsphere.password and vsphere.passwordFile are mutually exclusive")
	}

	if c.VSphere.ImageImport != nil && strings.TrimSpace(c.VSphere.ImageImport.ContentLibrary) == "" {
		return errors.New("vsphere.imageImport.contentLibrary is required when vsphere.imageImport is set")
	}

	return nil
}

// LoadPassword reads PasswordFile into Password. It does nothing when the
// password is set inline.
func (c *Config) LoadPassword() error {
	if c.VSphere.PasswordFile == "" {
		return nil
	}

	raw, err := os.ReadFile(c.VSphere.PasswordFile)
	if err != nil {
		return fmt.Errorf("failed to read vsphere.passwordFile: %w", err)
	}

	password := strings.TrimRight(string(raw), "\r\n")
	if password == "" {
		return fmt.Errorf("vsphere.passwordFile %q is empty", c.VSphere.PasswordFile)
	}

	c.VSphere.Password = password

	return nil
}
