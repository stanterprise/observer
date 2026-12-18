package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/search"
	"github.com/stanterprise/observer/internal/searchhttp"
)

const (
	queryProxyCapacity = 32
	queryProxyVia      = "1.1 observer-api-query"
)

type QueryProxy struct {
	proxy     *httputil.ReverseProxy
	transport *http.Transport
	slots     chan struct{}
	logger    *slog.Logger
}

func NewQueryProxy(rawURL string, logger *slog.Logger) (*QueryProxy, error) {
	target, err := url.Parse(rawURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" ||
		target.User != nil || (target.Path != "" && target.Path != "/") || target.RawPath != "" ||
		target.RawQuery != "" || target.ForceQuery || target.Fragment != "" {
		return nil, errors.New("QUERY_BACKEND_URL must be an HTTP(S) origin with no credentials, path, query, or fragment")
	}
	if logger == nil {
		logger = slog.Default()
	}
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:    time.Second,
		ResponseHeaderTimeout:  6 * time.Second,
		IdleConnTimeout:        60 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		MaxConnsPerHost:        queryProxyCapacity,
		MaxIdleConnsPerHost:    8,
		DisableCompression:     true,
	}
	p := &QueryProxy{transport: transport, slots: make(chan struct{}, queryProxyCapacity), logger: logger}
	p.proxy = &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			headers := make(http.Header)
			for _, name := range []string{"Accept", "Content-Type", "Content-Encoding"} {
				if values := r.Out.Header.Values(name); len(values) != 0 {
					headers[name] = values
				}
			}
			headers.Set("X-Request-ID", r.In.Header.Get("X-Request-ID"))
			headers.Set("Via", queryProxyVia)
			r.Out.Header = headers
			r.Out.Trailer = nil
		},
		ModifyResponse: boundedQueryResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.writeFailure(w, r, err)
		},
	}
	return p, nil
}

func (p *QueryProxy) Close() {
	p.transport.CloseIdleConnections()
}

func (p *QueryProxy) RegisterRoutes(r chi.Router) {
	searchhttp.RegisterRoutes(r, p.forward(7*time.Second), p.forward(4*time.Second), p.forward(4*time.Second))
}

func (p *QueryProxy) forward(timeout time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Via") == queryProxyVia {
			p.logger.Error("query upstream routed back to the API")
			searchhttp.WriteError(w, http.StatusBadGateway, "query service unavailable", nil)
			return
		}
		select {
		case p.slots <- struct{}{}:
			defer func() { <-p.slots }()
		default:
			p.logger.Warn("query proxy admission limit reached")
			searchhttp.WriteError(w, http.StatusServiceUnavailable, "query service busy", nil)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.Clone(ctx)
		r.Header.Set("X-Request-ID", rand.Text())

		controller := http.NewResponseController(w)
		deadline, _ := ctx.Deadline()
		if err := controller.SetWriteDeadline(deadline.Add(time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			p.writeFailure(w, r, err)
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			if err := controller.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
				p.writeFailure(w, r, err)
				return
			}
			// Give Query the extra byte so its own decoder decides between malformed and oversized inputs.
			body, err := io.ReadAll(io.LimitReader(r.Body, searchhttp.MaximumRequestBytes+1))
			if err != nil {
				if isQueryTimeout(err) {
					p.writeFailure(w, r, err)
				} else if ctx.Err() == nil {
					p.logger.Warn("failed to read search request", "request_id", r.Header.Get("X-Request-ID"))
					searchhttp.WriteError(w, http.StatusBadRequest, "invalid request body", nil)
				}
				return
			}
			if len(body) > searchhttp.MaximumRequestBytes {
				w.Header().Set("Connection", "close")
			}
			if err := controller.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
				p.writeFailure(w, r, err)
				return
			}
			if len(body) == 0 {
				r.Body = http.NoBody
			} else {
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			r.ContentLength = int64(len(body))
			r.TransferEncoding = nil
		}
		p.proxy.ServeHTTP(w, r)
	}
}

func boundedQueryResponse(r *http.Response) error {
	if r.StatusCode >= 300 && r.StatusCode < 400 || r.StatusCode == http.StatusSwitchingProtocols {
		return fmt.Errorf("unexpected Query response status %d", r.StatusCode)
	}
	if r.ContentLength > search.MaximumResponseBytes {
		return errors.New("query response exceeded the size limit")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, search.MaximumResponseBytes+1))
	if err != nil {
		return err
	}
	if len(body) > search.MaximumResponseBytes {
		return errors.New("query response exceeded the size limit")
	}
	if err := r.Body.Close(); err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

func (p *QueryProxy) writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(r.Context().Err(), context.Canceled) {
		return
	}
	status, message := http.StatusBadGateway, "query service unavailable"
	if isQueryTimeout(err) || errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		status, message = http.StatusGatewayTimeout, "query service timed out"
	}
	p.logger.Warn("query forwarding failed", "status", status, "request_id", r.Header.Get("X-Request-ID"), "error_type", fmt.Sprintf("%T", err))
	searchhttp.WriteError(w, status, message, nil)
}

func isQueryTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}
