package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

// streamErrPolicy says what a failed stream read is worth. The transports
// disagree here on purpose: the chat-completions and Gemini paths replay a
// retryable failure but refuse to resend content already delivered unless
// the connection itself broke; the Messages path replays anything and tells
// the caller to throw the partial away; the Responses path reads one body
// and returns whatever it saw.
type streamErrPolicy int

const (
	streamErrShared streamErrPolicy = iota
	streamErrAlways
	streamErrNever
)

// repairResult says what a repair decided.
type repairResult int

const (
	repairNone      repairResult = iota // nothing to repair
	repairSpend                         // rebuild and replay; it costs the attempt slot
	repairSameSlot                      // rebuild and replay; a repair is not a failed attempt
)

// streamRetryOpts carries the per-provider differences the five stream
// loops used to implement separately. The loop below is the one place that
// owns attempt counting, backoff waits, retryable-status handling, the
// 401-refresh-once rule, repair slots and the terminal error framing, so a
// fix to any of those lands on every transport instead of one.
//
// A repair, a 401 refresh and a recovery all replay without spending the
// retry budget (attempt-- in the old loops); a plain retryable failure
// spends one.
type streamRetryOpts struct {
	// send builds and issues ONE provider request. It runs again after a
	// repair or a refreshed credential, so the rebuilt request goes out.
	send func(ctx context.Context) (*http.Response, error)
	// transportWrap, when set, frames a transport failure for lastErr
	// (the chat-completions and Gemini transports prefix "request:").
	transportWrap func(err error) error
	// readStream consumes a 2xx body. emitted says whether any delta
	// reached the caller, which the always-replay policy uses to signal
	// a restart before the replay lands on top of the partial.
	readStream func(io.Reader) (emitted bool, err error)
	// statusError turns a non-2xx response into the ProviderError the
	// caller sees: body rendering, retryability, Retry-After. Nil keeps
	// the raw body and asks shouldRetry.
	statusError func(resp *http.Response, raw []byte) *ProviderError
	// on401Refresh, when set, gets ONE forced credential exchange on a
	// 401 before the status turns terminal; true replays the attempt.
	on401Refresh func(ctx context.Context) bool
	// repair, when set, can rebuild the request after a repairable
	// failure: a status body (streamErr nil) or a stream error.
	repair func(status int, raw []byte, streamErr error) repairResult
	// recover, when set, repairs provider state and replays without
	// spending the budget, at most MaxRecoveries times per request.
	recover func(ctx context.Context, status int, raw []byte) (retry bool, message string)
	// backoffFor picks the wait before the next attempt.
	backoffFor func(attempt int) time.Duration
	// statusDelayFor overrides the wait for a retryable status; nil
	// means the Retry-After the error carries, else backoffFor.
	statusDelayFor func(attempt int, perr *ProviderError) time.Duration
	// policy decides what a failed stream read is worth.
	policy streamErrPolicy
	// wrapError frames the terminal error with the attempt count. Nil
	// returns the last error bare.
	wrapError func(lastErr error, attempts int) error
}

// executeStreamWithRetry is the one attempt/retry/backoff/refresh loop the
// per-provider transports share.
func (c *StreamingClient) executeStreamWithRetry(ctx context.Context, opts streamRetryOpts) error {
	maxRetries := c.cfg.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	recoveries := 0
	var lastErr error
	// attempts tracks completed provider round trips, including the one
	// in flight when the loop exits, so the reported count is the number
	// actually made.
	attempts := 0
	for attempt := 0; attempt <= maxRetries; attempt++ {
		attempts = attempt + 1
		resp, err := opts.send(ctx)
		if err != nil {
			lastErr = err
			if opts.transportWrap != nil {
				lastErr = opts.transportWrap(err)
			}
			if ctx.Err() != nil {
				return lastErr
			}
			if attempt < maxRetries {
				if !sleepContext(ctx, opts.backoffFor(attempt)) {
					break
				}
				continue
			}
			break
		}
		if resp.StatusCode >= 300 {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if readErr != nil {
				raw = []byte(readErr.Error())
			}
			perr := &ProviderError{Status: resp.StatusCode, Body: string(raw), Retryable: shouldRetry(resp), RetryAfter: retryAfter(resp.Header)}
			if opts.statusError != nil {
				perr = opts.statusError(resp, raw)
			}
			lastErr = perr
			if opts.repair != nil {
				if r := opts.repair(perr.Status, raw, nil); r != repairNone {
					if r == repairSameSlot {
						attempt--
					}
					continue
				}
			}
			if perr.Status == http.StatusUnauthorized && opts.on401Refresh != nil && opts.on401Refresh(ctx) {
				attempt--
				continue
			}
			if opts.recover != nil && recoveries < MaxRecoveries {
				if retry, message := opts.recover(ctx, perr.Status, raw); retry {
					recoveries++
					if message != "" {
						perr.RecoverMessage = message
					}
					perr.Recovered = true
					attempt--
					continue
				} else if message != "" {
					perr.RecoverMessage = message
				}
			}
			if perr.Retryable && attempt < maxRetries {
				delay := perr.RetryAfter
				if delay <= 0 {
					delay = opts.backoffFor(attempt)
				}
				if opts.statusDelayFor != nil {
					delay = opts.statusDelayFor(attempt, perr)
				}
				if c.cfg.OnRetry != nil {
					c.cfg.OnRetry(perr, attempt+1, delay)
				}
				if !sleepContext(ctx, delay) {
					break
				}
				continue
			}
			break
		}
		emitted, err := opts.readStream(resp.Body)
		_ = resp.Body.Close()
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return err
		}
		if opts.repair != nil {
			if r := opts.repair(0, nil, err); r != repairNone {
				if r == repairSameSlot {
					attempt--
				}
				continue
			}
		}
		switch opts.policy {
		case streamErrNever:
			return err
		case streamErrAlways:
			if attempt < maxRetries {
				if emitted && c.cfg.OnStreamRestart != nil {
					c.cfg.OnStreamRestart()
				}
				if !sleepContext(ctx, opts.backoffFor(attempt)) {
					return err
				}
				continue
			}
			return err
		default: // streamErrShared
			if streamErr, ok := err.(*StreamError); ok && streamErr.Retryable && attempt < maxRetries {
				// Partial output is only resent when the connection is
				// what broke. Any other retryable failure with content
				// already delivered would repeat an answer the caller is
				// holding, so it is returned as it stands.
				if streamErr.Partial && !midStreamDrop(streamErr.Err) {
					return err
				}
				if streamErr.Partial && c.cfg.OnStreamRestart != nil {
					c.cfg.OnStreamRestart()
				}
				delay := retryDelay(streamErr, attempt, c.cfg.RetryBackoff)
				if c.cfg.OnRetry != nil {
					c.cfg.OnRetry(streamErr, attempt+1, delay)
				}
				if !sleepContext(ctx, delay) {
					break
				}
				continue
			}
			return err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("provider request failed")
	}
	if opts.wrapError != nil {
		return opts.wrapError(lastErr, attempts)
	}
	return lastErr
}
