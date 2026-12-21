// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vapi/library"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vim25"
	"go.uber.org/zap/zaptest"
)

const testSchematicID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// testOVA is a minimal OVA: a tar holding an OVF descriptor. A disk is left
// out, as the simulator parses .vmdk files as real disk descriptors.
func testOVA(t *testing.T) []byte {
	t.Helper()

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)

	for name, content := range map[string]string{"talos.ovf": "<Envelope/>"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}

		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// imageServer serves an OVA over HTTPS, with redirects to test the probe.
func imageServer(t *testing.T, ova []byte) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/image/talos.ova", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "talos.ova", time.Time{}, bytes.NewReader(ova))
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/image/talos.ova?signature=SECRET", http.StatusFound)
	})
	mux.HandleFunc("/twice", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/redirect", http.StatusFound)
	})
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/image.ova", http.StatusFound)
	})
	mux.HandleFunc("/missing", http.NotFound)
	mux.HandleFunc("/image/broken.ova", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "broken.ova", time.Time{}, strings.NewReader("this is not a tar file"))
	})

	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	return srv
}

// skipOnSimulatorRace skips a test that drives content library update
// sessions under the race detector: govmomi's simulator completes a session in
// a goroutine that writes its state while a later request reads it, without a
// lock. CI runs these tests without the race detector.
func skipOnSimulatorRace(t *testing.T) {
	t.Helper()

	if raceEnabled {
		t.Skip("govmomi's simulator races on content library update sessions")
	}
}

func TestResolveImageSource(t *testing.T) {
	t.Parallel()

	ova := testOVA(t)
	srv := imageServer(t, ova)
	p := &Provisioner{imageClient: srv.Client()}

	resolve := func(path string) (imageSource, error) {
		return p.resolveImageSource(t.Context(), imagefactory.InstallationMedia{URL: srv.URL + path})
	}

	source, err := resolve("/image/talos.ova")
	if err != nil {
		t.Fatalf("direct: %v", err)
	}

	if source.url != srv.URL+"/image/talos.ova" || source.size != int64(len(ova)) || source.thumbprint == "" {
		t.Errorf("direct: got %+v, want the URL, size %d and a thumbprint", source, len(ova))
	}

	source, err = resolve("/redirect")
	if err != nil {
		t.Fatalf("same-host redirect: %v", err)
	}

	if source.url != srv.URL+"/image/talos.ova?signature=SECRET" {
		t.Errorf("same-host redirect: vCenter gets %q, want the redirect target", source.url)
	}

	for path, want := range map[string]string{
		"/away":    "which the provider does not follow",
		"/twice":   "a second time",
		"/missing": "404",
	} {
		if _, err = resolve(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want it to mention %q", path, err, want)
		}
	}

	if _, err = p.resolveImageSource(t.Context(), imagefactory.InstallationMedia{URL: "http://factory.example/image.ova"}); err == nil ||
		!strings.Contains(err.Error(), "not HTTPS") {
		t.Errorf("plain HTTP: error %v", err)
	}

	if _, err = p.resolveImageSource(t.Context(), imagefactory.InstallationMedia{
		URL: srv.URL + "/image/talos.ova", Headers: http.Header{"Authorization": {"Bearer x"}},
	}); err == nil || !strings.Contains(err.Error(), "headers") {
		t.Errorf("headers: error %v", err)
	}

	// The default client does not trust the test server's certificate, and the
	// error must not repeat the signed URL.
	untrusting := &Provisioner{}

	if _, err = untrusting.resolveImageSource(t.Context(), imagefactory.InstallationMedia{URL: srv.URL + "/image/talos.ova?token=SECRET"}); err == nil {
		t.Error("untrusted certificate accepted")
	} else if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error leaks the URL: %v", err)
	}
}

func TestRedirectAllowed(t *testing.T) {
	t.Parallel()

	start, _ := url.Parse("https://factory.talos.dev/image/x/v1.12.0/vmware-amd64.ova") //nolint:errcheck

	for target, want := range map[string]bool{
		"https://assets.factory.talos.dev/assets/abc?sig=1": true,
		"https://factory.talos.dev/other":                   true,
		"http://assets.factory.talos.dev/assets/abc":        false,
		"https://evil.example/assets/abc":                   false,
		"https://assets.factory.talos.dev:8443/assets/abc":  false,
		"https://user:pw@assets.factory.talos.dev/assets":   false,
		"https://assets.assets.factory.talos.dev/x":         false,
	} {
		next, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}

		if got := redirectAllowed(start, next); got != want {
			t.Errorf("redirectAllowed(%s) = %v, want %v", target, got, want)
		}
	}
}

func TestImageItemName(t *testing.T) {
	t.Parallel()

	if got := imageItemName("v1.12.0", testSchematicID); got != "talos-1.12.0-0123456789abcdef-amd64" {
		t.Errorf("imageItemName() = %q", got)
	}

	if got := imageItemName("1.12.0", "abc"); got != "talos-1.12.0-abc-amd64" {
		t.Errorf("imageItemName() with a short ID = %q", got)
	}
}

// TestEnsureImportedImage imports an image into a simulated content library:
// the first call starts the pull and asks for a retry, later calls find the
// finished item, and a second machine reuses it without a new import.
//
// Not parallel: govmomi's simulator races when two simulated vCenters start at
// the same time.
func TestEnsureImportedImage(t *testing.T) {
	skipOnSimulatorRace(t)

	ova := testOVA(t)
	srv := imageServer(t, ova)

	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		user := url.UserPassword("user", "pass")
		p := NewProvisioner(&govmomi.Client{Client: client, SessionManager: session.NewManager(client)}, zaptest.NewLogger(t), user)
		p.imageClient = srv.Client()

		calls := 0
		media := func(context.Context) (imagefactory.InstallationMedia, error) {
			calls++

			return imagefactory.InstallationMedia{URL: srv.URL + "/redirect", SchematicID: testSchematicID}, nil
		}

		if _, _, err := p.ensureImportedImage(ctx, "1.12.0", media, zaptest.NewLogger(t)); err == nil ||
			!strings.Contains(err.Error(), "no vsphere.imageImport.contentLibrary") {
			t.Fatalf("without an image library: %v", err)
		}

		rc := rest.NewClient(client)
		if err := rc.Login(ctx, user); err != nil {
			t.Fatal(err)
		}

		datastore, err := find.NewFinder(client).Datastore(ctx, "LocalDS_0")
		if err != nil {
			t.Fatal(err)
		}

		manager := library.NewManager(rc)

		if _, err = manager.CreateLibrary(ctx, library.Library{
			Name:    "talos-images",
			Type:    "LOCAL",
			Storage: []library.StorageBacking{{DatastoreID: datastore.Reference().Value, Type: "DATASTORE"}},
		}); err != nil {
			t.Fatal(err)
		}

		p.SetImageLibrary("talos-images")

		const want = "talos-1.12.0-0123456789abcdef-amd64"

		_, _, err = p.ensureImportedImage(ctx, "1.12.0", media, zaptest.NewLogger(t))
		if err == nil || !strings.Contains(err.Error(), "started importing") {
			t.Fatalf("first call = %v, want a retry error for the started import", err)
		}

		var itemID string

		for range 50 {
			if itemID, _, err = p.ensureImportedImage(ctx, "1.12.0", media, zaptest.NewLogger(t)); err == nil {
				break
			}

			if !strings.Contains(err.Error(), "being imported") {
				t.Fatalf("while importing: %v", err)
			}

			time.Sleep(100 * time.Millisecond)
		}

		if err != nil {
			t.Fatal(err)
		}

		lib, err := manager.GetLibraryByName(ctx, "talos-images")
		if err != nil {
			t.Fatal(err)
		}

		ids, err := manager.FindLibraryItems(ctx, library.FindItem{LibraryID: lib.ID, Name: want})
		if err != nil || len(ids) != 1 || ids[0] != itemID {
			t.Fatalf("library items named %q: %v, %v", want, ids, err)
		}

		files, err := manager.ListLibraryItemFiles(ctx, ids[0])
		if err != nil || len(files) == 0 {
			t.Fatalf("files of the imported item: %v, %v", files, err)
		}

		// A second machine with the same image reuses the item at once.
		if reused, _, reuseErr := freshProvisioner(p, "talos-images").ensureImportedImage(ctx, "v1.12.0", media, zaptest.NewLogger(t)); reuseErr != nil || reused != itemID {
			t.Fatalf("reuse = %q, %v", reused, reuseErr)
		}

		// A matching short name must not authorize use of another schematic.
		if _, err = p.imageItem(ctx, manager, lib.ID, want, "1.12.0", testSchematicID[:16]+"ffff"); err == nil || !strings.Contains(err.Error(), "conflicts") {
			t.Fatalf("mismatched full schematic ID: %v", err)
		}

		for _, tc := range []struct{ version, kind, description string }{
			{"1.12.1", library.ItemTypeOVF, "uploaded by hand"},
			{"1.12.2", "iso", imageDescription("1.12.2", testSchematicID)},
			{"1.12.3", library.ItemTypeOVF, imageDescription("1.12.4", testSchematicID)},
		} {
			name := imageItemName(tc.version, testSchematicID)
			if _, err = manager.CreateLibraryItem(ctx, library.Item{LibraryID: lib.ID, Name: name, Type: tc.kind, Description: &tc.description}); err != nil {
				t.Fatal(err)
			}
			if _, err = p.imageItem(ctx, manager, lib.ID, name, tc.version, testSchematicID); err == nil || !strings.Contains(err.Error(), "conflicts") {
				t.Fatalf("expected metadata conflict for %q, got %v", name, err)
			}
		}

		if calls < 3 {
			t.Errorf("media asked %d times", calls)
		}
	})
}

// TestEnsureImportedImageRetriesFailedImport checks that an import vCenter
// gives up on is noticed and started again, with the reason in the log.
//
// Not parallel: see TestEnsureImportedImage.
func TestEnsureImportedImageRetriesFailedImport(t *testing.T) {
	skipOnSimulatorRace(t)

	srv := imageServer(t, testOVA(t))

	simulator.Test(func(ctx context.Context, client *vim25.Client) {
		user := url.UserPassword("user", "pass")
		p := NewProvisioner(&govmomi.Client{Client: client, SessionManager: session.NewManager(client)}, zaptest.NewLogger(t), user)
		p.imageClient = srv.Client()

		rc := rest.NewClient(client)
		if err := rc.Login(ctx, user); err != nil {
			t.Fatal(err)
		}

		datastore, err := find.NewFinder(client).Datastore(ctx, "LocalDS_0")
		if err != nil {
			t.Fatal(err)
		}

		if _, err = library.NewManager(rc).CreateLibrary(ctx, library.Library{
			Name:    "talos-images",
			Type:    "LOCAL",
			Storage: []library.StorageBacking{{DatastoreID: datastore.Reference().Value, Type: "DATASTORE"}},
		}); err != nil {
			t.Fatal(err)
		}

		p.SetImageLibrary("talos-images")

		media := func(context.Context) (imagefactory.InstallationMedia, error) {
			return imagefactory.InstallationMedia{URL: srv.URL + "/image/broken.ova", SchematicID: testSchematicID}, nil
		}

		if _, _, err = p.ensureImportedImage(ctx, "1.12.0", media, zaptest.NewLogger(t)); err == nil || !strings.Contains(err.Error(), "started importing") {
			t.Fatalf("first call = %v", err)
		}

		restarted := false

		for range 50 {
			_, _, err = p.ensureImportedImage(ctx, "1.12.0", media, zaptest.NewLogger(t))
			if err == nil {
				t.Fatal("a broken image was reported as imported")
			}

			if strings.Contains(err.Error(), "started importing") {
				restarted = true

				break
			}

			time.Sleep(100 * time.Millisecond)
		}

		if !restarted {
			t.Fatalf("the failed import was not started again; last error: %v", err)
		}
	})
}

// freshProvisioner returns a fresh provisioner on p's vCenter, with no
// imports in progress, as after a provider restart.
func freshProvisioner(p *Provisioner, library string) *Provisioner {
	fresh := NewProvisioner(p.vsphereClient, p.logger, p.userInfo)
	fresh.SetImageLibrary(library)
	fresh.imageClient = p.imageClient

	return fresh
}
