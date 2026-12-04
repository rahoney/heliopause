package publichttp

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func testRequest(t *testing.T) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, "https://registry.test/archive?token=secret-value", nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func testResponse(status int) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("verified"))}
}

func TestDoRecoversOnlyConnectionFailureWithinOneDeadline(t *testing.T) {
	calls := 0
	var firstDeadline time.Time
	var firstBudget time.Duration
	client := &http.Client{Timeout: time.Second, Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		deadline, ok := request.Context().Deadline()
		if !ok {
			t.Fatal("shared request deadline is missing")
		}
		budget, ok := request.Context().Value(connectBudgetKey{}).(time.Duration)
		if !ok || budget <= 0 {
			t.Fatal("per-dial budget is missing")
		}
		if calls == 1 {
			firstDeadline = deadline
			firstBudget = budget
			time.Sleep(10 * time.Millisecond)
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
		}
		if !deadline.Equal(firstDeadline) {
			t.Fatalf("retry deadline = %v, first = %v", deadline, firstDeadline)
		}
		if budget >= firstBudget {
			t.Fatalf("retry dial budget = %s, first = %s", budget, firstBudget)
		}
		return testResponse(http.StatusOK), nil
	})}
	response, err := Do(client, testRequest(t))
	if err != nil || calls != 2 || response.StatusCode != http.StatusOK {
		t.Fatalf("Do() = %v, %v; calls = %d", response, err, calls)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "verified" {
		t.Fatalf("response body = %q, %v", body, err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDoPersistentConnectionFailureKeepsSanitizedFirstAndLast(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
		}
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("private address detail")}
	})}
	_, err := Do(client, testRequest(t))
	if calls != 2 || err == nil || !strings.Contains(err.Error(), "first=connect_timeout last=connect_failure") {
		t.Fatalf("Do() error = %v; calls = %d", err, calls)
	}
	for _, secret := range []string{"secret-value", "private address detail", "registry.test"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error exposed %q: %v", secret, err)
		}
	}
}

func TestDoDoesNotRetrySecurityHTTPOrBodyFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result func() (*http.Response, error)
	}{
		{"TLS certificate", func() (*http.Response, error) { return nil, x509.UnknownAuthorityError{} }},
		{"wrapped TLS certificate", func() (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: x509.UnknownAuthorityError{}}
		}},
		{"HTTP status", func() (*http.Response, error) { return testResponse(http.StatusServiceUnavailable), nil }},
		{"incomplete body", func() (*http.Response, error) {
			response := testResponse(http.StatusOK)
			response.Body = &incompleteBody{}
			return response, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return tc.result()
			})}
			response, err := Do(client, testRequest(t))
			if calls != 1 {
				t.Fatalf("calls = %d", calls)
			}
			if strings.Contains(tc.name, "TLS certificate") {
				if err == nil || !strings.Contains(err.Error(), "tls_certificate_failure") {
					t.Fatalf("TLS error = %v", err)
				}
				return
			}
			if err != nil || response == nil {
				t.Fatalf("Do() = %v, %v", response, err)
			}
			if tc.name == "HTTP status" && response.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status = %d", response.StatusCode)
			}
			if tc.name == "incomplete body" {
				if _, err := io.ReadAll(response.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("body error = %v", err)
				}
			}
			_ = response.Body.Close()
		})
	}
}

func TestTransportRecoversOneFailedDialWithoutRepeatingResponse(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("verified"))
	}))
	defer server.Close()
	var dials atomic.Int32
	transport := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
		}
		return DialContext(ctx, network, address)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second}
	request, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := Do(client, request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "verified" || dials.Load() != 2 || requests.Load() != 1 {
		t.Fatalf("body=%q error=%v dials=%d requests=%d", body, err, dials.Load(), requests.Load())
	}
}

func TestDoRetriesTemporaryDNSButNotPermanentDNS(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dns   *net.DNSError
		calls int
	}{
		{"temporary", &net.DNSError{IsTemporary: true, Err: "private address"}, 2},
		{"permanent", &net.DNSError{Err: "private address"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, tc.dns
			})}
			_, err := Do(client, testRequest(t))
			if err == nil || calls != tc.calls || strings.Contains(err.Error(), "private address") {
				t.Fatalf("error=%v calls=%d", err, calls)
			}
		})
	}
}

func TestDoDoesNotRetryCancelledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := testRequest(t).WithContext(ctx)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		cancel()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.Canceled}
	})}
	_, err := Do(client, request)
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v calls=%d", err, calls)
	}
}

type incompleteBody struct{}

func (*incompleteBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (*incompleteBody) Close() error             { return nil }
