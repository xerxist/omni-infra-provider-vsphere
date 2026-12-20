# Omni Infrastructure Provider for vSphere

[![Release](https://github.com/xerxist/omni-infra-provider-vsphere/actions/workflows/release.yml/badge.svg)](https://github.com/xerxist/omni-infra-provider-vsphere/actions/workflows/release.yml)

> :warning: This is **not** an official Sidero Labs provider. It is an
> independent, community-maintained project and is not affiliated with,
> endorsed by, or supported by Sidero Labs. :warning:

Can be used to automatically provision Talos nodes in `vSphere`.

**NOTE: This provider supports Talos v1.12 or newer only.**
It hands each VM its hostname (and the `ca_cert` trusted roots) as config documents of their own next to the join config, which Talos accepts from v1.12 on.
A cluster on an older Talos version gets no VMs: the provider reports the version as unsupported and retries every 30 seconds, so choose a newer Talos version for the cluster in Omni.

## Features

- **Talos VMs through Omni**: machine classes create, configure and power on Talos VMs, several at a time, and remove them when Omni releases the machine. Join settings go in through guestinfo, so images need no Omni kernel arguments.
- **[Three image sources](#prerequisites-to-use)**: clone a VM template, deploy an OVF item from a content library, or [let the provider import the Talos image from the Image Factory](#talos-images-from-the-image-factory) for each Talos version, with VMware Tools, the extensions Omni asks for and `initial_extensions`, and delete images no machine uses any more.
- **[Placement by resource pool, cluster or host](#placement)**: put a VM into a resource pool or cluster, or pin it to one ESXi host; `datastore: auto` picks the datastore with the most free space that the target hosts can reach.
- **[Machine class check](#machine-class-check)**: before creating a VM, every name, the placement and the vCenter user's privileges are checked against vCenter, and all problems are reported at once with the values (or privileges) that would work.
  Nothing is created until the machine class matches.
- **[Dropdowns in the Omni machine class form](#machine-class-form)**: datacenters, clusters, hosts, resource pools, datastores, networks, folders, templates, content libraries, storage policies, tags and PCI devices are offered as lists, refreshed from vCenter every 5 minutes.
- **[`list` command](#listing-the-vcenter-inventory)**: prints everything a machine class can use, from datacenters to passthrough PCI devices.
- **[Extra network adapters and disks](#additional-network-adapters-and-disks)**: `additional_nics` and `additional_disks` add NICs on other networks and empty data disks, which are deleted with the VM.
- **[Static IP addresses](#static-ip-addresses)**: give the first and any additional network adapter a fixed address from a pool in the machine class, with gateway, DNS servers and time servers. Addresses are unique across the provider's machines, and addresses VMware Tools reports for other VMs are skipped.
- **[VM settings](#other-options)**: CPU, memory, disk size, [boot firmware](#boot-firmware), storage policy, VM folder with optional per-cluster subfolders, vCenter tags, a custom CA certificate and [vSphere advanced parameters](#pci-passthrough-and-advanced-parameters).
- **[PCI passthrough](#pci-passthrough-and-advanced-parameters)**: pass through GPUs and other devices by hardware label, device name (`A100`), vendor and device ID, or PCI address.
- **[VM tracking by vCenter ID](#vm-tracking)**: each machine remembers its VM's vCenter ID, so deprovisioning never deletes a different VM that happens to have the same name.
- **[Provider health in Omni](#provider-health)**: the vCenter connection is checked every 30 seconds and a failure shows on the provider in Omni.
- **[Secrets from files](#credentials)**: the Omni service account key and the vCenter password are read from mounted secret files; an inline `password` in the config file and the key in an environment variable work too.
- **[Deployment examples](#using-docker-compose)**: Docker Compose and Kubernetes (Kustomize) setups that run the provider as non-root, read-only and without capabilities.
- **[Builds and releases](#container-images-and-releases)**: multi-arch distroless images that run as a non-root user on GHCR, with signed build provenance, `govulncheck` in CI and Renovate for dependencies.

## Running Infrastructure Provider

Create the configuration file for the provider:

```yaml
vsphere:
  uri: https://<vsphere IP or dns name>/sdk
  user: <vsphere user>
  passwordFile: /run/secrets/vsphere-password
  insecureSkipVerify: false
  # optional, for machine classes with image_import: true
  imageImport:
    contentLibrary: talos-images
    # delete imported images no machine uses any more (default true)
    deleteUnusedImages: true
```

Set the vCenter password in one of two ways (not both):

- `passwordFile` (recommended) points to a file holding only the vCenter password, such as a mounted Docker or Kubernetes secret; trailing line breaks are ignored.
- `password` sets it inline in the config file, so existing config files keep working:

  ```yaml
  vsphere:
    uri: https://<vsphere IP or dns name>/sdk
    user: <vsphere user>
    password: <vsphere password>
  ```

  This keeps the password in plain text in the config file, so make that file readable only by the provider; the `vsphere-password` secret file is then not needed.

Keep `insecureSkipVerify: false` and trust a private vCenter CA by mounting it (see [Credentials](#credentials)) rather than turning certificate checks off.
A commented example is in [`deploy/examples/config.yaml`](deploy/examples/config.yaml).

### Credentials

The provider needs two secrets, each in a file of its own:

- the Omni service account key that Omni shows when you create the infrastructure provider, read from `OMNI_SERVICE_ACCOUNT_KEY_FILE` (or `--omni-service-account-key-file`);
- the vCenter password, read from `passwordFile` in the config.

`OMNI_SERVICE_ACCOUNT_KEY` (or `--omni-service-account-key`) with the key itself still works, but then the key shows in the container's environment, for example in `docker inspect`; set one of the two, not both.
`OMNI_ENDPOINT` (or `--omni-api-endpoint`) is the URL of your Omni instance.
`--id` must match the provider ID created in Omni (default `vsphere`).

Pin the image by the digest listed in each [release](https://github.com/xerxist/omni-infra-provider-vsphere/releases).
The image runs as UID/GID `65532:65532`, so the config and secret files must be readable by that user.
To trust a private CA for vCenter or the Image Factory instead of turning certificate checks off, put its PEM file in the directory mounted at `/etc/provider/certs/`.

### Using Docker Compose

[`docker-compose.yml`](docker-compose.yml) runs a released image with a read-only filesystem, no capabilities and no privilege escalation.

```shell
cp .env.example .env                 # then fill in the image digest, Omni URL and host paths
mkdir -p ~/omni-vsphere/secrets ~/omni-vsphere/certs
cp deploy/examples/config.yaml ~/omni-vsphere/config.yaml  # then fill in vCenter
printf '%s' '<omni service account key>' > ~/omni-vsphere/secrets/omni-service-account-key
printf '%s' '<vcenter password>' > ~/omni-vsphere/secrets/vsphere-password
chmod 0400 ~/omni-vsphere/secrets/*
sudo chown -R 65532:65532 ~/omni-vsphere
docker compose up -d
docker compose logs -f provider
```

In `.env`, point `PROVIDER_CONFIG_FILE`, `PROVIDER_SECRETS_DIR` and `PROVIDER_CERTS_DIR` at those paths; the certs directory may stay empty.
`.env` holds only paths and settings and is ignored by Git.
Typing a secret on the command line leaves it in your shell history; to avoid that, write the files with an editor instead.

### Using Kubernetes

[`deploy/kubernetes/`](deploy/kubernetes/) is a [Kustomize](https://kubectl.docs.kubernetes.io/references/kustomize/) setup for `kubectl apply -k`: a namespace with the `restricted` Pod Security level, and one provider pod (one replica, `Recreate`) that runs as non-root with a read-only root filesystem, no capabilities and no Kubernetes API token.
The config, settings and secrets are generated from files next to `kustomization.yaml` that Git ignores:

```shell
cd deploy/kubernetes
cp provider.env.example provider.env                 # Omni URL and provider ID
cp ../examples/config.yaml config.yaml               # then fill in vCenter
mkdir -p secrets
printf '%s' '<omni service account key>' > secrets/omni-service-account-key
printf '%s' '<vcenter password>' > secrets/vsphere-password
# set the release image digest under images: in kustomization.yaml
kubectl apply -k .
kubectl -n omni-infra-provider-vsphere logs -f deploy/omni-infra-provider-vsphere
```

For a private CA, put its PEM file in `certs/` and uncomment the `provider-certs` generator in `kustomization.yaml`.
A changed config, setting or secret gets a new generated name, so `kubectl apply -k .` rolls the pod with it.
If you manage secrets another way (for example External Secrets or Sealed Secrets), drop the `secretGenerator` and provide a Secret named `provider-credentials` with the same two keys.

### Using docker run

```bash
docker run --name omni-infra-provider-vsphere --rm -it --read-only --cap-drop=ALL --security-opt no-new-privileges:true \
  -e OMNI_ENDPOINT=https://<instance>.<region>.omni.siderolabs.io \
  -e OMNI_SERVICE_ACCOUNT_KEY_FILE=/run/secrets/omni-service-account-key \
  -v ~/omni-vsphere/config.yaml:/etc/provider/config.yaml:ro \
  -v ~/omni-vsphere/secrets:/run/secrets:ro \
  ghcr.io/xerxist/omni-infra-provider-vsphere@sha256:<digest> --config-file /etc/provider/config.yaml
```

### Provider health

Every 30 seconds the provider checks that its vCenter session is alive, logging in again if it has ended, and reads the datacenters at the top of the inventory.
A failure shows as an error on the provider in Omni and clears after the next successful check; each check gives up after 15 seconds.
The error in Omni is a short reason (unreachable, login rejected, permission missing, no datacenters visible, timeout); the full error is in the provider log.

The check only reads, so it does not prove that the vCenter user may clone, reconfigure or delete VMs, or that a datastore has room.

### Machines in parallel

The provider creates and removes up to 4 machines at the same time, so scaling a cluster does not wait for one VM after another.
Set `--provision-concurrency` to change that: `1` handles one machine at a time, a higher value puts more clone and import tasks on vCenter at once.

## Prerequisites to Use

A machine class gets its Talos image in one of three ways: a VM template, an item in a content library, or an import from the Image Factory that the provider does itself (see [Talos images from the Image Factory](#talos-images-from-the-image-factory)).
For the first two, you will need to import an OVA for the provider to clone from.
This should be generated from [https://factory.talos.dev](https://factory.talos.dev).
Select the VMWare image and add the vmtoolsd system extension (and any other desired extensions).
You **should not** add in kernel args to do joining to Omni.
These will be set by the provider in the talos.config guestinfo section when creating the VM.

## Listing the vCenter inventory

`list` prints what a machine class can refer to, using the same config file as the provider.
It reads datacenters, clusters and hosts, resource pools, datastores with their free space, networks (standard, distributed and opaque), VM folders, templates, storage policies, tags, content libraries and passthrough PCI devices per host.
Nothing in vCenter is changed.

```bash
docker run --rm --read-only --cap-drop=ALL -v ~/omni-vsphere/config.yaml:/etc/provider/config.yaml:ro -v ~/omni-vsphere/secrets:/run/secrets:ro ghcr.io/xerxist/omni-infra-provider-vsphere@sha256:<digest> list --config-file /etc/provider/config.yaml
```

- `-o json` or `-o yaml` prints machine-readable output instead of the outline.
- `--skip-pci` skips the passthrough device query, which costs one request per connected host.
- Parts the vCenter user may not read, such as tags or storage policies, are reported under `Warnings` while the rest is still listed.

Resource pools and VM folders are printed as full inventory paths, which the `resource_pool` and `folder` fields always accept.

## Use

See [`deploy/examples/`](deploy/examples/) for a machine class and a cluster template, but generally:

- Create a machine class with `omnictl apply -f machineclass.yaml`
- Create a cluster that uses the machine class with `omnictl cluster template sync -f cluster-template.yaml`

### Machine class provider data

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
| `image_import` | yes\* | `true` to import the Talos image from the Image Factory; see [Talos images from the Image Factory](#talos-images-from-the-image-factory) |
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

### Machine class check

Before creating a VM, the provider checks the machine class against vCenter and reports every problem at once, with the values that would work:

```text
machine class does not match vCenter: datastore "ssd-01" not found; available: nfs-backup, ssd-1, ssd-2; network "VLAN20" is not connected to any usable host of cluster "prod"; connected there: VLAN10, VLAN30, VM Network
```

- The cluster's Talos version must be v1.12 or newer (see the note at the top).
- Every name must exist: datacenter, resource pool, cluster, host, datastore, network, folder, template or content library item, storage policy and tags.
  A name that matches several objects, such as `Resources`, is reported with the full paths to choose from.
- With `image_import`, the content library named in the provider config must exist; the image itself is imported after the check passes.
- The placement fields must agree: a `host` must belong to the cluster or standalone host of the resource pool, and a `resource_pool` must belong to `cluster` when both are set.
- The cluster or standalone host behind the resource pool must have at least one usable host: connected, powered on and not in maintenance mode.
  With `host` set, only that host counts.
- The datastore and networks (including those of `additional_nics`) must be reachable from at least one usable host there, and every PCI device (by label, name, ID or address) must be offered by one of them.
- A datastore with less free space than `disk_size` plus `additional_disks` is only logged as a warning, since thin provisioning may still fit the disks.
- The provider's vCenter user must hold the privileges it needs to build the VM, on the objects it uses:

  | Object | Privileges |
  | --- | --- |
  | VM folder | Virtual machine → Edit inventory → Create from existing (template), or Create new and vApp → Import (content library and `image_import`); Folder → Create folder with `cluster_folder` |
  | Resource pool | Resource → Assign virtual machine to resource pool; vApp → Import for content library and `image_import` |
  | Template | Virtual machine → Provisioning → Deploy template, or Clone virtual machine when the source is a plain VM |
  | Datastore | Datastore → Allocate space |
  | Network, and each network of `additional_nics` | Network → Assign network |
  | VM folder or resource pool | Virtual machine → Change Configuration → Change CPU count, Change Memory, Advanced configuration; Interaction → Power on, Power off; Edit inventory → Remove. Depending on the machine class also Extend virtual disk (`disk_size`), Modify device settings (`network` with a template), Change Settings (`firmware`), Add or remove device (`pci_devices`, `additional_nics`), Change resource (`pci_devices`), Add new disk (`additional_disks`), and vSphere Tagging → Assign or Unassign vSphere Tag (`tags`) |

  A new VM inherits permissions from both its folder and its resource pool, so the VM privileges may be granted on either.
  The problem names each missing privilege as the vSphere Client shows it, with its ID, for example `Datastore > Allocate space (Datastore.AllocateSpace)`.
  Content library privileges cannot be checked this way, as they are global permissions (see [Talos images from the Image Factory](#talos-images-from-the-image-factory)).
  When vCenter cannot answer the check, for example because the user lacks System → Read, the provider logs a warning and goes on; vCenter still enforces every privilege when the VM is built.

The check runs before anything is created, so a mismatch leaves no folder or VM behind; the provider tries again every 30 seconds.
Names are resolved the same way as during provisioning, so the check never rejects a value the provider would otherwise accept.

### Placement

`resource_pool`, `cluster` and `host` choose where the VM runs, and at least one of them must be set:

| Set | VM runs in |
| --- | --- |
| `resource_pool` | that resource pool, on any host of its cluster or standalone host |
| `cluster` | the cluster's root resource pool |
| `host` | the root resource pool of the host's cluster (or of the standalone host), on that host |
| `cluster` and `host` | the cluster's root resource pool, on that host |
| `resource_pool` and `host` | that resource pool, on that host |

Without `host`, vCenter picks the host within the cluster; this provider does not configure DRS.
A pinned VM stays on its host only as long as nothing moves it: with DRS in fully automated mode, vCenter may migrate it later.
A machine class with `host` set puts every VM of the machine set on one host, so use it for single-node setups or for hardware such as a GPU that only one host has.

With `datastore: auto`, the provider picks the datastore with the most free space among the ones that are accessible, not in maintenance mode, and mounted on a usable host of the target (or on the pinned host).
The choice is made for each VM when it is created, so the VMs of one machine set may land on different datastores.
A datastore cluster (Storage DRS) is not used as such; its member datastores are candidates like any other.

For example, to run in a cluster on the roomiest datastore, or on one host of it:

```yaml
      datacenter: "Datacenter"
      cluster: "prod"
      # host: "esx-01.example.com"
      datastore: "auto"
```

### Other options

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

### Talos images from the Image Factory

With `image_import: true`, the provider gets the Talos image from the [Image Factory](https://factory.talos.dev) that Omni uses, instead of a template you prepared.
The image has the machine's Talos version and the extensions Omni asks for (set per cluster or machine set in Omni), plus VMware Tools (`siderolabs/vmtoolsd-guest-agent`, always added) and the machine class's `initial_extensions`.
The join settings are not part of the image; the provider passes them through guestinfo as usual, so machines of all clusters share it.

```yaml
      image_import: true
      initial_extensions:
        - siderolabs/iscsi-tools
```

The provider imports each image once, as an OVF item named `talos-<version>-<image ID>-amd64` in the content library set under `imageImport.contentLibrary` in the provider config.
Later machines with the same Talos version and extensions reuse that item; the first one waits while vCenter imports the image, which takes a few minutes.

Imported images that no machine uses any more are deleted automatically, see [Cleaning up imported images](#cleaning-up-imported-images).

Before you use it:

- Create the content library (a local library on a datastore with a few GB free) and name it in the provider config.
- Give the vCenter user its content library privileges as a **global permission** (Administration → Access Control → Global Permissions) with **Propagate to children** on.
  Content libraries sit directly under the global root, so permissions set on the vCenter or a datacenter do not reach them ([Content Library Privileges](https://techdocs.broadcom.com/us/en/vmware-cis/vsphere/vsphere/8-0/vsphere-security/defined-privileges/content-library-privileges.html)).
  Without it, the provider cannot create the library item and keeps retrying.
  A custom role with Content Library → Add library item, Update files, Update library item, Download files and Delete library item (for the cleanup) is enough; the built-in "Content library administrator (sample)" role also works, but can create and delete libraries as well.
  The same global permission is needed for machine classes that use `content_library` and `library_item`.
- vCenter downloads the image itself, so it needs outbound HTTPS access to the Image Factory, for the public one `factory.talos.dev` and `assets.factory.talos.dev`.
- The provider checks the download URL first, verifying the server's certificate against its trusted CAs, and hands vCenter that certificate to accept. It follows one redirect, to the same host or its `assets.` subdomain. A private factory with its own CA works when that CA is mounted into `/etc/provider/certs/`.
- VMware Tools (`siderolabs/vmtoolsd-guest-agent`) are always part of the image, so vCenter sees the VM's IP addresses and can shut it down cleanly, as with a hand-made template; there is no need to list them.
- The Image Factory's VMware image boots BIOS; set `firmware: efi` for UEFI, see [Boot firmware](#boot-firmware).

#### Cleaning up imported images

Every hour (the first time 10 minutes after the provider starts) the provider deletes the items of the image library that it imported and that no machine of this provider uses.
A machine uses the item it was created from; the provider records its Talos version and image ID when the VM is created.
To stay on the safe side, an item is kept when:

- it was created less than a day ago, or a machine got it from the provider in the last 6 hours;
- it is still being imported;
- the provider did not create it: only items named `talos-<version>-<image ID>-amd64` with the provider's note in their description are ever deleted, so templates and other items you keep in the same library are left alone;
- the provider cannot list its machines from Omni; then nothing is deleted.

A machine upgraded to a newer Talos version in Omni keeps the item it was created from, so the old item stays until the machine is replaced.
A deleted image is imported again when a new machine needs it, which takes a few minutes.
Machines created by a release before v1.2.0 have no image recorded, so the images they came from may be deleted; that only means a re-import when such a cluster scales up.
Do not let two provider instances share one image library, as each only knows its own machines.

The vCenter user needs Content Library → Delete library item (in the same global permission); without it the provider logs a warning and keeps the item.
Set `deleteUnusedImages: false` under `imageImport` to keep every imported image.

`initial_extensions` take official extension names without a version (`siderolabs/<name>`); the Image Factory picks the version that matches the Talos release.
They apply when a machine is created. Changing them does not touch existing machines; change extensions of running machines in Omni, which upgrades them to a new image.

### Additional network adapters and disks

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

### Static IP addresses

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
- by a gateway or DNS server of the machine class, or the network and broadcast address of an IPv4 subnet.

A machine keeps its addresses for its lifetime; they return to the pool when Omni removes the machine.
When the pool is used up, the machine waits and the provider tries again every 30 seconds.

The provider writes the settings as Talos network documents: a link alias per adapter, matched by its MAC address, with the address or DHCP, plus a `ResolverConfig` for `nameservers` and `search_domains` and a `TimeSyncConfig` for `time_servers`.
They go into the config the VM boots with, so the machine can reach Omni through its static address, and into a config patch `000-network-<machine>` in Omni, so they stay once Omni applies its config.
Once one adapter has a static address, Talos stops running DHCP on the others ([Talos DHCP](https://docs.siderolabs.com/talos/v1.12/networking/configuration/dynamic)), so the provider turns DHCP on for every adapter without `static_ip`.
Without `nameservers`, Talos uses its defaults, 1.1.1.1 and 8.8.8.8, on a machine without DHCP.
`time_servers` sets the NTP servers in a `TimeSyncConfig` document. Without them Talos uses `time.cloudflare.com` and waits at boot until the time is synced, so a network without internet access needs its own time servers ([Talos TimeSyncConfig](https://docs.siderolabs.com/talos/v1.12/reference/configuration/network/timesyncconfig)).
Changing the pools affects new machines only.

### Boot firmware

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

### PCI passthrough and advanced parameters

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

### Machine class form

The form shows the fields in groups, in the order of the table above: Placement, Image, Hardware, Network and Talos.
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

### VM tracking

As soon as a VM is created, the provider stores its vCenter ID (managed object reference, such as `vm-1234`) with the machine in Omni.
Later steps and deprovisioning look the VM up by that ID and also check that its name still matches, so they never act on another VM with the same name, for example one in a different folder.
If the VM is already gone, deprovisioning treats it as deleted; if it was renamed in vCenter, the provider stops with an error rather than guess.
Machines created by a release before v1.0.2 have no stored ID and are still found by name.

## Development

Build the binary with the version from `git describe`:

```shell
make build
```

Build a local single-platform image without pushing:

```shell
make image IMAGE=omni-infra-provider-vsphere:dev
```

`make generate` regenerates the protobuf sources in `api/specs/`; it needs `protoc` installed.
The generated files are checked in, so normal builds don't need it.

## Container images and releases

Release images are published to `ghcr.io/xerxist/omni-infra-provider-vsphere` for `linux/amd64` and `linux/arm64`.
Each [GitHub release](https://github.com/xerxist/omni-infra-provider-vsphere/releases) lists the image digest; deploy `image@sha256:<digest>` rather than a mutable tag.
Verify the signed build provenance with:

```shell
gh attestation verify oci://ghcr.io/xerxist/omni-infra-provider-vsphere@sha256:<digest> --repo xerxist/omni-infra-provider-vsphere
```

[`.github/workflows/release.yml`](.github/workflows/release.yml) runs `go vet`, `go test` and `govulncheck` in the pinned builder image on every push and pull request.
Pull requests and `main` pushes then build both platforms and smoke-test the image without publishing.
Pushing a tag `vMAJOR.MINOR.PATCH[-prerelease]` that points to a commit on `main` publishes the image, attests it and creates the GitHub release:

```shell
git tag -a v1.0.0 -m v1.0.0
git push origin v1.0.0
```

[Renovate](https://docs.renovatebot.com/) ([`renovate.json`](renovate.json)) opens weekly PRs for Go modules, pinned actions, `govulncheck` and the builder/runtime image digests, after a 3-day minimum release age.

## About

This project is an independent rewrite of
[`siderolabs/omni-infra-provider-vsphere`](https://github.com/siderolabs/omni-infra-provider-vsphere).
The Go module uses the
[public repository](https://github.com/xerxist/omni-infra-provider-vsphere); release images
are published to `ghcr.io/xerxist/omni-infra-provider-vsphere`.

License: [Mozilla Public License 2.0](LICENSE).
