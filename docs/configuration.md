# Provider configuration

The provider reads a YAML config file for vCenter, and its Omni settings from flags and environment variables. A commented example is in [`deploy/examples/config.yaml`](../deploy/examples/config.yaml).

## Config file

| Field | Description |
| --- | --- |
| `vsphere.uri` | vCenter SDK URL, such as `https://vcenter.example.com/sdk` |
| `vsphere.user` | vCenter user; see [vCenter privileges](vcenter-privileges.md) |
| `vsphere.passwordFile` | File holding only the vCenter password, such as a mounted secret |
| `vsphere.password` | The vCenter password inline, instead of `passwordFile` |
| `vsphere.insecureSkipVerify` | `false`; keep certificate checks on and trust a private CA instead |
| `vsphere.imageImport.contentLibrary` | Content library for imported Talos images; see [Images from the Image Factory](image-import.md) |
| `vsphere.imageImport.deleteUnusedImages` | `true`; delete imported images no machine uses any more |

## vCenter password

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

## Credentials

The provider needs two secrets, each in a file of its own:

- the Omni service account key that Omni shows when you create the infrastructure provider, read from `OMNI_SERVICE_ACCOUNT_KEY_FILE` (or `--omni-service-account-key-file`);
- the vCenter password, read from `passwordFile` in the config.

`OMNI_SERVICE_ACCOUNT_KEY` (or `--omni-service-account-key`) with the key itself still works, but then the key shows in the container's environment, for example in `docker inspect`; set one of the two, not both.
`OMNI_ENDPOINT` (or `--omni-api-endpoint`) is the URL of your Omni instance.
`--id` must match the provider ID created in Omni (default `vsphere`).

Pin the image by the digest listed in each [release](https://github.com/xerxist/omni-infra-provider-vsphere/releases).
The image runs as UID/GID `65532:65532`, so the config and secret files must be readable by that user.
To trust a private CA for vCenter or the Image Factory instead of turning certificate checks off, put its PEM file in the directory mounted at `/etc/provider/certs/`.

## Flags and environment

| Flag | Environment | Default | Description |
| --- | --- | --- | --- |
| `--config-file` | | | The provider config file |
| `--omni-api-endpoint` | `OMNI_ENDPOINT` | | URL of your Omni instance |
| `--omni-service-account-key-file` | `OMNI_SERVICE_ACCOUNT_KEY_FILE` | | File holding the Omni service account key |
| `--omni-service-account-key` | `OMNI_SERVICE_ACCOUNT_KEY` | | The key itself; shows in the process environment, so prefer the file |
| `--id` | | `vsphere` | Provider ID; must match the one created in Omni |
| `--provider-name` | | `vsphere` | Provider name as it appears in Omni |
| `--provider-description` | | `vsphere infrastructure provider` | Provider description as it appears in Omni |
| `--insecure-skip-verify` | | `false` | Skip certificate checks towards Omni; keep it off |
| `--provision-concurrency` | | `4` | How many machines are created or removed at the same time |
| `--form-dropdowns` | | `true` | Fill the machine class form with vCenter names; see [Machine class form](machineclasses.md#machine-class-form) |
| `--form-refresh-interval` | | `5m` | How often to refresh those names; `0` reads them only at start |

The Docker Compose and Kubernetes setups set `--id`, `--provider-name` and `--provider-description` from `PROVIDER_ID`, `PROVIDER_NAME` and `PROVIDER_DESCRIPTION` in `.env` or `provider.env`.

## Machines in parallel

The provider creates and removes up to 4 machines at the same time, so scaling a cluster does not wait for one VM after another.
Set `--provision-concurrency` to change that: `1` handles one machine at a time, a higher value puts more clone and import tasks on vCenter at once.
