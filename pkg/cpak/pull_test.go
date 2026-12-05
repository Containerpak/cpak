package cpak

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	fvsrepo "github.com/fvs-lab/fvs2/repo"
	"github.com/mirkobrombin/cpak/pkg/integrity"
	"github.com/mirkobrombin/cpak/pkg/oci"
)

func TestLayerAvailableRequiresExactDirectory(t *testing.T) {
	c := newTestCpak(t)
	if err := os.MkdirAll(c.GetInStoreDir("layers", "abc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.GetInStoreDir("layers", "abc.partial-old"), 0755); err != nil {
		t.Fatal(err)
	}
	available, err := c.layerAvailable("abc")
	if err != nil || !available {
		t.Fatalf("expected exact layer directory to be available: %v", err)
	}
	available, err = c.layerAvailable("ab")
	if err != nil || available {
		t.Fatalf("partial digest must not match: available=%v err=%v", available, err)
	}
	if _, err := os.Stat(filepath.Join(c.Options.StorePath, "layers", "abc.partial-old")); err != nil {
		t.Fatal(err)
	}
}

func TestPullRefreshesLegacyLayerAndReusesVerifiedLayer(t *testing.T) {
	c := newTestCpak(t)
	content := testLayer(t, mediaOCILayerZstd, []testLayerEntry{
		{name: "usr/share/value", mode: 0644, content: []byte("registry")},
	})
	digest := fmt.Sprintf("%x", sha256.Sum256(content))
	layer := oci.Descriptor{
		Digest:    "sha256:" + digest,
		Size:      int64(len(content)),
		MediaType: mediaOCILayerZstd,
		Annotations: map[string]string{
			"io.github.containers.zstd-chunked.manifest-position": "0:1:1:1",
			"io.github.containers.zstd-chunked.manifest-checksum": "sha256:" + digest,
		},
	}
	seedFVSLayerFile(t, c, digest, "usr/share/value", []byte("legacy"))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Header.Get("Range") != "" {
			t.Error("pull requested a partial blob")
		}
		_, _ = writer.Write(content)
	}))
	defer server.Close()
	ref, err := oci.ParseReference(strings.TrimPrefix(server.URL, "http://") + "/example/app")
	if err != nil {
		t.Fatal(err)
	}
	client := &oci.Client{HTTP: server.Client()}
	layers, err := c.unpackImageLayers("test", client, ref, []oci.Descriptor{layer})
	if err != nil {
		t.Fatal(err)
	}
	layerID := integrity.VerifiedOCILayerPrefix + digest
	if len(layers) != 1 || layers[0] != layerID {
		t.Fatalf("pull did not return the verified layer: %v", layers)
	}
	if got := readFVSLayerFile(t, c, layerID, "usr/share/value"); string(got) != "registry" {
		t.Fatalf("verified layer contains %q", got)
	}
	if got := readFVSLayerFile(t, c, digest, "usr/share/value"); string(got) != "legacy" {
		t.Fatalf("existing installed layer changed to %q", got)
	}
	layers, err = c.unpackImageLayers("test", client, ref, []oci.Descriptor{layer})
	if err != nil || len(layers) != 1 || layers[0] != layerID || requests.Load() != 1 {
		t.Fatalf("verified layer was not reused: layers=%v requests=%d err=%v", layers, requests.Load(), err)
	}
}

func TestDownloadLayerDoesNotPublishOnDigestMismatch(t *testing.T) {
	c := newTestCpak(t)
	content := testLayer(t, mediaOCILayerGzip, []testLayerEntry{
		{name: "value", mode: 0644, content: []byte("registry")},
	})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write(content)
	}))
	defer server.Close()
	ref, err := oci.ParseReference(strings.TrimPrefix(server.URL, "http://") + "/example/app")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	layer := oci.Descriptor{Digest: "sha256:" + digest, Size: int64(len(content)), MediaType: mediaOCILayerGzip}
	if _, err = c.unpackImageLayers("test", &oci.Client{HTTP: server.Client()}, ref, []oci.Descriptor{layer}); err == nil ||
		!strings.Contains(err.Error(), "layer digest mismatch") {
		t.Fatalf("expected a layer digest mismatch, got %v", err)
	}
	layerID := integrity.VerifiedOCILayerPrefix + digest
	if available, err := c.fvsLayerAvailable(layerID); err != nil || available {
		t.Fatalf("unverified layer is available: %v, %v", available, err)
	}
	bindings, err := c.layerBindings()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := bindings.Lookup(layerID); err != nil || found {
		t.Fatalf("unverified layer has a binding: %v, %v", found, err)
	}
}

func TestPublishLayerAcceptsExistingLayer(t *testing.T) {
	c := newTestCpak(t)
	seedFVSLayerFile(t, c, "abc", "value", []byte("existing"))
	source, writer, err := c.beginFVSLayerSnapshot("abc", fvsrepo.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(fvsrepo.Entry{Path: "new", Kind: fvsrepo.EntryFile, Mode: 0o644, Size: 3}, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = publishFVSLayer(source, c.fvsLayerPath("abc")); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("temporary layer still exists: %v", err)
	}
}

func TestPublishLayerRejectsExistingFile(t *testing.T) {
	c := newTestCpak(t)
	target := c.fvsLayerPath("abc")
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("invalid"), 0644); err != nil {
		t.Fatal(err)
	}
	source, err := os.MkdirTemp(c.fvsLayersPath(), "abc.partial-")
	if err != nil {
		t.Fatal(err)
	}
	if err = publishFVSLayer(source, target); err == nil {
		t.Fatal("expected an existing file to reject the layer")
	}
}

func TestDownloadLayerRejectsContentBeyondDeclaredSize(t *testing.T) {
	content := []byte("oversized")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write(content)
	}))
	defer server.Close()

	cp := newTestCpak(t)
	cp.Ctx = context.Background()
	cp.Options.CachePath = t.TempDir()
	ref, err := oci.ParseReference(strings.TrimPrefix(server.URL, "http://") + "/example/app")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	descriptor := oci.Descriptor{Digest: "sha256:" + digest, Size: 4}
	err = cp.downloadLayer(&oci.Client{HTTP: server.Client()}, ref, descriptor, digest)
	if err == nil || !strings.Contains(err.Error(), "received more than 4") {
		t.Fatalf("oversized layer was accepted: %v", err)
	}
	entries, err := os.ReadDir(cp.Options.CachePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("partial layer was retained: %v", entries)
	}
}

func TestDownloadLayerStreamsWithoutCompressedCache(t *testing.T) {
	content := testLayer(t, mediaOCILayerGzip, []testLayerEntry{
		{name: "usr/share/value", typeflag: 0, mode: 0644, content: []byte("streamed")},
	})
	hash := sha256.Sum256(content)
	digest := fmt.Sprintf("%x", hash[:])
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write(content)
	}))
	defer server.Close()

	cp := newTestCpak(t)
	cp.Options.CachePath = t.TempDir()
	ref, err := oci.ParseReference(strings.TrimPrefix(server.URL, "http://") + "/example/app")
	if err != nil {
		t.Fatal(err)
	}
	descriptor := oci.Descriptor{
		Digest:    "sha256:" + digest,
		Size:      int64(len(content)),
		MediaType: mediaOCILayerGzip,
	}
	if err = cp.downloadLayer(&oci.Client{HTTP: server.Client()}, ref, descriptor, digest); err != nil {
		t.Fatal(err)
	}
	got := readFVSLayerFile(t, cp, digest, "usr/share/value")
	if string(got) != "streamed" {
		t.Fatalf("content: %q", got)
	}
	entries, err := os.ReadDir(cp.Options.CachePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("compressed cache was retained: %v", entries)
	}
}

func TestDownloadLayerResumesInterruptedBlob(t *testing.T) {
	content := testLayer(t, mediaOCILayerGzip, []testLayerEntry{
		{name: "usr/share/value", typeflag: 0, mode: 0644, content: []byte("resumed")},
	})
	hash := sha256.Sum256(content)
	digest := fmt.Sprintf("%x", hash[:])
	cut := len(content) / 2
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		if request.Header.Get("Range") == "" {
			writer.Header().Set("Content-Length", fmt.Sprint(len(content)))
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write(content[:cut])
			return
		}
		expected := fmt.Sprintf("bytes=%d-%d", cut, len(content)-1)
		if request.Header.Get("Range") != expected {
			t.Fatalf("range: %q", request.Header.Get("Range"))
		}
		writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", cut, len(content)-1, len(content)))
		writer.Header().Set("Content-Length", fmt.Sprint(len(content)-cut))
		writer.WriteHeader(http.StatusPartialContent)
		_, _ = writer.Write(content[cut:])
	}))
	defer server.Close()

	cp := newTestCpak(t)
	ref, err := oci.ParseReference(strings.TrimPrefix(server.URL, "http://") + "/example/app")
	if err != nil {
		t.Fatal(err)
	}
	descriptor := oci.Descriptor{
		Digest:    "sha256:" + digest,
		Size:      int64(len(content)),
		MediaType: mediaOCILayerGzip,
	}
	if err = cp.downloadLayer(&oci.Client{HTTP: server.Client()}, ref, descriptor, digest); err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("blob requests: %d", requests)
	}
	if got := readFVSLayerFile(t, cp, digest, "usr/share/value"); string(got) != "resumed" {
		t.Fatalf("content: %q", got)
	}
}

func TestPullUsesCredentialBoundToPackageOrigin(t *testing.T) {
	origin := "github.com/example/private"
	server, image := authenticatedRegistry(t, "user", "secret")
	defer server.Close()

	ref, err := oci.ParseReference(image)
	if err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(t.TempDir(), "auth.json")
	auth := fmt.Sprintf(`{"records":[{"origin":%q,"registry":%q,"repository":%q,"username":"user","password":"secret"}]}`, origin, ref.Registry, ref.Repository)
	if err = os.WriteFile(authPath, []byte(auth), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CPAK_REGISTRY_AUTH_FILE", authPath)

	cp := newTestCpak(t)
	cp.Ctx = context.Background()
	_, config, digest, err := cp.pull(image, "private", origin)
	if err != nil {
		t.Fatal(err)
	}
	if config == "" || !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("unexpected image result: config=%q digest=%q", config, digest)
	}
}

func TestPullDoesNotReuseCredentialForAnotherOrigin(t *testing.T) {
	origin := "github.com/example/private"
	server, image := authenticatedRegistry(t, "user", "secret")
	defer server.Close()

	ref, err := oci.ParseReference(image)
	if err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(t.TempDir(), "auth.json")
	auth := fmt.Sprintf(`{"records":[{"origin":%q,"registry":%q,"repository":%q,"username":"user","password":"secret"}]}`, origin, ref.Registry, ref.Repository)
	if err = os.WriteFile(authPath, []byte(auth), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CPAK_REGISTRY_AUTH_FILE", authPath)

	cp := newTestCpak(t)
	cp.Ctx = context.Background()
	if _, _, _, err = cp.pull(image, "private", "github.com/example/other"); err == nil {
		t.Fatal("credential was reused for another package origin")
	}
}

func authenticatedRegistry(t *testing.T, username, password string) (*httptest.Server, string) {
	t.Helper()
	config := []byte(`{"architecture":"amd64","os":"linux","config":{}}`)
	configHash := sha256.Sum256(config)
	configDigest := fmt.Sprintf("sha256:%x", configHash[:])
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, configDigest, len(config)))

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		actualUsername, actualPassword, authenticated := request.BasicAuth()
		if !authenticated || actualUsername != username || actualPassword != password {
			writer.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch request.URL.Path {
		case "/v2/example/private/manifests/latest":
			writer.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = writer.Write(manifest)
		case "/v2/example/private/blobs/" + configDigest:
			_, _ = writer.Write(config)
		default:
			http.NotFound(writer, request)
		}
	}))
	return server, strings.TrimPrefix(server.URL, "http://") + "/example/private:latest"
}
