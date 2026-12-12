//go:build linux

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

const (
	sourceScannerPath      = "/haa-source-scanner"
	sourceScannerUser      = "1000:1000"
	sourceScannerOwner     = "io.heliopause.source-scanner"
	sourceScannerMemory    = 256 << 20
	sourceScannerProcesses = 32
	sourceScannerReportMax = 1 << 20
)

type sourceScannerRunner interface {
	CommandRunner
	discardCommandRunner
	dockerRecoveryLabeler
	StartSourceScanner(context.Context, string, io.Reader) ([]byte, error)
}

type sourceScannerObserver interface {
	profiledTraceObserver
	Fail(error)
}

type sourceScanner struct {
	runner   sourceScannerRunner
	observer sourceScannerObserver
	config   string
	manifest string
	layer    string
}

// NewProtectedSourceScanner binds a preverified image identity to an installed
// Host executor and its shared observer. The release owner must verify the
// signed supply and load its image before connecting this scanner to an inspector.
func NewProtectedSourceScanner(executor sourceScannerRunner, supervisor *ObserverSupervisor, image runtimeidentity.SourceScannerImage) (func(context.Context, io.Reader) ([]byte, error), error) {
	if executor == nil || supervisor == nil || supervisor.observer == nil || supervisor.helper == nil || !image.Valid() {
		return nil, errors.New("protected source scanner requires an exact supply and observer")
	}
	if key, owner := executor.DockerRecoveryLabel(); key == "" || owner == "" {
		return nil, errors.New("protected source scanner requires D3 recovery")
	}
	scanner := &sourceScanner{
		runner: executor, observer: supervisor.observer,
		config:   "sha256:" + image.ConfigSHA256,
		manifest: "sha256:" + image.ManifestSHA256,
		layer:    "sha256:" + image.LayerSHA256,
	}
	return scanner.run, nil
}

type sourceScannerConfig struct {
	Entrypoint []string
	Cmd        []string
	User       string
	WorkingDir string
	Env        []string
}

func (c sourceScannerConfig) valid() bool {
	return slices.Equal(c.Entrypoint, []string{sourceScannerPath}) && len(c.Cmd) == 0 &&
		c.User == sourceScannerUser && c.WorkingDir == "/" &&
		slices.Equal(c.Env, []string{"LANG=C", "LC_ALL=C"})
}

// CheckSourceScannerImage verifies the loaded image selected by a verified release.
func CheckSourceScannerImage(ctx context.Context, runner CommandRunner, image runtimeidentity.SourceScannerImage) error {
	if runner == nil || !image.Valid() {
		return errors.New("protected source scanner image identity is unavailable")
	}
	_, err := verifiedSourceScannerImage(ctx, runner, "sha256:"+image.ConfigSHA256,
		"sha256:"+image.ManifestSHA256, "sha256:"+image.LayerSHA256)
	return err
}

func verifiedSourceScannerImage(ctx context.Context, runner CommandRunner, config, manifest, layer string) (string, error) {
	var image struct {
		ID           string `json:"Id"`
		OS           string `json:"Os"`
		Architecture string
		Descriptor   struct{ Digest, MediaType string }
		RootFS       struct {
			Type   string
			Layers []string
		}
		Config sourceScannerConfig
	}
	id := config
	data, err := runner.Output(ctx, "docker", "image", "inspect", "--format", "{{json .}}", id)
	if err != nil {
		id = manifest
		data, err = runner.Output(ctx, "docker", "image", "inspect", "--format", "{{json .}}", id)
	}
	if err != nil || len(data) > 32<<10 || json.Unmarshal(data, &image) != nil ||
		image.ID != id || image.OS != "linux" || image.Architecture != "amd64" ||
		image.RootFS.Type != "layers" || !slices.Equal(image.RootFS.Layers, []string{layer}) || !image.Config.valid() {
		return "", errors.New("protected source scanner image differs from the verified supply")
	}
	if id == manifest && (image.Descriptor.Digest != manifest || image.Descriptor.MediaType != "application/vnd.docker.distribution.manifest.v2+json") {
		return "", errors.New("protected source scanner image manifest differs from the verified supply")
	}
	return id, nil
}

type sourceScannerContainer struct {
	ID     string `json:"Id"`
	Name   string
	Image  string
	Mounts []json.RawMessage
	Config struct {
		sourceScannerConfig
		Labels    map[string]string
		OpenStdin bool
		StdinOnce bool
		Tty       bool
	}
	HostConfig struct {
		NetworkMode    string
		Runtime        string
		ReadonlyRootfs bool
		Privileged     bool
		AutoRemove     bool
		CapAdd         []string
		CapDrop        []string
		SecurityOpt    []string
		Memory         int64
		NanoCpus       int64
		PidsLimit      int64
		LogConfig      struct{ Type string }
		Ulimits        []struct {
			Name       string
			Soft, Hard int64
		}
	}
	State struct {
		Status    string
		Error     string
		ExitCode  *int
		OOMKilled *bool
	}
}

func (s *sourceScanner) inspect(ctx context.Context, id, imageID, session, key, owner string) (sourceScannerContainer, error) {
	var actual sourceScannerContainer
	result, err := s.runner.Output(ctx, "docker", "inspect", "--format", "{{json .}}", id)
	if err != nil || len(result) > 32<<10 || json.Unmarshal(result, &actual) != nil ||
		actual.ID != id || actual.Name != "/haa-source-scanner-"+session || actual.Image != imageID ||
		actual.Config.Labels[key] != owner || actual.Config.Labels[sourceScannerOwner] != session {
		return sourceScannerContainer{}, errors.New("protected source scanner container ownership is unproven")
	}
	return actual, nil
}

func (c sourceScannerContainer) ready() bool {
	h := c.HostConfig
	cpuBounded := slices.ContainsFunc(h.Ulimits, func(limit struct {
		Name       string
		Soft, Hard int64
	}) bool {
		return limit.Name == "cpu" && limit.Soft == 30 && limit.Hard == 30
	})
	return c.State.Status == "created" && c.Config.sourceScannerConfig.valid() &&
		c.Config.OpenStdin && c.Config.StdinOnce && !c.Config.Tty && len(c.Mounts) == 0 && cpuBounded &&
		h.NetworkMode == "none" && h.Runtime == gVisorRuntimeName && h.ReadonlyRootfs &&
		!h.Privileged && !h.AutoRemove && len(h.CapAdd) == 0 &&
		slices.Equal(h.CapDrop, []string{"ALL"}) &&
		(slices.Equal(h.SecurityOpt, []string{"no-new-privileges"}) ||
			slices.Equal(h.SecurityOpt, []string{"no-new-privileges:true"})) &&
		h.Memory == sourceScannerMemory && h.NanoCpus == 1_000_000_000 &&
		h.PidsLimit == sourceScannerProcesses && h.LogConfig.Type == "none"
}

func (s *sourceScanner) listContainers(ctx context.Context, session, id string) ([]string, error) {
	filter := "id=" + id
	if id == "" {
		filter = "name=^/haa-source-scanner-" + session + "$"
	}
	raw, err := s.runner.Output(ctx, "docker", "ps", "--all", "--quiet", "--no-trunc",
		"--filter", filter)
	if err != nil || len(raw) > 1024 {
		return nil, errors.New("protected source scanner cleanup inventory is unavailable")
	}
	ids := strings.Fields(string(raw))
	if len(ids) > 1 || (len(ids) == 1 && !exactObservationContainerID(ids[0])) {
		return nil, errors.New("protected source scanner cleanup identity is ambiguous")
	}
	return ids, nil
}

func (s *sourceScanner) retire(ctx context.Context, session, key, owner, id, imageID string) error {
	ids, err := s.listContainers(ctx, session, id)
	if err != nil || len(ids) == 0 {
		return err
	}
	if id != "" && ids[0] != id {
		return errors.New("protected source scanner cleanup identity differs")
	}
	id = ids[0]
	if _, err := s.inspect(ctx, id, imageID, session, key, owner); err != nil {
		return err
	}
	if err := s.runner.RunDiscard(ctx, "docker", "rm", "--force", id); err != nil {
		return errors.New("protected source scanner container removal failed")
	}
	if remaining, err := s.listContainers(ctx, session, id); err != nil || len(remaining) != 0 {
		return errors.New("protected source scanner container remains or absence is unproven")
	}
	return nil
}

func (s *sourceScanner) run(ctx context.Context, input io.Reader) (report []byte, resultErr error) {
	if ctx == nil || input == nil {
		return nil, errors.New("protected source scanner input is required")
	}
	key, owner := s.runner.DockerRecoveryLabel()
	if key == "" || owner == "" || key == sourceScannerOwner {
		return nil, errors.New("protected source scanner recovery owner is unavailable")
	}
	run, cancel := context.WithTimeout(ctx, sandboxWallTimeout)
	defer cancel()
	imageID, err := verifiedSourceScannerImage(run, s.runner, s.config, s.manifest, s.layer)
	if err != nil {
		return nil, &ports.ScannerImageError{Cause: err}
	}
	session, err := domain.NewSandboxSessionID()
	if err != nil {
		return nil, err
	}
	name := "haa-source-scanner-" + session.String()
	var id string
	var startedTrace, endedTrace bool
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		resultErr = errors.Join(resultErr, s.retire(cleanup, session.String(), key, owner, id, imageID), ctx.Err(), context.Cause(ctx))
		stop()
		if startedTrace && !endedTrace {
			s.observer.Fail(errors.New("protected source scanner observation did not finish"))
		}
		if resultErr != nil {
			report = nil
		}
	}()
	rawID, err := s.runner.Output(run, "docker", "create", "--pull", "never", "--name", name,
		"--label", sourceScannerOwner+"="+session.String(), "--interactive",
		"--runtime", gVisorRuntimeName, "--network", "none", "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--pids-limit", "32", "--memory", "256m", "--cpus", "1",
		"--ulimit", "cpu=30:30", "--log-driver", "none", imageID)
	if err != nil || !exactObservationContainerID(strings.TrimSpace(string(rawID))) {
		return nil, errors.New("protected source scanner container creation was unconfirmed")
	}
	id = strings.TrimSpace(string(rawID))
	actual, err := s.inspect(run, id, imageID, session.String(), key, owner)
	if err != nil || !actual.ready() {
		return nil, errors.Join(errors.New("protected source scanner container settings differ"), err)
	}
	trace, err := s.observer.StartProfile(run, id, sourceContentObserverProfile)
	if err != nil || trace == nil {
		return nil, errors.Join(errors.New("protected source scanner observation could not start"), err)
	}
	startedTrace = true
	output, err := s.runner.StartSourceScanner(run, id, input)
	if err != nil || len(output) == 0 || len(output) > sourceScannerReportMax {
		return nil, errors.Join(errors.New("protected source scanner response is incomplete"), err)
	}
	_, limitation, diagnostic := collectTraceDiagnostic(run, trace)
	endedTrace = diagnostic.SessionComplete
	if limitation != "" || !endedTrace || len(diagnostic.KindCounts) != 1 || diagnostic.KindCounts["process-exec-expected"] != 1 {
		return nil, errors.New("protected source scanner observation lacks an exact clean terminal")
	}
	terminal, err := s.inspect(run, id, imageID, session.String(), key, owner)
	if err != nil || terminal.State.Status != "exited" || terminal.State.Error != "" ||
		terminal.State.ExitCode == nil || *terminal.State.ExitCode != 0 ||
		terminal.State.OOMKilled == nil || *terminal.State.OOMKilled || run.Err() != nil {
		return nil, errors.Join(errors.New("protected source scanner guest terminal was not successful"), err, run.Err())
	}
	return output, nil
}
