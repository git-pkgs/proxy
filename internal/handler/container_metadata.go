package handler

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/git-pkgs/proxy/internal/records"
)

// storeContainerTagResolution records a HEAD's digest without a storage
// object. The empty storage_path distinguishes this bodiless metadata row.
func (h *ContainerHandler) storeContainerTagResolution(cacheKey, digest string) error {
	if h.proxy.DB == nil {
		return nil
	}
	return h.proxy.DB.UpsertMetadataCache(&records.MetadataEntry{
		Ecosystem:     containerManifestTagEcosystem,
		Name:          cacheKey,
		ContentDigest: digest,
		Size:          0,
		FetchedAt:     time.Now(),
	})
}

func (h *ContainerHandler) storeContainerMetadata(ctx context.Context, ecosystem, cacheKey string, body []byte, etag, link, contentType, contentDigest string, lastModified, fetchedAt time.Time) (int64, error) {
	if h.proxy.DB == nil || h.proxy.Storage == nil {
		return int64(len(body)), nil
	}

	storagePath := metadataStoragePath(ecosystem, cacheKey)
	size, _, err := h.proxy.Storage.Store(ctx, storagePath, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("storing metadata: %w", err)
	}
	err = h.proxy.DB.UpsertMetadataCache(&records.MetadataEntry{
		Ecosystem:     ecosystem,
		Name:          cacheKey,
		StoragePath:   storagePath,
		ETag:          etag,
		Link:          link,
		ContentType:   contentType,
		ContentDigest: contentDigest,
		Size:          size,
		LastModified:  lastModified,
		FetchedAt:     fetchedAt,
	})
	if err != nil {
		return 0, err
	}
	return size, nil
}

// loadContainerMetadata returns a cached metadata row and its body, or nil
// when nothing usable is cached.
func (h *ContainerHandler) loadContainerMetadata(ctx context.Context, ecosystem, cacheKey string) (*records.MetadataEntry, []byte, error) {
	if h.proxy.DB == nil || h.proxy.Storage == nil {
		return nil, nil, nil
	}
	entry, err := h.proxy.DB.GetMetadataCache(ecosystem, cacheKey)
	if err != nil || entry == nil {
		return nil, nil, err
	}
	reader, err := h.proxy.Storage.Open(ctx, entry.StoragePath)
	if err != nil {
		return nil, nil, nil
	}
	defer func() { _ = reader.Close() }()
	body, err := h.proxy.ReadMetadata(reader)
	if err != nil {
		return nil, nil, err
	}
	h.proxy.recordMetadataRead(entry)
	return entry, body, nil
}
