// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package inventory

import (
	"fmt"
	"io"
	"strings"
)

// WriteText writes the snapshot as an indented, human-readable outline. The
// names and paths it prints are the values a machine class accepts.
func (s *Snapshot) WriteText(w io.Writer) error {
	p := &printer{w: w}

	for _, dc := range s.Datacenters {
		p.line(0, "Datacenter %s", dc.Name)

		for _, cr := range dc.ComputeResources {
			kind := "Standalone host"
			if cr.Cluster {
				kind = "Cluster"
			}

			p.line(1, "%s %s", kind, cr.Name)

			for _, h := range cr.Hosts {
				p.line(2, "Host %s (%s)", h.Name, hostState(h))

				for _, d := range h.PCIDevices {
					p.line(3, "PCI %s", pciDescription(d))
				}

				if len(h.VGPUProfiles) > 0 {
					p.line(3, "vGPU profiles: %s", strings.Join(h.VGPUProfiles, ", "))
				}
			}

			p.list(2, "Resource pools", cr.ResourcePools)
		}

		if len(dc.Datastores) > 0 {
			p.line(1, "Datastores:")

			for _, ds := range dc.Datastores {
				p.line(2, "%s (%s, %s free of %s%s)", ds.Name, ds.Type, bytesIEC(ds.FreeBytes), bytesIEC(ds.CapacityBytes), datastoreState(ds))
			}
		}

		if len(dc.Networks) > 0 {
			p.line(1, "Networks:")

			for _, n := range dc.Networks {
				switch n.Kind {
				case NetworkKindDistributed:
					p.line(2, "%s (distributed port group on %s)", n.Name, n.Switch)
				case NetworkKindOpaque:
					p.line(2, "%s (opaque network)", n.Name)
				default:
					p.line(2, "%s", n.Name)
				}
			}
		}

		p.list(1, "VM folders", dc.Folders)
		p.list(1, "Templates", dc.Templates)
	}

	p.list(0, "Storage policies", s.StoragePolicies)

	if len(s.Tags) > 0 {
		tagNames := make([]string, 0, len(s.Tags))
		for _, t := range s.Tags {
			tagNames = append(tagNames, t.Category+"/"+t.Name)
		}

		p.list(0, "Tags (category/name)", tagNames)
	}

	if len(s.ContentLibraries) > 0 {
		p.line(0, "Content libraries:")

		for _, lib := range s.ContentLibraries {
			p.list(1, lib.Name, lib.Items)
		}
	}

	if len(s.Warnings) > 0 {
		p.list(0, "Warnings", s.Warnings)
	}

	return p.err
}

type printer struct {
	w   io.Writer
	err error
}

func (p *printer) line(indent int, format string, args ...any) {
	if p.err != nil {
		return
	}

	_, p.err = fmt.Fprintf(p.w, "%s%s\n", strings.Repeat("  ", indent), fmt.Sprintf(format, args...))
}

// list prints a heading followed by one item per line, or "(none)" when empty.
func (p *printer) list(indent int, heading string, items []string) {
	if len(items) == 0 {
		p.line(indent, "%s: (none)", heading)

		return
	}

	p.line(indent, "%s:", heading)

	for _, item := range items {
		p.line(indent+1, "%s", item)
	}
}

func hostState(h Host) string {
	if h.Usable() {
		return "ready"
	}

	var states []string

	if h.ConnectionState != "connected" {
		states = append(states, h.ConnectionState)
	}

	if h.PowerState != "poweredOn" {
		states = append(states, h.PowerState)
	}

	if h.Maintenance {
		states = append(states, "maintenance mode")
	}

	return strings.Join(states, ", ")
}

func datastoreState(ds Datastore) string {
	var states []string

	if !ds.Accessible {
		states = append(states, "inaccessible")
	}

	if ds.Maintenance != "" && ds.Maintenance != "normal" {
		states = append(states, "maintenance: "+ds.Maintenance)
	}

	if len(states) == 0 {
		return ""
	}

	return ", " + strings.Join(states, ", ")
}

func pciDescription(d PCIDevice) string {
	name := strings.TrimSpace(d.VendorName + " " + d.DeviceName)
	ids := d.VendorID + ":" + d.DeviceID

	if d.Dynamic {
		label := d.Label
		if label == "" {
			label = "no label set"
		}

		return fmt.Sprintf("dynamic, label %q: %s [%s]", label, name, ids)
	}

	return fmt.Sprintf("static, address %s: %s [%s]", d.Address, name, ids)
}

// bytesIEC formats a byte count with binary units, as vCenter shows them.
func bytesIEC(n int64) string {
	const unit = 1024

	if n < unit {
		return fmt.Sprintf("%d B", n)
	}

	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
