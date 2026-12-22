// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package formschema fills the machine class JSON schema with the names vCenter
// has, so the Omni machine class form shows them as dropdowns.
//
// Omni also validates provider data against this schema whenever a machine
// class changes, so every value the provider accepts must be in the lists:
// names and full inventory paths, and "auto" for the datastore. A list is only
// added when it has values, as an empty enum would reject everything.
package formschema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
)

// autoDatastore is the datastore value that lets the provider pick one.
const autoDatastore = "auto"

// Build returns base with enum lists taken from the snapshot. The order of the
// schema's keys is kept, as the Omni form shows fields in that order.
func Build(base string, snap *inventory.Snapshot) (string, error) {
	if snap == nil {
		return base, nil
	}

	var root object

	if err := json.Unmarshal([]byte(base), &root); err != nil {
		return "", fmt.Errorf("failed to parse the schema: %w", err)
	}

	for _, field := range fields(snap) {
		if len(field.values) == 0 {
			continue
		}

		if err := root.setEnum(field.path, field.values); err != nil {
			return "", fmt.Errorf("schema field %v: %w", field.path, err)
		}
	}

	out, err := json.Marshal(root)
	if err != nil {
		return "", err
	}

	var indented bytes.Buffer

	if err = json.Indent(&indented, out, "", "  "); err != nil {
		return "", err
	}

	return indented.String(), nil
}

type field struct {
	path   []string
	values []string
}

// fields lists the schema properties to fill and their values.
func fields(snap *inventory.Snapshot) []field {
	var (
		datacenters, clusters, hosts, pools, datastores []string
		networks, folders, templates, labels            []string
		libraries, items, tags, pciNames, pciAddresses  []string
	)

	for _, dc := range snap.Datacenters {
		datacenters = append(datacenters, dc.Name)

		for _, cr := range dc.ComputeResources {
			if cr.Cluster {
				clusters = append(clusters, cr.Name, cr.Path)
			}

			pools = append(pools, cr.ResourcePools...)

			for _, h := range cr.Hosts {
				hosts = append(hosts, h.Name)

				for _, device := range h.PCIDevices {
					if !device.Dynamic {
						if device.Address != "" {
							pciAddresses = append(pciAddresses, device.Address)
						}

						continue
					}

					if device.Label != "" {
						labels = append(labels, device.Label)
					}

					// The device name alone keeps the list readable; the provider
					// matches it as part of the vendor and device name. A device
					// without a device name is listed by its vendor name.
					name := strings.TrimSpace(device.DeviceName)
					if name == "" {
						name = strings.TrimSpace(device.VendorName)
					}

					if name != "" {
						pciNames = append(pciNames, name)
					}
				}
			}
		}

		for _, ds := range dc.Datastores {
			datastores = append(datastores, ds.Name)
		}

		for _, n := range dc.Networks {
			networks = append(networks, n.Name)
		}

		folders = append(folders, dc.Folders...)
		templates = append(templates, dc.Templates...)
	}

	for _, lib := range snap.ContentLibraries {
		libraries = append(libraries, lib.Name)
		items = append(items, lib.Items...)
	}

	tagNames := make([]string, 0, len(snap.Tags))

	for _, tag := range snap.Tags {
		tags = append(tags, tag.Category+"/"+tag.Name)
		tagNames = append(tagNames, tag.Name)
	}

	tags = append(tags, uniqueOnly(tagNames)...)

	if len(datastores) > 0 {
		datastores = append(datastores, autoDatastore)
	}

	return []field{
		{[]string{"datacenter"}, datacenters},
		{[]string{"cluster"}, clusters},
		{[]string{"host"}, hosts},
		{[]string{"resource_pool"}, withUniqueBaseNames(pools)},
		{[]string{"datastore"}, datastores},
		{[]string{"network"}, networks},
		{[]string{"additional_nics", "items", "network"}, networks},
		{[]string{"folder"}, withUniqueBaseNames(folders)},
		{[]string{"template"}, templates},
		{[]string{"content_library"}, libraries},
		{[]string{"library_item"}, items},
		{[]string{"storage_policy"}, snap.StoragePolicies},
		{[]string{"tags", "items"}, tags},
		{[]string{"pci_devices", "items", "label"}, labels},
		{[]string{"pci_devices", "items", "name"}, pciNames},
		{[]string{"pci_devices", "items", "address"}, pciAddresses},
	}
}

// withUniqueBaseNames returns the inventory paths plus the last element of each
// path that no other path shares, so a short name that the provider can resolve
// is accepted too.
func withUniqueBaseNames(paths []string) []string {
	names := make([]string, 0, len(paths))
	for _, p := range paths {
		names = append(names, path.Base(p))
	}

	return append(slices.Clone(paths), uniqueOnly(names)...)
}

// uniqueOnly returns the values that occur exactly once.
func uniqueOnly(values []string) []string {
	count := map[string]int{}
	for _, v := range values {
		count[v]++
	}

	var unique []string

	for _, v := range values {
		if count[v] == 1 {
			unique = append(unique, v)
		}
	}

	return unique
}

// member is one key of a JSON object, in document order.
type member struct {
	key   string
	value json.RawMessage
}

// object is a JSON object that keeps the order of its keys.
type object []member

func (o *object) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))

	tok, err := dec.Token()
	if err != nil {
		return err
	}

	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return errors.New("not a JSON object")
	}

	*o = nil

	for dec.More() {
		tok, err = dec.Token()
		if err != nil {
			return err
		}

		key, ok := tok.(string)
		if !ok {
			return errors.New("object key is not a string")
		}

		var value json.RawMessage

		if err = dec.Decode(&value); err != nil {
			return err
		}

		*o = append(*o, member{key: key, value: value})
	}

	_, err = dec.Token()

	return err
}

func (o object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer

	buf.WriteByte('{')

	for i, m := range o {
		if i > 0 {
			buf.WriteByte(',')
		}

		key, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}

		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(m.value)
	}

	buf.WriteByte('}')

	return buf.Bytes(), nil
}

func (o object) get(key string) (json.RawMessage, bool) {
	for _, m := range o {
		if m.key == key {
			return m.value, true
		}
	}

	return nil, false
}

// set replaces the value of key, or adds key at the end.
func (o *object) set(key string, value json.RawMessage) {
	for i := range *o {
		if (*o)[i].key == key {
			(*o)[i].value = value

			return
		}
	}

	*o = append(*o, member{key: key, value: value})
}

// setEnum sets the enum of the property at fieldPath. Each element is a
// property name, except "items", which steps into an array's item schema.
func (o *object) setEnum(fieldPath []string, values []string) error {
	return o.update(fieldPath, func(schema *object) error {
		list := slices.Clone(values)
		slices.Sort(list)
		list = slices.Compact(list)

		// Omni renders titled oneOf constants as a dropdown. Use a visible
		// label for the empty string so switching sources clears old values.
		switch fieldPath[0] {
		case "template", "content_library", "library_item":
			type option struct {
				Title string `json:"title"`
				Value string `json:"const"`
			}

			clearLabel := "Clear selection"
			for slices.Contains(list, clearLabel) {
				clearLabel += " (empty)"
			}

			options := []option{{Title: clearLabel}}
			for _, name := range list {
				if name != "" {
					options = append(options, option{Title: name, Value: name})
				}
			}

			raw, err := json.Marshal(options)
			if err != nil {
				return err
			}

			schema.set("oneOf", raw)

			return nil
		}

		raw, err := json.Marshal(list)
		if err != nil {
			return err
		}

		schema.set("enum", raw)

		return nil
	})
}

// update applies change to the schema at fieldPath, below o.
func (o *object) update(fieldPath []string, change func(*object) error) error {
	if len(fieldPath) == 0 {
		return change(o)
	}

	container, key := "properties", fieldPath[0]
	if key == "items" {
		container = ""
	}

	var holder object

	if container == "" {
		holder = *o
	} else {
		raw, ok := o.get(container)
		if !ok {
			return fmt.Errorf("no %q", container)
		}

		if err := json.Unmarshal(raw, &holder); err != nil {
			return err
		}
	}

	raw, ok := holder.get(key)
	if !ok {
		return fmt.Errorf("no property %q", key)
	}

	var child object

	if err := json.Unmarshal(raw, &child); err != nil {
		return err
	}

	if err := child.update(fieldPath[1:], change); err != nil {
		return err
	}

	childRaw, err := json.Marshal(child)
	if err != nil {
		return err
	}

	holder.set(key, childRaw)

	if container == "" {
		*o = holder

		return nil
	}

	holderRaw, err := json.Marshal(holder)
	if err != nil {
		return err
	}

	o.set(container, holderRaw)

	return nil
}
