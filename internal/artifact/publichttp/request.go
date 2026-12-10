// Package publichttp owns bounded connection attempts for public Artifact GETs.
package publichttp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

const maximumConnectTime = 15 * time.Second

type connectBudgetKey struct{}

// DialContext gives each new connection a limit inside the request budget.
// net/http does not pass Client.Timeout's deadline to Transport.DialContext,
// so Do carries the chosen connection limit as a context value.
func DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	budget, ok := ctx.Value(connectBudgetKey{}).(time.Duration)
	if !ok || budget <= 0 || budget > maximumConnectTime {
		budget = maximumConnectTime
	}
	return (&net.Dialer{Timeout: budget, KeepAlive: 30 * time.Second}).DialContext(ctx, network, address)
}

// RequestError omits URLs and network addresses, including signed redirect
// query strings. Its two categories retain the first and final failure.
type RequestError struct {
	first, last string
	attempts    int
	cause       error
}

func (e *RequestError) Error() string {
	if e.attempts == 1 {
		return fmt.Sprintf("public GET failed: attempt=1 kind=%s", e.first)
	}
	return fmt.Sprintf("public GET failed: attempts=2 first=%s last=%s", e.first, e.last)
}

func (e *RequestError) Unwrap() error { return e.cause }

// LastKind returns a safe, stable category without a URL or network address.
func (e *RequestError) LastKind() string { return e.last }
func (e *RequestError) Timeout() bool {
	return e.last == "dns_timeout" || e.last == "connect_timeout" || e.last == "http2_header_timeout" || e.last == "request_timeout" || e.last == "request_deadline"
}
func (e *RequestError) Temporary() bool { return e.Timeout() }

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// Do retries only an exact bodyless GET whose first attempt failed during
// connection setup. Both attempts share the original request and client limit.
// HTTP status, TLS, response body and integrity failures are never retried.
func Do(client *http.Client, request *http.Request) (*http.Response, error) {
	return do(client, request, false)
}

// DoMetadata also permits a single retry of a written HTTP/2 metadata GET
// that timed out before any response. Connection and header failures share
// the same two attempts and the same overall deadline.
func DoMetadata(client *http.Client, request *http.Request) (*http.Response, error) {
	return do(client, request, true)
}

func do(client *http.Client, request *http.Request, metadata bool) (*http.Response, error) {
	if client == nil || request == nil {
		return nil, errors.New("public GET client or request is missing")
	}
	ctx := request.Context()
	var cancel context.CancelFunc
	if client.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
	}
	budget := connectBudget(ctx)
	request = request.WithContext(context.WithValue(ctx, connectBudgetKey{}, budget))
	response, firstKind, firstErr := attempt(client, request, metadata)
	if firstErr == nil {
		return finish(response, cancel), nil
	}
	canRetry := retryableConnect(firstErr) || firstKind == "http2_header_timeout"
	if response != nil || request.Method != http.MethodGet || request.Body != nil || ctx.Err() != nil || !canRetry {
		cause := safeCause(ctx, firstErr)
		if cancel != nil {
			cancel()
		}
		return response, &RequestError{first: firstKind, last: firstKind, attempts: 1, cause: cause}
	}
	// A second dial gets a fresh share of the *remaining* total budget.
	// Transport may keep a dial running briefly after its request is canceled.
	retry := request.Clone(context.WithValue(ctx, connectBudgetKey{}, connectBudget(ctx)))
	response, lastKind, lastErr := attempt(client, retry, metadata)
	if lastErr == nil {
		return finish(response, cancel), nil
	}
	cause := safeCause(ctx, lastErr)
	if cancel != nil {
		cancel()
	}
	return response, &RequestError{first: firstKind, last: lastKind, attempts: 2, cause: cause}
}

func attempt(client *http.Client, request *http.Request, metadata bool) (*http.Response, string, error) {
	var http2, written, responseStarted atomic.Bool
	if _, bounded := request.Context().Deadline(); metadata && bounded {
		trace := &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				conn, ok := info.Conn.(*tls.Conn)
				http2.Store(ok && conn.ConnectionState().NegotiatedProtocol == "h2")
				written.Store(false)
			},
			WroteRequest:         func(info httptrace.WroteRequestInfo) { written.Store(info.Err == nil) },
			GotFirstResponseByte: func() { responseStarted.Store(true) },
		}
		request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	}
	response, err := client.Do(request)
	if err == nil {
		return response, "", nil
	}
	var timeout net.Error
	if response == nil && request.Context().Err() == nil && http2.Load() && written.Load() && !responseStarted.Load() && errors.As(err, &timeout) && timeout.Timeout() {
		return nil, "http2_header_timeout", err
	}
	return response, failureKind(err, response), err
}

func safeCause(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return nil
}

func finish(response *http.Response, cancel context.CancelFunc) *http.Response {
	if response != nil && cancel != nil {
		response.Body = &cancelBody{ReadCloser: response.Body, cancel: cancel}
	}
	return response
}

func connectBudget(ctx context.Context) time.Duration {
	budget := maximumConnectTime
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if share := remaining * 3 / 5; share < budget {
			budget = share
		}
	}
	if budget < time.Millisecond {
		return time.Millisecond
	}
	return budget
}

func retryableConnect(err error) bool {
	var certificate x509.CertificateInvalidError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var record tls.RecordHeaderError
	if errors.As(err, &certificate) || errors.As(err, &authority) || errors.As(err, &hostname) || errors.As(err, &record) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return dns.IsTimeout || dns.IsTemporary
	}
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		return false
	}
	return true
}

func failureKind(err error, response *http.Response) string {
	if response != nil {
		return "redirect_failure"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		if dns.IsTimeout {
			return "dns_timeout"
		}
		if dns.IsTemporary {
			return "dns_temporary"
		}
		return "dns_failure"
	}
	var certificate x509.CertificateInvalidError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	if errors.As(err, &certificate) || errors.As(err, &authority) || errors.As(err, &hostname) {
		return "tls_certificate_failure"
	}
	var record tls.RecordHeaderError
	if errors.As(err, &record) {
		return "tls_failure"
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		if op.Timeout() {
			return "connect_timeout"
		}
		return "connect_failure"
	}
	if errors.Is(err, context.Canceled) {
		return "request_canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "request_deadline"
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "request_timeout"
	}
	return "transport_failure"
}
