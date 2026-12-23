// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/cel"
	"github.com/siderolabs/talos/pkg/machinery/cel/celenv"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.yaml.in/yaml/v4"

	"github.com/xerxist/omni-infra-provider-vsphere/api/specs"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

// StaticIP gives a network adapter a fixed address from a pool instead of
// DHCP. Every machine gets the lowest address of the pool that no other
// machine of this provider has, and that no VM in the datacenter reports
// through VMware Tools.
type StaticIP struct {
	// Addresses is the pool: single addresses ("10.0.0.10") and ranges
	// ("10.0.0.10-10.0.0.50"), all in one subnet.
	Addresses []string `yaml:"addresses,omitempty"`
	// Prefix is the prefix length of the subnet, such as 24.
	Prefix prefixLength `yaml:"prefix,omitempty"`
	// Gateway is the default gateway; optional, and set on one adapter at most.
	Gateway string `yaml:"gateway,omitempty"`
}

type prefixLength int

// UnmarshalYAML treats a cleared numeric form field (.nan) like an omitted
// prefix. parseStaticIP still requires a valid prefix for every address pool.
func (p *prefixLength) UnmarshalYAML(node *yaml.Node) error {
	if node.ShortTag() == "!!float" && strings.EqualFold(node.Value, ".nan") {
		*p = 0

		return nil
	}

	return node.Decode((*int)(p))
}

// enabled reports whether the adapter gets a static address. The Omni form may
// send an empty object for a pool that was never filled in, which means DHCP.
func (s *StaticIP) enabled() bool {
	return s != nil && len(s.Addresses) > 0
}

// addressRange is an inclusive range of addresses.
type addressRange struct {
	from, to netip.Addr
}

// staticPool is a parsed StaticIP.
type staticPool struct {
	ranges  []addressRange
	subnet  netip.Prefix
	gateway netip.Addr // invalid when not set
}

// staticNIC is a network adapter with a pool. Adapter 0 is the first one
// (Network); adapter n is AdditionalNICs[n-1].
type staticNIC struct {
	nic  int
	pool staticPool
}

// parseStaticIP checks a pool and returns it parsed.
func parseStaticIP(s *StaticIP) (staticPool, error) {
	var pool staticPool

	if !s.enabled() {
		if s != nil && (s.Prefix != 0 || s.Gateway != "") {
			return pool, errors.New("addresses is empty; list the addresses to hand out, or leave the static IP settings out for DHCP")
		}

		return pool, nil
	}

	for i, entry := range s.Addresses {
		first, last, isRange := strings.Cut(entry, "-")

		from, err := parseHostAddr(first)
		if err != nil {
			return pool, fmt.Errorf("addresses[%d]: %w", i, err)
		}

		to := from

		if isRange {
			if to, err = parseHostAddr(last); err != nil {
				return pool, fmt.Errorf("addresses[%d]: %w", i, err)
			}

			if from.Is4() != to.Is4() || from.Compare(to) > 0 {
				return pool, fmt.Errorf("addresses[%d]: %q is not a range from a lower to a higher address of one IP version", i, entry)
			}
		}

		if len(pool.ranges) > 0 && pool.ranges[0].from.Is4() != from.Is4() {
			return pool, fmt.Errorf("addresses[%d]: %q mixes IPv4 and IPv6; use one pool per IP version", i, entry)
		}

		pool.ranges = append(pool.ranges, addressRange{from: from, to: to})
	}

	first := pool.ranges[0].from

	prefix := int(s.Prefix)
	if prefix < 1 || prefix > first.BitLen() {
		return pool, fmt.Errorf("prefix %d is not a prefix length between 1 and %d, such as 24", prefix, first.BitLen())
	}

	pool.subnet = netip.PrefixFrom(first, prefix).Masked()

	for i, r := range pool.ranges {
		if !pool.subnet.Contains(r.from) || !pool.subnet.Contains(r.to) {
			return pool, fmt.Errorf("addresses[%d]: %q is outside subnet %s; all addresses of a pool share one subnet", i, s.Addresses[i], pool.subnet)
		}
	}

	if s.Gateway != "" {
		gateway, err := parseHostAddr(s.Gateway)
		if err != nil {
			return pool, fmt.Errorf("gateway: %w", err)
		}

		if !pool.subnet.Contains(gateway) {
			return pool, fmt.Errorf("gateway %s is outside subnet %s", gateway, pool.subnet)
		}

		pool.gateway = gateway
	}

	return pool, nil
}

// parseHostAddr parses a plain IP address, without zone or prefix length.
func parseHostAddr(s string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("%q is not an IP address", strings.TrimSpace(s))
	}

	return addr.Unmap(), nil
}

// usable reports whether an address may be handed out: not the gateway, and
// not the network or broadcast address of an IPv4 subnet that has them.
func (pool staticPool) usable(addr netip.Addr) bool {
	if addr == pool.gateway {
		return false
	}

	if addr.Is4() && pool.subnet.Bits() <= 30 {
		return addr != pool.subnet.Addr() && addr != lastAddr(pool.subnet)
	}

	return true
}

// lastAddr returns the highest address of an IPv4 subnet.
func lastAddr(subnet netip.Prefix) netip.Addr {
	a := subnet.Addr().As4()
	host := uint32(1)<<(32-subnet.Bits()) - 1

	for i := range a {
		a[i] |= byte(host >> (8 * (3 - i)))
	}

	return netip.AddrFrom4(a)
}

// nextFree returns the lowest usable address of the pool, in the order the
// pool lists them, that is not in used.
func (pool staticPool) nextFree(used map[netip.Addr]struct{}) (netip.Addr, bool) {
	for _, r := range pool.ranges {
		for addr := r.from; addr.IsValid() && addr.Compare(r.to) <= 0; addr = addr.Next() {
			if _, taken := used[addr]; !taken && pool.usable(addr) {
				return addr, true
			}
		}
	}

	return netip.Addr{}, false
}

// staticNICs returns the adapters that have a pool. Validate has checked the
// pools.
func staticNICs(data Data) []staticNIC {
	var nics []staticNIC

	add := func(nic int, s *StaticIP) {
		if pool, err := parseStaticIP(s); err == nil && s.enabled() {
			nics = append(nics, staticNIC{nic: nic, pool: pool})
		}
	}

	add(0, data.StaticIP)

	for i, nic := range data.AdditionalNICs {
		add(i+1, nic.StaticIP)
	}

	return nics
}

// hasTalosNetworkConfig reports whether the machine class asks for network
// settings beyond DHCP.
func (d Data) hasTalosNetworkConfig() bool {
	return len(staticNICs(d)) > 0 || len(d.Nameservers) > 0 || len(d.SearchDomains) > 0 || len(d.TimeServers) > 0
}

// validateNetworkConfig checks the static IP pools, DNS and time servers.
func (d Data) validateNetworkConfig() error {
	gateways := map[bool]string{} // by IPv4

	check := func(field string, s *StaticIP) error {
		pool, err := parseStaticIP(s)
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}

		if !pool.gateway.IsValid() {
			return nil
		}

		if other, ok := gateways[pool.gateway.Is4()]; ok {
			return fmt.Errorf("%s: a gateway is already set in %s; set the default gateway on one network adapter", field, other)
		}

		gateways[pool.gateway.Is4()] = field

		return nil
	}

	if err := check("static_ip", d.StaticIP); err != nil {
		return err
	}

	for i, nic := range d.AdditionalNICs {
		if err := check(fmt.Sprintf("additional_nics[%d].static_ip", i), nic.StaticIP); err != nil {
			return err
		}
	}

	for i, server := range d.Nameservers {
		if _, err := parseHostAddr(server); err != nil {
			return fmt.Errorf("nameservers[%d]: %w", i, err)
		}
	}

	for i, domain := range d.SearchDomains {
		if domain = strings.TrimSpace(domain); domain == "" || strings.ContainsAny(domain, " \t/") {
			return fmt.Errorf("search_domains[%d]: %q is not a domain name", i, domain)
		}
	}

	for i, server := range d.TimeServers {
		if server = strings.TrimSpace(server); server == "" || strings.ContainsAny(server, " \t/") {
			return fmt.Errorf("time_servers[%d]: %q is not a host name or IP address", i, server)
		}
	}

	return nil
}

// allocateStaticAddresses returns an address for every adapter with a pool:
// the one in have when there is one, otherwise the lowest free one. Addresses
// handed out here count as used for the adapters after it.
func allocateStaticAddresses(nics []staticNIC, have map[int]netip.Addr, used map[netip.Addr]struct{}) (map[int]netip.Addr, error) {
	used = maps.Clone(used)
	if used == nil {
		used = map[netip.Addr]struct{}{}
	}

	out := make(map[int]netip.Addr, len(nics))

	for _, nic := range nics {
		if addr, ok := have[nic.nic]; ok {
			out[nic.nic] = addr
			used[addr] = struct{}{}
		}
	}

	for _, nic := range nics {
		if _, ok := out[nic.nic]; ok {
			continue
		}

		addr, ok := nic.pool.nextFree(used)
		if !ok {
			return nil, fmt.Errorf("%s: every address of the pool is in use", nicField(nic.nic))
		}

		out[nic.nic] = addr
		used[addr] = struct{}{}
	}

	return out, nil
}

// nicField names the machine class field of an adapter's pool.
func nicField(nic int) string {
	if nic == 0 {
		return "static_ip"
	}

	return fmt.Sprintf("additional_nics[%d].static_ip", nic-1)
}

// recordedAddresses returns the addresses a machine state holds, by adapter.
func recordedAddresses(state *specs.MachineSpec) map[int]netip.Addr {
	out := map[int]netip.Addr{}

	for _, a := range state.GetStaticAddresses() {
		if addr, err := netip.ParseAddr(a.GetAddress()); err == nil {
			out[int(a.GetNic())] = addr
		}
	}

	return out
}

// machineLister lists the machine states of this provider.
type machineLister func(ctx context.Context) ([]*resources.Machine, error)

// assignStaticAddresses returns the address of every adapter with a pool and
// records new ones in the machine state. An address is free when no other
// machine of this provider has it, in its state or handed out but not saved
// yet, and no VM in the datacenter other than vm reports it.
//
// Addresses stay reserved in memory until releaseStaticAddresses, as the state
// of the machine is only saved once the step ends.
func (p *Provisioner) assignStaticAddresses(
	ctx context.Context,
	requestID string,
	state *specs.MachineSpec,
	data Data,
	list machineLister,
	datacenter, vm types.ManagedObjectReference,
) (map[int]netip.Addr, error) {
	nics := staticNICs(data)
	if len(nics) == 0 {
		return nil, nil
	}

	have := recordedAddresses(state)

	p.staticMu.Lock()
	defer p.staticMu.Unlock()

	if p.staticReserved == nil {
		p.staticReserved = map[netip.Addr]string{}
	}

	used := map[netip.Addr]struct{}{}

	if slices.ContainsFunc(nics, func(n staticNIC) bool { _, ok := have[n.nic]; return !ok }) {
		machines, err := list(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list the machines of this provider: %w", err)
		}

		for _, machine := range machines {
			if machine.Metadata().ID() == requestID {
				continue
			}

			for _, addr := range recordedAddresses(machine.TypedSpec().Value) {
				used[addr] = struct{}{}
			}
		}

		for addr, owner := range p.staticReserved {
			if owner != requestID {
				used[addr] = struct{}{}
			}
		}

		guest, err := guestAddresses(ctx, p.vsphereClient.Client, datacenter, vm)
		if err != nil {
			return nil, err
		}

		for addr := range guest {
			used[addr] = struct{}{}
		}

		// Reserve literal server addresses without resolving NTP hostnames.
		for _, servers := range [][]string{data.Nameservers, data.TimeServers} {
			for _, server := range servers {
				if addr, err := parseHostAddr(server); err == nil {
					used[addr] = struct{}{}
				}
			}
		}

		// A gateway set on one adapter is never handed out on another.
		for _, nic := range nics {
			if nic.pool.gateway.IsValid() {
				used[nic.pool.gateway] = struct{}{}
			}
		}
	}

	addrs, err := allocateStaticAddresses(nics, have, used)
	if err != nil {
		return nil, err
	}

	state.StaticAddresses = state.StaticAddresses[:0]

	for _, nic := range nics {
		addr := addrs[nic.nic]
		p.staticReserved[addr] = requestID
		state.StaticAddresses = append(state.StaticAddresses, &specs.StaticAddress{Nic: uint32(nic.nic), Address: addr.String()})
	}

	return addrs, nil
}

// releaseStaticAddresses frees the in-memory reservations of a machine.
func (p *Provisioner) releaseStaticAddresses(requestID string) {
	p.staticMu.Lock()
	defer p.staticMu.Unlock()

	for addr, owner := range p.staticReserved {
		if owner == requestID {
			delete(p.staticReserved, addr)
		}
	}
}

// guestAddresses returns the IP addresses that VMware Tools reports for the
// VMs of a datacenter, except skip. VMs the vCenter user cannot see are not
// included.
func guestAddresses(ctx context.Context, client *vim25.Client, datacenter, skip types.ManagedObjectReference) (map[netip.Addr]struct{}, error) {
	v, err := view.NewManager(client).CreateContainerView(ctx, datacenter, []string{"VirtualMachine"}, true)
	if err != nil {
		return nil, fmt.Errorf("failed to list the VMs of the datacenter: %w", err)
	}

	defer v.Destroy(context.WithoutCancel(ctx)) //nolint:errcheck

	var vms []mo.VirtualMachine

	if err = v.Retrieve(ctx, []string{"VirtualMachine"}, []string{"guest"}, &vms); err != nil {
		return nil, fmt.Errorf("failed to read the IP addresses of the VMs in the datacenter: %w", err)
	}

	out := map[netip.Addr]struct{}{}

	add := func(s string) {
		if addr, err := netip.ParseAddr(s); err == nil {
			out[addr.WithZone("").Unmap()] = struct{}{}
		}
	}

	for _, vm := range vms {
		if vm.Self == skip || vm.Guest == nil {
			continue
		}

		add(vm.Guest.IpAddress)

		for _, nic := range vm.Guest.Net {
			for _, a := range nic.IpAddress {
				add(a)
			}
		}
	}

	return out, nil
}

// nicMACs returns the MAC address of every network adapter by adapter number:
// the first adapter, then one per additional NIC, matched by the network it
// connects to as attachAdditionalNICs adds them.
func nicMACs(ctx context.Context, finder *find.Finder, vm *object.VirtualMachine, data Data) ([]string, error) {
	devices, err := vm.Device(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the VM's devices: %w", err)
	}

	cards := devices.SelectByType((*types.VirtualEthernetCard)(nil))
	if len(cards) == 0 {
		return nil, errors.New("the VM has no network adapter")
	}

	keys, err := additionalNICKeys(ctx, finder, data)
	if err != nil {
		return nil, err
	}

	mac := func(device types.BaseVirtualDevice) (string, error) {
		card, ok := device.(types.BaseVirtualEthernetCard)
		if !ok || card.GetVirtualEthernetCard().MacAddress == "" {
			return "", errors.New("a network adapter has no MAC address yet")
		}

		return strings.ToLower(card.GetVirtualEthernetCard().MacAddress), nil
	}

	first, err := mac(cards[0])
	if err != nil {
		return nil, err
	}

	macs := []string{first}
	taken := make([]bool, len(cards))

	for i, key := range keys {
		found := -1

		for j := 1; j < len(cards); j++ {
			if !taken[j] && nicBackingKey(cards[j].GetVirtualDevice().Backing) == key {
				found = j

				break
			}
		}

		if found < 0 {
			return nil, fmt.Errorf("additional_nics[%d]: the VM has no network adapter on network %q", i, data.AdditionalNICs[i].Network)
		}

		taken[found] = true

		addr, err := mac(cards[found])
		if err != nil {
			return nil, err
		}

		macs = append(macs, addr)
	}

	return macs, nil
}

// linkName is the Talos link alias of an adapter. Talos finds the link by MAC
// address, so the name does not depend on how the guest names its interfaces.
func linkName(nic int) string {
	return fmt.Sprintf("net%d", nic)
}

// networkConfigDocuments builds the Talos network documents: an alias per
// adapter, a static address on the adapters with a pool and DHCP on the
// others, the DNS settings and the time servers. Talos stops running DHCP on every link once
// one link is configured, so the adapters without a pool get DHCP explicitly.
// It returns nil when there is nothing to configure.
func networkConfigDocuments(data Data, macs []string, addrs map[int]netip.Addr) ([]byte, error) {
	var docs []talosconfig.Document

	if len(addrs) > 0 {
		pools := map[int]staticPool{}
		for _, nic := range staticNICs(data) {
			pools[nic.nic] = nic.pool
		}

		for nic, mac := range macs {
			match, err := cel.ParseBooleanExpression(fmt.Sprintf("mac(link.permanent_addr) == %q", mac), celenv.LinkLocator())
			if err != nil {
				return nil, fmt.Errorf("failed to build the link selector of %s: %w", mac, err)
			}

			alias := network.NewLinkAliasConfigV1Alpha1(linkName(nic))
			alias.Selector.Match = match
			docs = append(docs, alias)

			addr, static := addrs[nic]
			if !static {
				docs = append(docs, network.NewDHCPv4ConfigV1Alpha1(linkName(nic)))

				continue
			}

			pool := pools[nic]
			up := true

			link := network.NewLinkConfigV1Alpha1(linkName(nic))
			link.LinkUp = &up
			link.LinkAddresses = []network.AddressConfig{{AddressAddress: netip.PrefixFrom(addr, pool.subnet.Bits())}}

			if pool.gateway.IsValid() {
				link.LinkRoutes = []network.RouteConfig{{RouteGateway: meta.Addr{Addr: pool.gateway}}}
			}

			docs = append(docs, link)
		}
	}

	if len(data.Nameservers) > 0 || len(data.SearchDomains) > 0 {
		resolver := network.NewResolverConfigV1Alpha1()

		for _, server := range data.Nameservers {
			addr, err := parseHostAddr(server)
			if err != nil {
				return nil, fmt.Errorf("nameservers: %w", err)
			}

			resolver.ResolverNameservers = append(resolver.ResolverNameservers, network.NameserverConfig{Address: meta.Addr{Addr: addr}})
		}

		for _, domain := range data.SearchDomains {
			resolver.ResolverSearchDomains.SearchDomains = append(resolver.ResolverSearchDomains.SearchDomains, strings.TrimSpace(domain))
		}

		docs = append(docs, resolver)
	}

	if len(data.TimeServers) > 0 {
		timeSync := network.NewTimeSyncConfigV1Alpha1()
		timeSync.TimeNTP = &network.NTPConfig{}

		for _, server := range data.TimeServers {
			timeSync.TimeNTP.Servers = append(timeSync.TimeNTP.Servers, strings.TrimSpace(server))
		}

		docs = append(docs, timeSync)
	}

	if len(docs) == 0 {
		return nil, nil
	}

	ctr, err := container.New(docs...)
	if err != nil {
		return nil, fmt.Errorf("failed to build the network config: %w", err)
	}

	return ctr.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
}
