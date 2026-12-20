// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	_ "github.com/vmware/govmomi/pbm/simulator" // registers the storage policy endpoint
	"github.com/vmware/govmomi/simulator"
	_ "github.com/vmware/govmomi/vapi/simulator" // registers the tags and content library endpoints

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
)

func TestListCommand(t *testing.T) {
	model := simulator.VPX()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}

	defer model.Remove()

	server := model.Service.NewServer()
	defer server.Close()

	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.yaml")
	passwordFile := filepath.Join(dir, "password")

	if err := os.WriteFile(passwordFile, []byte("pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	config := fmt.Sprintf("vsphere:\n  uri: %s\n  user: user\n  passwordFile: %s\n  insecureSkipVerify: true\n", server.URL.String(), passwordFile)
	if err := os.WriteFile(configFile, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		resetFlags(t)
		rootCmd.SetOut(nil)
		rootCmd.SetArgs(nil)
	})

	run := func(args ...string) string {
		t.Helper()

		// Cobra keeps flag values between Execute calls on the same command, so a
		// flag set by one run would silently apply to the next.
		resetFlags(t)

		var out bytes.Buffer

		rootCmd.SetOut(&out)
		rootCmd.SetArgs(append([]string{"list", "--config-file", configFile}, args...))

		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("list %v: %v", args, err)
		}

		return out.String()
	}

	text := run()
	for _, want := range []string{"Datacenter DC0", "Cluster DC0_C0", "/DC0/host/DC0_C0/Resources", "LocalDS_0", "VM Network"} {
		if !strings.Contains(text, want) {
			t.Errorf("text output lacks %q:\n%s", want, text)
		}
	}

	var snapshot inventory.Snapshot
	if err := json.Unmarshal([]byte(run("-o", "json", "--skip-pci")), &snapshot); err != nil {
		t.Fatalf("json output does not parse: %v", err)
	}

	if len(snapshot.Datacenters) != 1 || snapshot.Datacenters[0].Name != "DC0" {
		t.Errorf("json datacenters = %+v", snapshot.Datacenters)
	}

	if yamlOut := run("-o", "yaml"); !strings.Contains(yamlOut, "name: DC0") {
		t.Errorf("yaml output lacks the datacenter:\n%s", yamlOut)
	}

	resetFlags(t)
	rootCmd.SetArgs([]string{"list", "--config-file", configFile, "-o", "xml"})

	if err := rootCmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown output format") {
		t.Errorf("invalid output format gave %v", err)
	}
}

// resetFlags puts every flag of the command tree back to its default.
func resetFlags(t *testing.T) {
	t.Helper()

	reset := func(f *pflag.Flag) {
		if err := f.Value.Set(f.DefValue); err != nil {
			t.Fatalf("failed to reset flag %s: %v", f.Name, err)
		}

		f.Changed = false
	}

	for _, cmd := range append([]*cobra.Command{rootCmd}, rootCmd.Commands()...) {
		cmd.Flags().VisitAll(reset)
		cmd.PersistentFlags().VisitAll(reset)
	}
}

func TestRootRejectsArguments(t *testing.T) {
	t.Cleanup(func() { rootCmd.SetArgs(nil) })

	rootCmd.SetArgs([]string{"run"})

	if err := rootCmd.Execute(); err == nil {
		t.Fatal("a positional argument was accepted")
	}
}
