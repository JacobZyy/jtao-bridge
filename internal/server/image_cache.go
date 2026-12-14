package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"

	"github.com/JacobZyy/jtao-bridge/internal/config"
	"github.com/JacobZyy/jtao-bridge/internal/store"
)

const maxBugImageBytes = 10 << 20

var (
	unsafeBugID         = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	errUnsafeImageFile  = errors.New("expected a regular bug image file")
	errUnsupportedImage = errors.New("unsupported bug image type")
)

type cachedBugImage struct {
	*os.File
	size   int64
	mime   string
	digest []byte
}

func bugImageDir(id string) (string, error) {
	dbPath, err := config.DBPath()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(dbPath)
	for _, part := range []string{"bug-images", unsafeBugID.ReplaceAllString(id, "_")} {
		dir = filepath.Join(dir, part)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return "", errors.New("invalid bug image directory")
		}
	}
	return dir, nil
}

func (b *Bridge) openBugImage(ctx context.Context, card store.BugCard, index int, src string) (*cachedBugImage, error) {
	dir, err := bugImageDir(card.ID)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("img-%d", index)
	dest := filepath.Join(dir, name)
	source := card.ID + "\x00" + card.MeegleProjectKey + "\x00" + card.MeegleWorkItemID + "\x00" + src
	if image, err := inspectBugImage(dest, source); err == nil {
		if image.matchesDigest(dest + ".sha256") {
			return image, nil
		}
		image.Close()
	} else if errors.Is(err, errUnsafeImageFile) {
		return nil, err
	}

	// Keep partial CLI output and rejected payloads out of the published slot.
	tmp, err := os.MkdirTemp(dir, ".download-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	path := filepath.Join(tmp, name)
	if err := b.meegle.DownloadAttachment(ctx, card.MeegleProjectKey, card.MeegleWorkItemID, src, path); err != nil {
		return nil, err
	}
	image, err := inspectBugImage(path, source)
	if err != nil {
		return nil, err
	}
	if err := image.publish(dest); err != nil {
		image.Close()
		return nil, err
	}
	return image, nil
}

func (image *cachedBugImage) publish(dest string) error {
	path := image.Name()
	if err := os.WriteFile(path+".sha256", image.digest, 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".sha256", dest+".sha256"); err != nil {
		return err
	}
	return os.Rename(path, dest)
}

func inspectBugImage(path, source string) (image *cachedBugImage, err error) {
	entry, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, errUnsafeImageFile
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(entry, info) {
		// A concurrent replacement is a cache miss.
		return nil, errors.New("bug image changed while opening")
	}
	size := info.Size()
	if size <= 0 || size > maxBugImageBytes {
		return nil, errors.New("invalid bug image size")
	}
	header := make([]byte, min(size, 512))
	if _, err := file.ReadAt(header, 0); err != nil {
		return nil, err
	}
	mime := bugImageMIME(header)
	if mime == "" {
		return nil, errUnsupportedImage
	}

	// Bind the source and bytes together. A changed URL or racing pair of
	// renames is a cache miss, and signed URLs never need to be saved.
	hash := sha256.New()
	io.WriteString(hash, source+"\x00")
	if _, err := io.CopyN(hash, io.NewSectionReader(file, 0, size), size); err != nil {
		return nil, err
	}
	return &cachedBugImage{File: file, size: size, mime: mime, digest: hash.Sum(nil)}, nil
}

func (image *cachedBugImage) matchesDigest(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != sha256.Size {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && bytes.Equal(data, image.digest)
}

func bugImageMIME(header []byte) string {
	mime := http.DetectContentType(header)
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "image/bmp":
		return mime
	}
	// AVIF declares its major and compatible brands in an ISO BMFF file
	// type box. Only inspect aligned brands inside that box, skipping the version.
	if mime != "application/octet-stream" || len(header) < 16 || string(header[4:8]) != "ftyp" {
		return ""
	}
	size := binary.BigEndian.Uint32(header[:4])
	if size < 16 || size%4 != 0 || size > uint32(len(header)) {
		return ""
	}
	for offset := uint32(8); offset < size; offset += 4 {
		if offset == 12 {
			continue
		}
		switch string(header[offset : offset+4]) {
		case "avif", "avis":
			return "image/avif"
		}
	}
	return ""
}
