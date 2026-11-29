//go:build !componentizego_async

package wasihttpc

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	witTypes "go.bytecodealliance.org/pkg/wit/types"
	outgoinghandler "go.bytecodealliance.org/wasi/imports/wasi_http_0_2_8_outgoing_handler"
	types "go.bytecodealliance.org/wasi/imports/wasi_http_0_2_8_types"
)

// Transport implements [net/http.RoundTripper] for [wasi:http].
//
// [wasi:http]: https://github.com/WebAssembly/wasi-http
type Transport struct {
	ConnectTimeout time.Duration
}

var _ http.RoundTripper = (*Transport)(nil)

// DefaultTransport is the default implementation of [Transport] and is used by [DefaultClient].
// It is configured to use the same timeout value as [net/http.DefaultTransport].
var DefaultTransport = &Transport{
	ConnectTimeout: 30 * time.Second, // NOTE(lxf): Same as stdlib http.Transport
}

// DefaultClient is the default [net/http.Client] that uses [DefaultTransport] to adapt [net/http] to [wasi:http].
//
// [wasi:http]: https://github.com/WebAssembly/wasi-http
var DefaultClient = &http.Client{Transport: DefaultTransport}

func (r *Transport) requestOptions() *types.RequestOptions {
	options := types.MakeRequestOptions()
	if r.ConnectTimeout > 0 {
		// Go’s time.Duration is a nanosecond count, and WASI’s monotonic-clock duration is also a u64 of nanoseconds
		options.SetConnectTimeout(
			witTypes.Some(types.Duration(r.ConnectTimeout)),
		)
	} else {
		options.SetConnectTimeout(
			witTypes.None[types.Duration](),
		)
	}
	return options
}

// RoundTrip implements the [net/http.RoundTripper] interface.
func (r *Transport) RoundTrip(incomingRequest *http.Request) (*http.Response, error) {
	outHeaders := types.MakeFields()
	if err := httpToWASIHeader(incomingRequest.Header, outHeaders); err != nil {
		return nil, fmt.Errorf("failed to convert outgoing headers: %w", err)
	}

	// The authority is the URL's host, which is what guard-io's egress check
	// sees. req.Host (the Host header) may not name another host: it was
	// used as the authority before, so a redirect (http.Client leaves Host
	// empty) was sent with an empty authority and denied, and a Host
	// different from the URL would have sent the request to that host.
	authority := incomingRequest.URL.Host
	if authority == "" {
		return nil, fmt.Errorf("wasihttp: request URL %q has no host", incomingRequest.URL.Redacted())
	}
	if h := incomingRequest.Host; h != "" && !strings.EqualFold(h, authority) {
		return nil, fmt.Errorf("wasihttp: Host %q differs from the URL host %q: a Host header for another host is not supported", h, authority)
	}

	outRequest := types.MakeOutgoingRequest(outHeaders)

	outRequest.SetAuthority(witTypes.Some(authority))
	outRequest.SetMethod(toWASIMethod(incomingRequest.Method))

	// The path as escaped in the URL (not the decoded Path, whose "%2F" or
	// "?" would change the request) and the query as given.
	pathWithQuery := incomingRequest.URL.EscapedPath()
	if pathWithQuery == "" {
		pathWithQuery = "/"
	}
	if incomingRequest.URL.RawQuery != "" {
		pathWithQuery += "?" + incomingRequest.URL.RawQuery
	}
	outRequest.SetPathWithQuery(witTypes.Some(pathWithQuery))

	switch incomingRequest.URL.Scheme {
	case "http":
		outRequest.SetScheme(witTypes.Some(types.MakeSchemeHttp()))
	case "https":
		outRequest.SetScheme(witTypes.Some(types.MakeSchemeHttps()))
	default:
		outRequest.SetScheme(witTypes.Some(types.MakeSchemeOther(incomingRequest.URL.Scheme)))
	}

	bodyResult := outRequest.Body()
	if bodyResult.IsErr() {
		return nil, fmt.Errorf("failed to acquire resource handle to request body")
	}
	body := bodyResult.Ok()

	handleResult := outgoinghandler.Handle(outRequest, witTypes.Some(r.requestOptions()))
	if handleResult.IsErr() {
		return nil, fmt.Errorf("failed to acquire handle to outbound request: %v", handleResult.Err())
	}
	futureResponse := handleResult.Ok()

	maybeTrailers := witTypes.None[*types.Fields]()
	if len(incomingRequest.Trailer) > 0 {
		outTrailers := types.MakeFields()
		if err := httpToWASIHeader(incomingRequest.Trailer, outTrailers); err != nil {
			return nil, fmt.Errorf("failed to convert outgoing trailers: %w", err)
		}
		maybeTrailers = witTypes.Some(outTrailers)
	}

	// NOTE(lxf): If request includes a body, copy it to the adapted wasi body
	if incomingRequest.Body != nil {
		// For client requests, the Transport is responsible for calling Close on request's body.
		defer func() { _ = incomingRequest.Body.Close() }()
		adaptedBody, err := newOutgoingBody(body)
		if err != nil {
			return nil, fmt.Errorf("failed to adapt body: %w", err)
		}
		if _, err := io.Copy(adaptedBody, incomingRequest.Body); err != nil {
			return nil, fmt.Errorf("failed to copy body: %w", err)
		}
		if err := adaptedBody.Close(); err != nil {
			return nil, fmt.Errorf("failed to close body: %w", err)
		}
	}

	// From `outgoing-body` documentation:
	// Finalize an outgoing body, optionally providing trailers. This must be
	// called to signal that the response is complete.
	outFinish := types.OutgoingBodyFinish(body, maybeTrailers)
	if outFinish.IsErr() {
		return nil, fmt.Errorf("failed to finish body: %v", outFinish.Err())
	}

	// wait until resp is returned
	pollable := futureResponse.Subscribe()
	pollable.Block()
	pollable.Drop()

	incomingResponseOuterOption := futureResponse.Get()
	if incomingResponseOuterOption.IsNone() {
		// NOTE: This should never happen since we subscribe to response readiness above
		return nil, fmt.Errorf("failed to wait for future-incoming-response readiness")
	}

	// Unwrap the outer Option and the outer Result within it
	outerResult := incomingResponseOuterOption.Some()
	if outerResult.IsErr() {
		return nil, fmt.Errorf("failed to unwrap the outer result for incoming-response")
	}

	// Unwrap the inner Result
	innerResult := outerResult.Ok()
	if innerResult.IsErr() {
		return nil, fmt.Errorf("failed to unwrap the inner result for incoming-response: %v", innerResult.Err())
	}
	incomingResponse := innerResult.Ok()

	incomingBody, incomingTrailers, err := newIncomingBodyTrailer(incomingResponse)
	if err != nil {
		return nil, fmt.Errorf("failed to parse incoming-response: %w", err)
	}

	incomingHeaders := http.Header{}
	headers := incomingResponse.Headers()
	wasiToHTTPHeader(headers, &incomingHeaders)
	headers.Drop()

	resp := &http.Response{
		StatusCode: int(incomingResponse.Status()),
		Status:     http.StatusText(int(incomingResponse.Status())),
		Request:    incomingRequest,
		Header:     incomingHeaders,
		Body:       incomingBody,
		Trailer:    incomingTrailers,
	}

	return resp, nil
}
