# Quick start

Set up the provider and create a first machine class. The other guides, listed in the [README](../README.md#documentation), describe every option.

## 1. Check the Talos version

**NOTE: This provider supports Talos v1.12 or newer only.**
It hands each VM its hostname (and the `ca_cert` trusted roots) as config documents of their own next to the join config, which Talos accepts from v1.12 on.
A cluster on an older Talos version gets no VMs: the provider reports the version as unsupported and retries after 30 seconds with increasing delays up to five minutes, so choose a newer Talos version for the cluster in Omni.

## 2. Prepare a Talos image

A machine class gets its Talos image in one of three ways: a VM template, an item in a content library, or an import from the Image Factory that the provider does itself (see [Talos images from the Image Factory](image-import.md)).
For the first two, you will need to import an OVA for the provider to clone from.
This should be generated from [https://factory.talos.dev](https://factory.talos.dev).
Select the VMware image and add the vmtoolsd system extension (and any other desired extensions).
You **should not** add in kernel args to do joining to Omni.
These will be set by the provider in the talos.config guestinfo section when creating the VM.

## 3. Write the provider config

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

Keep `insecureSkipVerify: false` and trust a private vCenter CA by mounting it (see [Credentials](configuration.md#credentials)) rather than turning certificate checks off.
A commented example is in [`deploy/examples/config.yaml`](../deploy/examples/config.yaml).

The vCenter password can also be set inline; see [Configuration](configuration.md#vcenter-password).

## 4. Provide the credentials

The provider needs two secrets, each in a file of its own:

- the Omni service account key that Omni shows when you create the infrastructure provider, read from `OMNI_SERVICE_ACCOUNT_KEY_FILE` (or `--omni-service-account-key-file`);
- the vCenter password, read from `passwordFile` in the config.

The image runs as UID/GID `65532:65532`, so the config and secret files must be readable by that user.
Pin the image by the digest listed in each [release](https://github.com/xerxist/omni-infra-provider-vsphere/releases).
[Credentials](configuration.md#credentials) covers the other ways to pass the key and how to trust a private CA.

## 5. Run the provider

### Docker Compose

[`docker-compose.yml`](../docker-compose.yml) runs a released image with a read-only filesystem, no capabilities and no privilege escalation.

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

### Kubernetes

[`deploy/kubernetes/`](../deploy/kubernetes/) is a [Kustomize](https://kubectl.docs.kubernetes.io/references/kustomize/) setup for `kubectl apply -k`: a namespace with the `restricted` Pod Security level, and one provider pod (one replica, `Recreate`) that runs as non-root with a read-only root filesystem, no capabilities and no Kubernetes API token.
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

### docker run

```bash
docker run --name omni-infra-provider-vsphere --rm -it --read-only --cap-drop=ALL --security-opt no-new-privileges:true \
  -e OMNI_ENDPOINT=https://<instance>.<region>.omni.siderolabs.io \
  -e OMNI_SERVICE_ACCOUNT_KEY_FILE=/run/secrets/omni-service-account-key \
  -v ~/omni-vsphere/config.yaml:/etc/provider/config.yaml:ro \
  -v ~/omni-vsphere/secrets:/run/secrets:ro \
  ghcr.io/xerxist/omni-infra-provider-vsphere@sha256:<digest> --config-file /etc/provider/config.yaml
```

## 6. Create a machine class and a cluster

See [`deploy/examples/`](../deploy/examples/) for a machine class and a cluster template, but generally:

- Create a machine class with `omnictl apply -f machineclass.yaml`
- Create a cluster that uses the machine class with `omnictl cluster template sync -f cluster-template.yaml`

[MachineClasses](machineclasses.md) describes every field. Before creating a VM, the provider checks the machine class against vCenter; see [Machine class check](machineclasses.md#machine-class-check).
