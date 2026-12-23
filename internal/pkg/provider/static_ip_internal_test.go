// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap/zaptest"
	"go.yaml.in/yaml/v4"

	"github.com/xerxist/omni-infra-provider-vsphere/api/specs"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

func TestParseStaticIP(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		in      *StaticIP
		wantErr string
		subnet  string
	}{
		{name: "nil keeps DHCP", in: nil},
		{name: "empty object keeps DHCP", in: &StaticIP{}},
		{name: "single and range", in: &StaticIP{Addresses: []string{"10.0.0.5", " 10.0.0.10 - 10.0.0.20 "}, Prefix: 24, Gateway: "10.0.0.1"}, subnet: "10.0.0.0/24"},
		{name: "IPv6", in: &StaticIP{Addresses: []string{"fd00::10-fd00::20"}, Prefix: 64, Gateway: "fd00::1"}, subnet: "fd00::/64"},
		{name: "prefix without addresses", in: &StaticIP{Prefix: 24}, wantErr: "addresses is empty"},
		{name: "not an address", in: &StaticIP{Addresses: []string{"10.0.0.300"}, Prefix: 24}, wantErr: `addresses[0]: "10.0.0.300" is not an IP address`},
		{name: "address with prefix", in: &StaticIP{Addresses: []string{"10.0.0.5/24"}, Prefix: 24}, wantErr: "is not an IP address"},
		{name: "reversed range", in: &StaticIP{Addresses: []string{"10.0.0.20-10.0.0.10"}, Prefix: 24}, wantErr: "not a range from a lower to a higher address"},
		{name: "range across versions", in: &StaticIP{Addresses: []string{"10.0.0.1-fd00::1"}, Prefix: 24}, wantErr: "not a range"},
		{name: "mixed versions", in: &StaticIP{Addresses: []string{"10.0.0.1", "fd00::1"}, Prefix: 24}, wantErr: "mixes IPv4 and IPv6"},
		{name: "missing prefix", in: &StaticIP{Addresses: []string{"10.0.0.1"}}, wantErr: "prefix 0 is not a prefix length between 1 and 32"},
		{name: "prefix too long", in: &StaticIP{Addresses: []string{"10.0.0.1"}, Prefix: 33}, wantErr: "between 1 and 32"},
		{name: "outside subnet", in: &StaticIP{Addresses: []string{"10.0.0.5", "10.0.1.5"}, Prefix: 24}, wantErr: `addresses[1]: "10.0.1.5" is outside subnet 10.0.0.0/24`},
		{name: "range leaves subnet", in: &StaticIP{Addresses: []string{"10.0.0.250-10.0.1.5"}, Prefix: 24}, wantErr: "outside subnet"},
		{name: "gateway outside subnet", in: &StaticIP{Addresses: []string{"10.0.0.5"}, Prefix: 24, Gateway: "10.0.1.1"}, wantErr: "gateway 10.0.1.1 is outside subnet 10.0.0.0/24"},
		{name: "bad gateway", in: &StaticIP{Addresses: []string{"10.0.0.5"}, Prefix: 24, Gateway: "router"}, wantErr: `gateway: "router" is not an IP address`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pool, err := parseStaticIP(tc.in)

			switch {
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseStaticIP() = %v, want an error containing %q", err, tc.wantErr)
				}
			case err != nil:
				t.Fatalf("parseStaticIP() = %v", err)
			case tc.subnet != "" && pool.subnet.String() != tc.subnet:
				t.Fatalf("subnet = %s, want %s", pool.subnet, tc.subnet)
			}
		})
	}
}

func TestNextFree(t *testing.T) {
	t.Parallel()

	pool := func(prefix prefixLength, gateway string, addresses ...string) staticPool {
		t.Helper()

		p, err := parseStaticIP(&StaticIP{Addresses: addresses, Prefix: prefix, Gateway: gateway})
		if err != nil {
			t.Fatal(err)
		}

		return p
	}

	set := func(addrs ...string) map[netip.Addr]struct{} {
		out := map[netip.Addr]struct{}{}
		for _, a := range addrs {
			out[netip.MustParseAddr(a)] = struct{}{}
		}

		return out
	}

	for _, tc := range []struct {
		name string
		pool staticPool
		used map[netip.Addr]struct{}
		want string // empty: pool exhausted
	}{
		{name: "lowest first", pool: pool(24, "", "10.0.0.10-10.0.0.20"), want: "10.0.0.10"},
		{name: "skips used", pool: pool(24, "", "10.0.0.10-10.0.0.20"), used: set("10.0.0.10", "10.0.0.11"), want: "10.0.0.12"},
		{name: "skips gateway", pool: pool(24, "10.0.0.10", "10.0.0.10-10.0.0.20"), want: "10.0.0.11"},
		{name: "skips network and broadcast", pool: pool(30, "", "10.0.0.0-10.0.0.3"), used: set("10.0.0.1", "10.0.0.2"), want: ""},
		{name: "a /31 has no network address", pool: pool(31, "", "10.0.0.0-10.0.0.1"), want: "10.0.0.0"},
		{name: "pool order wins", pool: pool(24, "", "10.0.0.50", "10.0.0.10"), want: "10.0.0.50"},
		{name: "next entry when the first is used", pool: pool(24, "", "10.0.0.50", "10.0.0.10"), used: set("10.0.0.50"), want: "10.0.0.10"},
		{name: "exhausted", pool: pool(24, "", "10.0.0.10-10.0.0.11"), used: set("10.0.0.10", "10.0.0.11"), want: ""},
		{name: "end of the address space", pool: pool(24, "", "255.255.255.254"), used: set(), want: "255.255.255.254"},
		{name: "IPv6", pool: pool(64, "fd00::1", "fd00::1-fd00::3"), used: set("fd00::2"), want: "fd00::3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := tc.pool.nextFree(tc.used)

			switch {
			case tc.want == "" && ok:
				t.Fatalf("nextFree() = %s, want none", got)
			case tc.want != "" && (!ok || got.String() != tc.want):
				t.Fatalf("nextFree() = %s, %v, want %s", got, ok, tc.want)
			}
		})
	}
}

func TestLastAddr(t *testing.T) {
	t.Parallel()

	for prefix, want := range map[string]string{
		"10.0.0.0/24":  "10.0.0.255",
		"10.0.0.0/30":  "10.0.0.3",
		"10.0.0.0/8":   "10.255.255.255",
		"10.0.0.64/26": "10.0.0.127",
	} {
		if got := lastAddr(netip.MustParsePrefix(prefix)); got.String() != want {
			t.Errorf("lastAddr(%s) = %s, want %s", prefix, got, want)
		}
	}
}

func TestValidateNetworkConfig(t *testing.T) {
	t.Parallel()

	static := func(gateway string) *StaticIP {
		return &StaticIP{Addresses: []string{"10.0.0.10-10.0.0.20"}, Prefix: 24, Gateway: gateway}
	}

	for _, tc := range []struct {
		name    string
		data    Data
		wantErr string
	}{
		{name: "nothing set", data: Data{}},
		{
			name: "pools, one gateway and DNS",
			data: Data{
				StaticIP:       static("10.0.0.1"),
				AdditionalNICs: []AdditionalNIC{{Network: "storage", StaticIP: static("")}, {Network: "other"}},
				Nameservers:    []string{"10.0.0.2", "fd00::53"},
				SearchDomains:  []string{"example.com"},
			},
		},
		{
			name:    "error names the additional NIC",
			data:    Data{AdditionalNICs: []AdditionalNIC{{Network: "a"}, {Network: "b", StaticIP: &StaticIP{Addresses: []string{"x"}, Prefix: 24}}}},
			wantErr: `additional_nics[1].static_ip: addresses[0]: "x" is not an IP address`,
		},
		{
			name:    "two gateways",
			data:    Data{StaticIP: static("10.0.0.1"), AdditionalNICs: []AdditionalNIC{{Network: "a", StaticIP: static("10.0.0.2")}}},
			wantErr: "additional_nics[0].static_ip: a gateway is already set in static_ip",
		},
		{
			name: "one gateway per IP version",
			data: Data{
				StaticIP:       static("10.0.0.1"),
				AdditionalNICs: []AdditionalNIC{{Network: "a", StaticIP: &StaticIP{Addresses: []string{"fd00::10"}, Prefix: 64, Gateway: "fd00::1"}}},
			},
		},
		{name: "bad nameserver", data: Data{Nameservers: []string{"dns.example.com"}}, wantErr: `nameservers[0]: "dns.example.com" is not an IP address`},
		{name: "bad search domain", data: Data{SearchDomains: []string{"example.com", " "}}, wantErr: `search_domains[1]`},
		{name: "time servers by name and address", data: Data{TimeServers: []string{"ntp.example.com", "10.0.0.3", "fd00::123"}}},
		{name: "empty time server", data: Data{TimeServers: []string{""}}, wantErr: `time_servers[0]: "" is not a host name or IP address`},
		{name: "time server URL", data: Data{TimeServers: []string{"ntp://ntp.example.com"}}, wantErr: `time_servers[0]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.data.validateNetworkConfig()

			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("validateNetworkConfig() = %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("validateNetworkConfig() = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestAllocateStaticAddresses(t *testing.T) {
	t.Parallel()

	data := Data{
		StaticIP: &StaticIP{Addresses: []string{"10.0.0.10-10.0.0.11"}, Prefix: 24},
		AdditionalNICs: []AdditionalNIC{
			{Network: "a"},
			{Network: "b", StaticIP: &StaticIP{Addresses: []string{"10.0.0.10-10.0.0.12"}, Prefix: 24}},
		},
	}
	nics := staticNICs(data)

	if len(nics) != 2 || nics[0].nic != 0 || nics[1].nic != 2 {
		t.Fatalf("staticNICs() = %+v, want adapters 0 and 2", nics)
	}

	t.Run("adapters of one machine get different addresses", func(t *testing.T) {
		t.Parallel()

		got, err := allocateStaticAddresses(nics, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		if got[0].String() != "10.0.0.10" || got[2].String() != "10.0.0.11" {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("recorded addresses are kept", func(t *testing.T) {
		t.Parallel()

		have := map[int]netip.Addr{2: netip.MustParseAddr("10.0.0.10")}

		got, err := allocateStaticAddresses(nics, have, nil)
		if err != nil {
			t.Fatal(err)
		}

		if got[0].String() != "10.0.0.11" || got[2].String() != "10.0.0.10" {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("exhausted pool names the field", func(t *testing.T) {
		t.Parallel()

		used := map[netip.Addr]struct{}{netip.MustParseAddr("10.0.0.10"): {}, netip.MustParseAddr("10.0.0.11"): {}, netip.MustParseAddr("10.0.0.12"): {}}

		_, err := allocateStaticAddresses(nics, nil, used)
		if err == nil || !strings.Contains(err.Error(), "static_ip: every address of the pool is in use") {
			t.Fatalf("allocateStaticAddresses() = %v", err)
		}

		if len(used) != 3 {
			t.Fatalf("the used set was changed: %v", used)
		}
	})
}

func TestNetworkConfigDocuments(t *testing.T) {
	t.Parallel()

	data := Data{
		StaticIP:       &StaticIP{Addresses: []string{"10.0.0.10"}, Prefix: 24, Gateway: "10.0.0.1"},
		AdditionalNICs: []AdditionalNIC{{Network: "dhcp"}, {Network: "storage", StaticIP: &StaticIP{Addresses: []string{"192.168.5.10"}, Prefix: 24}}},
		Nameservers:    []string{"10.0.0.2"},
		SearchDomains:  []string{"example.com"},
		TimeServers:    []string{"ntp.example.com", " 10.0.0.3 "},
	}
	macs := []string{"00:50:56:00:00:01", "00:50:56:00:00:02", "00:50:56:00:00:03"}
	addrs := map[int]netip.Addr{0: netip.MustParseAddr("10.0.0.10"), 2: netip.MustParseAddr("192.168.5.10")}

	out, err := networkConfigDocuments(data, macs, addrs)
	if err != nil {
		t.Fatal(err)
	}

	text := string(out)

	for _, want := range []string{
		"kind: LinkAliasConfig\nname: net0\nselector:\n    match: mac(link.permanent_addr) == \"00:50:56:00:00:01\"",
		"kind: LinkConfig\nname: net0\nup: true\naddresses:\n    - address: 10.0.0.10/24\nroutes:\n    - gateway: 10.0.0.1",
		"kind: DHCPv4Config\nname: net1",
		"kind: LinkConfig\nname: net2\nup: true\naddresses:\n    - address: 192.168.5.10/24\n",
		"kind: ResolverConfig\nnameservers:\n    - address: 10.0.0.2\nsearchDomains:\n    domains:\n        - example.com",
		"kind: TimeSyncConfig\nntp:\n    servers:\n        - ntp.example.com\n        - 10.0.0.3\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("network config lacks\n%s\ngot:\n%s", want, text)
		}
	}

	if strings.Count(text, "routes:") != 1 {
		t.Errorf("want one route, got:\n%s", text)
	}

	// Talos must read the documents back, also joined with a hostname
	// document as the VM boots with them.
	joined := joinDocuments([]byte("apiVersion: v1alpha1\nkind: HostnameConfig\nhostname: vm-1\n"), out)

	cfg, err := configloader.NewFromBytes(joined)
	if err != nil {
		t.Fatalf("Talos cannot load the config: %v\n%s", err, joined)
	}

	if got := len(cfg.Documents()); got != 9 {
		t.Errorf("Talos read %d documents, want 9 (hostname, 3 aliases, 2 links, DHCP, resolver, time sync)", got)
	}

	for _, doc := range cfg.Documents() {
		validator, ok := doc.(talosconfig.Validator)
		if !ok {
			continue
		}

		warnings, err := validator.Validate(metalMode{})
		if err != nil || len(warnings) > 0 {
			t.Errorf("Talos rejects the %s document: %v, warnings %v", doc.Kind(), err, warnings)
		}
	}

	t.Run("DNS only", func(t *testing.T) {
		t.Parallel()

		out, err := networkConfigDocuments(Data{Nameservers: []string{"10.0.0.2"}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(out), "Link") || !strings.Contains(string(out), "kind: ResolverConfig") {
			t.Fatalf("got:\n%s", out)
		}
	})

	t.Run("time servers only", func(t *testing.T) {
		t.Parallel()

		data := Data{TimeServers: []string{"ntp.example.com"}}
		if !data.hasTalosNetworkConfig() {
			t.Fatal("time servers alone do not count as network settings")
		}

		out, err := networkConfigDocuments(data, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(out), "Link") || strings.Contains(string(out), "Resolver") || !strings.Contains(string(out), "kind: TimeSyncConfig") {
			t.Fatalf("got:\n%s", out)
		}
	})

	t.Run("nothing to configure", func(t *testing.T) {
		t.Parallel()

		out, err := networkConfigDocuments(Data{}, nil, nil)
		if err != nil || out != nil {
			t.Fatalf("got %q, %v", out, err)
		}
	})
}

// metalMode is the runtime mode of a VM, for Talos validation.
type metalMode struct{}

func (metalMode) String() string        { return "metal" }
func (metalMode) RequiresInstall() bool { return true }
func (metalMode) InContainer() bool     { return false }

func TestJoinDocuments(t *testing.T) {
	t.Parallel()

	got := string(joinDocuments([]byte("a: 1\n"), []byte("---\nb: 2"), nil, []byte("\n\nc: 3\n\n")))
	if want := "a: 1\n---\nb: 2\n---\nc: 3\n"; got != want {
		t.Fatalf("joinDocuments() = %q, want %q", got, want)
	}
}

// TestAssignStaticAddresses hands out addresses against a simulator, with
// another machine's state, a reservation and a VM reporting addresses through
// VMware Tools, and checks that a retry keeps the addresses.
//
// Not parallel: govmomi's simulator races when two models start at once.
func TestAssignStaticAddresses(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)

		finder := find.NewFinder(client, true)

		dc, err := finder.Datacenter(ctx, "DC0")
		if err != nil {
			t.Fatal(err)
		}

		finder.SetDatacenter(dc)

		vms, err := finder.VirtualMachineList(ctx, "*")
		if err != nil || len(vms) < 2 {
			t.Fatalf("simulator VMs: %v, %v", vms, err)
		}

		own, other := vms[0], vms[1]

		// Another VM reports two pool addresses through VMware Tools.
		simVM, ok := simulator.Map(ctx).Get(other.Reference()).(*simulator.VirtualMachine)
		if !ok {
			t.Fatal("not a simulator VM")
		}

		simVM.Guest.IpAddress = "10.0.0.10"
		simVM.Guest.Net = []types.GuestNicInfo{{IpAddress: []string{"10.0.0.11", "fe80::1"}}}

		// The VM being configured reports an address too, which is its own.
		ownVM, ok := simulator.Map(ctx).Get(own.Reference()).(*simulator.VirtualMachine)
		if !ok {
			t.Fatal("not a simulator VM")
		}

		ownVM.Guest.IpAddress = "10.0.0.12"

		// Another machine of this provider has 10.0.0.13 in its state.
		otherMachine := resources.NewMachine("ns", "other-machine")
		otherMachine.TypedSpec().Value.StaticAddresses = []*specs.StaticAddress{{Nic: 0, Address: "10.0.0.13"}}

		// A third machine got 10.0.0.14 but its state is not saved yet.
		p := env.provisioner
		p.staticReserved = map[netip.Addr]string{netip.MustParseAddr("10.0.0.14"): "pending-machine"}

		calls := 0
		list := func(context.Context) ([]*resources.Machine, error) {
			calls++

			self := resources.NewMachine("ns", "machine-1")
			self.TypedSpec().Value.StaticAddresses = []*specs.StaticAddress{{Nic: 0, Address: "10.0.0.16"}}

			return []*resources.Machine{otherMachine, self}, nil
		}

		data := Data{
			StaticIP:       &StaticIP{Addresses: []string{"10.0.0.10-10.0.0.20"}, Prefix: 24, Gateway: "10.0.0.15"},
			AdditionalNICs: []AdditionalNIC{{Network: "VM Network", StaticIP: &StaticIP{Addresses: []string{"10.0.0.10-10.0.0.20"}, Prefix: 24}}},
			Nameservers:    []string{"10.0.0.17"},
		}

		state := &specs.MachineSpec{}

		got, err := p.assignStaticAddresses(ctx, "machine-1", state, data, list, dc.Reference(), own.Reference())
		if err != nil {
			t.Fatal(err)
		}

		// 10.0.0.10-11 guest, 12 is free (own VM), 13 other machine, 14 reserved,
		// 15 gateway, 16 is this machine's own stale state, 17 nameserver.
		if got[0].String() != "10.0.0.12" || got[1].String() != "10.0.0.16" {
			t.Fatalf("assignStaticAddresses() = %v, want 10.0.0.12 and 10.0.0.16", got)
		}

		if len(state.StaticAddresses) != 2 || state.StaticAddresses[1].GetNic() != 1 || state.StaticAddresses[1].GetAddress() != "10.0.0.16" {
			t.Fatalf("state = %v", state.StaticAddresses)
		}

		// A retry keeps the recorded addresses without listing again.
		again, err := p.assignStaticAddresses(ctx, "machine-1", state, data, list, dc.Reference(), own.Reference())
		if err != nil || again[0] != got[0] || again[1] != got[1] || calls != 1 {
			t.Fatalf("retry = %v, %v after %d listings", again, err, calls)
		}

		// Another machine now skips the reserved addresses of machine-1.
		second := Data{
			StaticIP: data.StaticIP, Nameservers: data.Nameservers,
			TimeServers:    []string{"ntp.example.org", " 10.0.0.18 ", "fd00::1"},
			AdditionalNICs: []AdditionalNIC{{StaticIP: &StaticIP{Addresses: []string{"fd00::1-fd00::2"}, Prefix: 64}}},
		}
		next, err := p.assignStaticAddresses(ctx, "machine-2", &specs.MachineSpec{}, second, list, dc.Reference(), own.Reference())
		if err != nil || next[0].String() != "10.0.0.19" || next[1].String() != "fd00::2" {
			t.Fatalf("machine-2 = %v, %v, want 10.0.0.19 and fd00::2", next, err)
		}

		// Released addresses are free again once the machine state is gone.
		p.releaseStaticAddresses("machine-1")

		if _, held := p.staticReserved[got[0]]; held {
			t.Fatal("machine-1 still holds its address after release")
		}

		failing := func(context.Context) ([]*resources.Machine, error) { return nil, errors.New("omni down") }

		if _, err = p.assignStaticAddresses(ctx, "machine-3", &specs.MachineSpec{}, Data{StaticIP: data.StaticIP}, failing, dc.Reference(), own.Reference()); err == nil || !strings.Contains(err.Error(), "omni down") {
			t.Fatalf("listing failure = %v", err)
		}
	})
}

// TestNICMACs reads the MAC addresses of a simulator VM's adapters after
// additional NICs are attached.
//
// Not parallel: govmomi's simulator races when two models start at once.
func TestNICMACs(t *testing.T) {
	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		env := newSimEnv(ctx, t, client)
		vm := env.template

		data := Data{AdditionalNICs: []AdditionalNIC{{Network: "DC0_DVPG0"}, {Network: "VM Network"}}}

		if err := attachAdditionalNICs(ctx, env.finder, vm, data, zaptest.NewLogger(t)); err != nil {
			t.Fatal(err)
		}

		macs, err := nicMACs(ctx, env.finder, vm, data)
		if err != nil {
			t.Fatal(err)
		}

		if len(macs) != 3 {
			t.Fatalf("nicMACs() = %v, want 3", macs)
		}

		seen := map[string]bool{}

		for _, mac := range macs {
			if mac == "" || mac != strings.ToLower(mac) || seen[mac] {
				t.Fatalf("nicMACs() = %v, want distinct lower-case MAC addresses", macs)
			}

			seen[mac] = true
		}

		_, err = nicMACs(ctx, env.finder, vm, Data{AdditionalNICs: []AdditionalNIC{{Network: "DC0_DVPG0"}, {Network: "DC0_DVPG0"}}})
		if err == nil || !strings.Contains(err.Error(), `additional_nics[1]: the VM has no network adapter on network "DC0_DVPG0"`) {
			t.Fatalf("missing adapter = %v", err)
		}
	})
}

func TestValidateChecksNetworkConfig(t *testing.T) {
	t.Parallel()

	data := Data{Template: "talos", StaticIP: &StaticIP{Addresses: []string{"10.0.0.10"}}}

	if err := data.Validate(); err == nil || !strings.Contains(err.Error(), "static_ip: prefix 0") {
		t.Fatalf("Validate() = %v, want the static_ip error", err)
	}
}

// TestEmptiedStaticIPFields checks that a static_ip block the Omni form left
// with null fields means DHCP.
func TestEmptiedStaticIPFields(t *testing.T) {
	t.Parallel()

	var data Data

	err := yaml.Unmarshal([]byte("template: talos\nstatic_ip: {addresses: null, prefix: null, gateway: null}\n"+
		"additional_nics: [{network: storage, static_ip: {addresses: [], prefix: null, gateway: \"\"}}]\n"), &data)
	if err != nil {
		t.Fatal(err)
	}

	if err = data.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	if data.hasTalosNetworkConfig() {
		t.Fatal("an emptied static_ip block configures the network")
	}
}

func TestStaticIPPrefixFromForm(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		fields  string
		wantErr string
	}{
		{"DHCP on both adapters", "static_ip: {addresses: null, prefix: .nan, gateway: null}\n" +
			"additional_nics: [{network: storage, static_ip: {addresses: [], prefix: .NaN}}]", ""},
		{"missing primary prefix", "static_ip: {addresses: [10.0.0.10], prefix: .nan}", "static_ip: prefix"},
		{"missing additional prefix", "additional_nics: [{network: storage, static_ip: {addresses: [10.0.0.10], prefix: .nan}}]", "additional_nics[0].static_ip: prefix"},
		{"gateway without addresses", "static_ip: {prefix: .nan, gateway: 10.0.0.1}", "static_ip: addresses is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data Data
			if err := yaml.Unmarshal([]byte("template: talos\n"+tc.fields), &data); err != nil {
				t.Fatal(err)
			}

			err := data.Validate()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Validate() = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || data.hasTalosNetworkConfig() {
				t.Fatalf("expected DHCP, got %+v, error %v", data, err)
			}
		})
	}
}

func TestStaticIPPrefixDecoding(t *testing.T) {
	t.Parallel()

	var data Data
	if err := yaml.Unmarshal([]byte("static_ip: {addresses: [10.0.0.10], prefix: 24}"), &data); err != nil {
		t.Fatal(err)
	}
	if data.StaticIP == nil || data.StaticIP.Prefix != 24 {
		t.Fatalf("expected prefix 24, got %+v", data.StaticIP)
	}

	for _, input := range []string{"static_ip: {prefix: 24.5}", "static_ip: {prefix: .inf}", "static_ip: {prefix: '.nan'}", "cpu: .nan"} {
		if err := yaml.Unmarshal([]byte(input), &Data{}); err == nil {
			t.Errorf("expected a decode error for %q", input)
		}
	}
}
