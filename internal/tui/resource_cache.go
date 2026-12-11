package tui

import (
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/privatefs"
	"github.com/zigai/sesh/internal/tui/providers"
)

const maxResourceCacheBytes = 4 * 1024 * 1024

type resourceCacheFile struct {
	Version int                      `json:"version"`
	Sample  providers.ResourceSample `json:"sample"`
}

func resourceCachePath() string {
	return filepath.Join(config.GetXDGPaths().CacheHome, "sesh", "resource-sample.json")
}

func readResourceCache(path string) providers.ResourceSample {
	var empty providers.ResourceSample

	dir, name, err := privatefs.OpenParent(path, false)
	if err != nil {
		return empty
	}

	data, readErr := dir.Read(name, maxResourceCacheBytes)
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return empty
	}

	var cache resourceCacheFile
	if err := json.Unmarshal(data, &cache); err != nil || cache.Version != 1 {
		return empty
	}

	return cache.Sample
}

func writeResourceCache(path string, sample providers.ResourceSample) error {
	data, err := json.Marshal(resourceCacheFile{Version: 1, Sample: sample})
	if err != nil {
		return oops.In("tui").Code("resource_cache_failed").With("operation", "encode").Wrap(err)
	}

	if len(data) > maxResourceCacheBytes {
		return nil
	}

	dir, err := privatefs.Ensure(filepath.Dir(path))
	if err != nil {
		return oops.In("tui").
			Code("resource_cache_failed").
			With("operation", "create_directory").
			Wrap(err)
	}

	writeErr := dir.ReplaceUnsynced(filepath.Base(path), data)
	if err := errors.Join(writeErr, dir.Close()); err != nil {
		return oops.In("tui").Code("resource_cache_failed").With("operation", "save").Wrap(err)
	}

	return nil
}
