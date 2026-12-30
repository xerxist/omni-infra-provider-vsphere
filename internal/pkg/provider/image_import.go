// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/vmware/govmomi/vapi/library"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vim25/soap"
	"go.uber.org/zap"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/resources"
)

const (
	// imageImportRetryInterval is how often a machine waiting for its image
	// checks the import again.
	imageImportRetryInterval = 30 * time.Second
	// imageFileName is the file name the OVA gets in the library item.
	imageFileName = "vmware-amd64.ova"
	// imageProbeTimeout bounds the provider's check of the download URL. The
	// Image Factory builds an image the first time it is asked for, which can
	// take a few minutes.
	imageProbeTimeout = 10 * time.Minute
	// imageTokenTTL is how long a download URL from a factory that uses tokens
	// must stay valid, as vCenter may start the download a little later.
	imageTokenTTL = time.Hour
)

// importedSession is an import this provider started and is waiting for.
type importedSession struct {
	sessionID string
	itemName  string
}

// imageMediaSpec is the Talos image the provider imports: the VMware OVA, as a
// URL vCenter can download without extra request headers.
func imageMediaSpec() provision.MediaSpec {
	return provision.MediaSpec{
		MediaSpec: imagefactory.MediaSpec{
			Kind:         imagefactory.InstallationMediaKindDisk,
			Platform:     "vmware",
			Architecture: "amd64",
			Format:       "ova",
		},
		DownloadTokenTTL: imageTokenTTL,
		StandaloneURL:    true,
	}
}

// mediaFunc returns the Talos image a machine needs from the Image Factory.
type mediaFunc func(ctx context.Context) (imagefactory.InstallationMedia, error)

// vmToolsExtension runs VMware Tools in the guest, so vCenter sees the VM's IP
// addresses and can shut it down cleanly. Every imported image has it.
const vmToolsExtension = "siderolabs/vmtoolsd-guest-agent"

// imageExtensions returns the extensions the provider adds to an imported image:
// VMware Tools plus the machine class's initial extensions, without duplicates.
func imageExtensions(data Data) []string {
	extensions := []string{vmToolsExtension}

	for _, extension := range data.InitialExtensions {
		if !slices.Contains(extensions, extension) {
			extensions = append(extensions, extension)
		}
	}

	return extensions
}

// machineImage returns the mediaFunc for a machine: the image of its Talos
// version with the extensions Omni asks for, VMware Tools and the machine
// class's initial extensions. The connection parameters are left out, as the
// provider passes them through guestinfo, so machines of all clusters share the
// image.
func machineImage(pctx provision.Context[*resources.Machine], data Data, logger *zap.Logger) mediaFunc {
	return func(ctx context.Context) (imagefactory.InstallationMedia, error) {
		return pctx.EnsureInstallationMedia(ctx, logger, imageMediaSpec(),
			provision.WithoutConnectionParams(),
			provision.WithExtraExtensions(imageExtensions(data)...))
	}
}

// imageItemName names the library item of a Talos version and image. The image
// ID is cut to 16 hex digits, which keeps the name readable and is still unique.
func imageItemName(talosVersion, schematicID string) string {
	id := schematicID
	if len(id) > 16 {
		id = id[:16]
	}

	return fmt.Sprintf("talos-%s-%s-amd64", strings.TrimPrefix(talosVersion, "v"), id)
}

// ensureImportedImage returns the ID of the library item that holds the
// machine's Talos image in the image library, importing it first when needed,
// and the image's schematic ID.
//
// An import takes minutes, so this does not wait: it starts the import and
// returns a retry error, and a later call sees it finished. A finished item is
// reused by every machine with the same Talos version and image, until the
// image cleanup deletes it once no machine uses it (see cleanupImages).
func (p *Provisioner) ensureImportedImage(ctx context.Context, talosVersion string, media mediaFunc, logger *zap.Logger) (string, string, error) {
	if p.imageLibrary == "" {
		return "", "", errors.New("image_import is set, but the provider config has no vsphere.imageImport.contentLibrary")
	}

	image, err := media(ctx)
	if err != nil {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval, "failed to get the Talos image from the Image Factory: %w", err)
	}

	if image.SchematicID == "" {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval, "the Image Factory returned no image ID")
	}

	name := imageItemName(talosVersion, image.SchematicID)

	// One import per item at a time, also when several machines wait for it.
	p.imageMu.Lock()
	defer p.imageMu.Unlock()

	rc := rest.NewClient(p.vsphereClient.Client)
	if err = rc.Login(ctx, p.userInfo); err != nil {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval, "failed to log in to the vAPI REST endpoint: %w", err)
	}

	defer logoutREST(ctx, rc, logger)

	manager := library.NewManager(rc)

	lib, err := manager.GetLibraryByName(ctx, p.imageLibrary)
	if err != nil {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval, "failed to find the image library %q: %w", p.imageLibrary, err)
	}

	itemID, err := p.imageItem(ctx, manager, lib.ID, name, talosVersion, image.SchematicID)
	if err != nil {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval, "%w", err)
	}

	ready, lastFailure, err := p.importState(ctx, manager, itemID, name)
	if err != nil {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval, "%w", err)
	}

	if ready {
		// Recorded under imageMu, so the cleanup never deletes an item that a
		// machine is about to deploy.
		p.imageLastUsed[name] = time.Now()

		return itemID, image.SchematicID, nil
	}

	if lastFailure == "" && p.imports[itemID].sessionID != "" {
		return "", "", provision.NewRetryError(importProgress(fmt.Sprintf("Talos image %q is being imported into content library %q", name, p.imageLibrary)), imageImportRetryInterval)
	}

	source, err := p.resolveImageSource(ctx, image)
	if err != nil {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval, "Talos image %q: %w", name, err)
	}

	sessionID, err := startImport(ctx, manager, itemID, source)
	if err != nil {
		return "", "", provision.NewRetryErrorf(imageImportRetryInterval,
			"failed to start importing Talos image %q into content library %q: %w", name, p.imageLibrary, err)
	}

	p.imports[itemID] = importedSession{sessionID: sessionID, itemName: name}

	logger.Info("importing Talos image from the Image Factory",
		zap.String("library_item", name),
		zap.String("content_library", p.imageLibrary),
		zap.String("talos_version", talosVersion),
		zap.String("schematic_id", image.SchematicID),
		zap.String("image_factory", image.ImageFactoryHost),
		zap.String("previous_failure", lastFailure),
	)

	return "", "", provision.NewRetryError(importProgress(fmt.Sprintf("started importing Talos image %q into content library %q", name, p.imageLibrary)), imageImportRetryInterval)
}

func imageDescription(version, schematicID string) string {
	return fmt.Sprintf("Talos %s from the Image Factory, schematic %s; %s", version, schematicID, imageItemMarker)
}

var imageDescriptionPattern = regexp.MustCompile(`^Talos ([0-9A-Za-z.+-]+) from the Image Factory, schematic ([0-9a-f]+); ` + regexp.QuoteMeta(imageItemMarker) + `$`)

// importedSchematic identifies provider OVFs for both reuse and cleanup.
// The name must agree with the version and schematic in the description.
// imageItemName accepts versions with and without a leading v.
func importedSchematic(item library.Item) string {
	if item.Type != library.ItemTypeOVF || item.Description == nil {
		return ""
	}

	parts := imageDescriptionPattern.FindStringSubmatch(*item.Description)
	if parts == nil || item.Name != imageItemName(parts[1], parts[2]) {
		return ""
	}

	return parts[2]
}

// imageItem returns the ID of the library item for the image, creating the
// (empty) item when it does not exist.
func (p *Provisioner) imageItem(ctx context.Context, manager *library.Manager, libraryID, name, talosVersion, schematicID string) (string, error) {
	ids, err := manager.FindLibraryItems(ctx, library.FindItem{LibraryID: libraryID, Name: name})
	if err != nil {
		return "", fmt.Errorf("failed to search the image library %q: %w", p.imageLibrary, err)
	}

	switch len(ids) {
	case 1:
		item, getErr := manager.GetLibraryItem(ctx, ids[0])
		if getErr != nil {
			return "", fmt.Errorf("failed to read library item %q: %w", name, getErr)
		}

		if item.LibraryID != libraryID || item.Name != name || importedSchematic(*item) != schematicID {
			return "", fmt.Errorf("library item %q in %q conflicts with the expected provider OVF for Talos %s, schematic %s; check its type and description", name, p.imageLibrary, talosVersion, schematicID)
		}

		return ids[0], nil
	case 0:
	default:
		return "", fmt.Errorf("content library %q has %d items named %q; remove the extra ones", p.imageLibrary, len(ids), name)
	}

	// The cleanup only ever deletes items whose description has the marker.
	description := imageDescription(talosVersion, schematicID)

	id, err := manager.CreateLibraryItem(ctx, library.Item{
		LibraryID:   libraryID,
		Name:        name,
		Type:        library.ItemTypeOVF,
		Description: &description,
	})
	if err != nil {
		return "", fmt.Errorf("failed to create library item %q in content library %q: %w", name, p.imageLibrary, err)
	}

	return id, nil
}

// importState reports whether the item holds a finished image. When an import
// this provider started has failed, it returns the reason, so the caller can
// start a new one.
func (p *Provisioner) importState(ctx context.Context, manager *library.Manager, itemID, name string) (bool, string, error) {
	if tracked, ok := p.imports[itemID]; ok {
		session, err := manager.GetLibraryItemUpdateSession(ctx, tracked.sessionID)
		if err != nil && !rest.IsStatusError(err, http.StatusNotFound) {
			return false, "", fmt.Errorf("failed to check import of %q: %w", name, err)
		}

		if err != nil {
			// The session is gone, for example after vCenter cleaned it up; the
			// item's files tell whether it finished.
			delete(p.imports, itemID)
		} else {
			switch session.State {
			case "ACTIVE":
				// Update sessions expire when nobody shows interest in them.
				_ = manager.KeepAliveLibraryItemUpdateSession(ctx, tracked.sessionID) //nolint:errcheck

				return false, "", nil
			case "DONE":
				delete(p.imports, itemID)
			case "ERROR", "CANCELED", "EXPIRED":
				delete(p.imports, itemID)

				reason := session.State
				if session.ErrorMessage != nil && session.ErrorMessage.DefaultMessage != "" {
					reason = session.ErrorMessage.DefaultMessage
				}

				_ = manager.DeleteLibraryItemUpdateSession(ctx, tracked.sessionID) //nolint:errcheck

				return false, fmt.Sprintf("importing %q failed: %s", name, reason), nil
			default:
				return false, "", fmt.Errorf("unknown import state %q for %q", session.State, name)
			}
		}
	}

	files, err := manager.ListLibraryItemFiles(ctx, itemID)
	if err != nil {
		return false, "", fmt.Errorf("failed to read the files of library item %q: %w", name, err)
	}

	return len(files) > 0, "", nil
}

// startImport has vCenter download the image into the item.
func startImport(ctx context.Context, manager *library.Manager, itemID string, source imageSource) (string, error) {
	sessionID, err := manager.CreateLibraryItemUpdateSession(ctx, library.Session{LibraryItemID: itemID})
	if err != nil {
		return "", err
	}

	endpoint := &library.TransferEndpoint{URI: source.url, SSLCertificateThumbprint: source.thumbprint}

	if _, err = manager.AddLibraryItemFile(ctx, sessionID, library.UpdateFile{
		Name:           imageFileName,
		SourceType:     "PULL",
		SourceEndpoint: endpoint,
		Size:           source.size,
	}); err != nil {
		_ = manager.DeleteLibraryItemUpdateSession(ctx, sessionID) //nolint:errcheck

		return "", err
	}

	// Completing right away is what govc does for a pull: vCenter finishes the
	// session once the download is done.
	if err = manager.CompleteLibraryItemUpdateSession(ctx, sessionID); err != nil {
		_ = manager.DeleteLibraryItemUpdateSession(ctx, sessionID) //nolint:errcheck

		return "", err
	}

	return sessionID, nil
}

// imageSource is what vCenter downloads the image from.
type imageSource struct {
	url string
	// thumbprint is the certificate vCenter is to accept for the download: the
	// one the provider verified against its trusted CAs.
	thumbprint string
	size       int64
}

// resolveImageSource checks the download URL from the provider, verifying the
// server's certificate against the trusted CAs. The public Image Factory
// redirects downloads to its asset host, which has a certificate of its own, so
// one redirect to the same host or to "assets.<host>" is followed, and vCenter
// gets the final URL with that server's certificate pinned.
//
// The URL can carry a signature or token, so it is never logged or put in an
// error.
func (p *Provisioner) resolveImageSource(ctx context.Context, image imagefactory.InstallationMedia) (imageSource, error) {
	if len(image.Headers) > 0 {
		return imageSource{}, errors.New("the Image Factory needs request headers for the download, which vCenter cannot send")
	}

	start, err := url.Parse(image.URL)
	if err != nil {
		return imageSource{}, errors.New("the Image Factory returned a download URL that cannot be parsed")
	}

	if start.Scheme != "https" {
		return imageSource{}, fmt.Errorf("the download URL from %s is not HTTPS", start.Host)
	}

	probeCtx, cancel := context.WithTimeout(ctx, imageProbeTimeout)
	defer cancel()

	res, err := p.probeImage(probeCtx, start)
	if err != nil {
		return imageSource{}, err
	}

	final := start

	if isRedirect(res.StatusCode) {
		next, locErr := res.Location()
		if locErr != nil {
			return imageSource{}, fmt.Errorf("%s redirected the download without a usable location", start.Host)
		}

		if !redirectAllowed(start, next) {
			return imageSource{}, fmt.Errorf("%s redirected the download to %s, which the provider does not follow; "+
				"only HTTPS on the same host or assets.%s is", start.Host, next.Host, start.Hostname())
		}

		if res, err = p.probeImage(probeCtx, next); err != nil {
			return imageSource{}, err
		}

		if isRedirect(res.StatusCode) {
			return imageSource{}, fmt.Errorf("%s redirected the download a second time", next.Host)
		}

		final = next
	}

	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		return imageSource{}, fmt.Errorf("downloading the image from %s returned %s", final.Host, res.Status)
	}

	if res.TLS == nil || len(res.TLS.PeerCertificates) == 0 {
		return imageSource{}, fmt.Errorf("%s presented no certificate", final.Host)
	}

	return imageSource{
		url:        final.String(),
		thumbprint: soap.ThumbprintSHA1(res.TLS.PeerCertificates[0]),
		size:       imageSize(res),
	}, nil
}

// probeImage requests the first byte of the image, without following
// redirects or sending credentials.
func (p *Provisioner) probeImage(ctx context.Context, target *url.URL) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build the request to %s", target.Host)
	}

	req.Header.Set("Range", "bytes=0-0")

	res, err := p.imageHTTPClient().Do(req)
	if err != nil {
		// A url.Error repeats the URL, which may hold a signature.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return nil, fmt.Errorf("failed to reach %s: %w", target.Host, err)
	}

	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10)) //nolint:errcheck
	_ = res.Body.Close()                                         //nolint:errcheck

	return res, nil
}

// imageHTTPClient returns the client for probing download URLs. It trusts the
// system CAs plus those in SSL_CERT_DIR, and never follows redirects itself.
func (p *Provisioner) imageHTTPClient() *http.Client {
	client := &http.Client{Timeout: imageProbeTimeout}

	if p.imageClient != nil {
		copied := *p.imageClient
		client = &copied
	}

	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return client
}

// redirectAllowed reports whether the provider follows a download redirect
// from start to next: HTTPS on the same port, without credentials, to the same
// host or to its "assets." subdomain.
func redirectAllowed(start, next *url.URL) bool {
	return next.Scheme == "https" && next.User == nil && next.Port() == start.Port() &&
		(next.Hostname() == start.Hostname() || next.Hostname() == "assets."+start.Hostname())
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// imageSize reads the full size from a range response, or 0 when unknown;
// vCenter accepts an unknown size.
func imageSize(res *http.Response) int64 {
	if total, found := strings.CutPrefix(res.Header.Get("Content-Range"), "bytes 0-0/"); found {
		if size, err := strconv.ParseInt(total, 10, 64); err == nil {
			return size
		}
	}

	if res.StatusCode == http.StatusOK && res.ContentLength > 0 {
		return res.ContentLength
	}

	return 0
}
