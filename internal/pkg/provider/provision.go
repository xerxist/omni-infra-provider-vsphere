// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package provider implements vsphere infra provider core.
package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/stdpatches"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/pbm"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/xerxist/omni-infra-provider-vsphere/api/specs"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/meta"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

const (
	GiB = uint64(1024 * 1024 * 1024)
)

// Provisioner implements Talos emulator infra provider.
type Provisioner struct {
	vsphereClient *govmomi.Client
	logger        *zap.Logger
	userInfo      *url.Userinfo

	// imageLibrary is the content library for imported Talos images; empty
	// when image import is not configured. See ensureImportedImage.
	imageLibrary string
	// imageMu serializes imports; imports tracks the ones in progress by
	// library item ID.
	imageMu sync.Mutex
	imports map[string]importedSession
	// imageLastUsed is when a machine last got each image item, by name.
	imageLastUsed map[string]time.Time
	// imageClient probes download URLs; nil uses the default. Tests set it to
	// trust their server.
	imageClient *http.Client

	// privilegeCheck reports the session's privileges for preflight; nil asks
	// vCenter. Tests set it, as the simulator grants every privilege.
	privilegeCheck privilegeChecker

	// staticMu serializes static address assignment; staticReserved holds the
	// addresses handed out, by address, with the machine request ID that has
	// them. See assignStaticAddresses.
	staticMu       sync.Mutex
	staticReserved map[netip.Addr]string

	// sessionMu serializes session checks and re-logins. Steps of several
	// machines run concurrently and share one vSphere session.
	sessionMu sync.Mutex

	// inventoryCache is the last inventory read for preflight suggestions; see
	// cachedInventory.
	inventoryMu      sync.Mutex
	inventoryCache   *inventory.Snapshot
	inventoryReadAt  time.Time
	inventoryHasREST bool
}

// ensureSession logs in again when the shared vSphere session has ended.
//
// The check reads SessionManager.currentSession, which every logged-in user may
// read and which is empty once the session is gone. SessionIsActive is not used:
// it needs the Sessions.ValidateSession privilege, so a least-privilege account
// fails it every time. Any other error, such as a network problem, is returned
// as is, without logging out a session that may still be valid and in use by
// other machines' steps.
func (p *Provisioner) ensureSession(ctx context.Context) error {
	p.sessionMu.Lock()
	defer p.sessionMu.Unlock()

	current, err := p.vsphereClient.SessionManager.UserSession(ctx)
	if err != nil {
		return fmt.Errorf("failed to check the vSphere session: %w", err)
	}

	if current != nil {
		return nil
	}

	p.logger.Warn("vSphere session ended, logging in again", zap.String("username", p.userInfo.Username()))

	if err = p.vsphereClient.SessionManager.Login(ctx, p.userInfo); err != nil {
		p.logger.Error("vSphere re-login failed", zap.Error(err))

		return err
	}

	p.logger.Info("vSphere session re-established")

	return nil
}

// resizeDisk resizes the first disk of the VM to the specified size in GiB.
func resizeDisk(ctx context.Context, vm *object.VirtualMachine, diskSizeGiB uint64) error {
	if diskSizeGiB == 0 {
		return nil
	}

	devices, err := vm.Device(ctx)
	if err != nil {
		return fmt.Errorf("failed to get VM devices: %w", err)
	}

	var disk *types.VirtualDisk

	for _, device := range devices {
		if d, ok := device.(*types.VirtualDisk); ok {
			disk = d

			break
		}
	}

	if disk == nil {
		return fmt.Errorf("no disk found on VM")
	}

	newCapacityKB := int64(diskSizeGiB * GiB / 1024)
	currentCapacityKB := disk.CapacityInKB

	if newCapacityKB <= currentCapacityKB {
		return nil
	}

	disk.CapacityInKB = newCapacityKB

	spec := types.VirtualMachineConfigSpec{
		DeviceChange: []types.BaseVirtualDeviceConfigSpec{
			&types.VirtualDeviceConfigSpec{
				Operation: types.VirtualDeviceConfigSpecOperationEdit,
				Device:    disk,
			},
		},
	}

	task, err := vm.Reconfigure(ctx, spec)
	if err != nil {
		return fmt.Errorf("failed to reconfigure VM for disk resize: %w", err)
	}

	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("disk resize task failed: %w", err)
	}

	return nil
}

// normalizePEMCert ensures a PEM certificate string uses proper newlines and
// 64-character base64 line wrapping. The Omni UI may deliver the cert as a
// single line with spaces in place of newlines; this function reconstructs
// the correct PEM block(s) in that case.
func normalizePEMCert(cert string) string {
	// Normalize CRLF and trim surrounding whitespace.
	cert = strings.ReplaceAll(cert, "\r\n", "\n")
	cert = strings.TrimSpace(cert)

	// Already has newlines – just ensure a single trailing newline.
	if strings.Contains(cert, "\n") {
		return strings.TrimRight(cert, "\n") + "\n"
	}

	// Single-line cert: spaces replaced newlines (e.g. from the Omni UI textarea).
	// Reconstruct each PEM block individually.
	var out strings.Builder

	const (
		beginPrefix  = "-----BEGIN "
		endPrefix    = "-----END "
		markerSuffix = "-----"
	)

	for len(cert) > 0 {
		if !strings.HasPrefix(cert, beginPrefix) {
			break
		}

		// Locate end of BEGIN line, e.g. "-----BEGIN CERTIFICATE-----".
		beginRest := cert[len(beginPrefix):]
		headerTailIdx := strings.Index(beginRest, markerSuffix)

		if headerTailIdx < 0 {
			break
		}

		headerEnd := len(beginPrefix) + headerTailIdx + len(markerSuffix)
		header := cert[:headerEnd]
		cert = strings.TrimLeft(cert[headerEnd:], " ")

		// Locate start of END line, e.g. "-----END CERTIFICATE-----".
		endStart := strings.Index(cert, endPrefix)
		if endStart < 0 {
			break
		}

		// Base64 body is everything before the END marker; strip spaces.
		body := strings.ReplaceAll(cert[:endStart], " ", "")

		// Locate end of END line.
		endRest := cert[endStart+len(endPrefix):]
		footerTailIdx := strings.Index(endRest, markerSuffix)

		if footerTailIdx < 0 {
			break
		}

		footerEnd := endStart + len(endPrefix) + footerTailIdx + len(markerSuffix)
		footer := cert[endStart:footerEnd]
		cert = strings.TrimLeft(cert[footerEnd:], " ")

		out.WriteString(header)
		out.WriteByte('\n')

		for len(body) > 64 {
			out.WriteString(body[:64])
			out.WriteByte('\n')

			body = body[64:]
		}

		if len(body) > 0 {
			out.WriteString(body)
			out.WriteByte('\n')
		}

		out.WriteString(footer)
		out.WriteByte('\n')
	}

	if out.Len() == 0 {
		// Couldn't parse; return as-is with a trailing newline.
		return strings.TrimRight(cert, "\n") + "\n"
	}

	return out.String()
}

// resolveStoragePolicyID looks up a vSphere Storage Policy (SPBM) by name and
// returns its profile ID, suitable for a VirtualMachineDefinedProfileSpec.
func (p *Provisioner) resolveStoragePolicyID(ctx context.Context, name string) (string, error) {
	pbmClient, err := pbm.NewClient(ctx, p.vsphereClient.Client)
	if err != nil {
		return "", fmt.Errorf("failed to create PBM client: %w", err)
	}

	profiles, err := pbmClient.ProfileMap(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to load storage policy profiles: %w", err)
	}

	profile, ok := profiles.Name[name]
	if !ok {
		return "", fmt.Errorf("storage policy %q not found", name)
	}

	return profile.GetPbmProfile().ProfileId.UniqueId, nil
}

// diskProfileLocators reads the template's virtual disks and returns relocate
// disk locators that apply the given storage profile to each disk during a clone.
// The home-level VirtualMachineRelocateSpec.Profile does NOT cover the VMDKs, so
// per-disk locators are required for the storage policy to land on the disks.
func diskProfileLocators(
	ctx context.Context,
	template *object.VirtualMachine,
	datastoreRef types.ManagedObjectReference,
	profile []types.BaseVirtualMachineProfileSpec,
) ([]types.VirtualMachineRelocateSpecDiskLocator, error) {
	var templateMo mo.VirtualMachine
	if err := template.Properties(ctx, template.Reference(), []string{"config.hardware.device"}, &templateMo); err != nil {
		return nil, fmt.Errorf("failed to read template devices: %w", err)
	}

	if templateMo.Config == nil {
		return nil, fmt.Errorf("template has no hardware configuration available")
	}

	var locators []types.VirtualMachineRelocateSpecDiskLocator

	for _, dev := range templateMo.Config.Hardware.Device {
		if disk, ok := dev.(*types.VirtualDisk); ok {
			locators = append(locators, types.VirtualMachineRelocateSpecDiskLocator{
				DiskId:    disk.Key,
				Datastore: datastoreRef,
				Profile:   profile,
			})
		}
	}

	return locators, nil
}

// clusterFolderName derives a best-effort cluster name from an Omni machine
// request set ID. The machine request set ID equals the machine set ID
// ("<cluster>-<machine set suffix>"); the default control plane and worker
// suffixes are stripped to recover the cluster name. Custom-named machine sets
// keep the full ID, as the cluster name cannot be reliably separated from it.
func clusterFolderName(requestSetID string) string {
	for _, suffix := range []string{omni.ControlPlanesIDSuffix, omni.DefaultWorkersIDSuffix} {
		if cluster, ok := strings.CutSuffix(requestSetID, "-"+suffix); ok && cluster != "" {
			return cluster
		}
	}

	return requestSetID
}

// ensureSubfolder returns the child folder of parent with the given name,
// creating it when it does not exist. A creation race between concurrently
// provisioned machines of the same cluster is resolved by re-finding the folder.
func ensureSubfolder(ctx context.Context, finder *find.Finder, parent *object.Folder, name string) (*object.Folder, error) {
	childPath := path.Join(parent.InventoryPath, name)

	sub, err := finder.Folder(ctx, childPath)
	if err == nil {
		return sub, nil
	}

	if _, ok := errors.AsType[*find.NotFoundError](err); !ok { //nolint:errcheck // only the match matters, not the error itself
		return nil, fmt.Errorf("failed to look up folder %q: %w", childPath, err)
	}

	sub, err = parent.CreateFolder(ctx, name)
	if err != nil {
		if fault.Is(err, &types.DuplicateName{}) {
			return finder.Folder(ctx, childPath)
		}

		return nil, fmt.Errorf("failed to create folder %q: %w", childPath, err)
	}

	sub.SetInventoryPath(childPath)

	return sub, nil
}

// configureNetwork configures the VM's network adapter to use the specified network.
func configureNetwork(ctx context.Context, finder *find.Finder, vm *object.VirtualMachine, networkName string) error {
	if networkName == "" {
		return nil
	}

	network, err := finder.Network(ctx, networkName)
	if err != nil {
		return fmt.Errorf("failed to find network %q: %w", networkName, err)
	}

	devices, err := vm.Device(ctx)
	if err != nil {
		return fmt.Errorf("failed to get VM devices: %w", err)
	}

	var ethernetCard types.BaseVirtualEthernetCard

	for _, device := range devices {
		if card, ok := device.(types.BaseVirtualEthernetCard); ok {
			ethernetCard = card

			break
		}
	}

	if ethernetCard == nil {
		return fmt.Errorf("no network adapter found on VM")
	}

	backing, err := network.EthernetCardBackingInfo(ctx)
	if err != nil {
		return fmt.Errorf("failed to get network backing info: %w", err)
	}

	ethernetCard.GetVirtualEthernetCard().Backing = backing

	device, ok := ethernetCard.(types.BaseVirtualDevice)
	if !ok {
		return fmt.Errorf("failed to convert ethernet card to base virtual device")
	}

	spec := types.VirtualMachineConfigSpec{
		DeviceChange: []types.BaseVirtualDeviceConfigSpec{
			&types.VirtualDeviceConfigSpec{
				Operation: types.VirtualDeviceConfigSpecOperationEdit,
				Device:    device,
			},
		},
	}

	task, err := vm.Reconfigure(ctx, spec)
	if err != nil {
		return fmt.Errorf("failed to reconfigure VM for network change: %w", err)
	}

	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("network configuration task failed: %w", err)
	}

	return nil
}

// resolveProvisionedVM ensures the vSphere session is alive and looks up the VM
// that the createVM step recorded in machine state. Every step after createVM needs
// this same preamble, and all of them are retryable, so failures are returned as
// retry errors.
func (p *Provisioner) resolveProvisionedVM(ctx context.Context, state *specs.MachineSpec, datacenter string) (*object.VirtualMachine, error) {
	if err := p.ensureSession(ctx); err != nil {
		return nil, provision.NewRetryErrorf(time.Second*10, "failed to ensure vSphere session: %w", err)
	}

	if state.VmName == "" {
		return nil, provision.NewRetryErrorf(time.Second*10, "waiting for VM to be created")
	}

	vm, err := p.findProvisionedVM(ctx, state.VmMoref, datacenter, state.VmName)
	if err != nil {
		return nil, provision.NewRetryErrorf(time.Second*10, "failed to find VM %q: %w", state.VmName, err)
	}

	return vm, nil
}

// findProvisionedVM finds the VM createVM made for a machine.
//
// Machines whose state records the VM's managed object ID are looked up by it,
// and the VM must still carry the machine's name. A mismatch is an error rather
// than "not found", so nothing is powered off, destroyed or forgotten on the
// strength of a stale ID.
//
// Machines created by provider versions that did not record the ID fall back to
// a lookup by name across the datacenter.
//
// errVMNotFound means the VM no longer exists.
func (p *Provisioner) findProvisionedVM(ctx context.Context, moref, datacenter, vmName string) (*object.VirtualMachine, error) {
	if moref != "" {
		ref := types.ManagedObjectReference{Type: "VirtualMachine", Value: moref}
		vm := object.NewVirtualMachine(p.vsphereClient.Client, ref)

		var vmMo mo.VirtualMachine

		if err := vm.Properties(ctx, ref, []string{"name"}, &vmMo); err != nil {
			if fault.Is(err, &types.ManagedObjectNotFound{}) {
				return nil, errVMNotFound
			}

			return nil, fmt.Errorf("failed to read VM %s: %w", moref, err)
		}

		if vmMo.Self.Value == "" {
			return nil, errVMNotFound
		}

		if vmMo.Name != vmName {
			return nil, fmt.Errorf("VM %s is named %q, not %q; refusing to act on it", moref, vmMo.Name, vmName)
		}

		// Name() is derived from the inventory path, which a lookup by ID leaves empty.
		vm.SetInventoryPath(vmName)

		return vm, nil
	}

	finder := find.NewFinder(p.vsphereClient.Client, true)

	dc, err := finder.Datacenter(ctx, datacenter)
	if err != nil {
		return nil, fmt.Errorf("failed to find datacenter %q: %w", datacenter, err)
	}

	finder.SetDatacenter(dc)

	vm, err := finder.VirtualMachine(ctx, vmName)
	if err != nil {
		if _, ok := errors.AsType[*find.NotFoundError](err); ok { //nolint:errcheck // only the match matters, not the error itself
			return nil, errVMNotFound
		}

		return nil, fmt.Errorf("failed to find VM %q: %w", vmName, err)
	}

	return vm, nil
}

// checkTalosVersion rejects Talos versions older than 1.12. The provider hands
// the VM its hostname, and the ca_cert trusted roots, as config documents of
// their own next to the join config; Talos accepts those from 1.12 on, and older
// versions would get a config they cannot boot with.
func checkTalosVersion(version string) error {
	contract, err := config.ParseContractFromVersion(version)
	if err != nil {
		return fmt.Errorf("Talos version %q could not be read: %w", version, err)
	}

	if !contract.MultidocNetworkConfigSupported() {
		return fmt.Errorf("Talos %s is not supported: the provider needs Talos v1.12 or newer; "+
			"choose a newer Talos version for the cluster in Omni", version)
	}

	return nil
}

// ensureFirmware pins the boot firmware of a newly created VM, when the machine
// class asks for one. It is a reconfigure of its own, run before powerOnVM while
// the VM is still powered off, since neither the clone spec nor the OVF deploy
// spec can carry firmware. The current firmware is read first, so a retry of a
// step that already set it does no work.
func ensureFirmware(ctx context.Context, vm *object.VirtualMachine, data Data, logger *zap.Logger) error {
	var spec types.VirtualMachineConfigSpec

	applyFirmware(&spec, data)

	if spec.Firmware == "" {
		return nil
	}

	var vmMo mo.VirtualMachine

	if err := vm.Properties(ctx, vm.Reference(), []string{"config.firmware"}, &vmMo); err != nil {
		return fmt.Errorf("failed to read the current VM firmware: %w", err)
	}

	if vmMo.Config != nil && vmMo.Config.Firmware == spec.Firmware {
		return nil
	}

	logger.Info(
		"setting VM boot firmware",
		zap.String("name", vm.Name()),
		zap.String("firmware", spec.Firmware),
	)

	task, err := vm.Reconfigure(ctx, spec)
	if err != nil {
		return fmt.Errorf("failed to reconfigure VM firmware: %w", err)
	}

	if err := task.Wait(ctx); err != nil {
		return fmt.Errorf("VM firmware reconfigure task failed: %w", err)
	}

	return nil
}

// errVMNotFound reports that the recorded VM no longer exists.
var errVMNotFound = errors.New("VM not found")

// The VM annotation is set in the creation request itself. If the reply is
// lost before we save the MoRef, only a marked VM may be recovered by name.
const vmOwnerPrefix = "Omni vSphere provider: "

func vmOwner(requestID string) string {
	return vmOwnerPrefix + meta.ProviderID + " / " + requestID
}

func checkVMOwner(ctx context.Context, vm *object.VirtualMachine, requestID string, legacy bool) error {
	var info mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"name", "config.annotation"}, &info); err != nil {
		return fmt.Errorf("failed to read ownership of VM %s: %w", vm.Reference(), err)
	}

	if info.Config == nil || info.Name != requestID {
		return fmt.Errorf("cannot verify VM %s for request %q", vm.Reference(), requestID)
	}

	annotation := info.Config.Annotation
	if annotation == vmOwner(requestID) || (legacy && !strings.HasPrefix(annotation, vmOwnerPrefix)) {
		return nil
	}

	return fmt.Errorf("VM %s named %q has no matching Omni ownership marker; refusing to act on it", vm.Reference(), requestID)
}

// vmForCreate returns nil without error only when creation can safely start.
// A recorded ID must never fall back to another VM at the original path.
func (p *Provisioner) vmForCreate(ctx context.Context, finder *find.Finder, folder *object.Folder, moref, vmName string) (*object.VirtualMachine, error) {
	if moref != "" {
		return p.findProvisionedVM(ctx, moref, "", vmName)
	}

	vm, err := finder.VirtualMachine(ctx, path.Join(folder.InventoryPath, vmName))
	if err != nil {
		if _, ok := errors.AsType[*find.NotFoundError](err); ok { //nolint:errcheck // only the match matters
			return nil, nil
		}

		return nil, err
	}

	if err = checkVMOwner(ctx, vm, vmName, false); err != nil {
		return nil, err
	}

	return vm, nil
}

// cloneFromTemplate clones the inventory VM template named by the machine class into
// folder and returns the new VM, powered off. The optional storage policy (SPBM) is
// applied to both the VM home (Location.Profile) and every disk (Location.Disk), as
// the home profile alone does not cover the VMDKs during a clone.
func (p *Provisioner) cloneFromTemplate(
	ctx context.Context,
	finder *find.Finder,
	data Data,
	vmName string,
	folder *object.Folder,
	resourcePoolRef, datastoreRef types.ManagedObjectReference,
	hostRef *types.ManagedObjectReference,
	combinedConfigB64 string,
	logger *zap.Logger,
) (*object.VirtualMachine, error) {
	template, err := finder.VirtualMachine(ctx, data.Template)
	if err != nil {
		return nil, fmt.Errorf("failed to find template %q: %w", data.Template, err)
	}

	var (
		profileSpecs []types.BaseVirtualMachineProfileSpec
		diskLocators []types.VirtualMachineRelocateSpecDiskLocator
	)

	if data.StoragePolicy != "" {
		profileID, profileErr := p.resolveStoragePolicyID(ctx, data.StoragePolicy)
		if profileErr != nil {
			return nil, fmt.Errorf("failed to resolve storage policy %q: %w", data.StoragePolicy, profileErr)
		}

		logger.Info(
			"applying storage policy",
			zap.String("name", vmName),
			zap.String("storage_policy", data.StoragePolicy),
			zap.String("profile_id", profileID),
		)

		profileSpecs = []types.BaseVirtualMachineProfileSpec{
			&types.VirtualMachineDefinedProfileSpec{ProfileId: profileID},
		}

		diskLocators, err = diskProfileLocators(ctx, template, datastoreRef, profileSpecs)
		if err != nil {
			return nil, fmt.Errorf("failed to build disk profile locators: %w", err)
		}
	}

	cloneSpec := types.VirtualMachineCloneSpec{
		Location: types.VirtualMachineRelocateSpec{
			Pool:      &resourcePoolRef,
			Host:      hostRef,
			Datastore: &datastoreRef,
			Profile:   profileSpecs,
			Disk:      diskLocators,
		},
		Config: &types.VirtualMachineConfigSpec{
			Annotation:  vmOwner(vmName),
			NumCPUs:     int32(data.CPU),
			MemoryMB:    int64(data.Memory),
			ExtraConfig: extraConfigOptions(data, combinedConfigB64),
		},
		PowerOn: false,
	}

	task, err := template.Clone(ctx, folder, vmName, cloneSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to clone VM from template: %w", err)
	}

	info, err := task.WaitForResult(ctx)
	if err != nil {
		return nil, fmt.Errorf("VM creation task failed: %w", err)
	}

	ref, ok := info.Result.(types.ManagedObjectReference)
	if !ok || ref.Type != "VirtualMachine" || ref.Value == "" {
		return nil, fmt.Errorf("clone of %q returned no VM reference", vmName)
	}

	vm := object.NewVirtualMachine(p.vsphereClient.Client, ref)
	vm.SetInventoryPath(path.Join(folder.InventoryPath, vmName))

	return vm, nil
}

// createBootConfig builds the config the VM boots with through guestinfo:
// Omni's join config, the hostname, the trusted CA when the machine class sets
// one, and the extra documents. It also creates the hostname and CA machine
// config patches in Omni, so the settings stay once Omni applies its config.
// Creating a patch again updates it, so this may run more than once.
func createBootConfig(
	ctx context.Context,
	pctx provision.Context[*resources.Machine],
	data Data,
	vmName string,
	extra ...[]byte,
) ([]byte, error) {
	version := pctx.GetTalosVersion()

	versionContract, err := config.ParseContractFromVersion(version)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Talos contract from version. machine=%s version=%s", vmName, version)
	}

	hostnameConfig, err := stdpatches.WithStaticHostname(versionContract, vmName)
	if err != nil {
		return nil, provision.NewRetryErrorf(time.Second*10, "failed to create hostname config patch: %w", err)
	}

	if err = pctx.CreateConfigPatch(ctx, fmt.Sprintf("000-hostname-%s", vmName), hostnameConfig); err != nil {
		return nil, provision.NewRetryErrorf(time.Second*10, "failed to create hostname config patch in context: %w", err)
	}

	// Talos 1.12 and later read multi-document configs, so the documents are
	// joined as text rather than merged.
	docs := [][]byte{[]byte(pctx.ConnectionParams.JoinConfig), hostnameConfig}

	if data.CACert != "" {
		caConfig, caErr := stdpatches.WithTrustedRoots(versionContract, normalizePEMCert(data.CACert))
		if caErr != nil {
			return nil, provision.NewRetryErrorf(time.Second*10, "failed to create CA cert config patch: %w", caErr)
		}

		if err = pctx.CreateConfigPatch(ctx, fmt.Sprintf("000-custom-ca-%s", vmName), caConfig); err != nil {
			return nil, provision.NewRetryErrorf(time.Second*10, "failed to create CA cert config patch in context: %w", err)
		}

		docs = append(docs, caConfig)
	}

	return joinDocuments(append(docs, extra...)...), nil
}

// joinDocuments joins YAML documents into one multi-document YAML.
func joinDocuments(docs ...[]byte) []byte {
	var out bytes.Buffer

	for _, doc := range docs {
		doc = bytes.TrimPrefix(bytes.TrimSpace(doc), []byte("---\n"))
		if len(doc) == 0 {
			continue
		}

		if out.Len() > 0 {
			out.WriteString("---\n")
		}

		out.Write(doc)
		out.WriteString("\n")
	}

	return out.Bytes()
}

// setTalosGuestInfo replaces the config the VM boots with.
func setTalosGuestInfo(ctx context.Context, vm *object.VirtualMachine, talosConfig []byte) error {
	task, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{
		ExtraConfig: []types.BaseOptionValue{
			&types.OptionValue{Key: extraConfigKeyTalosConfig, Value: base64.StdEncoding.EncodeToString(talosConfig)},
		},
	})
	if err != nil {
		return err
	}

	return task.Wait(ctx)
}

// NewProvisioner creates a new provisioner.
func NewProvisioner(vsphereClient *govmomi.Client, logger *zap.Logger, userInfo *url.Userinfo) *Provisioner {
	return &Provisioner{
		vsphereClient: vsphereClient,
		logger:        logger,
		userInfo:      userInfo,
		imports:       map[string]importedSession{},
		imageLastUsed: map[string]time.Time{},
	}
}

// SetImageLibrary names the content library that Talos images imported from
// the Image Factory go to, which machine classes with image_import need.
func (p *Provisioner) SetImageLibrary(name string) {
	p.imageLibrary = name
}

// ProvisionSteps implements infra.Provisioner.
//
//nolint:gocognit,gocyclo,cyclop,maintidx
func (p *Provisioner) ProvisionSteps() []provision.Step[*resources.Machine] {
	steps := []provision.Step[*resources.Machine]{
		provision.NewStep(
			"createVM",
			func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
				// Ensure session is active
				if err := p.ensureSession(ctx); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to ensure vSphere session: %w", err)
				}

				// Unmarshal provider-specific configuration
				var data Data
				if err := pctx.UnmarshalProviderData(&data); err != nil {
					return fmt.Errorf("failed to unmarshal provider data: %w", err)
				}

				if err := data.Validate(); err != nil {
					return fmt.Errorf("invalid provider data: %w", err)
				}

				vmName := pctx.GetRequestID()

				// Save the datacenter for recovery after a lost creation reply.
				// Only older releases wrote a VM name without its ID.
				state := pctx.State.TypedSpec().Value
				state.Datacenter = data.Datacenter

				logger.Info(
					"creating VM",
					zap.String("name", vmName),
					zap.String("datacenter", data.Datacenter),
					zap.String("resource_pool", data.ResourcePool),
					zap.String("network", data.Network),
					zap.String("datastore", data.Datastore),
					zap.Uint("cpu", data.CPU),
					zap.Uint("memory", data.Memory),
					zap.Uint64("disk_size", data.DiskSize),
					zap.String("storage_policy", data.StoragePolicy),
					zap.String("firmware", data.Firmware),
					zap.Bool("cluster_folder", data.ClusterFolder),
					zap.Bool("image_import", data.ImageImport),
					zap.Bool("ca_cert_set", data.CACert != ""),
					zap.Int("additional_nics", len(data.AdditionalNICs)),
					zap.Int("additional_disks", len(data.AdditionalDisks)),
					zap.Bool("static_ip", data.StaticIP.enabled()),
				)

				if err := checkTalosVersion(pctx.GetTalosVersion()); err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "%w", err)
				}

				// Resolve and check everything the machine class names before anything
				// is created, so a mismatch fails here with every problem listed and
				// no folder or VM is left behind.
				resolved, err := p.preflight(ctx, data, logger)
				if err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "%w", err)
				}

				finder := resolved.finder
				folder := resolved.folder
				resourcePool := resolved.resourcePool
				datastore := resolved.datastore

				var hostRef *types.ManagedObjectReference

				placementFields := []zap.Field{
					zap.String("name", vmName),
					zap.String("resource_pool", resourcePool.InventoryPath),
					zap.String("datastore", datastore.Name()),
				}

				if resolved.host != nil {
					ref := resolved.host.Reference()
					hostRef = &ref

					placementFields = append(placementFields, zap.String("host", resolved.host.InventoryPath))
				}

				logger.Info("placing VM", placementFields...)

				// Optionally place the VM in a per-cluster subfolder, creating it if needed.
				if data.ClusterFolder {
					requestSetID, ok := pctx.GetMachineRequestSetID()
					if !ok {
						return fmt.Errorf("cluster_folder is enabled, but the machine request has no machine request set label")
					}

					folderName := clusterFolderName(requestSetID)

					logger.Info("using cluster folder", zap.String("name", vmName), zap.String("cluster_folder", folderName))

					folder, err = ensureSubfolder(ctx, finder, folder, folderName)
					if err != nil {
						return provision.NewRetryErrorf(time.Second*10, "failed to ensure cluster folder %q: %w", folderName, err)
					}
				}

				// Build clone spec
				resourcePoolRef := resourcePool.Reference()
				datastoreRef := datastore.Reference()

				combinedConfig, err := createBootConfig(ctx, pctx, data, vmName)
				if err != nil {
					return err
				}

				combinedConfigB64 := base64.StdEncoding.EncodeToString(combinedConfig)

				// Pick up a VM left behind by an earlier attempt of this step rather than
				// creating a second one under the same name.
				vm, err := p.vmForCreate(ctx, finder, folder, state.VmMoref, vmName)
				if err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to look up existing VM %q: %w", vmName, err)
				}

				switch {
				case vm != nil:
					logger.Info("VM already exists, resuming its configuration", zap.String("name", vmName))
				case data.ImageImport:
					// Image Factory path: import the image into the image library
					// once, then deploy it like any library item.
					itemID, schematicID, importErr := p.ensureImportedImage(ctx, pctx.GetTalosVersion(), machineImage(pctx, data, logger), logger)
					if importErr != nil {
						return importErr
					}

					// The image cleanup keeps every item a machine records here.
					state.TalosVersion = pctx.GetTalosVersion()
					state.SchematicId = schematicID

					data.ContentLibrary, data.LibraryItem = p.imageLibrary, imageItemName(pctx.GetTalosVersion(), schematicID)

					vm, err = p.deployFromContentLibrary(ctx, finder, data, vmName, resourcePool, hostRef, folder, datastore, itemID, logger)
					if err != nil {
						return provision.NewRetryErrorf(time.Second*10, "failed to deploy imported Talos image: %w", err)
					}
				case data.LibraryItem != "":
					// Content Library deploy path: deploy from the OVF item, then apply the
					// config/cpu/memory/disk that the OVF deploy spec cannot carry cleanly.
					vm, err = p.deployFromContentLibrary(ctx, finder, data, vmName, resourcePool, hostRef, folder, datastore, "", logger)
					if err != nil {
						return provision.NewRetryErrorf(time.Second*10, "failed to deploy from content library: %w", err)
					}
				default:
					vm, err = p.cloneFromTemplate(ctx, finder, data, vmName, folder, resourcePoolRef, datastoreRef, hostRef, combinedConfigB64, logger)
					if err != nil {
						return provision.NewRetryErrorf(time.Second*10, "failed to create VM %q: %w", vmName, err)
					}
				}

				// Record the VM's ID as soon as it exists, so every later step and
				// deprovisioning act on this exact VM and never on another one that
				// happens to share its name.
				state.VmName = vmName
				state.VmMoref = vm.Reference().Value

				if err := p.checkVMResources(ctx, finder, vm, data); err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "VM %q: %w", vmName, err)
				}

				if err = ensureFirmware(ctx, vm, data, logger); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to set firmware on VM %q: %w", vmName, err)
				}

				// The Content Library path applies its network at deploy time, and covers
				// cpu/memory/disk in finalizeVM instead of the two steps below.
				if data.LibraryItem != "" || data.ImageImport {
					if err = p.finalizeVM(ctx, vm, data, combinedConfigB64, logger); err != nil {
						return provision.NewRetryErrorf(time.Second*10, "failed to finalize VM: %w", err)
					}

					return nil
				}

				// Resize disk if specified
				if data.DiskSize > 0 {
					logger.Info("resizing VM disk", zap.String("name", vmName), zap.Uint64("disk_size_gib", data.DiskSize))

					if err := resizeDisk(ctx, vm, data.DiskSize); err != nil {
						return provision.NewRetryErrorf(time.Second*10, "failed to resize disk: %w", err)
					}
				}

				// Configure network if specified
				if data.Network != "" {
					logger.Info("configuring VM network", zap.String("name", vmName), zap.String("network", data.Network))

					if err := configureNetwork(ctx, finder, vm, data.Network); err != nil {
						return provision.NewRetryErrorf(time.Second*10, "failed to configure network: %w", err)
					}
				}

				return nil
			},
		),
		provision.NewStep(
			"attachTags",
			func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
				// Unmarshal provider-specific configuration
				var data Data
				if err := pctx.UnmarshalProviderData(&data); err != nil {
					return fmt.Errorf("failed to unmarshal provider data: %w", err)
				}

				if len(data.Tags) == 0 {
					return nil
				}

				vmName := pctx.State.TypedSpec().Value.VmName

				vm, err := p.resolveProvisionedVM(ctx, pctx.State.TypedSpec().Value, data.Datacenter)
				if err != nil {
					return err
				}

				logger.Info("attaching vCenter tags", zap.String("name", vmName), zap.Strings("tags", data.Tags))

				if err := p.attachTags(ctx, vm.Reference(), data.Tags); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to attach tags to VM %q: %w", vmName, err)
				}

				return nil
			},
		),
		provision.NewStep(
			"attachNICsAndDisks",
			func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
				var data Data
				if err := pctx.UnmarshalProviderData(&data); err != nil {
					return fmt.Errorf("failed to unmarshal provider data: %w", err)
				}

				if len(data.AdditionalNICs) == 0 && len(data.AdditionalDisks) == 0 {
					return nil
				}

				vmName := pctx.State.TypedSpec().Value.VmName

				vm, err := p.resolveProvisionedVM(ctx, pctx.State.TypedSpec().Value, data.Datacenter)
				if err != nil {
					return err
				}

				finder := find.NewFinder(p.vsphereClient.Client, true)

				dc, err := finder.Datacenter(ctx, data.Datacenter)
				if err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to find datacenter %q: %w", data.Datacenter, err)
				}

				finder.SetDatacenter(dc)

				if err := p.checkVMResources(ctx, finder, vm, data); err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "VM %q: %w", vmName, err)
				}

				if err = attachAdditionalNICs(ctx, finder, vm, data, logger); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "VM %q: %w", vmName, err)
				}

				if err = p.attachAdditionalDisks(ctx, vm, data, logger); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "VM %q: %w", vmName, err)
				}

				return nil
			},
		),
		provision.NewStep(
			"configureTalosNetwork",
			func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
				var data Data
				if err := pctx.UnmarshalProviderData(&data); err != nil {
					return fmt.Errorf("failed to unmarshal provider data: %w", err)
				}

				if !data.hasTalosNetworkConfig() {
					return nil
				}

				if err := data.Validate(); err != nil {
					return fmt.Errorf("invalid provider data: %w", err)
				}

				vmName := pctx.State.TypedSpec().Value.VmName

				vm, err := p.resolveProvisionedVM(ctx, pctx.State.TypedSpec().Value, data.Datacenter)
				if err != nil {
					return err
				}

				finder := find.NewFinder(p.vsphereClient.Client, true)

				dc, err := finder.Datacenter(ctx, data.Datacenter)
				if err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to find datacenter %q: %w", data.Datacenter, err)
				}

				finder.SetDatacenter(dc)

				if err := p.checkVMResources(ctx, finder, vm, data); err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "VM %q: %w", vmName, err)
				}

				addrs, err := p.assignStaticAddresses(ctx, pctx.GetRequestID(), pctx.State.TypedSpec().Value, data, pctx.ListMachines, dc.Reference(), vm.Reference())
				if err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "VM %q: %w", vmName, err)
				}

				var macs []string

				if len(addrs) > 0 {
					if macs, err = nicMACs(ctx, finder, vm, data); err != nil {
						return provision.NewRetryErrorf(time.Second*10, "VM %q: %w", vmName, err)
					}
				}

				networkConfig, err := networkConfigDocuments(data, macs, addrs)
				if err != nil {
					return fmt.Errorf("VM %q: %w", vmName, err)
				}

				fields := []zap.Field{zap.String("name", vmName), zap.Strings("nameservers", data.Nameservers), zap.Strings("time_servers", data.TimeServers)}
				for nic, addr := range addrs {
					fields = append(fields, zap.String(linkName(nic), addr.String()))
				}

				logger.Info("configuring Talos network", fields...)

				if err = pctx.CreateConfigPatch(ctx, fmt.Sprintf("000-network-%s", vmName), networkConfig); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to create network config patch: %w", err)
				}

				// The VM boots with the network settings too, as it may need the
				// static address to reach Omni at all.
				bootConfig, err := createBootConfig(ctx, pctx, data, vmName, networkConfig)
				if err != nil {
					return err
				}

				if err = setTalosGuestInfo(ctx, vm, bootConfig); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to set the boot config of VM %q: %w", vmName, err)
				}

				return nil
			},
		),
		provision.NewStep(
			"attachPCIDevices",
			func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
				// Unmarshal provider-specific configuration
				var data Data
				if err := pctx.UnmarshalProviderData(&data); err != nil {
					return fmt.Errorf("failed to unmarshal provider data: %w", err)
				}

				if len(data.PCIDevices) == 0 {
					return nil
				}

				vmName := pctx.State.TypedSpec().Value.VmName

				vm, err := p.resolveProvisionedVM(ctx, pctx.State.TypedSpec().Value, data.Datacenter)
				if err != nil {
					return err
				}

				if err := p.checkVMResources(ctx, nil, vm, data); err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "VM %q: %w", vmName, err)
				}

				// Runs before powerOnVM, as passthrough devices can only be added while
				// the VM is powered off.
				if err := attachPCIDevices(ctx, vm, data, logger); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to attach PCI devices to VM %q: %w", vmName, err)
				}

				return nil
			},
		),
		provision.NewStep(
			"powerOnVM",
			func(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) error {
				// Unmarshal provider-specific configuration
				var data Data
				if err := pctx.UnmarshalProviderData(&data); err != nil {
					return fmt.Errorf("failed to unmarshal provider data: %w", err)
				}

				vmName := pctx.State.TypedSpec().Value.VmName

				vm, err := p.resolveProvisionedVM(ctx, pctx.State.TypedSpec().Value, data.Datacenter)
				if err != nil {
					return err
				}

				// Check power state
				powerState, err := vm.PowerState(ctx)
				if err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to get VM power state: %w", err)
				}

				if powerState == types.VirtualMachinePowerStatePoweredOn {
					logger.Info("VM is already powered on", zap.String("name", vmName))

					return nil
				}

				if err := p.checkVMResources(ctx, nil, vm, data); err != nil {
					return provision.NewRetryErrorf(preflightRetryInterval, "VM %q: %w", vmName, err)
				}

				logger.Info("powering on VM", zap.String("name", vmName))

				// Power on the VM
				task, err := vm.PowerOn(ctx)
				if err != nil {
					return provision.NewRetryErrorf(time.Second*10, "failed to power on VM: %w", err)
				}

				if err := task.Wait(ctx); err != nil {
					return provision.NewRetryErrorf(time.Second*10, "power on task failed: %w", err)
				}

				logger.Info("VM powered on successfully", zap.String("name", vmName))

				return nil
			},
		),
	}
	for i := range steps {
		steps[i] = withBackoff(steps[i])
	}
	return steps
}

// Deprovision implements infra.Provisioner.
func (p *Provisioner) Deprovision(ctx context.Context, logger *zap.Logger, machine *resources.Machine, machineRequest *infra.MachineRequest) error {
	// Ensure session is active
	if err := p.ensureSession(ctx); err != nil {
		return fmt.Errorf("failed to ensure vSphere session: %w", err)
	}

	vmName := machineRequest.Metadata().ID()

	if vmName == "" {
		return fmt.Errorf("empty vmName")
	}

	logger.Info("deprovisioning VM", zap.String("name", vmName))

	// The addresses go back to the pools once the machine is gone; until then
	// its state keeps them in use.
	defer p.releaseStaticAddresses(vmName)

	state := machine.TypedSpec().Value

	// Machines created before the VM's ID was recorded are found by name in their
	// datacenter. Get it from machine state, falling back to the machine request
	// when state has none - the request is what a VM in vCenter needs looked up if
	// the state was never recorded.
	datacenter := state.Datacenter
	if state.VmMoref == "" && datacenter == "" {
		var data Data

		if providerData := machineRequest.TypedSpec().Value.ProviderData; providerData != "" {
			if err := yaml.Unmarshal([]byte(providerData), &data); err != nil {
				logger.Warn(
					"failed to unmarshal provider data from machine request, cannot recover the datacenter",
					zap.Error(err),
					zap.String("name", vmName),
				)
			}
		}

		datacenter = data.Datacenter

		if datacenter == "" {
			// Provisioning failed before it got as far as a datacenter, so there is
			// nothing in vSphere to remove.
			logger.Info("datacenter not found in machine state or machine request", zap.String("name", vmName))

			return nil
		}

		logger.Info(
			"datacenter not recorded in machine state, using the machine request",
			zap.String("name", vmName),
			zap.String("datacenter", datacenter),
		)
	}

	vm, err := p.findProvisionedVM(ctx, state.VmMoref, datacenter, vmName)
	if err != nil {
		if errors.Is(err, errVMNotFound) {
			logger.Info("VM not found, already removed", zap.String("name", vmName))

			return nil
		}

		return err
	}

	if state.VmMoref == "" {
		// Pre-MoRef releases saved the name on its own. New requests
		// without an ID must prove ownership even after a failed preflight.
		if err = checkVMOwner(ctx, vm, vmName, state.VmName == vmName); err != nil {
			return err
		}
	}

	logger.Info("found VM", zap.String("name", vmName))

	// Check power state and power off if needed
	powerState, err := vm.PowerState(ctx)
	if err != nil {
		return fmt.Errorf("failed to get VM power state: %w", err)
	}

	if powerState == types.VirtualMachinePowerStatePoweredOn {
		logger.Info("powering off VM", zap.String("name", vmName))

		var task *object.Task

		task, err = vm.PowerOff(ctx)
		if err != nil {
			return fmt.Errorf("failed to power off VM: %w", err)
		}

		if err = task.Wait(ctx); err != nil {
			return fmt.Errorf("power off task failed: %w", err)
		}

		logger.Info("VM powered off", zap.String("name", vmName))
	}

	// Destroy (delete) the VM
	logger.Info("destroying VM", zap.String("name", vmName))

	task, err := vm.Destroy(ctx)
	if err != nil {
		return fmt.Errorf("failed to destroy VM: %w", err)
	}

	if err = task.Wait(ctx); err != nil {
		return fmt.Errorf("destroy task failed: %w", err)
	}

	logger.Info("VM destroyed successfully", zap.String("name", vmName))

	return nil
}
