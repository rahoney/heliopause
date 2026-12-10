package terraformprovider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rahoney/heliopause/internal/artifact/githubrelease"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
	"github.com/rahoney/heliopause/internal/storage"
)

type responseTransport struct {
	bodies map[string][]byte
	calls  map[string]int
	fault  string
}

func (r *responseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	u := request.URL.String()
	r.calls[u]++
	body, ok := r.bodies[u]
	if !ok {
		return nil, errors.New("unregistered fixture request")
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: request}
	if strings.HasSuffix(u, "/terraform.json") && r.fault == "redirect" {
		response.StatusCode = http.StatusFound
		response.Header.Set("Location", "https://mirror.example/v1/providers/")
	}
	if r.fault == "truncated" && strings.HasSuffix(u, ".zip") {
		response.ContentLength++
	}
	if r.fault == "excessive" && strings.HasSuffix(u, ".zip") {
		response.ContentLength = MaxProviderArchiveBytes + 1
	}
	return response, nil
}

func clientFixture(t *testing.T) (*Client, *responseTransport, domain.ArtifactReference) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	reference, _ := ParseReference("hashicorp/random@3.7.2")
	packageBody, err := os.ReadFile("testdata/hashicorp-random-3.7.2.json")
	if err != nil {
		t.Fatal(err)
	}
	archive := []byte("synthetic acquisition bytes; not a verified provider archive")
	packageBody = bytes.ReplaceAll(packageBody, []byte("7b8434212eef0f8c83f5a90c6d76feaf850f6502b61b53c329e85b3b281cba34"), []byte(sha256Hex(archive)))
	transport := &responseTransport{calls: map[string]int{}, bodies: map[string][]byte{
		registryEndpoint + "/.well-known/terraform.json":                                                                         []byte(`{"providers.v1":"/v1/providers/"}`),
		registryEndpoint + "/v1/providers/hashicorp/random/versions":                                                             []byte(`{"versions":[{"version":"3.7.2","protocols":["5.0"],"platforms":[{"os":"linux","arch":"amd64"}]}]}`),
		registryEndpoint + "/v1/providers/hashicorp/random/3.7.2/download/linux/amd64":                                           packageBody,
		"https://releases.hashicorp.com/terraform-provider-random/3.7.2/terraform-provider-random_3.7.2_SHA256SUMS":              []byte("synthetic checksums"),
		"https://releases.hashicorp.com/terraform-provider-random/3.7.2/terraform-provider-random_3.7.2_SHA256SUMS.72D7468F.sig": []byte("synthetic signature"),
		"https://releases.hashicorp.com/terraform-provider-random/3.7.2/terraform-provider-random_3.7.2_linux_amd64.zip":         archive,
	}}
	endpoint, _ := url.Parse(registryEndpoint)
	resolver, err := newResolver(endpoint, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	releases, err := githubrelease.NewPublicClient(root)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{intakeRoot: root, resolver: resolver, releases: releases, frozen: map[string]RegistrySnapshot{}}, transport, reference
}

func TestAcquisitionConsumesSingleFrozenRegistrySelection(t *testing.T) {
	client, transport, reference := clientFixture(t)
	resolved, err := client.Resolve(context.Background(), reference)
	if err != nil {
		t.Fatal(err)
	}
	// A changed live package response cannot silently select another artifact
	// during Acquire. Verification still has the original metadata and bytes.
	transport.bodies[registryEndpoint+"/v1/providers/hashicorp/random/3.7.2/download/linux/amd64"] = []byte(`{"malicious":"live drift"}`)
	run, err := domain.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := client.Acquire(context.Background(), run, resolved)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := ReadIntake(client.intakeRoot, artifact)
	if err != nil {
		t.Fatal(err)
	}
	registry, archive, err := ParseIntegrity(resolved.DeclaredIntegrity())
	if err != nil {
		t.Fatal(err)
	}
	if bundle.RegistryDigest() != registry || bundle.ArchiveDigest() != archive || artifact.ContentHandle() != "intake:"+run.String()+":linux/amd64" {
		t.Fatal("frozen content/Run binding differs")
	}
	for endpoint, count := range transport.calls {
		if count != 1 {
			t.Fatalf("selected endpoint repeated %s: %d", endpoint, count)
		}
	}
	if len(transport.calls) != 6 {
		t.Fatalf("requests=%d", len(transport.calls))
	}
	if _, err := client.Acquire(context.Background(), run, resolved); err == nil {
		t.Fatal("duplicate Run overwrote prior intake")
	}
	if _, err := ReadIntake(client.intakeRoot, artifact); err != nil {
		t.Fatalf("duplicate request damaged original intake: %v", err)
	}
}

func TestUpgradeRegistrySelectionRetainsOneFrozenVersionList(t *testing.T) {
	client, transport, _ := clientFixture(t)
	endpoint := registryEndpoint + "/v1/providers/hashicorp/random/versions"
	original := upgradeVersions(t, "3.7.1", "3.7.2")
	transport.bodies[endpoint] = original
	resolved, err := client.resolveUpgrade(context.Background(), Requirement{Address: "registry.terraform.io/hashicorp/random", Constraints: []string{"~>3.7.0"}})
	if err != nil || resolved.Identity().Version() != "3.7.2" {
		t.Fatal("latest selection failed", err)
	}
	transport.bodies[endpoint] = []byte(`{"versions":[]}`)
	run, _ := domain.NewRunID()
	acquired, err := client.Acquire(context.Background(), run, resolved)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := ReadIntake(client.intakeRoot, acquired)
	if err != nil || !bytes.Equal(bundle.parts[1], original) || transport.calls[endpoint] != 1 {
		t.Fatal("acquisition reselected versions instead of consuming the frozen response", err)
	}
}

func TestRegistryRedirectAndIncompleteDownloadsFailClosed(t *testing.T) {
	for _, fault := range []string{"redirect", "truncated", "excessive", "cancelled"} {
		t.Run(fault, func(t *testing.T) {
			client, transport, reference := clientFixture(t)
			transport.fault = fault
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if fault == "cancelled" {
				cancel()
			}
			resolved, err := client.Resolve(ctx, reference)
			if fault == "redirect" || fault == "cancelled" {
				if err == nil {
					t.Fatal("selection unexpectedly succeeded")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			run, err := domain.NewRunID()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Acquire(ctx, run, resolved); err == nil {
				t.Fatal("incomplete download was acquired")
			}
			if _, err := os.Lstat(filepath.Join(client.intakeRoot, run.String())); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("partial intake remains")
			}
		})
	}
}

func TestPrivateIntakeRejectsSubstitutionAndAliases(t *testing.T) {
	for _, fault := range []string{"tamper", "hardlink", "symlink", "mode", "Run alias", "wrong handle"} {
		t.Run(fault, func(t *testing.T) {
			client, _, reference := clientFixture(t)
			resolved, err := client.Resolve(context.Background(), reference)
			if err != nil {
				t.Fatal(err)
			}
			run, err := domain.NewRunID()
			if err != nil {
				t.Fatal(err)
			}
			artifact, err := client.Acquire(context.Background(), run, resolved)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(client.intakeRoot, run.String(), "provider.bundle")
			switch fault {
			case "tamper":
				body, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				body[len(body)-1] ^= 1
				if err := os.WriteFile(file, body, 0o600); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(file, file+".alias"); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(file, file+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("provider.bundle.original", file); err != nil {
					t.Fatal(err)
				}
			case "mode":
				if err := os.Chmod(file, 0o644); err != nil {
					t.Fatal(err)
				}
			case "Run alias":
				directory := filepath.Dir(file)
				if err := os.Rename(directory, directory+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Base(directory)+".original", directory); err != nil {
					t.Fatal(err)
				}
			case "wrong handle":
				artifact, err = domain.NewAcquiredArtifactWithDeclaredIntegrity(artifact.Identity(), artifact.Digest(), "intake:"+run.String()+":other", artifact.SizeBytes(), resolved.DeclaredIntegrity())
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ReadIntake(client.intakeRoot, artifact); err == nil {
				t.Fatal("substituted/aliased intake accepted")
			}
		})
	}
}

func TestAcquisitionStorageAdmissionAndLastUse(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "quota"}[denied], func(t *testing.T) {
			parent, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(parent, "haa")
			spec := domain.DefaultStoragePolicy().Spec()
			spec.MinimumFreeBytes = 1
			if denied {
				spec.TotalBytes, spec.CacheBytes, spec.EvidenceBytes = 64<<10, 16<<10, 32<<10
			}
			policy, err := domain.NewStoragePolicy(spec)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := storage.NewLocal(context.Background(), root, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			run, _ := domain.NewRunID()
			operation, _ := domain.NewOperationID()
			ctx := ports.WithStorageOperation(ports.WithStorage(context.Background(), owner), operation)

			client, transport, ref := clientFixture(t)
			client.intakeRoot = filepath.Join(root, "intake")
			resolved, err := client.Resolve(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			before := 0
			for _, n := range transport.calls {
				before += n
			}

			artifact, err := client.Acquire(ctx, run, resolved)
			calls := -before
			for _, n := range transport.calls {
				calls += n
			}
			if denied {
				if err == nil || calls != 0 {
					t.Fatalf("quota admitted download: calls=%d err=%v", calls, err)
				}
				return
			}
			if err != nil || calls == 0 {
				t.Fatalf("acquire: %v calls=%d", err, calls)
			}
			journal, err := os.ReadFile(filepath.Join(root, ".storage", "resources.jsonl"))
			if err != nil || !bytes.Contains(journal, []byte(`"phase":"RETAINED"`)) {
				t.Fatalf("unsealed intake: %s %v", journal, err)
			}
			if _, err := ReadIntake(client.intakeRoot, artifact); err != nil {
				t.Fatal(err)
			}
			if err := owner.Finish(ctx, true); err == nil {
				t.Fatal("deleted before inspection completion")
			}
			if err := owner.NoteInspection(ctx, run, true); err != nil {
				t.Fatal(err)
			}
			if err := owner.Finish(ctx, true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(client.intakeRoot, run.String())); !os.IsNotExist(err) {
				t.Fatalf("completed intake remains: %v", err)
			}
		})
	}
}

func TestRegistrySelectionHandlesHTTP2HeaderTimeoutWithinBudget(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stalls        int32
		failFirstDial bool
	}{
		{"transient header delay", 1, false},
		{"persistent header delay", 2, false},
		{"connection then header delay", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fixtures, ref := clientFixture(t)
			target := "/v1/providers/hashicorp/random/versions"
			stage := "versions"
			if tc.failFirstDial {
				target, stage = "/.well-known/terraform.json", "discovery"
			}
			var attempts, dials atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.ProtoMajor != 2 {
					t.Errorf("protocol %s", req.Proto)
				}
				if req.URL.Path == target && attempts.Add(1) <= tc.stalls {
					<-req.Context().Done()
					return
				}
				body, exists := fixtures.bodies[registryEndpoint+req.URL.Path]
				if !exists {
					http.NotFound(w, req)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			resolver, err := NewPublicResolver()
			if err != nil {
				t.Fatal(err)
			}
			transport := resolver.client.Transport.(*http.Transport)
			defer transport.CloseIdleConnections()
			transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			transport.TLSClientConfig.ServerName = "127.0.0.1"
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				if tc.failFirstDial && dials.Add(1) == 1 {
					return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
				}
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			transport.ResponseHeaderTimeout = 200 * time.Millisecond
			snapshot, artifact, err := resolver.ResolveSnapshot(context.Background(), ref)
			wantRequests := int32(2)
			if tc.failFirstDial {
				wantRequests = 1
			}
			if attempts.Load() != wantRequests {
				t.Fatalf("GET count=%d, want=%d, error=%v", attempts.Load(), wantRequests, err)
			}
			if tc.stalls == 1 && !tc.failFirstDial {
				if err != nil || len(snapshot.Package) == 0 || artifact.SHA256 == "" {
					t.Fatalf("selection failed: %v", err)
				}
			} else if err == nil || len(snapshot.Package) != 0 || !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), "attempts=2") || !strings.Contains(err.Error(), "last=http2_header_timeout") {
				t.Fatalf("expected bounded versions failure: %v", err)
			}
		})
	}
}
