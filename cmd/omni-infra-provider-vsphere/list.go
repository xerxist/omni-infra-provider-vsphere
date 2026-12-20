// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v4"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
)

var listFlags struct {
	output  string
	skipPCI bool
}

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List the vCenter inventory a machine class can refer to",
	Long: `Reads datacenters, clusters and hosts, resource pools, datastores, networks,
VM folders, templates, storage policies, tags, content libraries and passthrough
PCI devices from vCenter and prints them. Nothing in vCenter is changed.

The names and paths printed are the values the machine class fields accept.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		switch listFlags.output {
		case "text", "json", "yaml":
		default:
			return fmt.Errorf("unknown output format %q: use text, json or yaml", listFlags.output)
		}

		vsphereConfig, err := loadConfig(cfg.configFile)
		if err != nil {
			return err
		}

		client, userinfo, err := connectVSphere(cmd.Context(), vsphereConfig)
		if err != nil {
			return err
		}

		defer client.Logout(context.WithoutCancel(cmd.Context())) //nolint:errcheck // best effort on exit

		snapshot, err := inventory.Collect(cmd.Context(), client.Client, inventory.Options{
			Userinfo: userinfo,
			SkipPCI:  listFlags.skipPCI,
		})
		if err != nil {
			return err
		}

		out := cmd.OutOrStdout()

		switch listFlags.output {
		case "json":
			encoder := json.NewEncoder(out)
			encoder.SetIndent("", "  ")

			return encoder.Encode(snapshot)
		case "yaml":
			encoder := yaml.NewEncoder(out)
			defer encoder.Close() //nolint:errcheck // flushes; an error already surfaced from Encode

			return encoder.Encode(snapshot)
		default:
			return snapshot.WriteText(out)
		}
	},
}

func init() {
	listCmd.Flags().StringVarP(&listFlags.output, "output", "o", "text", "output format: text, json or yaml")
	listCmd.Flags().BoolVar(&listFlags.skipPCI, "skip-pci", false, "skip the per-host passthrough device query")

	rootCmd.AddCommand(listCmd)
}
