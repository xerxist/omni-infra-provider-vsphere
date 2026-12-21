# Operations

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

## Provider health

Every 30 seconds the provider checks that its vCenter session is alive, logging in again if it has ended, and reads the datacenters at the top of the inventory.
A failure shows as an error on the provider in Omni and clears after the next successful check; each check gives up after 15 seconds.
The error in Omni is a short reason (unreachable, login rejected, permission missing, no datacenters visible, timeout); the full error is in the provider log.

The check only reads, so it does not prove that the vCenter user may clone, reconfigure or delete VMs, or that a datastore has room.

## VM tracking

The provider sets the VM's Notes field (annotation) to `Omni vSphere provider: <provider ID> / <machine request ID>` when cloning a template or deploying an OVF.
It saves the VM's vCenter ID (managed object reference, such as `vm-1234`) and name together in Omni.

- Once the ID is recorded, creation retries, later steps and deprovisioning look up that ID and check the VM name. Moving the VM to a different folder preserves this association.
- If the recorded VM disappears, creation retries stop with an error and deprovisioning treats it as removed. A renamed VM also causes an error. The provider never switches to another VM at the original path.
- If vCenter created the VM but the provider lost the reply before recording its ID, recovery by name requires the matching annotation. Leave Notes intact during provisioning. If the marker conflicts, check the VM and request in vCenter and Omni before resolving the name conflict.
- Legacy machines with a recorded name but no ID can still be deprovisioned by name without a marker. A conflicting provider marker blocks removal.
