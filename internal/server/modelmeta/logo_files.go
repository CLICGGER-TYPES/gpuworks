package modelmeta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LogoTemporaryPrefix names the writer's temporary files in the logo
// directory. A crash can leave one behind; no model refers to it.
const LogoTemporaryPrefix = ".logo-"

// maxLogoBytes is the largest logo file that is served.
const maxLogoBytes = 2 << 20

// logoExtensions are the accepted image types, each with the extension its
// files are named with.
var logoExtensions = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif"}

// ErrNoLogo is a model without a logo this server can serve, whatever the
// reason: none is recorded, its name is no plain file name, or its file is
// missing, too large or of another type.
var ErrNoLogo = errors.New("the model has no logo")

// LogoFiles is the model logos kept as files in one directory, each named by
// its content (<SHA-256>.<extension>) and referred to by that name from the
// model's row. The row is the caller's: a logo is stored, and indexed for the
// other control-plane members, before its name is handed out to be recorded.
type LogoFiles struct {
	// Dir holds the files. Blank: this server keeps no logos.
	Dir string
	// Keep indexes a stored file among the cluster's material copies, and
	// Fetch brings a missing one to path from another member (ADR 0148
	// decision 5). Nil on a single server.
	Keep  func(ctx context.Context, digest, path string, size int64) error
	Fetch func(ctx context.Context, digest, path string) error
	// Digest is the SHA-256 a content-named file carries in its name, false
	// for any other name. The store owns the rule, and imports this package.
	Digest func(name string) (string, bool)
	// Transport is what Download sends through, asked for once the address
	// is known to be one. It must hold the server's outbound policy: the
	// address is whatever the model's source named.
	Transport func() http.RoundTripper
	// Log may be nil.
	Log *slog.Logger
}

// SaveUpload stores the logo of a base64 data URL and answers its name, empty
// when it is not an accepted image or could not be stored and indexed. The
// type is told from the bytes, not from what the URL declares.
func (f LogoFiles) SaveUpload(ctx context.Context, dataURL string) string {
	if strings.TrimSpace(f.Dir) == "" {
		return ""
	}
	prefix, encoded, ok := strings.Cut(dataURL, ",")
	if !ok || !strings.HasSuffix(strings.ToLower(prefix), ";base64") || len(encoded) > 3<<20 {
		return ""
	}
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(body) == 0 || len(body) > maxLogoBytes {
		return ""
	}
	return f.save(ctx, body, http.DetectContentType(body))
}

// Download stores the logo a model's source serves at rawURL and answers its
// name, empty when there is none: the address is not an HTTP one, the source
// does not serve an accepted image there, or it could not be stored and
// indexed. The type is the one the source declares, told from the bytes when
// it declares none.
func (f LogoFiles) Download(ctx context.Context, rawURL string) string {
	if strings.TrimSpace(rawURL) == "" || strings.TrimSpace(f.Dir) == "" {
		return ""
	}
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return ""
	}
	client := &http.Client{Transport: f.Transport(), Timeout: 10 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many logo redirects")
		}
		if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
			return fmt.Errorf("unsupported logo redirect scheme")
		}
		return nil
	}}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLogoBytes))
	if err != nil || len(body) == 0 || len(body) >= maxLogoBytes {
		return ""
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = http.DetectContentType(body)
	}
	return f.save(ctx, body, contentType)
}

// save stores and indexes a logo and answers its name, empty when its type is
// not accepted or either step failed.
func (f LogoFiles) save(ctx context.Context, body []byte, contentType string) string {
	ext := logoExtensions[contentType]
	if ext == "" {
		return ""
	}
	name, err := storeLogo(f.Dir, body, ext)
	if err != nil {
		return ""
	}
	if err := f.index(ctx, name, int64(len(body))); err != nil {
		return ""
	}
	return name
}

// index hands a stored logo to Keep, so that the other members can get the
// file before a row names it.
func (f LogoFiles) index(ctx context.Context, name string, size int64) error {
	if f.Keep == nil {
		return nil
	}
	if size <= 0 {
		return errors.New("model logo size must be positive")
	}
	digest, ok := f.Digest(name)
	if !ok {
		return fmt.Errorf("model logo name %q carries no digest", name)
	}
	if err := f.Keep(ctx, digest, filepath.Join(f.Dir, name), size); err != nil {
		if f.Log != nil {
			f.Log.WarnContext(ctx, "model logo could not be indexed in canonical material copies", "logo", name, "err", err)
		}
		return err
	}
	return nil
}

// Open opens the logo that recorded names, the name in the model's row, and
// answers it with its content type; the caller closes it. recorded is not
// asked when this server keeps no logos, and its failure is a model without a
// logo. A missing file is fetched first when its name carries a digest.
//
// It is ErrNoLogo when there is nothing to serve; any other error is Fetch's
// own.
func (f LogoFiles) Open(ctx context.Context, recorded func() (string, error)) (*os.File, string, error) {
	if strings.TrimSpace(f.Dir) == "" {
		return nil, "", ErrNoLogo
	}
	logoPath, err := recorded()
	if err != nil || logoPath == "" {
		return nil, "", ErrNoLogo
	}
	name := filepath.Base(logoPath)
	if name != logoPath || name == "." || name == ".." {
		return nil, "", ErrNoLogo
	}
	target := filepath.Join(f.Dir, name)
	file, err := os.Open(target)
	if err != nil && errors.Is(err, os.ErrNotExist) && f.Fetch != nil {
		if digest, ok := f.Digest(name); ok {
			if fetchErr := f.Fetch(ctx, digest, target); fetchErr != nil {
				return nil, "", fetchErr
			}
			file, err = os.Open(target)
		}
	}
	if err != nil {
		return nil, "", ErrNoLogo
	}
	contentType := logoContentType(name)
	if stat, err := file.Stat(); err != nil || stat.Size() > maxLogoBytes || contentType == "" {
		file.Close()
		return nil, "", ErrNoLogo
	}
	return file, contentType, nil
}

// logoContentType is the image type a file name's extension stands for, empty
// for any other.
func logoContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	for contentType, accepted := range logoExtensions {
		if ext == accepted {
			return contentType
		}
	}
	return ""
}

// IsLogoTemporary reports a name the writer gives its temporary files: the
// prefix and the digits os.CreateTemp appends.
func IsLogoTemporary(name string) bool {
	suffix, ok := strings.CutPrefix(name, LogoTemporaryPrefix)
	return ok && suffix != "" && strings.Trim(suffix, "0123456789") == ""
}

// RemoveStrayLogoTemporaries removes the temporary files a crashed writer
// left in dir. Run it before any writer starts; it removes regular files with
// a temporary name only.
func RemoveStrayLogoTemporaries(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.Type().IsRegular() && IsLogoTemporary(entry.Name()) {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// storeLogo makes logo bytes durable under their content digest before a
// model row may reference the returned name. A referenced name therefore never
// gets other bytes: a control-plane cluster treats it as immutable published
// material once a member has published it (ADR 0095).
func storeLogo(dir string, body []byte, ext string) (string, error) {
	name := fmt.Sprintf("%x%s", sha256.Sum256(body), ext)
	final := filepath.Join(dir, name)
	if existing, err := os.ReadFile(final); err == nil && bytes.Equal(existing, body) {
		return name, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	temporary, err := os.CreateTemp(dir, LogoTemporaryPrefix+"*")
	if err != nil {
		return "", err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(body); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Chmod(0o644); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", err
	}
	// Publish without replacing: a concurrent writer of the same bytes may
	// have linked the name first. Only other bytes at the name are replaced.
	// If that name was already published, replacing them changes published
	// material, and the cluster members close on it by design (ADR 0095,
	// decision 3); a name holding the wrong bytes is broken either way.
	if err := os.Link(temporary.Name(), final); errors.Is(err, os.ErrExist) {
		if existing, readErr := os.ReadFile(final); readErr != nil || !bytes.Equal(existing, body) {
			if err := os.Rename(temporary.Name(), final); err != nil {
				return "", err
			}
		}
	} else if err != nil {
		return "", err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
		return "", err
	}
	return name, nil
}
