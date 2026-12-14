package bug

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const (
	maxTriageImages     = 4
	maxTriageImageBytes = 10 << 20
)

var triageImageExtensions = []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".avif"}

type AttachmentDownloader interface {
	DownloadAttachment(ctx context.Context, projectKey, workItemID, fileURL, destPath string) error
}

// DownloadTriageImages returns usable local paths in description order. A failed
// download consumes its slot so even an entirely broken list costs at most four calls.
func DownloadTriageImages(ctx context.Context, client AttachmentDownloader, cacheDir string, card store.BugCard, imageURLs []string) []string {
	if client == nil || cacheDir == "" || card.ID == "" || card.MeegleProjectKey == "" ||
		card.MeegleWorkItemID == "" || len(imageURLs) == 0 || ctx.Err() != nil {
		return nil
	}
	base := filepath.Join(cacheDir, "triage-images")
	dir := filepath.Join(base, unsafeWorkspaceID.ReplaceAllString(card.ID, "_"))
	if err := ensurePlainDirs(base, dir); err != nil {
		slog.WarnContext(ctx, "prepare triage image cache", "bugId", card.ID, "error", err)
		return nil
	}

	imageURLs = imageURLs[:min(len(imageURLs), maxTriageImages)]
	names := make([]string, len(imageURLs))
	sources := make(map[string]string)
	for i, raw := range imageURLs {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		ext := strings.ToLower(path.Ext(u.Path))
		if !slices.Contains(triageImageExtensions, ext) {
			ext = ".png"
		}
		names[i] = fmt.Sprintf("img-%d%s", i, ext)
		sources[names[i]] = fmt.Sprintf("%x", sha256.Sum256([]byte(card.ID+"\x00"+raw)))
	}
	if err := updateTriageSources(dir, sources); err != nil {
		slog.WarnContext(ctx, "update triage image cache", "bugId", card.ID, "error", err)
		return nil
	}

	var paths []string
	for i, name := range names {
		if ctx.Err() != nil {
			break
		}
		if name == "" {
			continue
		}
		dest := filepath.Join(dir, name)
		if !cacheTriageImage(ctx, client, card, imageURLs[i], dest) {
			// Both the URL and CLI diagnostics can contain signed query parameters.
			slog.WarnContext(ctx, "skipping triage image", "bugId", card.ID, "index", i)
			continue
		}
		paths = append(paths, dest)
	}
	return paths
}

// Index files by a digest so editing a description cannot silently reuse a
// different screenshot at the same position. Never persist signed URLs.
func updateTriageSources(dir string, sources map[string]string) error {
	index := filepath.Join(dir, ".sources.json")
	var previous map[string]string
	if info, err := os.Lstat(index); err == nil {
		if !info.Mode().IsRegular() || info.Size() > 1024 {
			return errors.New("invalid triage image index")
		}
		data, err := os.ReadFile(index)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &previous); err != nil {
			return err
		}
		if maps.Equal(previous, sources) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// Only remove names we generate, never a path supplied by the index.
	for i := range maxTriageImages {
		for _, ext := range triageImageExtensions {
			name := fmt.Sprintf("img-%d%s", i, ext)
			if key, keep := sources[name]; keep && (previous == nil || previous[name] == key) {
				continue
			}
			file := filepath.Join(dir, name)
			if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() {
				if err := os.Remove(file); err != nil {
					return err
				}
			}
		}
	}

	tmp, err := os.CreateTemp(dir, ".sources-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := errors.Join(json.NewEncoder(tmp).Encode(sources), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), index)
}

func cacheTriageImage(ctx context.Context, client AttachmentDownloader, card store.BugCard, raw, dest string) bool {
	if info, err := os.Lstat(dest); err == nil {
		if !info.Mode().IsRegular() {
			return false
		}
		if validTriageImageSize(info.Size()) {
			return true
		}
		if os.Remove(dest) != nil {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}

	// Stage the CLI's output (including any .partial file) outside the cache
	// slot until the download succeeds and its size is known.
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".download-*")
	if err != nil {
		return false
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, filepath.Base(dest))
	if err := client.DownloadAttachment(ctx, card.MeegleProjectKey, card.MeegleWorkItemID, raw, file); err != nil {
		return false
	}
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || !validTriageImageSize(info.Size()) {
		return false
	}
	return os.Rename(file, dest) == nil
}

func validTriageImageSize(size int64) bool {
	return size > 0 && size <= maxTriageImageBytes
}
