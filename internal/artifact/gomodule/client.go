package gomodule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/rahoney/heliopause/internal/artifact/publichttp"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
)

// Client acquires only exact canonical public proxy URLs, without ambient
// credentials, proxies, redirects, VCS fallback or a user's module cache.
type Client struct {
	intakeRoot string
	http       *http.Client
}

func NewPublicClient(intakeRoot string) (*Client, error) {
	if !filepath.IsAbs(intakeRoot) || filepath.Clean(intakeRoot) != intakeRoot || intakeRoot == "/" {
		return nil, errors.New("go intake root must be absolute and canonical")
	}
	return &Client{intakeRoot: intakeRoot, http: PublicHTTPClient()}, nil
}

// PublicHTTPClient deliberately has no proxy or redirect discovery.
func PublicHTTPClient() *http.Client {
	return &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{Proxy: nil, DialContext: publichttp.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 4, MaxIdleConnsPerHost: 2}}
}

// Resolve is exact-only. Integrity declarations come from the frozen graph;
// calling this method never selects a newer version or authenticates content.
func (c *Client) Resolve(ctx context.Context, reference domain.ArtifactReference) (domain.ResolvedArtifact, error) {
	if ctx == nil || ctx.Err() != nil || c == nil || reference.Source() != Source() {
		return domain.ResolvedArtifact{}, errors.New("go exact resolution request is invalid")
	}
	ref, err := ParseReference(reference.Locator())
	if err != nil || ref != reference {
		return domain.ResolvedArtifact{}, errors.New("go exact reference is invalid")
	}
	name, version, err := splitReference(ref)
	if err != nil {
		return domain.ResolvedArtifact{}, err
	}
	identity, err := domain.NewResolvedArtifactIdentity(Source(), name, version, "module")
	if err != nil {
		return domain.ResolvedArtifact{}, err
	}
	locator, err := ProxyURL(name, version, ".zip")
	if err != nil {
		return domain.ResolvedArtifact{}, err
	}
	return domain.NewResolvedArtifact(identity, locator, "")
}

func splitReference(ref domain.ArtifactReference) (string, string, error) {
	for i, ch := range ref.Locator() {
		if ch == '@' {
			return ref.Locator()[:i], ref.Locator()[i+1:], nil
		}
	}
	return "", "", errors.New("go exact reference is invalid")
}

func (c *Client) Acquire(ctx context.Context, run domain.RunID, resolved domain.ResolvedArtifact) (result domain.AcquiredArtifact, err error) {
	if ctx == nil || ctx.Err() != nil || c == nil || c.http == nil || run.String() == "" || resolved.Identity().Source() != Source() || resolved.Identity().Variant() != "module" {
		return result, errors.New("go module acquisition request is invalid")
	}
	zipURL, err := ProxyURL(resolved.Identity().Name(), resolved.Identity().Version(), ".zip")
	if err != nil || zipURL != resolved.AcquisitionLocator() {
		return result, errors.New("go module acquisition locator is not canonical")
	}
	if resolved.DeclaredIntegrity() != "" {
		if _, _, err := ParseIntegrity(resolved.DeclaredIntegrity()); err != nil {
			return result, err
		}
	}
	var required []RequiredModReference
	if resolved.DeclaredIntegrity() != "" {
		required, err = RequiredModReferences(resolved.DeclaredIntegrity())
		if err != nil {
			return result, err
		}
	}
	if err := ValidateRequiredModReferences(resolved.Identity(), required); err != nil {
		return result, err
	}
	if len(required) > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
	}
	modURL, err := ProxyURL(resolved.Identity().Name(), resolved.Identity().Version(), ".mod")
	if err != nil {
		return result, err
	}
	if err := os.MkdirAll(c.intakeRoot, 0o700); err != nil {
		return result, err
	}
	info, err := os.Lstat(c.intakeRoot)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return result, errors.New("go module intake root is untrusted")
	}
	root, err := os.OpenRoot(c.intakeRoot)
	if err != nil {
		return result, err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return result, errors.New("go module intake root changed")
	}
	if err := root.Mkdir(run.String(), 0o700); err != nil {
		return result, err
	}

	allocation, err := root.Lstat(run.String())
	if err != nil {
		return result, err
	}
	directory, err := root.OpenRoot(run.String())
	if err != nil {
		return result, err
	}
	defer directory.Close()
	allocated, err := directory.Stat(".")
	if err != nil || !os.SameFile(allocation, allocated) {
		return result, errors.New("intake directory changed")
	}
	var lease ports.StorageLease
	defer func() {
		if err != nil {
			current, cleanupErr := root.Lstat(run.String())
			if cleanupErr == nil && os.SameFile(allocation, current) {
				// Never recursively remove members whose completed ownership
				// and last-use have not been established.
				cleanupErr = root.Remove(run.String())
				if cleanupErr == nil {
					parent, err := root.Open(".")
					cleanupErr = err
					if err == nil {
						cleanupErr = errors.Join(parent.Sync(), parent.Close())
					}
				}
			} else {
				cleanupErr = errors.Join(errors.New("intake cleanup ownership is unknown"), cleanupErr)
			}
			if lease != nil && cleanupErr == nil {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				cleanupErr = lease.Abort(cleanupCtx)
				cancel()
			}
			err = errors.Join(err, cleanupErr)
			result = domain.AcquiredArtifact{}
		}
		if lease != nil {
			err = errors.Join(err, lease.Close())
		}
	}()
	if storage := ports.StorageFromContext(ctx); storage != nil {
		lease, err = storage.Reserve(ctx, ports.StorageRequest{Operation: ports.StorageOperationFromContext(ctx), Run: run, Kind: "intake", Temporary: run.String(), Target: run.String(), Bytes: uint64(len(bundleRequiredHeader) + 8 + MaxModBytes + MaxZipBytes), Files: 1})
		if err != nil {
			return result, err
		}
	}
	mod, err := c.read(ctx, modURL, MaxModBytes)
	if err != nil {
		return result, err
	}
	var controls []RequiredModControl
	remaining := int64(MaxModBytes - len(mod))
	for _, ref := range required {
		if remaining <= 0 {
			return result, errors.New("required Go controls exceed combined bound")
		}
		endpoint, err := ProxyURL(resolved.Identity().Name(), ref.Version, ".mod")
		if err != nil {
			return result, err
		}
		body, err := c.read(ctx, endpoint, remaining)
		if err != nil {
			return result, err
		}
		remaining -= int64(len(body))
		controls = append(controls, RequiredModControl{ref.Version, body})
	}
	archive, err := c.read(ctx, zipURL, MaxZipBytes)
	if err != nil {
		return result, err
	}
	var body []byte
	if len(controls) == 0 {
		body, err = encodeBundle(mod, archive)
	} else {
		body, err = encodeBundleWithRequiredMods(mod, archive, controls)
	}
	if err != nil {
		return result, err
	}
	f, err := directory.OpenFile("module.bundle", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return result, err
	}
	_, writeErr := f.Write(body)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return result, err
	}
	digest := sha256.Sum256(body)
	content, err := domain.NewSHA256Digest(hex.EncodeToString(digest[:]))
	if err != nil {
		return result, err
	}
	result, err = domain.NewAcquiredArtifactWithDeclaredIntegrity(resolved.Identity(), content, "intake:"+run.String()+":module", uint64(len(body)), resolved.DeclaredIntegrity())
	if err != nil {
		return domain.AcquiredArtifact{}, err
	}
	if lease != nil {
		if err := lease.Commit(ctx); err != nil {
			return domain.AcquiredArtifact{}, err
		}
	}
	return result, nil
}

func (c *Client) read(ctx context.Context, endpoint string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("go proxy request is invalid")
	}
	req.Header.Set("User-Agent", "helox/0")
	response, err := publichttp.Do(c.http, req)
	if err != nil {
		return nil, fmt.Errorf("go proxy request failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength > limit {
		return nil, errors.New("go proxy returned unexpected response")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(body) == 0 || int64(len(body)) > limit {
		return nil, errors.New("go proxy content exceeds bounds or is incomplete")
	}
	return body, nil
}
