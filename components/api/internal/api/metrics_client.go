package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/stanterprise/observer/internal/metrics"
)

const (
	// MetricsEvaluatePath is Query's private evaluation route. The API never proxies it publicly.
	MetricsEvaluatePath         = "/internal/metrics/evaluate"
	metricsClientCapacity       = 16
	metricsClientTimeout        = 10 * time.Second
	maximumMetricsResponseBytes = 1 << 20
)

// MetricsEvaluation is a relayed Query response.
type MetricsEvaluation struct {
	Status     int
	Body       []byte
	RetryAfter string
}

// MetricsEvaluator evaluates a resolved Metric snapshot in Query.
type MetricsEvaluator interface {
	Evaluate(ctx context.Context, request metrics.EvaluationRequest) (MetricsEvaluation, error)
}

// ErrMetricsBusy is returned when the API-side admission limit for Query evaluations is full.
var ErrMetricsBusy = errors.New("metrics evaluation capacity exhausted")

// QueryMetricsClient is the typed internal client for Query's Metrics Engine.
type QueryMetricsClient struct {
	endpoint string
	client   *http.Client
	slots    chan struct{}
	logger   *slog.Logger
}

func NewQueryMetricsClient(rawURL string, logger *slog.Logger) (*QueryMetricsClient, error) {
	target, err := url.Parse(rawURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return nil, errors.New("QUERY_BACKEND_URL must be an HTTP(S) origin")
	}
	if logger == nil {
		logger = slog.Default()
	}
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   time.Second,
		ResponseHeaderTimeout: metricsClientTimeout,
		IdleConnTimeout:       60 * time.Second,
		MaxConnsPerHost:       metricsClientCapacity,
		MaxIdleConnsPerHost:   4,
	}
	return &QueryMetricsClient{
		endpoint: target.Scheme + "://" + target.Host + MetricsEvaluatePath,
		client:   &http.Client{Transport: transport, Timeout: metricsClientTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		slots:    make(chan struct{}, metricsClientCapacity),
		logger:   logger,
	}, nil
}

func (c *QueryMetricsClient) Close() {
	c.client.CloseIdleConnections()
}

func (c *QueryMetricsClient) Evaluate(ctx context.Context, request metrics.EvaluationRequest) (MetricsEvaluation, error) {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	default:
		return MetricsEvaluation{}, ErrMetricsBusy
	}
	body, err := json.Marshal(request)
	if err != nil {
		return MetricsEvaluation{}, err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return MetricsEvaluation{}, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("X-Request-ID", rand.Text())
	httpRequest.Header.Set("Via", queryProxyVia)
	response, err := c.client.Do(httpRequest)
	if err != nil {
		return MetricsEvaluation{}, err
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maximumMetricsResponseBytes+1))
	if err != nil {
		return MetricsEvaluation{}, err
	}
	if len(payload) > maximumMetricsResponseBytes {
		return MetricsEvaluation{}, errors.New("metrics response exceeded the size limit")
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return MetricsEvaluation{}, fmt.Errorf("unexpected Query response status %d", response.StatusCode)
	}
	return MetricsEvaluation{Status: response.StatusCode, Body: payload, RetryAfter: response.Header.Get("Retry-After")}, nil
}
