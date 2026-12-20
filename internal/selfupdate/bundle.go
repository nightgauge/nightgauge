package selfupdate

// Where a build's files come from: a Release's assets, or the one zip of a
// staging run (#3477). Both carry the same file names, and the installer runs
// the same checksum and version checks on either.

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
)

const (
	// maxArtifactBytes bounds a staging zip: every platform's archive and VSIX.
	maxArtifactBytes = 2 << 30
	// maxArchiveEntries bounds the entries of a zip or tar.
	maxArchiveEntries = 10000
)

// assetSource reads one named file of a build.
type assetSource interface {
	read(ctx context.Context, name string) ([]byte, error)
	close()
}

// openAssets returns the build's files. For a staging build it downloads the
// zip and checks it against the API's digest first.
func (in ReleaseInstaller) openAssets(ctx context.Context, b Build) (assetSource, error) {
	if b.Artifact == nil {
		return releaseAssets{in: in, build: b}, nil
	}
	return in.openArtifact(ctx, *b.Artifact)
}

type releaseAssets struct {
	in    ReleaseInstaller
	build Build
}

func (releaseAssets) close() {}

func (a releaseAssets) read(ctx context.Context, name string) ([]byte, error) {
	u, ok := assetURL(a.build, name)
	if !ok {
		return nil, fmt.Errorf("%s has no %s asset", a.build.Tag, name)
	}
	resp, err := a.in.get(ctx, u, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAssetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	if len(data) > maxAssetBytes {
		return nil, fmt.Errorf("download %s: larger than %d bytes", name, maxAssetBytes)
	}
	return data, nil
}

type artifactAssets struct {
	file  *os.File
	files []*zip.File
}

func (a *artifactAssets) close() {
	a.file.Close()
	os.Remove(a.file.Name())
}

// read finds name by its basename, which must be unique: the zip carries
// dist/ and packages/nightgauge/ prefixes.
func (a *artifactAssets) read(_ context.Context, name string) ([]byte, error) {
	var match *zip.File
	for _, f := range a.files {
		if f.Mode().IsDir() || path.Base(f.Name) != name {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("the staging artifact has more than one %s", name)
		}
		match = f
	}
	if match == nil {
		return nil, fmt.Errorf("the staging artifact has no %s", name)
	}
	if match.UncompressedSize64 > maxAssetBytes {
		return nil, fmt.Errorf("%s in the staging artifact is larger than %d bytes", name, maxAssetBytes)
	}
	r, err := match.Open()
	if err != nil {
		return nil, fmt.Errorf("open %s in the staging artifact: %w", name, err)
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxAssetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s from the staging artifact: %w", name, err)
	}
	if len(data) > maxAssetBytes {
		return nil, fmt.Errorf("%s in the staging artifact is larger than %d bytes", name, maxAssetBytes)
	}
	return data, nil
}

func (in ReleaseInstaller) openArtifact(ctx context.Context, a Artifact) (_ assetSource, err error) {
	token, err := in.artifactToken(ctx, a)
	if err != nil {
		return nil, err
	}
	resp, err := in.get(ctx, a.URL, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	f, err := os.CreateTemp("", "nightgauge-rc-artifact-*.zip")
	if err != nil {
		return nil, err
	}
	out := &artifactAssets{file: f}
	defer func() {
		if err != nil {
			out.close()
		}
	}()

	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(resp.Body, maxArtifactBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download the staging artifact: %w", err)
	}
	if n > maxArtifactBytes {
		return nil, fmt.Errorf("the staging artifact is larger than %d bytes", int64(maxArtifactBytes))
	}
	if hex.EncodeToString(sum.Sum(nil)) != a.SHA256 {
		return nil, errors.New("staging artifact: sha256 mismatch against the digest GitHub recorded")
	}
	zr, err := zip.NewReader(f, n)
	if err != nil {
		return nil, fmt.Errorf("open the staging artifact: %w", err)
	}
	if len(zr.File) > maxArchiveEntries {
		return nil, fmt.Errorf("the staging artifact has more than %d entries", maxArchiveEntries)
	}
	for _, e := range zr.File {
		if !safeEntryName(e.Name) {
			return nil, fmt.Errorf("the staging artifact has an unsafe path %q", e.Name)
		}
		if mode := e.Mode(); !mode.IsRegular() && !mode.IsDir() {
			return nil, fmt.Errorf("the staging artifact's %q is a link or a special file", e.Name)
		}
	}
	out.files = zr.File
	return out, nil
}

func (in ReleaseInstaller) artifactToken(ctx context.Context, a Artifact) (string, error) {
	if in.Token != nil {
		if token := in.Token(ctx); token != "" {
			return token, nil
		}
	}
	return "", fmt.Errorf("a staging build cannot be downloaded without a credential, even from a public repository: %s",
		tokenNeeded(a.Source))
}

// preflightArtifact proves the credential can download the zip without
// downloading it: the API answers with a redirect to storage.
func (in ReleaseInstaller) preflightArtifact(ctx context.Context, a Artifact) error {
	token, err := in.artifactToken(ctx, a)
	if err != nil {
		return err
	}
	req, client, err := in.request(ctx, a.URL, token)
	if err != nil {
		return err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return downloadError(req.URL, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusFound, http.StatusTemporaryRedirect:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return &SourceAccessError{Source: a.Source, Status: resp.StatusCode}
	}
	return fmt.Errorf("the staging artifact cannot be downloaded: HTTP %d", resp.StatusCode)
}

// request builds a checked GET and a client that never forwards its token.
func (in ReleaseInstaller) request(ctx context.Context, rawURL, token string) (*http.Request, *http.Client, error) {
	allow := in.allowHost
	if allow == nil {
		allow = allowedHost
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, errors.New("refusing a malformed download URL")
	}
	check := func(u *url.URL) error { return checkDownloadURL(u, allow) }
	if err := check(u); err != nil {
		return nil, nil, err
	}
	client := in.HTTP
	if client == nil {
		client = &http.Client{Timeout: downloadTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, noForwardClient(client, check), nil
}

// get performs a checked download; the caller closes the body.
func (in ReleaseInstaller) get(ctx context.Context, rawURL, token string) (*http.Response, error) {
	req, client, err := in.request(ctx, rawURL, token)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, downloadError(req.URL, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download %s: HTTP %d", redactURL(req.URL), resp.StatusCode)
	}
	return resp, nil
}

// downloadError reports a transport failure without the failing hop's URL,
// whose query is a signed storage credential.
func downloadError(u *url.URL, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("download %s: %w", redactURL(u), err)
}
