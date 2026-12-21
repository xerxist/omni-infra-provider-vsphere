# vCenter privileges

Use a dedicated vCenter user for the provider, with a custom role that holds only the privileges below, assigned on the objects the provider uses rather than on the whole vCenter.
Before creating a VM, the [machine class check](machineclasses.md#machine-class-check) verifies these privileges and names each missing one.

## Building VMs

The provider's vCenter user must hold the privileges it needs to build the VM, on the objects it uses:

| Object | Privileges |
| --- | --- |
| VM folder | Virtual machine → Edit inventory → Create from existing (template), or Create new and vApp → Import (content library and `image_import`); Folder → Create folder with `cluster_folder` |
| Resource pool | Resource → Assign virtual machine to resource pool; vApp → Import for content library and `image_import` |
| Template | Virtual machine → Provisioning → Deploy template, or Clone virtual machine when the source is a plain VM |
| Datastore | Datastore → Allocate space |
| Network, and each network of `additional_nics` | Network → Assign network |
| VM folder or resource pool | Virtual machine → Change Configuration → Change CPU count, Change Memory, Advanced configuration; Interaction → Power on, Power off; Edit inventory → Remove. Depending on the machine class also Extend virtual disk (`disk_size`), Modify device settings (`network` with a template), Change Settings (`firmware`), Add or remove device (`pci_devices`, `additional_nics`), Change resource (`pci_devices`), Add new disk (`additional_disks`), and vSphere Tagging → Assign or Unassign vSphere Tag (`tags`) |

A new VM inherits permissions from both its folder and its resource pool, so the VM privileges may be granted on either.
The machine class check names each missing privilege as the vSphere Client shows it, with its ID, for example `Datastore > Allocate space (Datastore.AllocateSpace)`.

## Content libraries

Content library privileges are global permissions, so the machine class check cannot verify them.
Machine classes with `content_library` and `library_item`, or with `image_import`, need them; see [Talos images from the Image Factory](image-import.md) for the privileges and how to grant them.

## VM folders per cluster

The vCenter user needs Folder → Create folder on the parent folder (`folder`, or the datacenter VM folder); assign it there rather than on the whole vCenter.
Without it, creating the VM fails with "Permission to perform this operation was denied" and the provider keeps retrying.
A folder that already exists is used as it is, so creating the folders by hand also works without that privilege.

## Reading the inventory

`provider list`, the provider health check and the dropdowns in the machine class form only read vCenter.
Tags and content libraries are read through the vAPI and storage policies through the SPBM service; when the user may not read them, `list` reports them under `Warnings` and the form keeps those fields free text.
