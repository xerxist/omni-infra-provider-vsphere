# Machine classes

See [`deploy/examples/`](../deploy/examples/) for a machine class and a cluster template, but generally:

- Create a machine class with `omnictl apply -f machineclass.yaml`
- Create a cluster that uses the machine class with `omnictl cluster template sync -f cluster-template.yaml`

Or create the machine class in the Omni UI, where the provider data is a form:

![Machine class form for the vsphere provider](images/machineclass-form.svg)

*Illustration, not a screenshot: generated from the provider's
[schema](../cmd/omni-infra-provider-vsphere/data/schema.json) by
[`scripts/render-form-illustration.py`](../scripts/render-form-illustration.py), filled
with the values of the example machine class. The fields with an arrow are dropdowns,
filled with the names in vCenter (see [Machine class form](#machine-class-form)).
Layout and styling in your Omni version may differ.*

## Choosing an image source

Choose exactly one source. Omni displays all the fields together. When switching sources, use **Clear selection** in the image dropdowns to remove earlier choices.

| Source | Import from Image Factory | Template | Content library and Library item |
| --- | --- | --- | --- |
| Image Factory | On | Empty | Both empty |
| VM template | Off | Select a template | Both empty |
| Existing OVF | Off | Empty | Select both |

Import uses the library in the provider configuration. Only import accepts `initial_extensions`. Conflicting selections fail validation before VM creation.

## Machine class provider data

The `providerdata` block of the machine class accepts the following fields:

| Field | Required | Description |
| --- | --- | --- |
| **Placement** | | |
| `datacenter` | yes | vSphere datacenter name |
| `cluster` | no | Compute cluster to run the VM in; its root resource pool is used when `resource_pool` is empty |
| `host` | no | ESXi host to pin the VM to |
| `resource_pool` | yes\*\* | Resource pool to place the VM in (\*\*set at least one of `resource_pool`, `cluster` and `host`; see [Placement](#placement)) |
| `folder` | no | VM folder path |
| `cluster_folder` | no | When `true`, VMs are placed in a subfolder named after the cluster, created automatically under `folder` (or the datacenter VM folder) |
| `datastore` | yes | Datastore to clone the VM onto, or `auto` to let the provider pick one |
| `storage_policy` | no | Name of a vSphere Storage Policy (SPBM) applied to the VM home and disks; the datastore default policy is used when omitted |
| `tags` | no | List of vCenter tags to attach to the VM; each entry is a tag name, or `category/name` when the tag name is not unique across categories |
| **Image** | | |
| `image_import` | yes\* | `true` to import the Talos image from the Image Factory; see [Talos images from the Image Factory](image-import.md) |
| `initial_extensions` | no | Official Talos extensions, such as `siderolabs/iscsi-tools`, added to the image of new machines; needs `image_import`. VMware Tools are always added |
| `template` | yes\* | Name of the OVA template to clone from (\*set exactly one image source: `template`, `content_library` with `library_item`, or `image_import`) |
| `content_library` | yes\* | Content Library name |
| `library_item` | yes\* | Name of the content library item |
| **Hardware** | | |
| `cpu` | yes | Number of vCPUs |
| `memory` | yes | Memory in MiB |
| `disk_size` | yes | Boot disk size in GiB |
| `firmware` | no | Boot firmware for the VM, `bios` or `efi`; inherited from the template or OVF when omitted |
| `additional_disks` | no | Empty disks to add after the boot disk; each entry is a `size` in GiB. Deleted with the VM |
| `pci_devices` | no | List of physical PCI devices to pass through to the VM; each entry selects a device by `label`, `name`, `vendor_id` and `device_id`, or `address`. An entry may repeat to ask for several such devices |
| `extra_config` | no | List of vSphere Advanced Parameters to set on the VM; each entry is a `key` and a `value` |
| **Network** | | |
| `network` | yes | Network to attach the VM's adapter to |
| `static_ip` | no | Fixed address for the first network adapter, from a pool: `addresses`, `prefix` and optionally `gateway`. See [Static IP addresses](#static-ip-addresses) |
| `additional_nics` | no | Network adapters to add after the first one; each entry is a `network`, optionally with a `static_ip`. See [Additional network adapters and disks](#additional-network-adapters-and-disks) |
| `nameservers` | no | DNS servers for the machine; they replace the ones DHCP hands out |
| `search_domains` | no | DNS search domains for the machine; they replace the ones DHCP hands out |
| `time_servers` | no | NTP servers for the machine, by name or address; without them Talos uses `time.cloudflare.com` |
| **Talos** | | |
| `ca_cert` | no | PEM-encoded CA certificate to add to the node's trusted roots |

## Machine class check

Before creating a VM, the provider checks the machine class against vCenter and reports every problem at once, with the values that would work:

```text
machine class does not match vCenter: datastore "ssd-01" not found; available: nfs-backup, ssd-1, ssd-2; network "VLAN20" is not connected to any usable host of cluster "prod"; connected there: VLAN10, VLAN30, VM Network
```

- The cluster's Talos version must be v1.12 or newer (see [Quick start](quickstart.md#1-check-the-talos-version)).
- Every name must exist: datacenter, resource pool, cluster, host, datastore, network, folder, template or content library item, storage policy and tags.
  A name that matches several objects, such as `Resources`, is reported with the full paths to choose from.
- With `image_import`, the content library named in the provider config must exist; the image itself is imported after the check passes.
- The placement fields must agree: a `host` must belong to the cluster or standalone host of the resource pool, and a `resource_pool` must belong to `cluster` when both are set.
- The cluster or standalone host behind the resource pool must have at least one usable host: connected, powered on and not in maintenance mode.
  With `host` set, only that host counts.
- At least one usable host must reach the datastore and all networks (including `additional_nics`) and offer all requested PCI devices together. Repeated dynamic selectors need distinct devices on that host.
- Named and automatic datastores must be accessible, outside maintenance mode and mounted read-write on the selected host. When a storage policy is set, vCenter must confirm compatibility before the provider ranks datastores by free space.
- A datastore with less free space than `disk_size` plus `additional_disks` is only logged as a warning, since thin provisioning may still fit the disks.
- The provider's vCenter user must hold the privileges it needs to build the VM, on the objects it uses; see [vCenter privileges](vcenter-privileges.md).
  When vCenter cannot answer the check, for example because the user lacks System → Read, the provider logs a warning and goes on; vCenter still enforces every privilege when the VM is built.

The initial check runs before the provider creates a folder or VM. Omni shows the error on the machine request. The first retry for a failed resource check is after 30 seconds. Other failed provisioning operations typically start at 10 seconds. Repeated failures of the same step double the delay up to five minutes. A successful step resets the delay. Normal image import polling keeps its existing interval.
Names are resolved the same way as during provisioning, so the check never rejects a value the provider would otherwise accept.

## Placement

`resource_pool`, `cluster` and `host` choose where the VM runs, and at least one of them must be set:

| Set | VM runs in |
| --- | --- |
| `resource_pool` | that resource pool, on any host of its cluster or standalone host |
| `cluster` | the cluster's root resource pool |
| `host` | the root resource pool of the host's cluster (or of the standalone host), on that host |
| `cluster` and `host` | the cluster's root resource pool, on that host |
| `resource_pool` and `host` | that resource pool, on that host |

Without `host`, vCenter picks the host when every usable host meets the datastore, network and PCI requirements. Otherwise the provider randomly selects one of the compatible hosts for initial placement.
Before configuration and power-on, the provider checks the VM's current host, networks, PCI devices, VM home and disk datastores. If a check fails, restore access or move the VM to a compatible host. Provisioning resumes automatically on a successful retry.
The provider does not configure DRS.
A pinned VM stays on its host only as long as nothing moves it: with DRS in fully automated mode, vCenter may migrate it later.
A machine class with `host` set puts every VM of the machine set on one host, so use it for single-node setups or for hardware such as a GPU that only one host has.

With `datastore: auto`, the provider picks the datastore with the most free space among the ones that are accessible, not in maintenance mode, and mounted on a usable host that meets the network and PCI requirements. With `host` set, only that host counts.
The choice is made for each VM when it is created, so the VMs of one machine set may land on different datastores.
A datastore cluster (Storage DRS) is not used as such; its member datastores are candidates like any other.

For example, to run in a cluster on the roomiest datastore, or on one host of it:

```yaml
      datacenter: "Datacenter"
      cluster: "prod"
      # host: "esx-01.example.com"
      datastore: "auto"
```

## Other options

When `storage_policy` is set, the named policy is resolved against vCenter and applied to both the VM home and every disk during the clone.
This lets you, for example, give control plane (etcd) disks a Storage Policy with a higher Storage I/O Control share or reservation than worker disks.
Provisioning fails with a clear error if the named policy does not exist.

When `cluster_folder` is set to `true`, the provider creates (if needed) a VM folder for each cluster and clones the VMs into it.
The folder name is derived from the Omni machine set backing the request: the default `-control-planes` and `-workers` suffixes are stripped, so both machine sets of a cluster share one folder named after the cluster.
The exact cluster name is not available to infrastructure providers at provision time, so for custom-named worker machine sets the folder is named after the full machine set (e.g. `mycluster-storage-nodes`).
Folders are not removed on deprovision.
The vCenter user needs Folder → Create folder on the parent folder (`folder`, or the datacenter VM folder); assign it there rather than on the whole vCenter.
Without it, creating the VM fails with "Permission to perform this operation was denied" and the provider keeps retrying.
A folder that already exists is used as it is, so creating the folders by hand also works without that privilege.

When `tags` is set, each named tag is resolved against vCenter and attached to the VM after cloning, before power-on.
This lets external tooling that keys off vCenter tags (for example backup software assigning VMs to backup policies) pick up the machines without manual tagging.
The tags and their categories must already exist in vCenter; the provider does not create them.
A plain tag name must be unique across categories — use the `category/name` form to disambiguate.
Provisioning fails with a clear error if a tag cannot be resolved.

## Additional network adapters and disks

```yaml
      network: "VM Network"
      additional_nics:
        - network: "storage-vlan"
        - network: "backup-vlan"
      additional_disks:
        - size: 100 # GiB
        - size: 500
```

`additional_nics` adds a VMXNET3 adapter for each entry after the first adapter (the one `network` sets), up to 9; the same network may be listed more than once.
Talos runs DHCP on the adapters; give an adapter on a network without DHCP a [static IP](#static-ip-addresses).

`additional_disks` adds empty, thin-provisioned disks after the boot disk, up to 14, on the boot disk's datastore and controller, with `storage_policy` when it is set.
They are deleted with the VM, so do not keep data on them that must outlive the machine.
Talos leaves them alone until a volume is configured for them, for example with a `UserVolumeConfig` or a storage system such as Longhorn or Rook.

Both are added while the VM is still powered off, in a step of their own; a step that is retried does not add anything twice.
The template or OVF should have one network adapter and one disk, as the provider counts the adapters and disks after the first as the additional ones.
Changing these lists later only affects new machines.

## Static IP addresses

```yaml
      network: "VM Network"
      static_ip:
        addresses:
          - "10.0.10.20-10.0.10.49"
          - "10.0.10.60"
        prefix: 24
        gateway: "10.0.10.1"
      additional_nics:
        - network: "storage-vlan"
          static_ip:
            addresses:
              - "192.168.50.20-192.168.50.49"
            prefix: 24
        - network: "backup-vlan" # DHCP
      nameservers:
        - "10.0.10.2"
      search_domains:
        - "example.com"
      time_servers:
        - "ntp.example.com"
```

A `static_ip` block gives an adapter a fixed address instead of DHCP: the first adapter with `static_ip` at the top level, an additional one with `static_ip` in its `additional_nics` entry.
`addresses` is the pool, as single addresses and ranges (`first-last`) in one subnet, IPv4 or IPv6; `prefix` is the subnet's prefix length.
Set `gateway` on one adapter only, as it becomes the default route.

Each new machine gets the lowest address of the pool, in the order listed, that is not taken:

- by another machine of this provider, including one that is still being created;
- by a VM in the same datacenter that reports it through VMware Tools (VMs the vCenter user cannot see, and other devices on the network, are not checked: leave their addresses out of the pool);
- by a gateway, DNS server or literal NTP server address of the machine class, or the network and broadcast address of an IPv4 subnet. NTP hostnames are not resolved during allocation.

A machine keeps its addresses for its lifetime; they return to the pool when Omni removes the machine.
When the pool is used up, the provider retries after 30 seconds with the backoff described above.

The provider writes the settings as Talos network documents: a link alias per adapter, matched by its MAC address, with the address or DHCP, plus a `ResolverConfig` for `nameservers` and `search_domains` and a `TimeSyncConfig` for `time_servers`.
They go into the config the VM boots with, so the machine can reach Omni through its static address, and into a config patch `000-network-<machine>` in Omni, so they stay once Omni applies its config.
Once one adapter has a static address, Talos stops running DHCP on the others ([Talos DHCP](https://docs.siderolabs.com/talos/v1.12/networking/configuration/dynamic)), so the provider turns DHCP on for every adapter without `static_ip`.
Without `nameservers`, Talos uses its defaults, 1.1.1.1 and 8.8.8.8, on a machine without DHCP.
`time_servers` sets the NTP servers in a `TimeSyncConfig` document. Without them Talos uses `time.cloudflare.com` and waits at boot until the time is synced, so a network without internet access needs its own time servers ([Talos TimeSyncConfig](https://docs.siderolabs.com/talos/v1.12/reference/configuration/network/timesyncconfig)).
Changing the pools affects new machines only.

## Boot firmware

`firmware` pins the VM's boot firmware to `bios` or `efi`.
When it is omitted, vSphere inherits the firmware of the template or OVF the VM was created from, which is how the provider has always behaved.

This matters because a Talos OVA downloaded from [factory.talos.dev](https://factory.talos.dev) imports as a **BIOS** VM: the OVF wrapper declares BIOS, so every VM cloned from that template boots BIOS as well.
Setting `firmware: efi` in the machine class produces UEFI VMs directly, instead of having to deploy the OVA once, change the firmware by hand, and convert it back into a template.

```yaml
      template: "talos-template"
      firmware: "efi"
```

Two things to know:

- The firmware is applied at provision time only, as a reconfigure of the new VM while it is still powered off, and it works the same for the template and Content Library paths.
  Changing `firmware` in a machine class does not touch VMs that already exist.
- Switching a template to `efi` only works if its disk image can boot UEFI.
  Talos images carry an EFI system partition, so this is safe for Talos templates; it is not a safe blanket change for arbitrary templates, where it shows up as a VM that no longer finds a boot device.

## PCI passthrough and advanced parameters

`pci_devices` attaches physical PCI devices — GPUs, SR-IOV NICs, FPGAs, NVMe drives — to the VM after it is created and before it is powered on.
`provider list` shows the devices each host offers, with their names, IDs, labels and addresses.

Most ways of selecting a device use **Dynamic DirectPath I/O**: vCenter picks any host that has a matching device, so the machine class is not tied to a single host.
The device must be marked available for passthrough on the hosts; the provider does not change host settings.

| Fields | Selects |
| --- | --- |
| `label` | a device with that hardware label, set beforehand under Host → Configure → Hardware → PCI Devices in vCenter |
| `name` | any device whose vendor and device name contain this text, ignoring letter case, such as `A100` or `NVIDIA`; every matching device model is allowed |
| `vendor_id` and `device_id` | a device with these PCI IDs in hex, such as `10de` and `20b5`; a `0x` prefix is allowed |
| `label` with `name`, or `label` with the IDs | a device that matches both |
| `address` | the one device at that PCI address, such as `0000:3b:00.0` (`domain:bus:slot.function`; the `0000:` domain may be left out), with **static DirectPath I/O** |

`name` is turned into vendor and device IDs when the VM is created, from the devices that hosts of the VM's cluster offer, so at least one of them must have a match.
`address` is used on its own and pins the VM to the one host holding that device, so provisioning fails if the VM lands elsewhere.

```yaml
      pci_devices:
        - name: "A100"
        - vendor_id: "10de"
          device_id: "20b5"
        - label: "training"
```

Attaching any PCI device makes vSphere require a full memory reservation before the VM will power on, so the provider reserves all guest memory automatically whenever `pci_devices` is set.

`extra_config` sets arbitrary vSphere Advanced Parameters (VM Options → Advanced → Configuration Parameters).
Each entry is a `key` and a `value`, applied in the order written.
It is a list rather than a map so that the machine class form in the Omni UI can render it; a free-form map shows up there as a label with no editable field.
Values are strings exactly as vCenter stores them — `"TRUE"`, not `true`.
The provider owns `guestinfo.talos.config` and `disk.enableUUID`; setting either through `extra_config`, in any letter case, is rejected, since overwriting the former would stop the machine from ever joining Omni.

Large-BAR GPUs such as the A100 and H100 will not initialize without 64-bit MMIO, which has no dedicated field — set it through `extra_config`:

```yaml
metadata:
  namespace: default
  type: MachineClasses.omni.sidero.dev
  id: vsphere-gpu-node
spec:
  autoprovision:
    providerid: vsphere
    providerdata: |
      cpu: 8
      memory: 32768 # in MB
      disk_size: 100 # in GB
      network: "VM Network"
      datastore: "datastore1"
      datacenter: "Datacenter"
      resource_pool: "gpu-pool"
      template: "talos-template"
      pci_devices:
        - label: "nvidia-a100"
      extra_config:
        - key: "pciPassthru.use64bitMMIO"
          value: "TRUE"
        - key: "pciPassthru.64bitMMIOSizeGB"
          value: "128"
```

Size `pciPassthru.64bitMMIOSizeGB` to comfortably exceed the total BAR size of the passed-through devices; too small a value shows up as a power-on failure rather than a configuration error.

## Machine class form

The form shows the fields in groups, in the order of the [provider data table](#machine-class-provider-data): Placement, Image, Hardware, Network and Talos.
Omni's form has no sections, so each label starts with its group name, such as `Placement: Datacenter`.

When the provider starts and every 5 minutes after that, it reads vCenter and fills the machine class form in Omni with what it finds.
These fields become dropdowns:

- datacenter, cluster, host, datastore (plus `auto`), network, template, content library, library item and storage policy, by name;
- resource pool and folder, by full path, plus the short name when only one object has it;
- tags, as `category/name`, plus the plain name when only one category has it;
- PCI devices: hardware labels, device names (such as `GA100 [A100 PCIe 40GB]`) and addresses.
  Only devices that are available for passthrough on a host are listed: in vCenter, Host → Configure → Hardware → PCI Devices → Passthrough-enabled devices.

Fields stay free text when vCenter has nothing for them, or when the vCenter user may not read them (tags and content libraries need the vAPI, storage policies the SPBM service).
The provider only writes to Omni when the lists change, and keeps the last lists when vCenter cannot be read.

Omni checks every new or changed machine class against these lists, also when it is applied with `omnictl`.
That catches typos straight away, but it also means:

- an object created in vCenter can only be used after the next refresh, up to 5 minutes later;
- a value has to be written exactly as listed: `auto` in lower case, a resource pool by its full path when its name is not unique, a PCI device `name` as the listed device name rather than a part such as `A100`;
- machine classes that already exist keep working; the check applies when they are changed.

Two flags control this:

| Flag | Default | Description |
| --- | --- | --- |
| `--form-dropdowns` | `true` | Set to `false` to keep the form as free text fields, without the check against vCenter names |
| `--form-refresh-interval` | `5m` | How often to refresh the lists; `0` reads them only when the provider starts |

Omni cannot narrow one list by another, so the host list shows every host, not only the hosts of the chosen cluster.
The [machine class check](#machine-class-check) still catches a combination that does not fit.
