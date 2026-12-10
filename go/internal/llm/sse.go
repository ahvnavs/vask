package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/vault"
)

const (
	maxSSELineBytes          = 16 * 1024 * 1024
	maxSSEEventBytes         = 16 * 1024 * 1024
	DefaultStreamIdleTimeout = 60 * time.Second
	DefaultStreamMaxDuration = 300 * time.Second
)

var (
	errStreamIdleTimeout = errors.New("llm stream idle timeout")
	errSSEEventTooLarge  = errors.New("sse event exceeds maximum size")
	errStreamMaxDuration = errors.New("llm stream exceeded maximum duration")
)

func readSSEEvents(ctx context.Context, r io.Reader, idleTimeout time.Duration, cancelStream func(error), handle func(data []byte) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var data []byte
	hasData := false

	var idleTimer *time.Timer
	if idleTimeout > 0 && cancelStream != nil {
		idleTimer = time.AfterFunc(idleTimeout, func() {
			cancelStream(errStreamIdleTimeout)
		})
		defer idleTimer.Stop()
	}

	resetIdle := func() {
		if idleTimer != nil {
			idleTimer.Reset(idleTimeout)
		}
	}

	flush := func() error {
		if !hasData {
			return nil
		}
		event := data
		data, hasData = nil, false
		return handle(event)
	}

	for {
		if err := ctx.Err(); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		line, err := readBoundedLine(br, maxSSELineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		resetIdle()

		if line != nil {
			trimmed := bytes.TrimRight(line, "\r\n")
			if len(trimmed) == 0 {
				if herr := flush(); herr != nil {
					return herr
				}
			} else if trimmed[0] != ':' {
				if bytes.HasPrefix(trimmed, []byte("data:")) {
					payload := bytes.TrimPrefix(trimmed, []byte("data:"))
					if len(payload) > 0 && payload[0] == ' ' {
						payload = payload[1:]
					}
					size := len(data) + len(payload)
					if hasData {
						size++
					}
					if size > maxSSEEventBytes {
						return errSSEEventTooLarge
					}
					if hasData {
						data = append(data, '\n')
					}
					data = append(data, payload...)
					hasData = true
				}
			}
		}

		if errors.Is(err, io.EOF) {
			return flush()
		}
	}
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return nil, errors.New("sse line exceeds maximum size")
		}
		buf = append(buf, frag...)
		if err == nil || errors.Is(err, io.EOF) {
			return buf, err
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

func readHTTPError(provider ProviderKind, resp *http.Response, redactor *vault.Redactor) *ProviderError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	msg := extractAPIErrorMessage(body)
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = resp.Status
	}
	if redactor != nil {
		msg = redactor.Redact(msg)
	}
	retryable := resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode == http.StatusRequestTimeout ||
		resp.StatusCode >= 500
	return &ProviderError{
		Provider:   provider,
		StatusCode: resp.StatusCode,
		Retryable:  retryable,
		Message:    msg,
	}
}

func extractAPIErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var env struct {
		Error json.RawMessage `json:"error"`
		Msg   string          `json:"message"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return ""
	}
	if len(env.Error) > 0 {
		var errStr string
		if json.Unmarshal(env.Error, &errStr) == nil && strings.TrimSpace(errStr) != "" {
			return strings.TrimSpace(errStr)
		}
		var errObj struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Status  string `json:"status"`
		}
		if json.Unmarshal(env.Error, &errObj) == nil {
			if m := strings.TrimSpace(errObj.Message); m != "" {
				return m
			}
			if t := strings.TrimSpace(errObj.Type); t != "" {
				return t
			}
			if s := strings.TrimSpace(errObj.Status); s != "" {
				return s
			}
		}
	}
	return strings.TrimSpace(env.Msg)
}

func withStreamTimeouts(ctx context.Context, idleTimeout, maxDuration time.Duration) (context.Context, func(error), context.CancelFunc) {
	if idleTimeout <= 0 {
		idleTimeout = DefaultStreamIdleTimeout
	}
	if maxDuration <= 0 {
		maxDuration = DefaultStreamMaxDuration
	}
	baseCtx, cancelCause := context.WithCancelCause(ctx)
	timer := time.AfterFunc(maxDuration, func() {
		cancelCause(errStreamMaxDuration)
	})
	cleanup := func() {
		timer.Stop()
		cancelCause(nil)
	}
	return baseCtx, cancelCause, cleanup
}
