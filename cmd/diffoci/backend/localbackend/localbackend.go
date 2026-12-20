package localbackend

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/transfer"
	transferlocal "github.com/containerd/containerd/v2/core/transfer/local"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/reproducible-containers/diffoci/cmd/diffoci/backend"
	"github.com/reproducible-containers/diffoci/pkg/envutil"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.etcd.io/bbolt"
)

const Name = "local"

func AddFlags(flags *pflag.FlagSet) {
	flags.String("local-cache", envutil.String("DIFFOCI_LOCAL_CACHE", defaultLocalCache()),
		"local cache [$DIFFOCI_LOCAL_CACHE]")
}

func defaultLocalCache() string {
	if os.Geteuid() != 0 {
		ucd, err := os.UserCacheDir()
		if err != nil || ucd == "" {
			log.L.WithError(err).Warn("failed to get user cache dir")
		} else {
			return filepath.Join(ucd, "diffoci")
		}
	}
	return "/var/cache/diffoci"
}

func New(cmd *cobra.Command) (backend.Backend, error) {
	flags := cmd.Flags()
	dir, err := flags.GetString("local-cache")
	if err != nil {
		return nil, err
	}
	labelsDir := filepath.Join(dir, "labels")
	for _, f := range []string{dir, labelsDir} {
		if err := os.MkdirAll(f, 0700); err != nil {
			return nil, err
		}
	}
	b := &localBackend{
		ns:     "diffoci",
		labels: &labelStore{dir: labelsDir},
	}
	b.contentStore, err = contentlocal.NewLabeledStore(dir, b.labels)
	if err != nil {
		return nil, err
	}
	dbRaw, err := bbolt.Open(filepath.Join(dir, "diffoci.db"), 0644, nil)
	if err != nil {
		return nil, err
	}
	b.db = metadata.NewDB(dbRaw, b.contentStore, nil)
	b.imageStore = metadata.NewImageStore(b.db)
	lm := metadata.NewLeaseManager(b.db)
	b.transferrer = transferlocal.NewTransferService(
		b.contentStore,
		b.imageStore,
		transferlocal.TransferConfig{
			Leases: lm,
		},
	)
	return b, nil
}

type localBackend struct {
	ns           string
	db           *metadata.DB
	labels       *labelStore
	contentStore content.Store
	imageStore   images.Store
	transferrer  transfer.Transferrer
}

func (b *localBackend) Info() backend.Info {
	return backend.Info{
		Name: Name,
	}
}

func (b *localBackend) Context(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, b.ns)
}

func (b *localBackend) ContentStore() content.Store {
	return b.contentStore
}

func (b *localBackend) ImageService() images.Store {
	return b.imageStore
}

func (b *localBackend) Transfer(ctx context.Context, source interface{}, destination interface{}, opts ...transfer.Opt) error {
	return b.transferrer.Transfer(ctx, source, destination, opts...)
}

func (b *localBackend) MaybeGC(ctx context.Context) error {
	// Transfers write directly to the filesystem store, so metadata GC alone
	// cannot reclaim blobs. The open Bolt database serializes local commands.
	ctx = b.Context(ctx)
	remaining, err := b.imageStore.List(ctx)
	if err != nil {
		return err
	}
	reachable := make(map[digest.Digest]bool)
	mark := images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if reachable[desc.Digest] {
			return nil, nil
		}
		reachable[desc.Digest] = true
		children, err := images.Children(ctx, b.contentStore, desc)
		if errdefs.IsNotFound(err) {
			// An index can reference platforms that were never downloaded.
			return nil, nil
		}
		return children, err
	})
	for _, image := range remaining {
		if err := images.Walk(ctx, mark, image.Target); err != nil {
			return err
		}
	}

	var unused []digest.Digest
	if err := b.contentStore.Walk(ctx, func(info content.Info) error {
		if !reachable[info.Digest] {
			unused = append(unused, info.Digest)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, d := range unused {
		if err := b.contentStore.Delete(ctx, d); err != nil {
			return err
		}
		if err := b.labels.Set(d, nil); err != nil {
			return err
		}
	}
	_, err = b.db.GarbageCollect(ctx)
	return err
}

type labelStore struct {
	dir string
	mu  sync.RWMutex
}

func (ls *labelStore) filepath(d digest.Digest) string {
	return filepath.Join(ls.dir, filepath.Clean(d.Algorithm().String()), filepath.Clean(d.Encoded()))
}

// TODO: flock
func (ls *labelStore) Get(d digest.Digest) (map[string]string, error) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	return ls.getUnlocked(d)
}

func (ls *labelStore) getUnlocked(d digest.Digest) (map[string]string, error) {
	f := ls.filepath(d)
	b, err := os.ReadFile(f)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// TODO: flock
func (ls *labelStore) Set(d digest.Digest, m map[string]string) error {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.setUnlocked(d, m)
}

func (ls *labelStore) setUnlocked(d digest.Digest, m map[string]string) error {
	f := ls.filepath(d)
	if len(m) == 0 {
		return os.RemoveAll(f)
	}
	dir := filepath.Dir(f)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(f, b, 0600)
}

// TODO: flock
func (ls *labelStore) Update(d digest.Digest, m map[string]string) (map[string]string, error) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	mm, err := ls.getUnlocked(d)
	if err != nil {
		return nil, err
	}
	if mm == nil {
		mm = make(map[string]string)
	}
	for k, v := range m {
		if k == "" {
			delete(mm, k)
		} else {
			mm[k] = v
		}
	}
	return mm, ls.setUnlocked(d, mm)
}
