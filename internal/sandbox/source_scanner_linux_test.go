//go:build linux

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/rahoney/heliopause/internal/core/ports"
	"github.com/rahoney/heliopause/internal/hosttool"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

var _ sourceScannerRunner = (*hosttool.Executor)(nil)

const (
	fixtureScannerID    = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	fixtureScannerOwner = "io.heliopause.test-recovery"
)

type scannerFixture struct {
	t       *testing.T
	scanner sourceScanner
	actual  sourceScannerContainer
	events  []TraceRecord
	order   []string
	name    string
	exists  bool

	noOwner, wrongLayer, interruptedCreate, cleanupUnknown, remains bool
	containerd, wrongDescriptor, wrongContainerImage                bool
	startErr, terminalErr                                           error
}

func newScannerFixture(t *testing.T) *scannerFixture {
	f := &scannerFixture{t: t, events: []TraceRecord{{Kind: "process-exec-expected"}}}
	f.scanner = sourceScanner{
		runner: f, observer: f, config: "sha256:" + strings.Repeat("a", 64),
		manifest: "sha256:" + strings.Repeat("c", 64), layer: "sha256:" + strings.Repeat("b", 64),
	}
	const settings = `{
		"State":{"Status":"created","ExitCode":0,"OOMKilled":false},
		"Config":{"Entrypoint":["/haa-source-scanner"],"User":"1000:1000","WorkingDir":"/",
		          "Env":["LANG=C","LC_ALL=C"],"OpenStdin":true,"StdinOnce":true},
		"HostConfig":{"NetworkMode":"none","Runtime":"runsc-trace","ReadonlyRootfs":true,
		              "CapDrop":["ALL"],"SecurityOpt":["no-new-privileges"],"Memory":268435456,
		              "NanoCpus":1000000000,"PidsLimit":32,"LogConfig":{"Type":"none"},
		              "Ulimits":[{"Name":"cpu","Soft":30,"Hard":30}]}
	}`
	if err := json.Unmarshal([]byte(settings), &f.actual); err != nil {
		t.Fatal(err)
	}
	f.actual.Image, f.actual.ID = f.scanner.config, fixtureScannerID
	return f
}

func (f *scannerFixture) DockerRecoveryLabel() (string, string) {
	if f.noOwner {
		return "", ""
	}
	return fixtureScannerOwner, "held"
}

func (f *scannerFixture) imageID() string {
	if f.containerd {
		return f.scanner.manifest
	}
	return f.scanner.config
}

func (f *scannerFixture) Output(_ context.Context, name string, args ...string) ([]byte, error) {
	f.t.Helper()
	if name != "docker" {
		f.t.Fatalf("unexpected command %s %v", name, args)
	}
	f.order = append(f.order, args[0])
	switch args[0] {
	case "image":
		if f.containerd && args[len(args)-1] == f.scanner.config {
			return nil, errors.New("config ID is not addressable")
		}
		if args[len(args)-1] != f.imageID() {
			f.t.Fatalf("image inspection did not target a pinned ID: %v", args)
		}
		layer := f.scanner.layer
		if f.wrongLayer {
			layer = f.scanner.config
		}
		descriptor := f.scanner.manifest
		if f.wrongDescriptor {
			descriptor = f.scanner.config
		}
		return json.Marshal(map[string]any{
			"Id": f.imageID(), "Os": "linux", "Architecture": "amd64",
			"RootFS":     map[string]any{"Type": "layers", "Layers": []string{layer}},
			"Descriptor": map[string]string{"digest": descriptor, "mediaType": "application/vnd.docker.distribution.manifest.v2+json"},
			"Config":     f.actual.Config.sourceScannerConfig,
		})
	case "create":
		f.name, f.exists = args[slices.Index(args, "--name")+1], true
		f.actual.Name = "/" + f.name
		if f.actual.Config.Labels == nil {
			f.actual.Config.Labels = map[string]string{
				fixtureScannerOwner: "held", sourceScannerOwner: strings.TrimPrefix(f.name, "haa-source-scanner-"),
			}
		}
		if args[len(args)-1] != f.imageID() || !slices.Contains(args, "--interactive") || !slices.Contains(args, "--read-only") {
			f.t.Fatalf("create omits required settings: %v", args)
		}
		f.actual.Image = f.imageID()
		if f.wrongContainerImage {
			f.actual.Image = f.scanner.config
		}
		if f.interruptedCreate {
			return nil, errors.New("create acknowledgement lost")
		}
		return []byte(fixtureScannerID + "\n"), nil
	case "inspect":
		if !f.exists || args[len(args)-1] != fixtureScannerID {
			f.t.Fatalf("inspection did not target the exact container: %v", args)
		}
		return json.Marshal(f.actual)
	case "ps":
		filter := args[len(args)-1]
		want := "id=" + fixtureScannerID
		if f.interruptedCreate && !slices.Contains(f.order, "rm") {
			want = "name=^/" + f.name + "$"
		}
		if filter != want {
			f.t.Fatalf("inventory filter = %s, want %s", filter, want)
		}
		if f.cleanupUnknown {
			return nil, errors.New("inventory unavailable")
		}
		if f.exists {
			return []byte(fixtureScannerID + "\n"), nil
		}
		return nil, nil
	default:
		f.t.Fatalf("unexpected Docker command: %v", args)
		return nil, nil
	}
}

func (f *scannerFixture) RunDiscard(_ context.Context, name string, args ...string) error {
	f.t.Helper()
	if name != "docker" || !slices.Equal(args, []string{"rm", "--force", fixtureScannerID}) {
		f.t.Fatalf("unexpected cleanup: %s %v", name, args)
	}
	f.order = append(f.order, "rm")
	f.exists = f.remains
	return nil
}

func (f *scannerFixture) StartSourceScanner(_ context.Context, id string, input io.Reader) ([]byte, error) {
	f.t.Helper()
	if id != fixtureScannerID || f.order[len(f.order)-1] != "observe" {
		f.t.Fatal("scanner did not start after registering the exact observer")
	}
	f.order = append(f.order, "start")
	f.actual.State.Status = "exited"
	if body, err := io.ReadAll(input); err != nil || string(body) != "framed source input" {
		f.t.Fatalf("framed input changed: %q, %v", body, err)
	}
	return []byte("scanner report"), f.startErr
}

func (f *scannerFixture) StartProfile(_ context.Context, id, profile string) (TraceReader, error) {
	f.t.Helper()
	if id != fixtureScannerID || profile != sourceContentObserverProfile || !f.actual.ready() {
		f.t.Fatal("unexpected observer identity or container settings")
	}
	f.order = append(f.order, "observe")
	return f, nil
}

func (f *scannerFixture) Next(context.Context) (TraceRecord, error) {
	if len(f.events) == 0 {
		if f.terminalErr != nil {
			return TraceRecord{}, f.terminalErr
		}
		return TraceRecord{}, io.EOF
	}
	event := f.events[0]
	f.events = f.events[1:]
	return event, nil
}

func (f *scannerFixture) Fail(error) { f.order = append(f.order, "fail-observation") }

func TestCheckSourceScannerImageUsesExactReleaseIdentity(t *testing.T) {
	f := newScannerFixture(t)
	f.scanner.config = "sha256:" + runtimeidentity.SourceScannerConfigSHA256
	f.scanner.layer = "sha256:" + runtimeidentity.SourceScannerLayerSHA256
	if err := CheckSourceScannerImage(context.Background(), f, runtimeidentity.LegacySourceScannerImage()); err != nil {
		t.Fatal(err)
	}
	f.wrongLayer = true
	if err := CheckSourceScannerImage(context.Background(), f, runtimeidentity.LegacySourceScannerImage()); err == nil {
		t.Fatal("a different root filesystem passed scanner readiness")
	}
	if !slices.Equal(f.order, []string{"image", "image"}) {
		t.Fatalf("readiness used commands beyond image inspection: %v", f.order)
	}
}

func TestProtectedSourceScannerImageRefusalPrecedesSession(t *testing.T) {
	f := newScannerFixture(t)
	f.wrongLayer = true
	input := strings.NewReader("framed source input")
	report, err := f.scanner.run(context.Background(), input)
	if _, ok := err.(*ports.ScannerImageError); !ok || report != nil || int64(input.Len()) != input.Size() || !slices.Equal(f.order, []string{"image"}) {
		t.Fatalf("expected an image-only failure before consuming input: %v %v", err, f.order)
	}
}

func TestProtectedSourceScannerReturnsReportAfterExactCleanup(t *testing.T) {
	f := newScannerFixture(t)
	report, err := f.scanner.run(context.Background(), strings.NewReader("framed source input"))
	if err != nil || string(report) != "scanner report" || f.exists {
		t.Fatalf("report = %q, err = %v, container remains = %v", report, err, f.exists)
	}
	want := []string{"image", "create", "inspect", "observe", "start", "inspect", "ps", "inspect", "rm", "ps"}
	if !slices.Equal(f.order, want) {
		t.Fatalf("execution order = %v, want %v", f.order, want)
	}
}

func TestProtectedSourceScannerUsesPinnedContainerdManifest(t *testing.T) {
	f := newScannerFixture(t)
	f.containerd = true
	f.scanner.manifest = "sha256:" + runtimeidentity.SourceScannerManifestSHA256
	f.scanner.config = "sha256:" + runtimeidentity.SourceScannerConfigSHA256
	f.scanner.layer = "sha256:" + runtimeidentity.SourceScannerLayerSHA256
	if err := CheckSourceScannerImage(context.Background(), f, runtimeidentity.LegacySourceScannerImage()); err != nil {
		t.Fatal(err)
	}
	f.order = nil
	report, err := f.scanner.run(context.Background(), strings.NewReader("framed source input"))
	if err != nil || string(report) != "scanner report" || f.exists {
		t.Fatalf("report = %q, err = %v, container remains = %v", report, err, f.exists)
	}
	want := []string{"image", "image", "create", "inspect", "observe", "start", "inspect", "ps", "inspect", "rm", "ps"}
	if !slices.Equal(f.order, want) {
		t.Fatalf("execution order = %v, want %v", f.order, want)
	}
}

func TestProtectedSourceScannerRejectsUnprovenReport(t *testing.T) {
	for _, tc := range []struct {
		name           string
		change         func(*scannerFixture)
		started        bool
		removed        bool
		observationEnd bool
	}{
		{name: "no D3 owner", change: func(f *scannerFixture) { f.noOwner = true }},
		{name: "wrong layer", change: func(f *scannerFixture) { f.wrongLayer = true }},
		{name: "wrong containerd manifest", change: func(f *scannerFixture) { f.containerd, f.wrongDescriptor = true, true }},
		{name: "wrong containerd layer", change: func(f *scannerFixture) { f.containerd, f.wrongLayer = true, true }},
		{name: "containerd container with different image", change: func(f *scannerFixture) { f.containerd, f.wrongContainerImage = true, true }},
		{name: "unowned container", change: func(f *scannerFixture) { f.actual.Config.Labels = map[string]string{} }},
		{name: "writable root", change: func(f *scannerFixture) { f.actual.HostConfig.ReadonlyRootfs = false }, removed: true},
		{name: "network enabled", change: func(f *scannerFixture) { f.actual.HostConfig.NetworkMode = "bridge" }, removed: true},
		{name: "create interrupted", change: func(f *scannerFixture) { f.interruptedCreate = true }, removed: true},
		{name: "worker failure", change: func(f *scannerFixture) { f.startErr = errors.New("worker failed") }, started: true, removed: true},
		{name: "observation fault", change: func(f *scannerFixture) { f.terminalErr = errors.New("observer disconnected") }, started: true, removed: true},
		{name: "missing exact exec", change: func(f *scannerFixture) { f.events = nil }, started: true, removed: true, observationEnd: true},
		{name: "duplicate exec", change: func(f *scannerFixture) { f.events[0].Count = 2 }, started: true, removed: true, observationEnd: true},
		{name: "unexpected network", change: func(f *scannerFixture) {
			f.events = append(f.events, TraceRecord{Kind: "network-attempt"})
		}, started: true, removed: true, observationEnd: true},
		{name: "nonzero exit", change: func(f *scannerFixture) { *f.actual.State.ExitCode = 9 }, started: true, removed: true, observationEnd: true},
		{name: "OOM", change: func(f *scannerFixture) { *f.actual.State.OOMKilled = true }, started: true, removed: true, observationEnd: true},
		{name: "inventory unavailable", change: func(f *scannerFixture) { f.cleanupUnknown = true }, started: true, observationEnd: true},
		{name: "container remains after rm", change: func(f *scannerFixture) { f.remains = true }, started: true, removed: true, observationEnd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScannerFixture(t)
			tc.change(f)
			report, err := f.scanner.run(context.Background(), strings.NewReader("framed source input"))
			if err == nil || report != nil {
				t.Fatalf("unproven run returned report %q, err %v", report, err)
			}
			if slices.Contains(f.order, "start") != tc.started || slices.Contains(f.order, "rm") != tc.removed ||
				slices.Contains(f.order, "fail-observation") != (tc.started && !tc.observationEnd) {
				t.Fatalf("unexpected execution and cleanup: %v", f.order)
			}
		})
	}
}

func TestReleaseBoundScannerImageChecksSelectedConfigAndManifest(t *testing.T) {
	for _, containerd := range []bool{false, true} {
		f := newScannerFixture(t)
		f.containerd = containerd
		image := runtimeidentity.SourceScannerImage{
			ArchiveSHA256:  strings.Repeat("d", 64),
			ConfigSHA256:   strings.TrimPrefix(f.scanner.config, "sha256:"),
			ManifestSHA256: strings.TrimPrefix(f.scanner.manifest, "sha256:"),
			LayerSHA256:    strings.TrimPrefix(f.scanner.layer, "sha256:"),
		}
		if err := CheckSourceScannerImage(context.Background(), f, image); err != nil {
			t.Fatal("selected release image was not ready", err)
		}
		image.LayerSHA256 = strings.Repeat("e", 64)
		if err := CheckSourceScannerImage(context.Background(), f, image); err == nil {
			t.Fatal("a different layer matched the selected release")
		}
	}
}
