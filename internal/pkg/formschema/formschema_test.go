// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package formschema_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"go.uber.org/zap/zaptest"
	"go.yaml.in/yaml/v4"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/formschema"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
)

func baseSchema(t *testing.T) string {
	t.Helper()

	data, err := os.ReadFile("../../../cmd/omni-infra-provider-vsphere/data/schema.json")
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func snapshot() *inventory.Snapshot {
	return &inventory.Snapshot{
		Datacenters: []inventory.Datacenter{{
			Name: "DC0",
			ComputeResources: []inventory.ComputeResource{
				{
					Name: "prod", Path: "/DC0/host/prod", Cluster: true,
					ResourcePools: []string{"/DC0/host/prod/Resources", "/DC0/host/prod/Resources/gpu"},
					Hosts: []inventory.Host{{
						Name: "esx-01",
						PCIDevices: []inventory.PCIDevice{
							{Dynamic: true, Label: "training", VendorName: "NVIDIA Corporation", DeviceName: "GA100 [A100 PCIe 40GB]"},
							{Dynamic: true, VendorName: "Intel Corporation", DeviceName: "Alder Lake-S GT1 [UHD Graphics 770]"},
							{Dynamic: true, VendorName: "NVIDIA Corporation", DeviceName: "GA100 [A100 PCIe 40GB]"},
							{Dynamic: true, VendorName: "Example Vendor"},
							{Address: "0000:3b:00.0", VendorName: "NVIDIA Corporation", DeviceName: "GA100 [A100 PCIe 40GB]"},
						},
					}},
				},
				{
					Name: "esx-09", Path: "/DC0/host/esx-09",
					ResourcePools: []string{"/DC0/host/esx-09/Resources"},
					Hosts:         []inventory.Host{{Name: "esx-09"}},
				},
			},
			Datastores: []inventory.Datastore{{Name: "ssd-1"}, {Name: "ssd-2"}},
			Networks:   []inventory.Network{{Name: "VLAN10"}},
			Folders:    []string{"/DC0/vm", "/DC0/vm/talos"},
			Templates:  []string{"talos-1.12"},
		}},
		StoragePolicies:  []string{"gold"},
		Tags:             []inventory.Tag{{Category: "backup", Name: "daily"}, {Category: "env", Name: "prod"}, {Category: "team", Name: "prod"}},
		ContentLibraries: []inventory.ContentLibrary{{Name: "talos", Items: []string{"talos-1.12-ova"}}},
	}
}

// property returns the schema of the property at the dot-separated path.
func property(t *testing.T, schema, fieldPath string) map[string]any {
	t.Helper()

	var root map[string]any

	if err := json.Unmarshal([]byte(schema), &root); err != nil {
		t.Fatal(err)
	}

	node := root

	for _, key := range strings.Split(fieldPath, ".") {
		if key == "items" {
			node, _ = node["items"].(map[string]any)

			continue
		}

		props, _ := node["properties"].(map[string]any)
		node, _ = props[key].(map[string]any)
	}

	if node == nil {
		t.Fatalf("no property %q", fieldPath)
	}

	return node
}

func enum(t *testing.T, schema, fieldPath string) []string {
	t.Helper()

	raw, ok := property(t, schema, fieldPath)["enum"].([]any)
	if !ok {
		return nil
	}

	values := make([]string, 0, len(raw))
	for _, v := range raw {
		values = append(values, v.(string)) //nolint:forcetypeassert
	}

	return values
}

func TestBuild(t *testing.T) {
	t.Parallel()

	base := baseSchema(t)

	schema, err := formschema.Build(base, snapshot())
	if err != nil {
		t.Fatalf("Build() = %v", err)
	}

	for _, tc := range []struct {
		field string
		want  []string
	}{
		{"datacenter", []string{"DC0"}},
		{"cluster", []string{"/DC0/host/prod", "prod"}},
		{"host", []string{"esx-01", "esx-09"}},
		{"resource_pool", []string{
			"/DC0/host/esx-09/Resources", "/DC0/host/prod/Resources", "/DC0/host/prod/Resources/gpu", "gpu",
		}},
		{"datastore", []string{"auto", "ssd-1", "ssd-2"}},
		{"network", []string{"VLAN10"}},
		{"additional_nics.items.network", []string{"VLAN10"}},
		{"folder", []string{"/DC0/vm", "/DC0/vm/talos", "talos", "vm"}},
		{"storage_policy", []string{"gold"}},
		{"tags.items", []string{"backup/daily", "daily", "env/prod", "team/prod"}},
		{"pci_devices.items.label", []string{"training"}},
		{"pci_devices.items.name", []string{
			"Alder Lake-S GT1 [UHD Graphics 770]", "Example Vendor", "GA100 [A100 PCIe 40GB]",
		}},
		{"pci_devices.items.address", []string{"0000:3b:00.0"}},
	} {
		if got := enum(t, schema, tc.field); !slices.Equal(got, tc.want) {
			t.Errorf("enum of %s = %q, want %q", tc.field, got, tc.want)
		}
	}

	for field, name := range map[string]string{
		"template": "talos-1.12", "content_library": "talos", "library_item": "talos-1.12-ova",
	} {
		options, ok := property(t, schema, field)["oneOf"].([]any)
		if !ok || len(options) != 2 {
			t.Fatalf("%s options = %v", field, options)
		}
		for i, want := range []string{"", name} {
			opt, ok := options[i].(map[string]any)
			if !ok || opt["const"] != want || (i == 0 && opt["title"] != "Clear selection") || (i == 1 && opt["title"] != name) {
				t.Errorf("%s option %d = %v", field, i, opt)
			}
		}
	}

	// Free-text fields stay free.
	if got := enum(t, schema, "pci_devices.items.vendor_id"); got != nil {
		t.Errorf("pci_devices vendor_id got an enum: %q", got)
	}

	// The Omni form shows fields in schema order, which must survive.
	if want, got := propertyOrder(t, base), propertyOrder(t, schema); !slices.Equal(want, got) {
		t.Errorf("field order changed:\nbase   %q\nfilled %q", want, got)
	}
}

// propertyOrder returns the top-level property names of a schema in document
// order.
func propertyOrder(t *testing.T, schema string) []string {
	t.Helper()

	var root struct {
		Properties json.RawMessage `json:"properties"`
	}

	if err := json.Unmarshal([]byte(schema), &root); err != nil {
		t.Fatal(err)
	}

	dec := json.NewDecoder(bytes.NewReader(root.Properties))

	if _, err := dec.Token(); err != nil { // opening brace
		t.Fatal(err)
	}

	var keys []string

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}

		keys = append(keys, tok.(string))

		var skip json.RawMessage
		if err = dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}

	if len(keys) == 0 {
		t.Fatal("schema has no properties")
	}

	return keys
}

func TestBuildLeavesEmptyListsOut(t *testing.T) {
	t.Parallel()

	base := baseSchema(t)

	schema, err := formschema.Build(base, &inventory.Snapshot{Datacenters: []inventory.Datacenter{{Name: "DC0"}}})
	if err != nil {
		t.Fatal(err)
	}

	if got := enum(t, schema, "datacenter"); !slices.Equal(got, []string{"DC0"}) {
		t.Errorf("datacenter enum = %q", got)
	}

	for _, field := range []string{"datastore", "network", "tags.items", "pci_devices.items.label", "pci_devices.items.name", "pci_devices.items.address"} {
		if got := enum(t, schema, field); got != nil {
			t.Errorf("%s got an enum without values: %q", field, got)
		}
	}

	if same, err := formschema.Build(base, nil); err != nil || same != base {
		t.Errorf("Build(nil) changed the schema or failed: %v", err)
	}
}

// TestBuildValidation checks the filled schema the way Omni validates a machine
// class: the names vCenter has, their paths and "auto" pass, other names fail.
func TestBuildValidation(t *testing.T) {
	t.Parallel()

	schema, err := formschema.Build(baseSchema(t), snapshot())
	if err != nil {
		t.Fatal(err)
	}

	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(schema))
	if err != nil {
		t.Fatal(err)
	}

	compiler := jsonschema.NewCompiler()
	if err = compiler.AddResource("schema.json", doc); err != nil {
		t.Fatal(err)
	}

	compiled, err := compiler.Compile("schema.json")
	if err != nil {
		t.Fatalf("Omni could not compile the filled schema: %v", err)
	}

	validate := func(providerData string) error {
		var v any
		if err := yaml.Unmarshal([]byte(providerData), &v); err != nil {
			t.Fatal(err)
		}

		return compiled.Validate(v)
	}

	const common = "cpu: 2\nmemory: 4096\ndisk_size: 20\ndatacenter: DC0\nnetwork: VLAN10\ntemplate: talos-1.12\n"

	for _, tc := range []struct {
		name string
		data string
		ok   bool
	}{
		{"cluster and auto datastore", common + "cluster: prod\ndatastore: auto\n", true},
		{"pool by path, host, tags and label", common + "resource_pool: /DC0/host/prod/Resources/gpu\nhost: esx-01\ndatastore: ssd-1\n" +
			"tags: [daily, team/prod]\npci_devices: [{label: training}, {name: \"Alder Lake-S GT1 [UHD Graphics 770]\"}, {address: \"0000:3b:00.0\"}]\n", true},
		{"pci name not in the list", common + "cluster: prod\ndatastore: auto\npci_devices: [{name: H100}]\n", false},
		{"blank pci entry", common + "cluster: prod\ndatastore: auto\npci_devices: [{}]\n", false},
		{"pci vendor id without device id", common + "cluster: prod\ndatastore: auto\npci_devices: [{vendor_id: \"10de\"}]\n", false},
		{"pci vendor and device id", common + "cluster: prod\ndatastore: auto\npci_devices: [{vendor_id: \"10de\", device_id: \"20b5\"}]\n", true},
		{"pool by unique short name", common + "resource_pool: gpu\ndatastore: ssd-2\n", true},
		{"unknown datastore", common + "cluster: prod\ndatastore: ssd-9\n", false},
		{"ambiguous tag name", common + "cluster: prod\ndatastore: auto\ntags: [prod]\n", false},
		{"ambiguous pool name", common + "resource_pool: Resources\ndatastore: auto\n", false},
		{"pci id that is not hex", common + "cluster: prod\ndatastore: auto\npci_devices: [{vendor_id: nvidia, device_id: 20b5}]\n", false},
		{"additional nic and disk", common + "cluster: prod\ndatastore: auto\nadditional_nics: [{network: VLAN10}]\nadditional_disks: [{size: 100}]\n", true},
		{"additional nic on an unknown network", common + "cluster: prod\ndatastore: auto\nadditional_nics: [{network: VLAN99}]\n", false},
		{"static IPs and DNS", common + "cluster: prod\ndatastore: auto\n" +
			"static_ip: {addresses: [\"10.0.10.20-10.0.10.49\", \" 10.0.10.60 \"], prefix: 24, gateway: 10.0.10.1}\n" +
			"additional_nics: [{network: VLAN10, static_ip: {addresses: [\"fd00::10 - fd00::20\"], prefix: 64}}, {network: VLAN10}]\n" +
			"nameservers: [10.0.10.2, \"fd00::53\"]\nsearch_domains: [example.com]\n", true},
		{"empty static IP block", common + "cluster: prod\ndatastore: auto\nstatic_ip: {}\n", true},
		{"static IP block left empty by the form", common + "cluster: prod\ndatastore: auto\nstatic_ip: {addresses: [], gateway: \"\"}\n" +
			"additional_nics: [{network: VLAN10, static_ip: {addresses: []}}]\n", true},
		{"static IP fields emptied in the form", common + "cluster: prod\ndatastore: auto\nstatic_ip: {prefix: null, gateway: null}\n" +
			"additional_nics: [{network: VLAN10, static_ip: {addresses: [], prefix: null, gateway: null}}]\n", true},
		{"static IP with a null prefix", common + "cluster: prod\ndatastore: auto\nstatic_ip: {addresses: [10.0.10.20], prefix: null}\n", false},
		{"static IP without prefix", common + "cluster: prod\ndatastore: auto\nstatic_ip: {addresses: [10.0.10.20]}\n", false},
		{"static IP range with a prefix length", common + "cluster: prod\ndatastore: auto\nstatic_ip: {addresses: [10.0.10.0/24], prefix: 24}\n", false},
		{"time servers", common + "cluster: prod\ndatastore: auto\ntime_servers: [ntp.example.com, 10.0.10.3]\n", true},
		{"time server URL", common + "cluster: prod\ndatastore: auto\ntime_servers: [\"ntp://ntp.example.com\"]\n", false},
		{"nameserver by name", common + "cluster: prod\ndatastore: auto\nnameservers: [dns.example.com]\n", false},
	} {
		err := validate(tc.data)
		if (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// TestImageSources exercises every combination with and without dropdowns.
// Clearing a selection writes an empty string. An untouched field is absent.
func TestImageSources(t *testing.T) {
	t.Parallel()
	base := baseSchema(t)
	filled, err := formschema.Build(base, snapshot())
	if err != nil {
		t.Fatal(err)
	}

	for mode, schema := range map[string]string{"text": base, "dropdown": filled} {
		t.Run(mode, func(t *testing.T) {
			doc, err := jsonschema.UnmarshalJSON(strings.NewReader(schema))
			if err != nil {
				t.Fatal(err)
			}
			compiler := jsonschema.NewCompiler()
			if err = compiler.AddResource("schema.json", doc); err != nil {
				t.Fatal(err)
			}
			compiled, err := compiler.Compile("schema.json")
			if err != nil {
				t.Fatal(err)
			}

			for mask := range 32 {
				imported, template := mask&1 != 0, mask&2 != 0
				library, item, extensions := mask&4 != 0, mask&8 != 0, mask&16 != 0
				want := (imported && !template && !library && !item) ||
					(!imported && !extensions && ((template && !library && !item) || (!template && library && item)))
				for _, cleared := range []bool{false, true} {
					data := map[string]any{"cpu": 2, "memory": 4096, "disk_size": 20, "datacenter": "DC0", "network": "VLAN10", "cluster": "prod", "datastore": "auto"}
					if cleared {
						data["template"], data["content_library"], data["library_item"] = "", "", ""
						data["image_import"], data["initial_extensions"] = false, []any{}
					}
					if imported {
						data["image_import"] = true
					}
					if template {
						data["template"] = "talos-1.12"
					}
					if library {
						data["content_library"] = "talos"
					}
					if item {
						data["library_item"] = "talos-1.12-ova"
					}
					if extensions {
						data["initial_extensions"] = []any{"siderolabs/iscsi-tools"}
					}
					if err := compiled.Validate(data); (err == nil) != want {
						t.Errorf("data %v: want valid=%v, got %v", data, want, err)
					}
				}
			}
		})
	}
}

// TestBaseSchemaRejectsBlankEntries checks the schema without vCenter names, as
// Omni gets it with --form-dropdowns=false: a PCI device or tag added in the
// form but left blank must be rejected there, not when the VM is created.
func TestBaseSchemaRejectsBlankEntries(t *testing.T) {
	t.Parallel()

	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(baseSchema(t)))
	if err != nil {
		t.Fatal(err)
	}

	compiler := jsonschema.NewCompiler()
	if err = compiler.AddResource("schema.json", doc); err != nil {
		t.Fatal(err)
	}

	compiled, err := compiler.Compile("schema.json")
	if err != nil {
		t.Fatal(err)
	}

	const common = "cpu: 2\nmemory: 4096\ndisk_size: 20\ndatacenter: DC0\nnetwork: VLAN10\ntemplate: talos\ncluster: prod\ndatastore: auto\n"

	const imported = "cpu: 2\nmemory: 4096\ndisk_size: 20\ndatacenter: DC0\nnetwork: VLAN10\ncluster: prod\ndatastore: auto\n"

	for _, tc := range []struct {
		name string
		data string
		ok   bool
	}{
		{"image import", imported + "image_import: true\ninitial_extensions: [siderolabs/iscsi-tools]\n", true},
		{"image import false and no other source", imported + "image_import: false\n", false},
		{"image import false with a template", common + "image_import: false\n", true},
		{"image import and template", common + "image_import: true\n", false},
		{"initial extensions without image import", common + "initial_extensions: [siderolabs/iscsi-tools]\n", false},
		{"initial extension with a version", imported + "image_import: true\ninitial_extensions: [\"siderolabs/iscsi-tools:v1\"]\n", false},
		{"no pci devices", common, true},
		{"pci device by name", common + "pci_devices: [{name: A100}]\n", true},
		{"blank pci entry", common + "pci_devices: [{}]\n", false},
		{"blank pci name", common + "pci_devices: [{name: \"\"}]\n", false},
		{"pci device id without vendor id", common + "pci_devices: [{device_id: \"20b5\"}]\n", false},
		{"blank tag", common + "tags: [\"\"]\n", false},
		{"additional disks", common + "additional_disks: [{size: 1}, {size: 500}]\n", true},
		{"additional disk of size 0", common + "additional_disks: [{size: 0}]\n", false},
		{"blank additional disk", common + "additional_disks: [{}]\n", false},
		{"blank additional nic", common + "additional_nics: [{}]\n", false},
	} {
		var v any
		if err := yaml.Unmarshal([]byte(tc.data), &v); err != nil {
			t.Fatal(err)
		}

		if err := compiled.Validate(v); (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func newProviderState(t *testing.T, providerID string) state.State {
	t.Helper()

	st := state.WrapCore(inmem.NewState())

	status := infra.NewProviderStatus(providerID)
	status.TypedSpec().Value.Schema = "initial"
	status.TypedSpec().Value.Name = "vsphere"

	if err := st.Create(t.Context(), status); err != nil {
		t.Fatal(err)
	}

	return st
}

func publishedSchema(t *testing.T, st state.State, providerID string) *infra.ProviderStatus {
	t.Helper()

	res, err := st.Get(t.Context(), resource.NewMetadata(infra.NewProviderStatus(providerID).Metadata().Namespace(),
		infra.InfraProviderStatusType, providerID, resource.VersionUndefined))
	if err != nil {
		t.Fatal(err)
	}

	status, ok := res.(*infra.ProviderStatus)
	if !ok {
		t.Fatalf("got %T", res)
	}

	return status
}

func TestRefresher(t *testing.T) {
	t.Parallel()

	const providerID = "vsphere"

	st := newProviderState(t, providerID)
	base := baseSchema(t)

	snap := snapshot()

	var (
		collectErr error
		publishes  int
	)

	r := &formschema.Refresher{
		Base: base,
		Collect: func(context.Context) (*inventory.Snapshot, error) {
			return snap, collectErr
		},
		Publish: func(ctx context.Context, schema string) error {
			publishes++

			return formschema.Publish(ctx, st, providerID, schema)
		},
		Logger: zaptest.NewLogger(t),
	}

	initial := r.Initial(t.Context())
	if !strings.Contains(initial, `"ssd-1"`) {
		t.Fatal("initial schema lacks the vCenter names")
	}

	// Unchanged inventory: nothing is written.
	if err := r.Refresh(t.Context()); err != nil || publishes != 0 {
		t.Fatalf("Refresh() = %v with %d publishes, want no publish", err, publishes)
	}

	// A new datastore is published, and only the schema changes.
	snap.Datacenters[0].Datastores = append(snap.Datacenters[0].Datastores, inventory.Datastore{Name: "nvme-1"})

	if err := r.Refresh(t.Context()); err != nil || publishes != 1 {
		t.Fatalf("Refresh() = %v with %d publishes, want one", err, publishes)
	}

	status := publishedSchema(t, st, providerID)
	if !strings.Contains(status.TypedSpec().Value.Schema, `"nvme-1"`) || status.TypedSpec().Value.Name != "vsphere" {
		t.Errorf("published status = %+v", status.TypedSpec().Value)
	}

	// vCenter unreachable: the published schema stays.
	collectErr = errors.New("connection refused")

	if err := r.Refresh(t.Context()); err == nil || publishes != 1 {
		t.Fatalf("Refresh() = %v with %d publishes, want an error and no publish", err, publishes)
	}

	if !strings.Contains(publishedSchema(t, st, providerID).TypedSpec().Value.Schema, `"nvme-1"`) {
		t.Error("published schema was replaced while vCenter was unreachable")
	}
}

func TestInitialFallsBackToBase(t *testing.T) {
	t.Parallel()

	r := &formschema.Refresher{
		Base: "base",
		Collect: func(context.Context) (*inventory.Snapshot, error) {
			return nil, errors.New("connection refused")
		},
		Logger: zaptest.NewLogger(t),
	}

	if got := r.Initial(t.Context()); got != "base" {
		t.Errorf("Initial() = %q, want the base schema", got)
	}
}

// TestBuildFromSimulator fills the schema from a real inventory read, as the
// provider does at start. Not parallel: govmomi's simulator races when two
// simulated vCenters start at the same time.
func TestBuildFromSimulator(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		snap, err := inventory.Collect(ctx, client, inventory.Options{})
		if err != nil {
			t.Fatal(err)
		}

		schema, err := formschema.Build(baseSchema(t), snap)
		if err != nil {
			t.Fatal(err)
		}

		for field, want := range map[string]string{
			"datacenter":    "DC0",
			"cluster":       "DC0_C0",
			"host":          "DC0_C0_H1",
			"resource_pool": "/DC0/host/DC0_C0/Resources",
			"datastore":     "LocalDS_0",
			"network":       "DC0_DVPG0",
			"folder":        "/DC0/vm",
		} {
			if got := enum(t, schema, field); !slices.Contains(got, want) {
				t.Errorf("enum of %s = %q, want it to contain %q", field, got, want)
			}
		}
	})
}

// TestSchemaFieldsAreGrouped checks that every field carries a group title, as
// the Omni form has no sections and shows the title as the field label.
func TestSchemaFieldsAreGrouped(t *testing.T) {
	t.Parallel()

	var root struct {
		Properties map[string]struct {
			Title string `json:"title"`
		} `json:"properties"`
	}

	if err := json.Unmarshal([]byte(baseSchema(t)), &root); err != nil {
		t.Fatal(err)
	}

	groups := []string{"Placement", "Image", "Hardware", "Network", "Talos"}
	last := -1

	for _, key := range propertyOrder(t, baseSchema(t)) {
		group, label, ok := strings.Cut(root.Properties[key].Title, ": ")
		at := slices.Index(groups, group)

		switch {
		case !ok || at < 0 || label == "":
			t.Errorf("%s: title %q is not \"<group>: <label>\" with a group out of %q", key, root.Properties[key].Title, groups)
		case at < last:
			t.Errorf("%s: group %q comes after a later group; keep the fields of a group together", key, group)
		default:
			last = at
		}
	}
}
