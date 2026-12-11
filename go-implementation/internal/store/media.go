package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// MaxImageSize is the largest accepted image upload (10 MB).
const MaxImageSize = 10 << 20

// AllowedImageExt is the extension whitelist (no SVG: it can carry script).
var AllowedImageExt = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".bmp": true, ".gif": true, ".tif": true, ".tiff": true, ".webp": true,
}

var formatExt = map[string]string{"jpeg": ".jpg", "png": ".png", "gif": ".gif", "bmp": ".bmp", "tiff": ".tif", "webp": ".webp"}

// Image upload errors (shown to the user).
var (
	ErrImageTooLarge   = errors.New("Image must be smaller than 10.0 MB.")
	ErrImageType       = errors.New("Unsupported image type.")
	ErrImageNotAnImage = errors.New("Upload a valid image. The file you uploaded was either not an image or a corrupted image.")
)

// Media stores uploaded images on disk under Dir. Files are never served
// directly; the web layer serves them only to logged-in users.
type Media struct {
	Dir string
}

// ValidateImage checks size, extension and real image content. It returns
// the extension to store the file with.
func ValidateImage(filename string, data []byte) (string, error) {
	if len(data) > MaxImageSize {
		return "", ErrImageTooLarge
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if !AllowedImageExt[ext] {
		return "", ErrImageType
	}
	if _, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
		return "", ErrImageNotAnImage
	}
	return ext, nil
}

// DetectImageExt returns the extension for image bytes, or "" if they are not
// a supported image.
func DetectImageExt(data []byte) string {
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return ""
	}
	return formatExt[format]
}

// Save writes data under eds_images/<kind>/<random><ext> and returns the
// relative path. Random names mean uploads cannot overwrite each other or
// choose their own path.
func (m *Media) Save(kind, ext string, data []byte) (string, error) {
	if kind != "vhx" && kind != "eds" {
		return "", fmt.Errorf("bad image kind %q", kind)
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	rel := filepath.ToSlash(filepath.Join("eds_images", kind, hex.EncodeToString(b)+ext))
	full := m.path(rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		return "", err
	}
	if err := os.WriteFile(full, data, 0o640); err != nil {
		return "", err
	}
	return rel, nil
}

func (m *Media) path(rel string) string {
	return filepath.Join(m.Dir, filepath.FromSlash(rel))
}

// Open opens a stored image. rel always comes from the database, but it is
// still checked to stay inside the media directory.
func (m *Media) Open(rel string) (*os.File, error) {
	if rel == "" || strings.Contains(rel, "..") || filepath.IsAbs(rel) {
		return nil, os.ErrNotExist
	}
	return os.Open(m.path(rel))
}

// Delete removes stored images, ignoring empty names and missing files.
func (m *Media) Delete(rels ...string) {
	for _, rel := range rels {
		if rel == "" || strings.Contains(rel, "..") {
			continue
		}
		os.Remove(m.path(rel))
	}
}

// ReadAllLimited reads at most limit+1 bytes so oversize input is detected
// without loading everything.
func ReadAllLimited(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit+1))
}
