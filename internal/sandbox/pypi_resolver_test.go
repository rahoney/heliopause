package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	artifactpypi "github.com/rahoney/heliopause/internal/artifact/pypi"
	"github.com/rahoney/heliopause/internal/core/domain"
	"github.com/rahoney/heliopause/internal/runtimeidentity"
)

const resolverTestSHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestPyTorchResolverCacheRequiresPinnedLocalImage(t *testing.T) {
	image := runtimeidentity.PythonResolverImageConfig
	for _, test := range []struct{ name, result, want string }{
		{"exact cache", image + "\n", image},
		{"unavailable cache", "", ""},
		{"other local image", runtimeidentity.PythonResolverBaseConfig, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := map[string]string{
				"docker version --format {{.Server.Version}}": runtimeidentity.DockerMinimumEngine,
				"runsc --version":      canonicalRunscVersionOutput,
				"runsc trace metadata": "Name: syscall/open_result\nName: syscall/socketpair_result\nName: sentry/mount_topology_snapshot\nName: sentry/mount_topology_mutation\nName: sentry/filesystem_mutation\n",
				"docker image inspect " + pythonImageReference + " --format {{.Id}}": runtimeidentity.PythonResolverBaseConfig,
			}
			if test.result != "" {
				output["docker image inspect --format {{.Id}} "+image] = test.result
			}
			capability, err := probePyTorchResolver(context.Background(), "linux", "amd64", fakeExecutor{outputs: output})
			if err != nil || !capability.Available || capability.Runtime != PinnedPythonRuntime() || capability.resolverImage != test.want {
				t.Fatalf("resolver probe returned %#v, %v", capability, err)
			}
		})
	}
}

func TestPyPIResolverKeepsSourceOwnershipAndCanonicalRootMetadataBudget(t *testing.T) {
	for _, tc := range []struct {
		root  string
		files int
		want  bool
	}{
		{"pypi", 1, true}, {"pypi", 4232, false},
		{"cpu", 4232, true}, {"cu126", 4232, true}, {"cu130", 4232, true}, {"cu132", 4232, true},
		{"cpu", 8193, false}, {"cu126", 8193, false}, {"cu130", 8193, false}, {"cu132", 8193, false},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.root, tc.files), func(t *testing.T) {
			ctx := context.Background()
			if tc.root != "pypi" {
				profile, _ := artifactpypi.PyTorchProfile(tc.root)
				var err error
				ctx, err = artifactpypi.ContextWithResourcePolicy(ctx, profile)
				if err != nil {
					t.Fatal(err)
				}
			}
			page := pypiResolverSimpleJSON("child", "child-2.0-py3-none-any.whl", "")
			var more strings.Builder
			for n := 1; n < tc.files; n++ {
				filename := fmt.Sprintf("child-9.0.%d-py3-none-any.whl", n)
				fmt.Fprintf(&more, `,{"filename":%q,"url":%q,"hashes":{"sha256":%q},"requires-python":"","yanked":false,"size":123}`, filename, "https://files.pythonhosted.org/packages/"+filename, resolverTestSHA256)
			}
			page = strings.TrimSuffix(page, "]}") + more.String() + "]}"
			runner := &recordingRunner{responses: [][]byte{
				[]byte("0123456789abcdef"), []byte("172.30.0.0/24"), []byte("0123456789abcdef"), nil, nil,
				[]byte(runtimeidentity.PythonVersion + "\n"), []byte("pip " + runtimeidentity.PipVersion + " from pip\n"), []byte("cp314-cp314-manylinux_2_36_x86_64\n"), nil, nil,
				[]byte(pypiResolverReportJSON()), []byte(page), []byte(pypiResolverSimpleJSON("primary", "primary-1.0-py3-none-any.whl", ">=3.14")),
			}}
			observer := &recordingObserver{reader: &traceReader{records: []TraceRecord{{Kind: "network-attempt", Bytes: 1}}}}
			resolver, err := NewPyPIResolver(runner, pypiStaticEndpoints{}, observer, availablePythonProbe, &recordingResolverPolicyService{})
			if err != nil {
				t.Fatal(err)
			}
			reference, _ := artifactpypi.ParseReference("primary@1.0")
			resolution, err := resolver.ResolveDependencies(ctx, reference, domain.InstallContext{})
			if (err == nil) != tc.want {
				t.Fatalf("resolution=%v error=%v want success=%v", resolution, err, tc.want)
			}
			if !tc.want && (!strings.Contains(err.Error(), "reason=FILES_LIMIT") || len(resolution.Graph().Nodes()) != 0) {
				t.Fatalf("nonqualifying metadata yielded graph: %v %v", resolution, err)
			}
			if tc.want {
				for _, node := range resolution.Graph().Nodes() {
					if node.Artifact().Identity().Source() != artifactpypi.PublicPyPIProfile().Source() {
						t.Fatal("root budget changed node source ownership")
					}
				}
			}
		})
	}
}

func TestPyPIResolverUsesGVisorDefaultDenyLifecycleAndCrossChecks(t *testing.T) {
	t.Parallel()

	report := pypiResolverReportJSON()
	runner := &recordingRunner{responses: [][]byte{
		[]byte("0123456789abcdef"), []byte("172.30.0.0/24"),
		[]byte("0123456789abcdef"), nil, nil, []byte(runtimeidentity.PythonVersion + "\n"), []byte("pip " + runtimeidentity.PipVersion + " from /usr/local/lib/python3.14/site-packages/pip\n"), []byte("Compatible tags:\n  cp314-cp314-manylinux_2_36_x86_64\n"), nil, nil,
		[]byte(report), []byte(pypiResolverSimpleJSON("child", "child-2.0-py3-none-any.whl", "")), []byte(pypiResolverSimpleJSON("primary", "primary-1.0-py3-none-any.whl", ">=3.14")),
	}}
	observer := &recordingObserver{reader: &traceReader{records: []TraceRecord{{Kind: "network-attempt", Bytes: 1}}}}
	resolver, err := NewPyPIResolver(runner, pypiStaticEndpoints{}, observer, availablePythonProbe, &recordingResolverPolicyService{})
	if err != nil {
		t.Fatal(err)
	}
	reference, err := artifactpypi.ParseReference("Primary@1.0")
	if err != nil {
		t.Fatal(err)
	}
	target, _ := domain.NewInstallTarget("/tmp/target")
	installContext, _ := domain.NewInstallContext(target)
	resolution, err := resolver.ResolveDependencies(context.Background(), reference, installContext)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolution.Graph().Nodes()) != 2 || len(resolution.Graph().Edges()) != 1 || resolution.RuntimeIdentity() == "" || resolution.LockfileDigest().String() == "" {
		t.Fatalf("resolution = %#v", resolution)
	}
	if observer.containerID != "0123456789abcdef" {
		t.Fatalf("observer container = %q", observer.containerID)
	}
	if len(runner.calls) != 15 {
		t.Fatalf("command calls = %d: %#v", len(runner.calls), runner.calls)
	}
	assertPyPIResolverCreate(t, runner.calls[2].arguments)
	if got := runner.calls[4]; got.binary != "docker" || !slices.Equal(got.arguments, boundaryReadinessArguments(observer.containerID)) {
		t.Fatal("missing boundary readiness after start")
	}
	if got := runner.calls[5]; got.binary != "docker" || !slices.Contains(got.arguments, "python") || !strings.Contains(strings.Join(got.arguments, " "), "sys.version_info") {
		t.Fatal("expected Python version query immediately after readiness")
	}
	if got := runner.calls[9]; got.binary != "docker" || strings.Contains(strings.Join(got.arguments, " "), "--only-binary") || !strings.Contains(strings.Join(got.arguments, " "), "primary==1.0") {
		t.Fatalf("pip resolution command = %#v", got)
	}
	if got := runner.calls[len(runner.calls)-1]; got.binary != "docker" || got.arguments[0] != "network" || got.arguments[1] != "rm" {
		t.Fatalf("network policy cleanup missing: %#v", got)
	}
	for _, call := range runner.calls[len(runner.calls)-5:] {
		if !call.bounded {
			t.Fatalf("cleanup call is unbounded: %#v", call)
		}
	}
}

func TestPyPIResolverStopsBeforePythonWhenReadinessIsAmbiguous(t *testing.T) {
	t.Parallel()

	const id = "0123456789abcdef"
	runner := &recordingRunner{
		responses: [][]byte{[]byte(id), []byte("172.30.0.0/24"), []byte(id)},
		errors:    []error{4: errObserverAuthorityAmbiguous},
	}
	observer := &recordingObserver{reader: &traceReader{records: []TraceRecord{{Kind: "network-attempt", Bytes: 1}}}}
	resolver, err := NewPyPIResolver(runner, pypiStaticEndpoints{}, observer, availablePythonProbe, &recordingResolverPolicyService{})
	if err != nil {
		t.Fatal(err)
	}
	err = resolver.withPythonResolverSourceSession(context.Background(), artifactpypi.PublicPyPIProfile().Source(), func(context.Context, string, PythonRuntime) error {
		t.Fatal("resolver ran without boundary readiness")
		return nil
	})
	var unavailable boundaryReadinessFailure
	if !errors.As(err, &unavailable) || !errors.Is(unavailable.cause, errObserverAuthorityAmbiguous) {
		t.Fatalf("lost readiness error: %v", err)
	}
	if len(runner.calls) != 7 || !slices.Equal(runner.calls[4].arguments, boundaryReadinessArguments(id)) ||
		!slices.Equal(runner.calls[5].arguments, []string{"rm", "--force", id}) || !strings.HasPrefix(strings.Join(runner.calls[6].arguments, " "), "network rm ") {
		t.Fatal("expected one readiness check followed only by container and network cleanup")
	}
}

func TestPyPIResolverFailsClosedForObserverOrEndpointFailure(t *testing.T) {
	t.Parallel()

	reference, _ := artifactpypi.ParseReference("primary@1.0")
	target, _ := domain.NewInstallTarget("/tmp/target")
	installContext, _ := domain.NewInstallContext(target)
	tests := []struct {
		name      string
		endpoints NamedEndpointResolver
		observer  TraceObserver
		responses [][]byte
	}{
		{
			name:      "untrusted endpoint",
			endpoints: pypiUnsafeEndpoints{},
			observer:  &emptyObserver{},
		},
		{
			name:      "observer stream incomplete",
			endpoints: pypiStaticEndpoints{},
			observer:  &recordingObserver{reader: &traceReader{err: errors.New("observer ended")}},
			responses: [][]byte{[]byte("0123456789abcdef"), []byte("172.30.0.0/24"), []byte("0123456789abcdef"), nil, nil, []byte(runtimeidentity.PythonVersion), []byte("pip " + runtimeidentity.PipVersion + " from pip"), []byte("cp314-cp314-manylinux_2_36_x86_64"), nil, []byte(pypiResolverReportJSON()), []byte(pypiResolverSimpleJSON("child", "child-2.0-py3-none-any.whl", "")), []byte(pypiResolverSimpleJSON("primary", "primary-1.0-py3-none-any.whl", ">=3.14"))},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			runner := &recordingRunner{responses: test.responses}
			resolver, err := NewPyPIResolver(runner, test.endpoints, test.observer, availablePythonProbe, &recordingResolverPolicyService{})
			if err != nil {
				t.Fatal(err)
			}
			if resolution, err := resolver.ResolveDependencies(context.Background(), reference, installContext); err == nil || len(resolution.Graph().Nodes()) != 0 {
				t.Fatalf("ResolveDependencies() = %#v, %v", resolution, err)
			}
		})
	}
}

func TestPyPINetworkArgumentsPinOnlyExpectedIPv4Addresses(t *testing.T) {
	t.Parallel()

	addresses, arguments, err := pypiNetworkArguments(map[string][]netip.Addr{
		pypiIndexEndpoint:        {netip.MustParseAddr("1.1.1.1")},
		pypiDistributionEndpoint: {netip.MustParseAddr("2.2.2.2")},
	})
	if err != nil || len(addresses) != 2 || len(arguments) != 4 {
		t.Fatalf("pypiNetworkArguments() = %v, %v, %v", addresses, arguments, err)
	}
	if _, _, err := pypiNetworkArguments(map[string][]netip.Addr{
		pypiIndexEndpoint:        {netip.MustParseAddr("127.0.0.1")},
		pypiDistributionEndpoint: {netip.MustParseAddr("2.2.2.2")},
	}); err == nil {
		t.Fatal("pypiNetworkArguments accepted loopback endpoint")
	}
}

func TestPyTorchResolverErrorDoesNotRetainChildOutput(t *testing.T) {
	t.Parallel()
	profile, ok := artifactpypi.PyTorchProfile("cpu")
	if !ok {
		t.Fatal("CPU profile is missing")
	}
	reference, err := artifactpypi.ParseReferenceForSource("torch@2.9.1+cpu", profile.Source())
	if err != nil {
		t.Fatal(err)
	}
	rawChildOutput := "resolver-output-must-not-escape"
	runner := &recordingRunner{errors: []error{errors.New(rawChildOutput)}}
	resolver := &PyPIResolver{runner: runner, profile: profile}
	_, _, err = resolver.resolvePyTorchCandidate(context.Background(), "0123456789abcdef", PythonRuntime{}, reference, profile, "torch==2.9.1+cpu", nil, 4<<20)
	if err == nil || strings.Contains(err.Error(), rawChildOutput) {
		t.Fatalf("resolver error retained child output: %v", err)
	}
}

func TestPyTorchNetworkArgumentsIncludeOnlyCanonicalHosts(t *testing.T) {
	profile, ok := artifactpypi.PyTorchProfile("cu126")
	if !ok {
		t.Fatal("cu126 profile is missing")
	}
	addresses := map[string][]netip.Addr{}
	for _, host := range artifactpypiProfileEndpoints(profile) {
		addresses[host] = []netip.Addr{netip.MustParseAddr("1.1.1.1")}
	}
	all, arguments, err := resolverNetworkArguments(profile, addresses)
	if err != nil || len(all) != 1 || len(arguments) != len(addresses)*2 {
		t.Fatalf("PyTorch network arguments = %v, %v, %v", all, arguments, err)
	}
	if _, _, err := resolverNetworkArguments(profile, map[string][]netip.Addr{"download.pytorch.org": {netip.MustParseAddr("1.1.1.1")}}); err == nil {
		t.Fatal("PyTorch network arguments accepted an incomplete endpoint set")
	}
}

func TestPyTorchResolveArgumentsDoNotEnableCrossIndexSelection(t *testing.T) {
	profile, ok := artifactpypi.PyTorchProfile("cpu")
	if !ok {
		t.Fatal("cpu profile is missing")
	}
	arguments := strings.Join(pypiResolveArguments(profile, "torch==2.0.0+cpu"), " ")
	if !strings.Contains(arguments, "--index-url "+profile.IndexURL()) || !strings.Contains(arguments, "--no-deps") {
		t.Fatalf("PyTorch resolve arguments = %q", arguments)
	}
	if strings.Contains(arguments, "--extra-index-url") || strings.Contains(arguments, artifactpypi.PublicPyPIProfile().IndexURL()) {
		t.Fatalf("PyTorch resolve arguments enable cross-index selection: %q", arguments)
	}
}

func assertPyPIResolverCreate(t *testing.T, arguments []string) {
	t.Helper()
	joined := strings.Join(arguments, " ")
	for _, required := range []string{"--pull never", "--runtime " + gVisorRuntimeName, "--network haa-resolver-", "--read-only", "--cap-drop ALL", "no-new-privileges", "--add-host pypi.org:", "--add-host files.pythonhosted.org:", pythonImageReference} {
		if !strings.Contains(joined, required) {
			t.Errorf("create command missing %q: %q", required, joined)
		}
	}
	for _, forbidden := range []string{"--mount", "--volume", "-v ", "--privileged", "--network host", "/var/run/docker.sock"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("create command contains forbidden %q: %q", forbidden, joined)
		}
	}
}

func availablePythonProbe(context.Context) (PythonCapability, error) {
	return PythonCapability{Available: true, Runtime: PinnedPythonRuntime()}, nil
}

type pypiStaticEndpoints struct{}

func (pypiStaticEndpoints) Resolve(context.Context, []string) (map[string][]netip.Addr, error) {
	return map[string][]netip.Addr{
		pypiIndexEndpoint:        {netip.MustParseAddr("1.1.1.1")},
		pypiDistributionEndpoint: {netip.MustParseAddr("2.2.2.2")},
	}, nil
}

type pypiUnsafeEndpoints struct{}

func (pypiUnsafeEndpoints) Resolve(context.Context, []string) (map[string][]netip.Addr, error) {
	return map[string][]netip.Addr{
		pypiIndexEndpoint:        {netip.MustParseAddr("127.0.0.1")},
		pypiDistributionEndpoint: {netip.MustParseAddr("2.2.2.2")},
	}, nil
}

func pypiResolverSimpleJSON(project, filename, requiresPython string) string {
	return `{"meta":{"api-version":"1.4"},"name":"` + project + `","files":[{"filename":"` + filename + `","url":"https://files.pythonhosted.org/packages/` + filename + `","hashes":{"sha256":"` + resolverTestSHA256 + `"},"requires-python":"` + requiresPython + `","yanked":false,"size":123}]}`
}

func pypiResolverReportJSON() string {
	return "{\"version\":\"1\",\"pip_version\":\"" + runtimeidentity.PipVersion + "\",\"environment\":{\"implementation_name\":\"cpython\",\"implementation_version\":\"" + runtimeidentity.PythonVersion + "\",\"python_full_version\":\"" + runtimeidentity.PythonVersion + "\",\"platform_machine\":\"x86_64\",\"sys_platform\":\"linux\"},\"install\":[{\"download_info\":{\"url\":\"https://files.pythonhosted.org/packages/primary-1.0-py3-none-any.whl\",\"archive_info\":{\"hash\":\"sha256=" + resolverTestSHA256 + `","hashes":{"sha256":"` + resolverTestSHA256 + `"}}},"is_direct":false,"requested":true,"metadata":{"name":"primary","version":"1.0","requires_python":">=3.14","requires_dist":["child>=2"]}},{"download_info":{"url":"https://files.pythonhosted.org/packages/child-2.0-py3-none-any.whl","archive_info":{"hash":"sha256=` + resolverTestSHA256 + `","hashes":{"sha256":"` + resolverTestSHA256 + `"}}},"is_direct":false,"requested":false,"metadata":{"name":"child","version":"2.0","requires_python":"","requires_dist":[]}}]}`
}

func TestPyTorchFetchScriptsSendTruthfulUserAgentAndPreserveInvariants(t *testing.T) {
	t.Parallel()

	scripts := []struct {
		name         string
		script       string
		acceptHeader string
		maxBytes     int
	}{
		{
			name:         "PyTorch HTML index fetch script",
			script:       pytorchHTMLFetchScript,
			acceptHeader: "text/html",
			maxBytes:     4194304,
		},
		{
			name:         "PyTorch Core Metadata fetch script",
			script:       pytorchCoreMetadataFetchScript,
			acceptHeader: "text/plain, application/octet-stream",
			maxBytes:     2097152,
		},
	}

	for _, tt := range scripts {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// 1. Truthful User-Agent identity helox/0
			wantUserAgent := "'User-Agent':'" + heloxUserAgent + "'"
			if !strings.Contains(tt.script, wantUserAgent) {
				t.Errorf("%s missing truthful User-Agent %q in headers", tt.name, wantUserAgent)
			}
			if heloxUserAgent != "helox/0" {
				t.Errorf("heloxUserAgent = %q, want %q", heloxUserAgent, "helox/0")
			}

			// 2. Exact Accept header preserved
			wantAccept := "'Accept':'" + tt.acceptHeader + "'"
			if !strings.Contains(tt.script, wantAccept) {
				t.Errorf("%s missing expected Accept header %q", tt.name, wantAccept)
			}

			// 3. NoRedirect handler preserved
			if !strings.Contains(tt.script, "class NoRedirect(urllib.request.HTTPRedirectHandler):") ||
				!strings.Contains(tt.script, "def redirect_request(self, req, fp, code, msg, headers, newurl): return None") ||
				!strings.Contains(tt.script, "urllib.request.build_opener(NoRedirect).open(request") {
				t.Errorf("%s missing NoRedirect handler", tt.name)
			}

			// 4. HTTP status == 200 requirement preserved
			if !strings.Contains(tt.script, "response.status != 200") {
				t.Errorf("%s missing response.status == 200 requirement", tt.name)
			}

			// 5. Exact response URL equality preserved
			if !strings.Contains(tt.script, "response.geturl() != url") {
				t.Errorf("%s missing response.geturl() == url check", tt.name)
			}

			// 6. Bounded response handling preserved
			maxBytesStr := strconv.Itoa(tt.maxBytes)
			readLimitStr := strconv.Itoa(tt.maxBytes + 1)
			if !strings.Contains(tt.script, "int(length) > "+maxBytesStr) ||
				!strings.Contains(tt.script, "response.read("+readLimitStr+")") ||
				!strings.Contains(tt.script, "len(body) > "+maxBytesStr) {
				t.Errorf("%s missing bounded response handling for maxBytes %d", tt.name, tt.maxBytes)
			}
		})
	}
}

func TestPyTorchFetchScriptsConstructValidPythonRequests(t *testing.T) {
	t.Parallel()
	pythonPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available on host")
	}

	testCases := []struct {
		name       string
		script     string
		args       []string
		wantAccept string
	}{
		{
			name:       "PyTorch HTML Request",
			script:     pytorchHTMLFetchScript,
			args:       []string{"https://download.pytorch.org/whl/", "torch"},
			wantAccept: "text/html",
		},
		{
			name:       "PyTorch Core Metadata Request",
			script:     pytorchCoreMetadataFetchScript,
			args:       []string{"https://download-r2.pytorch.org/whl/cpu/torch-2.14.0%2Bcpu-cp314-cp314-manylinux_2_28_x86_64.whl.metadata"},
			wantAccept: "text/plain, application/octet-stream",
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inspectScript := strings.Split(tc.script, "response=")[0] +
				"print('UA:' + request.headers.get('User-agent', ''))\n" +
				"print('ACCEPT:' + request.headers.get('Accept', ''))\n"

			cmdArgs := append([]string{"-I", "-c", inspectScript}, tc.args...)
			cmd := exec.Command(pythonPath, cmdArgs...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("failed to evaluate request in Python: %v, output: %s", err, string(out))
			}
			outStr := string(out)
			if !strings.Contains(outStr, "UA:helox/0") {
				t.Errorf("expected User-Agent helox/0, got output:\n%s", outStr)
			}
			if !strings.Contains(outStr, "ACCEPT:"+tc.wantAccept) {
				t.Errorf("expected Accept %s, got output:\n%s", tc.wantAccept, outStr)
			}
		})
	}
}
