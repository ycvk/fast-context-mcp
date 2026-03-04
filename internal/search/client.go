package search

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Reuse http.Client to leverage TCP/TLS connection pooling.
var defaultHTTPClient = sync.OnceValue(func() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        20,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
})

var insecureHTTPClient = sync.OnceValue(func() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
			MaxIdleConns:        20,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
})

var (
	tlsFallbackMu      sync.Mutex
	tlsFallbackApplied bool
)

func applyTLSFallbackIfAllowed() bool {
	tlsFallbackMu.Lock()
	defer tlsFallbackMu.Unlock()
	if tlsFallbackApplied {
		return true
	}
	if os.Getenv("NODE_TLS_REJECT_UNAUTHORIZED") != "" {
		return false
	}
	tlsFallbackApplied = true
	return true
}

func unaryRequest(ctx context.Context, url string, protoBytes []byte, compress bool) ([]byte, error) {
	headers := map[string]string{
		"Content-Type":             "application/proto",
		"Connect-Protocol-Version": "1",
		"User-Agent":               "connect-go/1.18.1 (go1.25.5)",
		"Accept-Encoding":          "gzip",
	}

	body := protoBytes
	if compress {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		if _, err := gz.Write(protoBytes); err != nil {
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
		body = b.Bytes()
		headers["Content-Encoding"] = "gzip"
	}

	do := func(client *http.Client) ([]byte, error) {
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &HTTPStatusError{Status: resp.StatusCode, Body: string(data)}
		}
		if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
			reader, err := gzip.NewReader(bytes.NewReader(data))
			if err == nil {
				unzipped, readErr := io.ReadAll(reader)
				_ = reader.Close()
				if readErr == nil {
					data = unzipped
				}
			}
		}
		return data, nil
	}

	data, err := do(defaultHTTPClient())
	if err == nil {
		return data, nil
	}
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) {
		return nil, err
	}

	if applyTLSFallbackIfAllowed() {
		return do(insecureHTTPClient())
	}
	return nil, err
}

func streamingRequest(ctx context.Context, protoBytes []byte, timeoutMS, maxRetries int, protocol protocolConfig) ([]byte, error) {
	frame, err := connectFrameEncode(protoBytes, true)
	if err != nil {
		return nil, err
	}
	traceID := strings.ReplaceAll(uuid.NewString(), "-", "")
	spanID := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	abortMS := timeoutMS + 5000

	headers := map[string]string{
		"Content-Type":             "application/connect+proto",
		"Connect-Protocol-Version": "1",
		"Connect-Accept-Encoding":  "gzip",
		"Connect-Content-Encoding": "gzip",
		"Connect-Timeout-Ms":       strconv.Itoa(timeoutMS),
		"User-Agent":               "connect-go/1.18.1 (go1.25.5)",
		"Accept-Encoding":          "identity",
		"Baggage": "sentry-release=language-server-windsurf@" + protocol.LSVersion +
			",sentry-environment=stable,sentry-sampled=false,sentry-trace_id=" + traceID +
			",sentry-public_key=b813f73488da69eedec534dba1029111",
		"Sentry-Trace": traceID + "-" + spanID + "-0",
	}

	do := func(client *http.Client) ([]byte, error) {
		reqCtx, cancel := context.WithTimeout(ctx, time.Duration(abortMS)*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, apiBase+"/GetDevstralStream", bytes.NewReader(frame))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &HTTPStatusError{Status: resp.StatusCode, Body: string(data)}
		}
		return data, nil
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		data, err := do(defaultHTTPClient())
		if err == nil {
			return data, nil
		}
		lastErr = err

		var statusErr *HTTPStatusError
		if errors.As(err, &statusErr) {
			if statusErr.Status >= 400 && statusErr.Status < 500 && statusErr.Status != 429 {
				return nil, err
			}
		}

		if attempt == 0 && applyTLSFallbackIfAllowed() {
			data, err2 := do(insecureHTTPClient())
			if err2 == nil {
				return data, nil
			}
			lastErr = err2
			if errors.As(err2, &statusErr) {
				if statusErr.Status >= 400 && statusErr.Status < 500 && statusErr.Status != 429 {
					return nil, err2
				}
			}
		}

		if attempt < maxRetries {
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
	}
	return nil, lastErr
}

// HTTPStatusError represents an HTTP error with status code and body.
type HTTPStatusError struct {
	Status int
	Body   string
}

func (e *HTTPStatusError) Error() string {
	if body := compactErrorBody(e.Body); body != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, body)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func statusFromError(err error) int {
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) {
		return statusErr.Status
	}
	return 0
}

func compactErrorBody(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	body = strings.ReplaceAll(body, "\r", " ")
	body = strings.ReplaceAll(body, "\n", " ")
	body = strings.Join(strings.Fields(body), " ")
	if len(body) > 220 {
		return body[:220] + "..."
	}
	return body
}
