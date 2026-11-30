package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/core/ports"
)

// SharedObserver receives only the helper's normalized records over a trusted
// Host-only datagram socket and attributes each record to exactly one container.
type SharedObserver struct {
	listener   *net.UnixConn
	endpoint   string
	endpointID os.FileInfo
	mu         sync.Mutex
	streams    map[string]*sharedTraceReader
	sessions   map[string]*observerSecuritySession
	failStop   func(context.Context) error
	helperDone <-chan struct{}
	diagnostic io.Writer
	sequence   uint64
	fault      error
	closing    bool
	closeOnce  sync.Once
	closeErr   error
	teardowns  sync.WaitGroup
	// teardownAfterPhase1, teardownBeforePhase2, and teardownAfterPhase2 are
	// unexported test seams.
	// Production leaves them nil. All run after SharedObserver.mu is released.
	teardownAfterPhase1  func()
	teardownBeforePhase2 func(*observerSecuritySession)
	teardownAfterPhase2  func(*observerSecuritySession)
	// startProfileBeforePublication pauses only a fully constructed but not yet
	// published profile session. Production leaves it nil; it never runs while
	// SharedObserver.mu is held.
	startProfileBeforePublication func(*observerSecuritySession)
}

// observerMountExpectation is trusted backend configuration. It is serialized
// only across the existing Host-only control socket and is never derived from
// trace traffic or Artifact input.
type observerMountExpectation struct {
	Mountpoint string `json:"mountpoint"`
	Class      string `json:"class"`
	Parent     string `json:"parent"`
	FSType     string `json:"filesystem_type"`
	ReadOnly   bool   `json:"read_only"`
	NoExec     bool   `json:"noexec"`
	NoSUID     bool   `json:"nosuid"`
	NoDev      bool   `json:"nodev"`
}

const sourceContentObserverProfile = "s04-source-content"

func observerExpectedTopology(profile string) ([]observerMountExpectation, bool) {
	root := observerMountExpectation{"/", "oci-root", "/", "", true, false, false, false}
	tmp := observerMountExpectation{"/tmp", "workspace", "/", "tmpfs", false, true, true, false}
	runtime := observerMountExpectation{"/haa-runtime", "helper", "/", "tmpfs", false, false, true, false}
	switch profile {
	case sourceContentObserverProfile:
		return []observerMountExpectation{root}, true
	case pythonExecutionProfile:
		return pythonClosureExpectedTopology("pypi-wheel", pythonClosureObservation)
	case nodeExecutionProfile:
		return nodeExecutionInputExpectedTopology(true)
	case bunExecutionProfile:
		return bunExecutionExpectedTopology()
	case pipxObserverProfile:
		data := observerMountExpectation{pipxRuntimeRoot, "workspace", "/", "9p", true, false, false, false}
		return []observerMountExpectation{root, tmp, runtime, data}, true
	case pipxNativeResolverProfile:
		runtime.FSType, runtime.NoSUID = "9p", false
		data := observerMountExpectation{pipxRuntimeRoot, "workspace", "/", "9p", true, false, false, false}
		wheels := observerMountExpectation{pipxNativeWheels, "workspace", "/", "9p", true, false, false, false}
		site := observerMountExpectation{pythonSitePath, "workspace", "/", "9p", false, false, false, false}
		return []observerMountExpectation{root, tmp, runtime, data, wheels, site}, true
	case bunProjectResolverProfile:
		runtime.FSType, runtime.NoSUID = "9p", false
		project := observerMountExpectation{bunProjectRoot, "workspace", "/tmp", "9p", false, false, false, false}
		return []observerMountExpectation{root, tmp, project, runtime}, true
	case bunResolverProfile:
		runtime.FSType, runtime.NoSUID = "9p", false
		return []observerMountExpectation{root, tmp, runtime}, true
	case pnpmResolverProfile:
		runtime.FSType, runtime.NoSUID = "9p", false
		project := observerMountExpectation{pnpmProjectRoot, "workspace", "/tmp", "9p", false, false, false, false}
		return []observerMountExpectation{root, tmp, project, runtime}, true
	case uvResolverProfile:
		// Named tmpfs is separately verified on the Host and exposed as 9p by
		// the pinned runtime. Guest flags do not assert its Host tmpfs flags.
		runtime.FSType, runtime.NoSUID = "9p", false
		site := observerMountExpectation{"/haa-site", "workspace", "/", "9p", false, false, false, false}
		return []observerMountExpectation{root, tmp, site, runtime}, true
	case "npm-lifecycle", "go-module-resolver", "go-module-build", "cargo-resolver", "cargo-build":
		return []observerMountExpectation{root, tmp, runtime}, true
	case "pypi-wheel", "pypi-wheel-pytorch-cpu", "pypi-wheel-pytorch-cu126", "pypi-wheel-pytorch-cu130", "pypi-wheel-pytorch-cu132":
		site := observerMountExpectation{"/haa-site", "workspace", "/", "tmpfs", false, false, true, false}
		return []observerMountExpectation{root, tmp, site, runtime}, true
	case "github-elf", "terraform-provider":
		work := observerMountExpectation{"/work", "workspace", "/", "tmpfs", false, false, true, false}
		return []observerMountExpectation{root, tmp, work, runtime}, true
	default:
		return nil, false
	}
}

type pythonClosurePhase string

const (
	pythonClosurePreparation            pythonClosurePhase = "PREPARATION"
	pythonClosureAnchor                 pythonClosurePhase = "ANCHOR"
	pythonClosureObservation            pythonClosurePhase = "OBSERVATION"
	pythonClosureEnvironmentPreparation pythonClosurePhase = "ENVIRONMENT_PREPARATION"
	pythonClosureEnvironmentAnchor      pythonClosurePhase = "ENVIRONMENT_ANCHOR"
	pythonClosureEnvironmentObservation pythonClosurePhase = "ENVIRONMENT_OBSERVATION"
)

// observationTraceLedger is shared by every phase of one observation
// transaction. SharedObserver.mu protects it, including concurrent anchor and
// probe streams. A new stream never replenishes the authorization.
type observationTraceLedger struct {
	maxEvents uint64
	maxBytes  uint64
	events    uint64
	bytes     uint64
}

// Go preparation and compilation share one ledger, including counted summaries.
const maximumGoBuildLedgerEvents = 40000

func newObservationTraceLedger(profile string) (*observationTraceLedger, error) {
	if !isPythonObserverProfile(profile) && profile != pipxObserverProfile && profile != goBuildProfile && profile != cargoBuildProfile && profile != "npm-lifecycle" && profile != "github-elf" && profile != "terraform-provider" {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	budget := traceBudgetForProfile(profile)
	if budget.events <= 0 || budget.bytes == 0 {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}

	maxEvents := uint64(budget.events)
	if profile == "npm-lifecycle" {
		maxEvents = ports.NPMEnvironmentTraceEventLimit
	}
	if profile == goBuildProfile {
		maxEvents = maximumGoBuildLedgerEvents
	}
	return &observationTraceLedger{maxEvents: maxEvents, maxBytes: budget.bytes}, nil
}

func goBuildInputExpectedTopology(readOnly bool) ([]observerMountExpectation, bool) {
	base, ok := observerExpectedTopology(goBuildProfile)
	if !ok {
		return nil, false
	}
	// The pinned runtime exposes Docker's named tmpfs as 9p. Host noexec is
	// separately checked; it does not assert a guest 9p flag. The build input
	// is read-only and distinct from the writable scratch /tmp mount.
	return append(base, observerMountExpectation{goBuildGuestInput, "workspace", "/tmp", "9p", readOnly, false, false, false}), true
}

func goBuildOutputExpectedTopology(readOnly bool) ([]observerMountExpectation, bool) {
	base, ok := goBuildInputExpectedTopology(readOnly)
	if !ok {
		return nil, false
	}
	return append(base, observerMountExpectation{goBuildGuestOutput, "workspace", "/tmp", "9p", false, false, false, false}), true
}

func cargoBuildExpectedTopology(readOnly bool) ([]observerMountExpectation, bool) {
	base, ok := observerExpectedTopology(cargoBuildProfile)
	if !ok {
		return nil, false
	}
	return append(base, observerMountExpectation{cargoBuildGuestInput, "workspace", "/tmp", "9p", readOnly, false, false, false}, observerMountExpectation{cargoBuildGuestTarget, "workspace", "/tmp", "9p", false, false, false, false}), true
}

func (l *observationTraceLedger) charge(record helperRecord, bytes uint64) error {
	if l == nil || bytes == 0 {
		return observerFault{reason: "LIFECYCLE_ERROR"}
	}
	events := uint64(1)
	if record.Count != nil {
		events = *record.Count
	}
	diagnostic := FaultLedgerDiagnostic{l.events, l.maxEvents, l.bytes, l.maxBytes, events, bytes}
	if events > l.maxEvents-l.events {
		return observerFault{reason: "EVENT_LIMIT", ledger: diagnostic}
	}
	if bytes > l.maxBytes-l.bytes {
		return observerFault{reason: "BYTE_LIMIT", ledger: diagnostic}
	}
	l.events += events
	l.bytes += bytes
	return nil
}

func (o *SharedObserver) observationUsage(ledger *observationTraceLedger) (uint64, uint64, error) {
	if o == nil || ledger == nil {
		return 0, 0, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fault != nil {
		return 0, 0, o.fault
	}
	return ledger.events, ledger.bytes, nil
}

// pythonClosureExpectedTopology is selected by a trusted phase, never by a
// wheel or caller-provided mount string. Docker volume identity is checked by
// the controller; this topology independently seals the gVisor guest mount.
func pythonClosureExpectedTopology(profile string, phase pythonClosurePhase) ([]observerMountExpectation, bool) {
	if !isPythonObserverProfile(profile) {
		return nil, false
	}
	base, ok := observerExpectedTopology(profile)
	if !ok {
		return nil, false
	}
	var readOnly bool
	switch phase {
	case pythonClosurePreparation, pythonClosureEnvironmentPreparation:
	case pythonClosureAnchor, pythonClosureObservation, pythonClosureEnvironmentAnchor, pythonClosureEnvironmentObservation:
		readOnly = true
	default:
		return nil, false
	}
	result := make([]observerMountExpectation, 0, len(base)+2)
	site := false
	for _, mount := range base {
		if mount.Mountpoint == pythonSitePath {
			site = true
			if phase == pythonClosureEnvironmentAnchor {
				continue
			}
			mount = observerMountExpectation{pythonSitePath, "workspace", "/", "9p", readOnly, false, false, false}
		}
		if mount.Mountpoint == environmentWorkspaceRoot && (phase == pythonClosureEnvironmentAnchor || phase == pythonClosureEnvironmentObservation) {
			mount = observerMountExpectation{environmentWorkspaceRoot, "workspace", "/", "9p", phase == pythonClosureEnvironmentAnchor, true, true, false}
		}
		result = append(result, mount)
	}
	if !site {
		return nil, false
	}
	if phase == pythonClosureEnvironmentPreparation {
		for _, kind := range []inspectionEnvironment{minimalEnvironment, developmentEnvironment} {
			result = append(result, observerMountExpectation{pythonEnvironmentPreparationPrefix + string(kind), "workspace", environmentWorkspaceRoot, "9p", false, false, false, false})
		}
	}
	return result, true
}

func isPythonObserverProfile(profile string) bool {
	switch profile {
	case "pypi-wheel", "pypi-wheel-pytorch-cpu", "pypi-wheel-pytorch-cu126", "pypi-wheel-pytorch-cu130", "pypi-wheel-pytorch-cu132":
		return true
	default:
		return false
	}
}

func encodeExpectedTopology(topology []observerMountExpectation) (string, bool) {
	if len(topology) == 0 || len(topology) > 64 {
		return "", false
	}
	entries := make([]string, 0, len(topology))
	for _, mount := range topology {
		if !normalizedObserverMountpoint(mount.Mountpoint) || !normalizedObserverMountpoint(mount.Parent) ||
			strings.ContainsAny(mount.Mountpoint+mount.Class+mount.Parent+mount.FSType, ",;|\"") {
			return "", false
		}
		bools := func(value bool) string {
			if value {
				return "1"
			}
			return "0"
		}
		entries = append(entries, strings.Join([]string{mount.Mountpoint, mount.Class, mount.Parent, mount.FSType,
			bools(mount.ReadOnly), bools(mount.NoExec), bools(mount.NoSUID), bools(mount.NoDev)}, "|"))
	}
	encoded := strings.Join(entries, ";")
	if len(encoded) == 0 || len(encoded) > 4096 {
		return "", false
	}
	return encoded, true
}

func normalizedObserverMountpoint(path string) bool {
	if path == "/" {
		return true
	}
	if !strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") || strings.Contains(path, "//") {
		return false
	}
	for _, component := range strings.Split(path[1:], "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

const ObserverControlEndpoint = "/run/heliopause-observer/haa-control.sock"

// observerControlEndpoint is immutable in production. Tests substitute a
// private Unixgram endpoint to exercise the request/ack protocol without
// exposing any test seam outside this package.
var observerControlEndpoint = ObserverControlEndpoint

func (d *FaultOutsideDiagnostic) UnmarshalJSON(payload []byte) error {
	type compact FaultOutsideDiagnostic
	var decoded compact
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*d = FaultOutsideDiagnostic(decoded)
	return nil
}

type helperRecord struct {
	ContainerID          string                 `json:"container_id"`
	Kind                 string                 `json:"kind"`
	Reason               string                 `json:"reason,omitempty"`
	FaultSite            string                 `json:"fault_site,omitempty"`
	FaultImageLocator    uint64                 `json:"fault_image_locator,omitempty"`
	FaultOpen            *FaultOpenDiagnostic   `json:"fault_open,omitempty"`
	FaultBudget          *FaultBudgetDiagnostic `json:"fault_budget,omitempty"`
	FaultRaw             *FaultRawDiagnostic    `json:"fault_raw,omitempty"`
	EventSource          string                 `json:"event_source,omitempty"`
	Family               string                 `json:"family,omitempty"`
	ProcessRelation      string                 `json:"process_relation,omitempty"`
	ProcessClass         string                 `json:"process_class,omitempty"`
	ClassificationReason string                 `json:"classification_reason,omitempty"`
	ParentRelation       string                 `json:"parent_relation,omitempty"`
	Count                *uint64                `json:"count,omitempty"`
}

type observerFault struct {
	reason, site     string
	stream           string
	imageLocator     uint64
	firstOutsideOpen FaultOpenDiagnostic
	open             FaultOpenDiagnostic
	budget           FaultBudgetDiagnostic
	raw              FaultRawDiagnostic
	ledger           FaultLedgerDiagnostic
}

func (e observerFault) Error() string                                   { return "observer stream is incomplete" }
func (e observerFault) TraceFaultReason() string                        { return e.reason }
func (e observerFault) TraceFaultSite() string                          { return e.site }
func (e observerFault) TraceFaultImageLocator() uint64                  { return e.imageLocator }
func (e observerFault) TraceFaultFirstOutsideOpen() FaultOpenDiagnostic { return e.firstOutsideOpen }
func (e observerFault) TraceFaultOpen() FaultOpenDiagnostic             { return e.open }
func (e observerFault) TraceFaultBudget() FaultBudgetDiagnostic         { return e.budget }
func (e observerFault) TraceFaultRaw() FaultRawDiagnostic               { return e.raw }
func (e observerFault) TraceFaultLedger() FaultLedgerDiagnostic         { return e.ledger }

const maximumHelperRecordBytes = 1024

// decodeHelperRecord validates only the fixed, normalized helper envelope. It
// intentionally does not expose or retain remote-sink protobuf payloads.
func decodeHelperRecord(payload []byte) (helperRecord, error) {
	if len(payload) == 0 || len(payload) > maximumHelperRecordBytes {
		return helperRecord{}, observerFault{reason: "ATTRIBUTION_FAILURE"}
	}
	var record helperRecord
	if err := json.Unmarshal(payload, &record); err != nil || !containerIDPattern.MatchString(record.ContainerID) || (record.Reason != "" && !validObserverReason(record.Reason)) || !validFaultSite(record) || !validRecordCount(record) || !validAttribution(record) {
		return helperRecord{}, observerFault{reason: "ATTRIBUTION_FAILURE"}
	}
	return record, nil
}

func validRecordCount(record helperRecord) bool {
	switch record.Kind {
	case "container-start", "stream-end", "stream-fault", "trusted-control-network", "trusted-bun-install-network":
		return record.Count == nil
	case "mount-anchors-ready":
		return record.Count == nil
	case "filesystem-workspace-access", "filesystem-workspace-create", "filesystem-workspace-write", "filesystem-workspace-rename", "filesystem-workspace-unlink", "filesystem-workspace-permission-operation", "filesystem-workspace-size-operation":
		return record.Count != nil && *record.Count >= 1 && *record.Count <= domain.MaximumObservationSummaryCount
	case "process-exec", "process-exec-expected", "process-exec-unexpected", "filesystem-outside-workspace", "network-attempt", "honeytoken-access":
		return record.Count == nil || (*record.Count == 1)
	default:
		return false
	}
}

func validAttribution(record helperRecord) bool {
	hasAttribution := record.EventSource != "" || record.Family != "" || record.ProcessRelation != "" || record.ProcessClass != "" || record.ClassificationReason != "" || record.ParentRelation != ""
	switch record.Kind {
	case "network-attempt":
		return validFixed(record.EventSource, "SOCKET", "CONNECT", "SENDTO", "SENDMSG", "SENDMMSG") && validFixed(record.Family, "INET", "INET6", "PACKET") &&
			validFixed(record.ProcessRelation, "BOOTSTRAP_ROOT", "BOOTSTRAP_CHILD", "DIRECT_EXEC_SESSION", "TRACKED_EXPECTED_GROUP", "TRACKED_UNEXPECTED_GROUP", "CONTROL_GROUP", "ARTIFACT_GROUP", "UNKNOWN") &&
			validFixed(record.ProcessClass, "SHELL", "PYTHON", "PIP", "NODE", "NPM", "GO", "ARTIFACT", "OTHER") && record.ClassificationReason == "" && record.ParentRelation == ""
	case "trusted-control-network":
		return validFixed(record.EventSource, "CONNECT", "SENDTO", "SENDMSG", "SENDMMSG") && validFixed(record.Family, "INET", "INET6") &&
			record.ProcessRelation == "DIRECT_EXEC_SESSION" && validFixed(record.ProcessClass, "SHELL", "PYTHON", "PIP", "NODE", "NPM", "GO", "ARTIFACT", "OTHER") && record.ClassificationReason == "" && record.ParentRelation == ""
	case "trusted-bun-install-network":
		return validFixed(record.EventSource, "CONNECT", "SENDTO", "SENDMSG", "SENDMMSG") && validFixed(record.Family, "INET", "INET6") &&
			record.ProcessRelation == "ARTIFACT_GROUP" && record.ProcessClass == "OTHER" && record.ClassificationReason == "" && record.ParentRelation == ""
	case "process-exec-unexpected":
		return record.EventSource == "SENTRY_EXEC" && record.Family == "" && record.ProcessRelation == "" &&
			validFixed(record.ProcessClass, "SHELL", "PYTHON", "PIP", "NODE", "NPM", "GO", "ARTIFACT", "SLEEP", "MKDIR", "CAT", "CHMOD", "OTHER") &&
			validFixed(record.ClassificationReason, "INVALID_PROCESS_IDENTITY", "START_TIME_MISMATCH", "CLASS_MISMATCH", "UNMODELED_PARENT", "BOOTSTRAP_ENDED", "DIRECT_EXEC_NOT_ALLOWED", "TRACKING_LIMIT", "UNKNOWN_CLASS", "ARTIFACT_ROLE", "ARTIFACT_LDCONFIG_QUERY", "OTHER") &&
			validFixed(record.ParentRelation, "BOOTSTRAP_ROOT", "BOOTSTRAP_CHILD", "TRACKED_PARENT", "TRACKED_GROUP", "ROOT", "UNTRACKED_PARENT", "ARTIFACT_GROUP", "UNKNOWN")
	default:
		return !hasAttribution
	}
}

func validFixed(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

func validObserverReason(reason string) bool {
	switch reason {
	case "OBSERVATION_PROFILE_INCOMPLETE", "EVENT_LIMIT", "BYTE_LIMIT", "READER_ERROR", "READER_TIMEOUT", "STREAM_FAULT", "ATTRIBUTION_FAILURE", "FINALIZATION_TIMEOUT", "UNKNOWN_EVENT_KIND", "CHANNEL_OVERFLOW", "CONTAINER_MISMATCH", "PROFILE_LOOKUP_FAILURE", "TOPOLOGY_INVALID", "TOPOLOGY_MISMATCH", "TOPOLOGY_MUTATION", "TOPOLOGY_NOT_READY", "SOCKET_AF_UNSPEC", "SOCKET_AF_NETLINK", "SOCKET_AF_PACKET", "SOCKET_OTHER_FAMILY", "CONNECT_ADDRESS_TOO_SHORT", "CONNECT_AF_UNSPEC", "CONNECT_AF_UNIX_INVALID_LENGTH", "CONNECT_AF_INET_INVALID_LENGTH", "CONNECT_AF_INET6_INVALID_LENGTH", "CONNECT_AF_NETLINK_INVALID_LENGTH", "CONNECT_AF_PACKET_INVALID_LENGTH", "CONNECT_UNKNOWN_FAMILY", "RAW_SYSCALL_INVALID", "FD_STATE_UNKNOWN", "FD_STATE_LIMIT", "EXEC_CORRELATION_INVALID", "PROCESS_PROVENANCE_UNKNOWN", "PROCESS_IDENTITY_REUSED", "CLONE_PROVENANCE_INVALID", "PROCESS_STATE_LIMIT", "CONTAINER_ROOT_INVALID", "CONTAINER_ROOT_DUPLICATE":
		return true
	default:
		return false
	}
}

// NewSharedObserver binds the HAA-only output endpoint used by the pinned helper.
func NewSharedObserver(endpoint string) (*SharedObserver, error) {
	return newSharedObserver(endpoint, true)
}

// newExclusiveSharedObserver is reserved for the process-scoped production
// supervisor. It never removes an existing pathname because that pathname may
// belong to another supervisor or a prior failed run.
func newExclusiveSharedObserver(endpoint string) (*SharedObserver, error) {
	return newSharedObserver(endpoint, false)
}

func newSharedObserver(endpoint string, removeStale bool) (*SharedObserver, error) {
	if endpoint == "" {
		return nil, errors.New("observer output endpoint is required")
	}
	if _, err := os.Lstat(endpoint); err == nil && !removeStale {
		return nil, errors.New("observer output endpoint is already owned")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("inspect observer output endpoint")
	}
	if removeStale {
		if err := os.Remove(endpoint); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("remove stale observer endpoint")
		}
	}
	listener, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: endpoint, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(endpoint, 0o600); err != nil {
		_ = listener.Close()
		return nil, errors.New("protect observer output endpoint")
	}
	endpointID, err := os.Lstat(endpoint)
	if err != nil {
		_ = listener.Close()
		return nil, errors.New("capture observer output endpoint identity")
	}
	observer := &SharedObserver{listener: listener, endpoint: endpoint, endpointID: endpointID, streams: make(map[string]*sharedTraceReader), sessions: make(map[string]*observerSecuritySession), diagnostic: os.Stderr}
	go observer.receive()
	return observer, nil
}

func (o *SharedObserver) endpointIdentity() (string, os.FileInfo) {
	if o == nil {
		return "", nil
	}
	return o.endpoint, o.endpointID
}

func (o *SharedObserver) Fail(err error) {
	if err == nil {
		err = errors.New("observer failed")
	}
	o.fail(err)
}

// setFailStop binds the observer to its owning supervisor's exact helper
// process handle. It is configured only during trusted composition.
func (o *SharedObserver) setFailStop(failStop func(context.Context) error, helperDone <-chan struct{}) {
	o.mu.Lock()
	o.failStop = failStop
	o.helperDone = helperDone
	o.mu.Unlock()
}

func (o *SharedObserver) failStopHelper(ctx context.Context) error {
	if o == nil || ctx == nil {
		return observerFault{reason: "LIFECYCLE_ERROR"}
	}
	o.mu.Lock()
	stop := o.failStop
	o.mu.Unlock()
	if stop == nil {
		return observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return stop(ctx)
}

// Close stops the trusted listener and removes its local endpoint. It is safe
// to call more than once.
func (o *SharedObserver) Close() error {
	if o == nil || o.listener == nil {
		return nil
	}
	o.closeOnce.Do(func() {
		o.beginClose()
		o.mu.Lock()
		batch := o.detachStreamsLocked()
		o.mu.Unlock()
		o.closeErr = o.listener.Close()
		o.completeTeardown(batch)
		o.teardowns.Wait()
	})
	return o.closeErr
}

func (o *SharedObserver) beginClose() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closing = true
	if o.fault == nil && len(o.streams) != 0 {
		o.fault = observerFault{reason: "LIFECYCLE_ERROR"}
	}
	for _, session := range o.sessions {
		requestObserverSessionTeardown(session)
	}
	for _, reader := range o.streams {
		closeSharedTraceReaderDone(reader)
	}
}

func (o *SharedObserver) Start(_ context.Context, containerID string) (TraceReader, error) {
	if o == nil || o.listener == nil || !containerIDPattern.MatchString(containerID) {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fault != nil {
		return nil, o.fault
	}
	if o.closing {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	if _, exists := o.streams[containerID]; exists {
		return nil, observerFault{reason: "PREVIOUS_TRACE_NOT_FINALIZED"}
	}
	reader := &sharedTraceReader{observer: o, records: make(chan TraceRecord, defaultTraceBudget.events+1), done: make(chan struct{}), mountReady: make(chan struct{}), budget: defaultTraceBudget, profile: "default", attributionCounts: make(map[string]uint64)}
	o.streams[containerID] = reader
	return reader, nil
}

func (o *SharedObserver) StartProfile(ctx context.Context, containerID, profile string) (TraceReader, error) {
	return o.startProfile(ctx, containerID, profile, nil)
}

// StartPNPMTargetLifecycleProfile admits only the fixed separately attested
// project mount. Ordinary npm lifecycle callers retain their original topology.
func (o *SharedObserver) StartPNPMTargetLifecycleProfile(ctx context.Context, containerID string) (TraceReader, error) {
	topology, ok := pnpmTargetLifecycleExpectedTopology()
	if !ok {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return o.startProfile(ctx, containerID, "npm-lifecycle", topology)
}

// StartBunTargetLifecycleProfile adds only the separately attested Bun project.
func (o *SharedObserver) StartBunTargetLifecycleProfile(ctx context.Context, containerID string) (TraceReader, error) {
	topology, ok := bunTargetLifecycleExpectedTopology()
	if !ok {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return o.startProfile(ctx, containerID, "npm-lifecycle", topology)
}

// StartNPMProjectTargetLifecycleProfile adds only the separately attested
// Node project workspace used by this complete npm inspection request.
func (o *SharedObserver) StartNPMProjectTargetLifecycleProfile(ctx context.Context, containerID string) (TraceReader, error) {
	topology, ok := nodeMaterializationExpectedTopology()
	if !ok {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return o.startProfile(ctx, containerID, "npm-lifecycle", topology)
}

// StartBunRuntimeTargetLifecycleProfile uses the separately attested native
// runtime volume. Ordinary Node-only Bun and PNPM sessions keep their topology.
func (o *SharedObserver) StartBunRuntimeTargetLifecycleProfile(ctx context.Context, containerID string) (TraceReader, error) {
	topology, ok := bunRuntimeTargetLifecycleExpectedTopology()
	if !ok {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return o.startProfile(ctx, containerID, "npm-lifecycle", topology)
}

func (o *SharedObserver) StartGoBuildInputProfile(ctx context.Context, containerID string, readOnly bool, budget *observationTraceLedger) (TraceReader, error) {
	if budget == nil {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	topology, ok := goBuildInputExpectedTopology(readOnly)
	if !ok {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return o.startProfileWithBudget(ctx, containerID, goBuildProfile, topology, budget)
}

func (o *SharedObserver) StartGoBuildOutputProfile(ctx context.Context, containerID string, readOnly bool, budget *observationTraceLedger) (TraceReader, error) {
	topology, ok := goBuildOutputExpectedTopology(readOnly)
	if budget == nil || !ok {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return o.startProfileWithBudget(ctx, containerID, goBuildProfile, topology, budget)
}

func (o *SharedObserver) StartCargoBuildProfile(ctx context.Context, containerID string, readOnly bool, budget *observationTraceLedger) (TraceReader, error) {
	topology, ok := cargoBuildExpectedTopology(readOnly)
	if budget == nil || !ok {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	return o.startProfileWithBudget(ctx, containerID, cargoBuildProfile, topology, budget)
}

func (o *SharedObserver) StartPythonClosureProfile(ctx context.Context, containerID, profile string, phase pythonClosurePhase) (TraceReader, error) {
	return o.StartPythonClosureProfileWithBudget(ctx, containerID, profile, phase, nil)
}

func (o *SharedObserver) StartPythonClosureProfileWithBudget(ctx context.Context, containerID, profile string, phase pythonClosurePhase, budget *observationTraceLedger, supplies ...*responderSupply) (TraceReader, error) {
	topology, ok := pythonClosureExpectedTopology(profile, phase)
	if !ok || len(supplies) > 1 || len(supplies) == 1 && phase != pythonClosureEnvironmentObservation {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	if len(supplies) == 1 {
		var err error
		topology, err = supplies[0].expectedTopology(topology)
		if err != nil {
			return nil, err
		}
	}
	return o.startProfileWithBudget(ctx, containerID, profile, topology, budget)
}

func (o *SharedObserver) startProfile(ctx context.Context, containerID, profile string, topology []observerMountExpectation) (TraceReader, error) {
	return o.startProfileWithBudget(ctx, containerID, profile, topology, nil)
}

func (o *SharedObserver) startProfileWithBudget(ctx context.Context, containerID, profile string, topology []observerMountExpectation, transactionBudget *observationTraceLedger) (TraceReader, error) {
	if ctx == nil || profile == "" {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	o.mu.Lock()
	fault, closing, helperDone := o.fault, o.closing, o.helperDone
	o.mu.Unlock()
	if fault != nil {
		return nil, fault
	}
	if closing {
		return nil, observerFault{reason: "LIFECYCLE_ERROR"}
	}
	var session *observerSecuritySession
	var err error
	if topology == nil {
		session, err = registerObserverProfile(ctx, containerID, profile)
	} else {
		session, err = registerObserverProfileWithTopology(ctx, containerID, profile, topology)
	}
	if err != nil {
		return nil, err
	}
	session.mu.Lock()
	session.failStop = o.failStopHelper
	session.helperDone = helperDone
	session.mu.Unlock()
	budget := traceBudgetForProfile(profile)
	shared := &sharedTraceReader{
		observer:          o,
		records:           make(chan TraceRecord, budget.events+1),
		done:              make(chan struct{}),
		mountReady:        make(chan struct{}),
		budget:            budget,
		profile:           profile,
		attributionCounts: make(map[string]uint64),
		session:           session,
		transactionBudget: transactionBudget,
	}
	// The reader/session relationship is complete before either is reachable
	// through SharedObserver maps. This closes the profile-publication race with
	// Phase 1 teardown.
	o.mu.Lock()
	hook := o.startProfileBeforePublication
	o.mu.Unlock()
	if hook != nil {
		hook(session)
	}

	var publicationErr error
	o.mu.Lock()
	switch {
	case o.fault != nil:
		publicationErr = o.fault
	case o.closing:
		publicationErr = observerFault{reason: "LIFECYCLE_ERROR"}
	case o.streams[containerID] != nil || o.sessions[containerID] != nil:
		publicationErr = observerFault{reason: "PREVIOUS_TRACE_NOT_FINALIZED"}
	default:
		// This is the sole publication point for a profiled reader. Phase 1
		// teardown either observes this complete relationship or rejects this
		// publication after it has detached the observer maps.
		o.streams[containerID] = shared
		o.sessions[containerID] = session
	}
	o.mu.Unlock()
	if publicationErr != nil {
		// registerObserverProfile already created exact observer authority. It
		// must be terminally invalidated outside SharedObserver.mu, because this
		// cleanup can wait for lifecycleGate and use the control peer.
		if cleanupErr := invalidateObserverSession(ctx, session); cleanupErr != nil {
			return nil, errors.Join(publicationErr, cleanupErr)
		}
		return nil, publicationErr
	}
	return shared, nil
}

func validObserverProfile(profile string) bool {
	_, ok := observerExpectedTopology(profile)
	return ok
}

func (o *SharedObserver) receive() {
	buffer := make([]byte, 1024)
	for {
		size, _, err := o.listener.ReadFromUnix(buffer)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				o.fail(errors.New("observer stream failed"))
			}
			return
		}
		record, err := decodeHelperRecord(buffer[:size])
		if err != nil {
			o.fail(err)
			return
		}
		o.mu.Lock()
		if o.closing || o.fault != nil {
			o.mu.Unlock()
			return
		}
		reader := o.streams[record.ContainerID]
		if reader == nil {
			o.mu.Unlock()
			o.fail(observerFault{reason: "ATTRIBUTION_FAILURE"})
			return
		}
		if (record.Kind == "trusted-bun-install-network" && reader.profile != bunProjectResolverProfile) ||
			(record.Kind == "trusted-control-network" && reader.profile == sourceContentObserverProfile) {
			o.mu.Unlock()
			o.fail(observerFault{reason: "ATTRIBUTION_FAILURE"})
			return
		}
		if reader.profile == sourceContentObserverProfile &&
			(record.Kind == "process-exec-expected" || record.Kind == "stream-end") {
			select {
			case <-reader.mountReady:
			default:
				o.mu.Unlock()
				o.fail(observerFault{reason: "TOPOLOGY_INVALID"})
				return
			}
		}
		if reader.transactionBudget != nil {
			if budgetErr := reader.transactionBudget.charge(record, uint64(size)); budgetErr != nil {
				o.mu.Unlock()
				o.fail(budgetErr)
				return
			}
		}
		if record.Kind == "stream-fault" {
			o.sequence++
			o.writeAttributionDiagnostic(sharedAttributionDiagnostic{o.sequence, reader.profile, reader.attributionCounts})
			reason := record.Reason
			if reason == "" {
				reason = "STREAM_FAULT"
			}
			if o.fault == nil {
				fault := observerFault{reason: reason, site: record.FaultSite, imageLocator: record.FaultImageLocator}
				if record.FaultSite == "DROPPED_COUNT" {
					fault.stream = record.ContainerID
				}
				if record.FaultOpen != nil {
					fault.open = *record.FaultOpen
				}
				if record.FaultOpen != nil && record.FaultOpen.FirstOutside != nil {
					fault.firstOutsideOpen = record.FaultOpen.FirstOutside.openDiagnostic()
				}
				if record.FaultBudget != nil {
					fault.budget = *record.FaultBudget
				}
				if record.FaultRaw != nil {
					fault.raw = *record.FaultRaw
				}
				o.fault = fault
			}
			batch := o.detachStreamsLocked()
			o.mu.Unlock()
			o.completeTeardown(batch)
			return
		}
		if record.Kind == "stream-end" {
			delete(o.streams, record.ContainerID)
			delete(o.sessions, record.ContainerID)
			o.sequence++
			o.writeAttributionDiagnostic(sharedAttributionDiagnostic{o.sequence, reader.profile, reader.attributionCounts})
			// A normal terminal stream only revokes its own authority. Other
			// concurrent closure phases (especially the persistent anchor)
			// must retain their independent observer sessions.
			batch := o.beginSingleTeardownLocked(reader.session)
			o.trackTeardownLocked(batch)
			closeSharedTraceReaderDone(reader)
			o.mu.Unlock()
			go o.completeTeardown(batch)
			continue
		}
		if record.Kind == "container-start" {
			o.mu.Unlock()
			continue
		}
		if record.Kind == "mount-anchors-ready" {
			select {
			case <-reader.mountReady:
				o.mu.Unlock()
				o.fail(observerFault{reason: "TOPOLOGY_INVALID"})
				return
			default:
				close(reader.mountReady)
			}
			o.mu.Unlock()
			continue
		}
		if record.Kind == "trusted-control-network" || record.Kind == "trusted-bun-install-network" {
			if key := attributionKey(record); key != "" {
				reader.attributionCounts[key]++
			}
			o.mu.Unlock()
			continue
		}
		if _, _, ok := traceObservation(record.Kind); !ok {
			o.mu.Unlock()
			o.fail(observerFault{reason: "UNKNOWN_EVENT_KIND"})
			return
		}
		if key := attributionKey(record); key != "" {
			reader.attributionCounts[key]++
		}
		count := uint64(1)
		if record.Count != nil {
			count = *record.Count
		}
		select {
		case reader.records <- TraceRecord{Kind: record.Kind, Bytes: uint64(size), Count: count}:
		default:
			o.mu.Unlock()
			o.fail(observerFault{reason: "CHANNEL_OVERFLOW"})
			return
		}
		o.mu.Unlock()
	}
}

func (o *SharedObserver) fail(err error) {
	o.mu.Lock()
	if o.fault == nil {
		o.fault = err
	}
	batch := o.detachStreamsLocked()
	o.mu.Unlock()
	o.completeTeardown(batch)
}

// rejectForHelperStop latches rejection before requesting process termination.
// The caller can own a direct-exec lease, so this must not wait for teardown.
func (o *SharedObserver) rejectForHelperStop(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fault == nil {
		o.fault = err
	}
	for _, session := range o.sessions {
		session.mu.Lock()
		requestObserverSessionTeardownLocked(session)
		markObserverSessionPoisonedLocked(session)
		session.mu.Unlock()
	}
	for _, reader := range o.streams {
		closeSharedTraceReaderDone(reader)
	}
}

func (o *SharedObserver) detachStreamsLocked() sharedObserverTeardownBatch {
	batch := o.beginTeardownLocked()
	for _, reader := range o.streams {
		closeSharedTraceReaderDone(reader)
		batch.add(reader.session)
	}
	o.streams = make(map[string]*sharedTraceReader)
	o.sessions = make(map[string]*observerSecuritySession)
	o.trackTeardownLocked(batch)
	return batch
}

// Register work before releasing mu. Close detaches the last sessions under
// the same lock before waiting, and no later receive or registration can add work.
func (o *SharedObserver) trackTeardownLocked(batch sharedObserverTeardownBatch) {
	if len(batch.sessions) != 0 {
		o.teardowns.Add(1)
	}
}

type sharedObserverTeardownBatch struct {
	sessions     []*observerSecuritySession
	seen         map[*observerSecuritySession]struct{}
	afterPhase1  func()
	beforePhase2 func(*observerSecuritySession)
	afterPhase2  func(*observerSecuritySession)
}

// beginTeardownLocked is Phase 1. SharedObserver.mu is held. It records
// irreversible session intent but never waits for a lifecycle gate or peer.
func (o *SharedObserver) beginTeardownLocked() sharedObserverTeardownBatch {
	batch := sharedObserverTeardownBatch{
		seen:         make(map[*observerSecuritySession]struct{}),
		afterPhase1:  o.teardownAfterPhase1,
		beforePhase2: o.teardownBeforePhase2,
		afterPhase2:  o.teardownAfterPhase2,
	}
	for _, session := range o.sessions {
		batch.add(session)
	}
	return batch
}

func (o *SharedObserver) beginSingleTeardownLocked(session *observerSecuritySession) sharedObserverTeardownBatch {
	batch := sharedObserverTeardownBatch{
		seen:         make(map[*observerSecuritySession]struct{}),
		afterPhase1:  o.teardownAfterPhase1,
		beforePhase2: o.teardownBeforePhase2,
		afterPhase2:  o.teardownAfterPhase2,
	}
	batch.add(session)
	return batch
}

func (b *sharedObserverTeardownBatch) add(session *observerSecuritySession) {
	if session == nil {
		return
	}
	if _, exists := b.seen[session]; exists {
		return
	}
	b.seen[session] = struct{}{}
	requestObserverSessionTeardown(session)
	b.sessions = append(b.sessions, session)
}

// completeTeardown is Phase 2. SharedObserver.mu is not held, so an external
// teardown can wait for an owner without creating a SharedObserver.mu to
// lifecycleGate lock edge.
func (o *SharedObserver) completeTeardown(batch sharedObserverTeardownBatch) {
	if len(batch.sessions) == 0 {
		return
	}
	defer o.teardowns.Done()
	if batch.afterPhase1 != nil {
		batch.afterPhase1()
	}
	for _, session := range batch.sessions {
		if batch.beforePhase2 != nil {
			batch.beforePhase2(session)
		}
		forgetObserverSession(session)
		if batch.afterPhase2 != nil {
			batch.afterPhase2(session)
		}
	}
}

func closeSharedTraceReaderDone(reader *sharedTraceReader) {
	if reader == nil {
		return
	}
	select {
	case <-reader.done:
	default:
		close(reader.done)
	}
}

type sharedTraceReader struct {
	observer          *SharedObserver
	records           chan TraceRecord
	done              chan struct{}
	mountReady        chan struct{}
	budget            traceBudget
	profile           string
	attributionCounts map[string]uint64
	session           *observerSecuritySession
	transactionBudget *observationTraceLedger
}

// AwaitMountAnchors is intentionally available only on the trusted shared
// observer implementation. A socket-ready helper is not sufficient: this
// waits for its authoritative topology reconciliation acknowledgement.
func (o *SharedObserver) AwaitMountAnchors(ctx context.Context, containerID string) error {
	if o == nil || ctx == nil || !containerIDPattern.MatchString(containerID) {
		return observerFault{reason: "LIFECYCLE_ERROR"}
	}
	o.mu.Lock()
	reader := o.streams[containerID]
	fault := o.fault
	o.mu.Unlock()
	if fault != nil || reader == nil {
		if fault != nil {
			return fault
		}
		return observerFault{reason: "TOPOLOGY_NOT_READY"}
	}
	select {
	case <-reader.mountReady:
		return nil
	case <-reader.done:
		o.mu.Lock()
		err := o.fault
		o.mu.Unlock()
		if err != nil {
			return err
		}
		return observerFault{reason: "TOPOLOGY_NOT_READY"}
	case <-ctx.Done():
		return observerFault{reason: "TOPOLOGY_NOT_READY"}
	}
}

type sharedAttributionDiagnostic struct {
	sequence uint64
	profile  string
	counts   map[string]uint64
}

func attributionKey(record helperRecord) string {
	switch record.Kind {
	case "network-attempt":
		return strings.Join([]string{"NETWORK", record.EventSource, record.Family, record.ProcessRelation, record.ProcessClass}, "/")
	case "trusted-control-network":
		return strings.Join([]string{"NETWORK", "TRUSTED_CONTROL", record.EventSource, record.Family, record.ProcessRelation, record.ProcessClass}, "/")
	case "trusted-bun-install-network":
		return strings.Join([]string{"NETWORK", "TRUSTED_BUN_INSTALL", record.EventSource, record.Family, record.ProcessRelation, record.ProcessClass}, "/")
	case "process-exec-unexpected":
		return strings.Join([]string{"PROCESS", record.EventSource, record.ProcessClass, record.ClassificationReason, record.ParentRelation}, "/")
	default:
		return ""
	}
}

func (o *SharedObserver) writeAttributionDiagnostic(d sharedAttributionDiagnostic) {
	if o.diagnostic == nil || len(d.counts) == 0 {
		return
	}
	keys := make([]string, 0, len(d.counts))
	for key := range d.counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", key, d.counts[key]))
	}
	_, _ = fmt.Fprintf(o.diagnostic, "observer_attribution sequence=%d profile=%s counts=%s\n", d.sequence, d.profile, strings.Join(parts, ","))
}

func (r *sharedTraceReader) traceBudget() traceBudget { return r.budget }

func (r *sharedTraceReader) Next(ctx context.Context) (TraceRecord, error) {
	// A stream-end datagram can arrive immediately after a final observation.
	// Preserve already accepted observations before reporting normal EOF.
	select {
	case record := <-r.records:
		return record, nil
	default:
	}
	select {
	case record := <-r.records:
		return record, nil
	case <-r.done:
		select {
		case record := <-r.records:
			return record, nil
		default:
		}
		r.observer.mu.Lock()
		err := r.observer.fault
		r.observer.mu.Unlock()
		if err != nil {
			return TraceRecord{}, err
		}
		return TraceRecord{}, io.EOF
	case <-ctx.Done():
		return TraceRecord{}, ctx.Err()
	}
}

// Fault sites are diagnostic enums from the pinned helper, never policy input.
func validFaultSite(record helperRecord) bool {
	if record.FaultRaw != nil {
		r := record.FaultRaw
		for _, operation := range []string{r.FDLastOperation, r.FDPreviousOperation} {
			if operation != "" && !validFixed(operation, "SOCKET", "SOCKETPAIR", "CLOSE", "DUP", "FCNTL", "CLONE", "EXEC", "CLOSE_RANGE") {
				return false
			}
		}
		if (r.FDLastOperation == "" && (r.FDLastFamily != 0 || r.FDPreviousOperation != "")) ||
			(r.FDPreviousOperation == "" && r.FDPreviousFamily != 0) {
			return false
		}
		if (r.SocketpairObserved && r.SocketpairSource != "GUEST_RETURN_BUFFER") ||
			(!r.SocketpairObserved && (r.SocketpairFDMatch || r.SocketpairDomain != 0 || r.SocketpairType != 0 || r.SocketpairSource != "")) {
			return false
		}
		if record.Kind != "stream-fault" || record.Reason != "FD_STATE_UNKNOWN" || record.FaultSite != "RAW" ||
			!validFixed(r.Check, "ARGUMENT", "TABLE", "DESCRIPTOR", "CLASSIFICATION", "FAMILY") ||
			(r.Sysno != 44 && r.Sysno != 46 && r.Sysno != 307 && r.Sysno != 206 && r.Sysno != 211 && r.Sysno != 269) ||
			!validFixed(r.KernelImage, "UNKNOWN", "BOUNDARY", "SETPRIV", "SHELL", "ENV", "NPM_CLI", "NODE", "CARGO", "TAR", "RUSTC", "GCC", "COLLECT2", "LLD_LAUNCHER", "RUST_LLD") ||
			!validFixed(r.Role, "CONTROL", "ARTIFACT", "UNKNOWN") || !validFixed(r.Provenance, "OCI_ROOT", "DIRECT_EXEC_ROOT", "CLONE_CHILD", "UNKNOWN") {
			return false
		}
	}
	if record.FaultBudget != nil {
		b := record.FaultBudget
		if record.Kind != "stream-fault" || record.Reason != "EVENT_LIMIT" || record.FaultSite != "EVENT_LIMIT" || b.Limit == 0 || b.Limit > maximumPyTorchCPUTraceEvents || b.Charged > b.Limit || b.Close > b.Charged || b.Fcntl > b.Charged || b.Raw > b.Charged || b.Other > b.Charged || b.Close+b.Fcntl+b.Raw+b.Other > b.Charged || b.Workspace > maximumTraceEvents {
			return false
		}
	}
	if record.FaultOpen != nil {
		opens := []*FaultOpenDiagnostic{record.FaultOpen}
		if first := record.FaultOpen.FirstOutside; first != nil {
			if record.Kind != "stream-fault" || record.Reason != "STREAM_FAULT" || record.FaultBudget != nil || record.FaultRaw != nil || first.PathLocator == 0 {
				return false
			}
			compact := first.openDiagnostic()
			opens = append(opens, &compact)
		}
		for _, open := range opens {
			if open.RustcArgc > 33 {
				return false
			}
			if record.Kind != "stream-fault" || !validFixed(record.FaultSite, "OPEN_RESULT_CLASSIFICATION_IMAGE", "OPEN_RESULT_CLASSIFICATION_PROC", "OPEN_RESULT_CLASSIFICATION_SYS", "OPEN_RESULT_CLASSIFICATION_OTHER", "OPEN_RESULT_CLASSIFICATION_PROCESS_NAME") ||
				!validFixed(open.Image, "SHELL", "PYTHON", "PIP", "NODE", "NPM", "GO", "ARTIFACT", "SLEEP", "MKDIR", "CAT", "CHMOD", "OTHER") ||
				(open.KernelImage != "" && !validFixed(open.KernelImage, "UNKNOWN", "BOUNDARY", "SETPRIV", "SHELL", "ENV", "NPM_CLI", "NODE", "CARGO", "TAR", "RUSTC", "GCC", "COLLECT2", "LLD_LAUNCHER", "RUST_LLD")) ||
				!validFixed(open.Role, "CONTROL", "ARTIFACT", "UNKNOWN") || !validFixed(open.Provenance, "OCI_ROOT", "DIRECT_EXEC_ROOT", "CLONE_CHILD", "UNKNOWN") ||
				!validFixed(open.Subject, "DEV_NULL", "PROC_SELF_AUXV", "PROC_SELF_MAPS", "PROC_SELF_STATM", "PROC_SELF_CGROUP", "PROC_SELF_COMM", "PROC_THREAD_COMM", "PROC_PARENT_COMM", "PROC_SELF_MOUNTINFO", "VM_OVERCOMMIT_MEMORY", "THP_PAGE_SIZE", "CGROUP_CPU_QUOTA", "OCI_IMAGE", "OTHER") ||
				!validFixed(open.Mount, "oci-root", "system", "workspace", "helper") {
				return false
			}
		}
	}
	if record.FaultImageLocator != 0 && (record.Kind != "stream-fault" || record.FaultSite != "OPEN_RESULT_CLASSIFICATION_IMAGE") {
		return false
	}
	if record.FaultSite == "" {
		return true
	}
	if record.Kind != "stream-fault" {
		return false
	}
	switch record.FaultSite {
	case "FILESYSTEM_MUTATION", "NONE", "RECV_TRUNC", "RECV_SHORT", "PROFILE_LOOKUP", "EVENT_LIMIT", "HEADER_SIZE", "DROPPED_COUNT", "CONTAINER_START", "SENTRY_CLONE", "SENTRY_EXIT_NOTIFY_PARENT", "SENTRY_EXEC", "EXEC_SYSCALL", "OPEN", "OPEN_RESULT", "OPEN_RESULT_ENVELOPE", "OPEN_RESULT_CORRELATION", "OPEN_RESULT_FAILURE_FORMAT", "OPEN_RESULT_SUCCESS_FORMAT", "OPEN_RESULT_ANCHOR", "OPEN_RESULT_SHADOW", "OPEN_RESULT_CLASSIFICATION", "OPEN_RESULT_CLASSIFICATION_PROCESS_NAME", "OPEN_RESULT_CLASSIFICATION_PROC", "OPEN_RESULT_CLASSIFICATION_SYS", "OPEN_RESULT_CLASSIFICATION_IMAGE", "OPEN_RESULT_CLASSIFICATION_OTHER", "TOPOLOGY_SNAPSHOT", "TOPOLOGY_MUTATION", "CONNECT", "SOCKET", "RAW", "FD_TRACK", "UNKNOWN_MESSAGE", "RECV_ERROR", "UNSEALED_TOPOLOGY", "PENDING_SOCKETS", "PENDING_OPENS", "WORKSPACE_SEND":
		return true
	default:
		return false
	}
}
