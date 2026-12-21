# Omni Infrastructure Provider for vSphere

[![Release](https://github.com/xerxist/omni-infra-provider-vsphere/actions/workflows/release.yml/badge.svg)](https://github.com/xerxist/omni-infra-provider-vsphere/actions/workflows/release.yml)

> :warning: This is **not** an official Sidero Labs provider. It is an
> independent, community-maintained project and is not affiliated with,
> endorsed by, or supported by Sidero Labs. :warning:

Provision Talos VMs on VMware vSphere through Omni. The provider creates the VMs that
machine classes ask for through vCenter, configures and powers them on, and deletes
them when Omni releases the machines. It supports **Talos v1.12 or newer** only; see
the [Quick start](docs/quickstart.md#1-check-the-talos-version).

## Features

- **Talos VMs through Omni**: machine classes create, configure and power on Talos VMs, several at a time, and remove them when Omni releases the machine. Join settings go in through guestinfo, so images need no Omni kernel arguments.
- **[Three image sources](docs/quickstart.md#2-prepare-a-talos-image)**: clone a VM template, deploy an OVF item from a content library, or [let the provider import the Talos image from the Image Factory](docs/image-import.md) for each Talos version, with VMware Tools, the extensions Omni asks for and `initial_extensions`, and delete images no machine uses any more.
- **[Placement by resource pool, cluster or host](docs/machineclasses.md#placement)**: put a VM into a resource pool or cluster, or pin it to one ESXi host; `datastore: auto` picks the datastore with the most free space that the target hosts can reach.
- **[Machine class check](docs/machineclasses.md#machine-class-check)**: before creating a VM, every name, the placement and the vCenter user's privileges are checked against vCenter, and all problems are reported at once with the values (or privileges) that would work.
  Nothing is created until the machine class matches.
- **[Dropdowns in the Omni machine class form](docs/machineclasses.md#machine-class-form)**: datacenters, clusters, hosts, resource pools, datastores, networks, folders, templates, content libraries, storage policies, tags and PCI devices are offered as lists, refreshed from vCenter every 5 minutes.
- **[`list` command](docs/operations.md#listing-the-vcenter-inventory)**: prints everything a machine class can use, from datacenters to passthrough PCI devices.
- **[Extra network adapters and disks](docs/machineclasses.md#additional-network-adapters-and-disks)**: `additional_nics` and `additional_disks` add NICs on other networks and empty data disks, which are deleted with the VM.
- **[Static IP addresses](docs/machineclasses.md#static-ip-addresses)**: give the first and any additional network adapter a fixed address from a pool in the machine class, with gateway, DNS servers and time servers. Addresses are unique across the provider's machines, and addresses VMware Tools reports for other VMs are skipped.
- **[VM settings](docs/machineclasses.md#other-options)**: CPU, memory, disk size, [boot firmware](docs/machineclasses.md#boot-firmware), storage policy, VM folder with optional per-cluster subfolders, vCenter tags, a custom CA certificate and [vSphere advanced parameters](docs/machineclasses.md#pci-passthrough-and-advanced-parameters).
- **[PCI passthrough](docs/machineclasses.md#pci-passthrough-and-advanced-parameters)**: pass through GPUs and other devices by hardware label, device name (`A100`), vendor and device ID, or PCI address.
- **[VM tracking by vCenter ID](docs/operations.md#vm-tracking)**: each machine remembers its VM's vCenter ID, so deprovisioning never deletes a different VM that happens to have the same name.
- **[Provider health in Omni](docs/operations.md#provider-health)**: the vCenter connection is checked every 30 seconds and a failure shows on the provider in Omni.
- **[Secrets from files](docs/configuration.md#credentials)**: the Omni service account key and the vCenter password are read from mounted secret files; an inline `password` in the config file and the key in an environment variable work too.
- **[Deployment examples](docs/quickstart.md#5-run-the-provider)**: Docker Compose and Kubernetes (Kustomize) setups that run the provider as non-root, read-only and without capabilities.
- **[Builds and releases](docs/container-ci.md)**: multi-arch distroless images that run as a non-root user on GHCR, with signed build provenance, `govulncheck` in CI and Renovate for dependencies.

Run **one provider instance** per provider ID; the Kubernetes setup uses one replica
and `Recreate`. Do not let two provider instances share one image library, as each only
knows its own machines. Guest upgrades and extension changes on running machines
remain Omni's responsibility.

## Documentation

| Guide | Contents |
| --- | --- |
| [Quick start](docs/quickstart.md) | Talos image, provider config, credentials, deployment and a first machine class. |
| [Configuration](docs/configuration.md) | Config file, vCenter password, secrets, CA trust, flags and parallel provisioning. |
| [Machine classes](docs/machineclasses.md) | Provider data, the machine class check, placement, NICs and disks, static IPs, firmware, PCI passthrough and the form. |
| [Images from the Image Factory](docs/image-import.md) | Automatic image import, initial extensions and cleanup of unused images. |
| [vCenter privileges](docs/vcenter-privileges.md) | The privileges the provider's vCenter user needs, and where to grant them. |
| [Operations](docs/operations.md) | The `list` command, provider health and VM tracking. |
| [Container images and releases](docs/container-ci.md) | Verifying images, the build checks, the release workflow and local builds. |

Configuration examples are in [`deploy/examples/`](deploy/examples/). Docker Compose
uses [`.env.example`](.env.example); Kubernetes uses the Kustomize setup in
[`deploy/kubernetes/`](deploy/kubernetes/). Keep credentials out of Git.

## Scope

The provider creates its own VMs and never adopts or deletes others. It does not
configure DRS, so vCenter may move a VM pinned to a host when DRS is fully automated.
It does not create tags, tag categories, content libraries or networks, does not
change host passthrough settings, and does not remove VM folders on deprovision.
Additional disks are deleted with their VM. Secure Boot is not supported.

This project is an independent rewrite of
[`siderolabs/omni-infra-provider-vsphere`](https://github.com/siderolabs/omni-infra-provider-vsphere).
The Go module uses the
[public repository](https://github.com/xerxist/omni-infra-provider-vsphere); release images
are published to `ghcr.io/xerxist/omni-infra-provider-vsphere`.

License: [Mozilla Public License 2.0](LICENSE).
