# Talos images from the Image Factory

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

Before reusing an item, the provider checks the OVF type, name, provider marker, Talos version and full schematic ID in its description. It deploys the validated item by ID.
If another item has the expected name but conflicting metadata, the provider reports the conflict. Check the item in vCenter and rename it if it belongs to another purpose. Keep the provider-generated descriptions intact.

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
- The Image Factory's VMware image boots BIOS; set `firmware: efi` for UEFI, see [Boot firmware](machineclasses.md#boot-firmware).

## Cleaning up imported images

Every hour (the first time 10 minutes after the provider starts) the provider deletes the items of the image library that it imported and that no machine of this provider uses.
A machine uses the item it was created from; the provider records its Talos version and image ID when the VM is created.
To stay on the safe side, an item is kept when:

- it was created less than a day ago, or a machine got it from the provider in the last 6 hours;
- its tracked import is active or vCenter cannot confirm the session status. Cleanup checks tracked sessions even after a machine request is cancelled, so finished and expired sessions no longer protect unused items;
- the provider did not create it: only OVF items whose names match the version and schematic in the provider-generated description are ever deleted, so templates and other items you keep in the same library are left alone;
- the provider cannot list its machines from Omni; then nothing is deleted.

A machine upgraded to a newer Talos version in Omni keeps the item it was created from, so the old item stays until the machine is replaced.
A deleted image is imported again when a new machine needs it, which takes a few minutes.
Machines created by a release before v1.2.0 have no image recorded, so the images they came from may be deleted; that only means a re-import when such a cluster scales up.
Do not let two provider instances share one image library, as each only knows its own machines.

The vCenter user needs Content Library → Delete library item (in the same global permission); without it the provider logs a warning and keeps the item.
Set `deleteUnusedImages: false` under `imageImport` to keep every imported image.

`initial_extensions` take official extension names without a version (`siderolabs/<name>`); the Image Factory picks the version that matches the Talos release.
They apply when a machine is created. Changing them does not touch existing machines; change extensions of running machines in Omni, which upgrades them to a new image.
