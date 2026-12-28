// Package agentclient provides the agent's outbound-only mTLS control-plane client.
package agentclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

const (
	requestTimeout = 30 * time.Second
	maxBackoff     = 5 * time.Minute
)

// Omit the root slash and empty fragment only when building requests.
// Ownership and sealed reports use the exact paired URL.
func (client *Client) requestOrigin() string {
	return strings.TrimRight(client.serverURL, "/#")
}

func (client *Client) send(
	ctx context.Context,
	path string,
	payload any,
	expected int,
	response any,
) error {
	status, err := client.sendStatus(ctx, path, payload, response)
	if err != nil {
		return err
	}
	if status != expected {
		return &StatusError{Status: status}
	}
	return nil
}

func (client *Client) sendStatus(
	ctx context.Context,
	path string,
	payload any,
	output any,
) (int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("encode agent request: %w", err)
	}
	for attempt := 0; ; attempt++ {
		if path == agentproto.PollPath && client.container != nil {
			if err := client.container.CheckIdle(ctx); err != nil {
				return 0, err
			}
		}
		request, err := http.NewRequestWithContext(
			ctx,
			http.MethodPost,
			client.requestOrigin()+path,
			bytes.NewReader(body),
		)
		if err != nil {
			return 0, fmt.Errorf("create agent request: %w", err)
		}
		request.Header.Set("Content-Type", "application/json")
		if err := client.setPollCapabilities(path, request); err != nil {
			return 0, err
		}
		response, err := client.http.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if err := client.wait(ctx, attempt, 0); err != nil {
				return 0, err
			}
			continue
		}
		if err := client.promotePin(response.TLS); err != nil {
			_ = response.Body.Close()
			return 0, err
		}
		if err := client.checkPollPolicy(path, response); err != nil {
			_ = response.Body.Close()
			return 0, err
		}
		if retryableStatus(response.StatusCode) {
			retryAfter := parseRetryAfter(
				response.Header.Get("Retry-After"),
				client.now(),
			)
			_ = response.Body.Close()
			if err := client.wait(ctx, attempt, retryAfter); err != nil {
				return 0, err
			}
			continue
		}
		if output != nil && response.StatusCode >= http.StatusOK &&
			response.StatusCode < http.StatusMultipleChoices &&
			response.StatusCode != http.StatusNoContent {
			reflect.ValueOf(output).Elem().SetZero()
			if err := decodeResponse(response.Body, output); err != nil {
				_ = response.Body.Close()
				if !errors.Is(err, io.EOF) &&
					!errors.Is(err, io.ErrUnexpectedEOF) {
					return 0, err
				}
				if err := client.wait(ctx, attempt, 0); err != nil {
					return 0, err
				}
				continue
			}
		}
		_ = response.Body.Close()
		return response.StatusCode, nil
	}
}

func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError && status < 600
}

// StatusError reports a non-retryable HTTP response without retaining its body.
type StatusError struct{ Status int }

func (err *StatusError) Error() string {
	return fmt.Sprintf("agent server returned HTTP %d", err.Status)
}

func (client *Client) wait(
	ctx context.Context,
	attempt int,
	retryAfter time.Duration,
) error {
	limit := time.Second
	for range attempt {
		if limit >= maxBackoff/2 {
			limit = maxBackoff
			break
		}
		limit *= 2
	}
	value, err := client.jitter(int64(limit))
	if err != nil {
		return fmt.Errorf("draw retry jitter: %w", err)
	}
	delay := time.Duration(value)
	if retryAfter > delay {
		delay = retryAfter
	}
	return client.sleep(ctx, delay)
}

func randomInt(limit int64) (int64, error) {
	value, err := rand.Int(rand.Reader, big.NewInt(limit))
	if err != nil {
		return 0, err
	}
	return value.Int64(), nil
}

func sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if seconds > math.MaxInt64/int64(time.Second) && (err == nil || strings.Trim(raw, "0123456789") == "") {
		return math.MaxInt64
	}
	if err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(raw)
	if err != nil || !when.After(now) {
		return 0
	}
	return when.Sub(now)
}

func decodeResponse(body io.Reader, output any) error {
	payload, err := io.ReadAll(
		io.LimitReader(body, agentproto.MaxRequestBytes+1),
	)
	if err != nil {
		return fmt.Errorf("read agent response: %w", err)
	}
	if len(payload) > agentproto.MaxRequestBytes || !utf8.Valid(payload) {
		return fmt.Errorf("invalid agent response")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		return fmt.Errorf("decode agent response: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode agent response: trailing data")
	}
	return nil
}
