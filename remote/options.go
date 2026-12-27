package remote

import (
	"net/http"

	"connectrpc.com/connect"
)

// Option configures NewHandler or NewClient. Options that apply to only one
// of them are ignored by the other.
type Option func(*options)

// DefaultMaxPageSize is the largest positive page_size a handler accepts
// unless WithMaxPageSize raises or lowers it. Zero still means an unpaged
// call. A larger page used to let one request reserve an unbounded result.
const DefaultMaxPageSize = 10_000

// compressMinBytes is the smallest message a handler compresses. Connect
// compresses every message by default, which for a small value or watch event
// costs far more time than the bytes it saves.
const compressMinBytes = 1024

// maxIdleConns is how many idle connections per server a Client keeps by
// default. net/http keeps 2, so more concurrent calls than that would open and
// close a connection for nearly every call.
const maxIdleConns = 64

// defaultHTTPClient returns http.DefaultClient with room for concurrent calls.
// If the application replaced its transport, it is used as it is.
func defaultHTTPClient() *http.Client {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok || http.DefaultClient.Transport != nil {
		return http.DefaultClient
	}
	t = t.Clone()
	t.MaxIdleConnsPerHost = max(t.MaxIdleConnsPerHost, maxIdleConns)
	c := *http.DefaultClient
	c.Transport = t
	return &c
}

type options struct {
	known       []error
	httpClient  connect.HTTPClient
	clientOpts  []connect.ClientOption
	handlerOpts []connect.HandlerOption
	maxPageSize int
}

func buildOptions(opts []Option) options {
	o := options{
		maxPageSize: DefaultMaxPageSize,
		handlerOpts: []connect.HandlerOption{connect.WithCompressMinBytes(compressMinBytes)},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.maxPageSize < 1 {
		o.maxPageSize = DefaultMaxPageSize
	}
	return o
}

// WithErrors names errors, such as the ones a validator returns, that should
// survive the network. Give the same errors to NewHandler and NewClient. The
// handler sends the text of the error a failure matches, and the client
// returns an error that errors.Is matches against it.
func WithErrors(errs ...error) Option {
	return func(o *options) {
		for _, err := range errs {
			if err != nil {
				o.known = append(o.known, err)
			}
		}
	}
}

// WithHTTPClient sets the HTTP client a Client uses. The default behaves like
// http.DefaultClient but keeps more idle connections. It speaks HTTP/1.1 to
// plain http URLs; gRPC needs a client that speaks HTTP/2.
func WithHTTPClient(c connect.HTTPClient) Option {
	return func(o *options) {
		if c != nil {
			o.httpClient = c
		}
	}
}

// WithClientOptions passes options to the underlying Connect client, for
// example connect.WithGRPC or an interceptor that adds credentials.
func WithClientOptions(opts ...connect.ClientOption) Option {
	return func(o *options) { o.clientOpts = append(o.clientOpts, opts...) }
}

// WithHandlerOptions passes options to the underlying Connect handler, for
// example an interceptor that checks credentials. Messages under 1 KB are not
// compressed unless connect.WithCompressMinBytes is given here.
func WithHandlerOptions(opts ...connect.HandlerOption) Option {
	return func(o *options) { o.handlerOpts = append(o.handlerOpts, opts...) }
}

// WithMaxPageSize sets the largest positive page_size the handler accepts.
// Values below 1 leave DefaultMaxPageSize in place. page_size zero remains
// the unpaged call and is not capped by this option.
func WithMaxPageSize(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.maxPageSize = n
		}
	}
}
