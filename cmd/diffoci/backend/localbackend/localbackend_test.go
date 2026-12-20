package localbackend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"
	"go.etcd.io/bbolt"
)

type gcTest struct {
	*localBackend
	ctx context.Context
	dir string
}

func newGCTest(t *testing.T) *gcTest {
	t.Helper()
	dir := t.TempDir()
	cmd := &cobra.Command{}
	cmd.Flags().String("local-cache", dir, "")
	backend, err := New(cmd)
	if err != nil {
		t.Fatal(err)
	}
	b := backend.(*localBackend)
	var db *bbolt.DB
	if err := b.db.View(func(tx *bbolt.Tx) error {
		db = tx.DB()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return &gcTest{b, b.Context(t.Context()), dir}
}

func (g *gcTest) blob(t *testing.T, mediaType string, data []byte) ocispec.Descriptor {
	t.Helper()
	d := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
	labels := content.WithLabels(map[string]string{"test": "present"})
	if err := content.WriteBlob(g.ctx, g.contentStore, d.Digest.String(), bytes.NewReader(data), d, labels); err != nil {
		t.Fatal(err)
	}
	return d
}

func (g *gcTest) manifest(t *testing.T, config, layer ocispec.Descriptor) ocispec.Descriptor {
	t.Helper()
	data, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
		Layers:    []ocispec.Descriptor{layer},
	})
	if err != nil {
		t.Fatal(err)
	}
	return g.blob(t, ocispec.MediaTypeImageManifest, data)
}

func (g *gcTest) image(t *testing.T, name string, target ocispec.Descriptor) {
	t.Helper()
	if _, err := g.imageStore.Create(g.ctx, images.Image{Name: name, Target: target}); err != nil {
		t.Fatal(err)
	}
}

func (g *gcTest) checkReadable(t *testing.T, descriptors ...ocispec.Descriptor) {
	t.Helper()
	for _, d := range descriptors {
		data, err := content.ReadBlob(g.ctx, g.contentStore, d)
		if err != nil {
			t.Fatal(err)
		}
		if digest.FromBytes(data) != d.Digest {
			t.Errorf("unexpected contents for %s", d.Digest)
		}
		info, err := g.contentStore.Info(g.ctx, d.Digest)
		if err != nil || info.Labels["test"] != "present" {
			t.Errorf("missing label for %s (Info error %v)", d.Digest, err)
		}
	}
}

func TestMaybeGCSharedLayer(t *testing.T) {
	g := newGCTest(t)
	layer := g.blob(t, ocispec.MediaTypeImageLayer, []byte("shared"))
	first := g.blob(t, ocispec.MediaTypeImageConfig, []byte(`{"architecture":"amd64"}`))
	second := g.blob(t, ocispec.MediaTypeImageConfig, []byte(`{"architecture":"arm64"}`))
	m1 := g.manifest(t, first, layer)
	m2 := g.manifest(t, second, layer)
	g.image(t, "first", m1)
	g.image(t, "second", m2)
	g.checkReadable(t, m1, first)

	if err := g.imageStore.Delete(g.ctx, "first", images.SynchronousDelete()); err != nil {
		t.Fatal(err)
	}
	if err := g.MaybeGC(g.ctx); err != nil {
		t.Fatal(err)
	}
	for _, d := range []digest.Digest{m1.Digest, first.Digest} {
		if _, err := g.contentStore.Info(g.ctx, d); !errdefs.IsNotFound(err) {
			t.Errorf("expected blob %s to be removed, got %v", d, err)
		}
		if _, err := os.Stat(filepath.Join(g.dir, "labels", d.Algorithm().String(), d.Encoded())); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected labels for %s to be removed, got %v", d, err)
		}
	}
	g.checkReadable(t, m2, second, layer)

	if err := g.imageStore.Delete(g.ctx, "second", images.SynchronousDelete()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := g.MaybeGC(g.ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.contentStore.Walk(g.ctx, func(info content.Info) error {
			t.Errorf("unexpected remaining blob %s", info.Digest)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMaybeGCPartialIndex(t *testing.T) {
	g := newGCTest(t)
	layer := g.blob(t, ocispec.MediaTypeImageLayer, []byte("layer"))
	config := g.blob(t, ocispec.MediaTypeImageConfig, []byte(`{}`))
	manifest := g.manifest(t, config, layer)
	manifest.Platform = &ocispec.Platform{OS: "linux", Architecture: "arm64"}
	missing := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("missing"),
		Size:      7,
		Platform:  &ocispec.Platform{OS: "linux", Architecture: "amd64"},
	}
	data, err := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []ocispec.Descriptor{missing, manifest},
	})
	if err != nil {
		t.Fatal(err)
	}
	index := g.blob(t, ocispec.MediaTypeImageIndex, data)
	g.image(t, "partial", index)
	if err := g.MaybeGC(g.ctx); err != nil {
		t.Fatal(err)
	}
	g.checkReadable(t, index, manifest, config, layer)
}

func TestMaybeGCMalformedManifest(t *testing.T) {
	g := newGCTest(t)
	unrelated := g.blob(t, ocispec.MediaTypeImageLayer, []byte("unrelated"))
	manifest := g.blob(t, ocispec.MediaTypeImageManifest, []byte(`{`))
	g.image(t, "broken", manifest)
	if err := g.MaybeGC(g.ctx); err == nil {
		t.Fatal("expected malformed manifest to prevent collection")
	}
	g.checkReadable(t, unrelated, manifest)
}
