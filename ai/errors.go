package ai

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

var (
	// ErrNotConfigured is returned when the app has no driver: set AI_DRIVER, AI_URL and
	// AI_MODEL.
	ErrNotConfigured = errors.New("ai: no model is configured: set AI_DRIVER, AI_URL and AI_MODEL")
	// ErrProvider is returned when the provider does not answer. Unless it is also
	// ErrUnauthorized or ErrRejected, clients see that the AI is not available, 503 on
	// HTTP, with the code ai_unavailable.
	ErrProvider = errors.New("ai: the provider failed")
	// ErrUnauthorized is returned, along with ErrProvider, when the provider refuses the
	// credentials or the account can't pay.
	ErrUnauthorized = errors.New("ai: the provider refused the account")
	// ErrRateLimited is returned, along with ErrProvider, when the provider throttles the
	// app. Retry later.
	ErrRateLimited = errors.New("ai: provider rate limit exceeded")
	// ErrRejected is returned, along with ErrProvider, when the provider refuses the
	// request, such as one for a model it does not have.
	ErrRejected = errors.New("ai: the provider refused the request")
	// ErrTooManySteps is returned when the agent still calls tools after MaxSteps.
	ErrTooManySteps = errors.New("ai: too many steps")
	// ErrInvalidOutput is returned when the answer is not a valid Output, also after the
	// model was told why.
	ErrInvalidOutput = errors.New("ai: invalid output")
)

// Error wraps the failure of a provider with its kind, one of the errors of this package. It
// never quotes a credential.
type Error struct {
	// Kind is ErrProvider alone when nil, or what the failure is besides that.
	Kind error
	// Detail describes the failure.
	Detail string
	Err    error
	// Wait is how long the provider asked to wait before another request, or 0.
	Wait time.Duration
}

// Error describes the failure.
func (e *Error) Error() string { return "ai: " + e.Detail }

var publicUnavailable = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "ai_unavailable",
	"The AI is not available. Try again later.")

// Unwrap lets errors.Is and errors.As match ErrProvider, Kind and the underlying cause, and
// channels find the public error.
func (e *Error) Unwrap() []error {
	errs := []error{ErrProvider}
	if e.Kind != nil {
		errs = append(errs, e.Kind)
	}
	if e.Err != nil {
		errs = append(errs, e.Err)
	}
	if !e.Permanent() {
		errs = append(errs, publicUnavailable)
	}
	return errs
}

// Permanent reports whether the same request fails again, so that origo/queue gives up a job
// at once.
func (e *Error) Permanent() bool {
	return slices.Contains([]error{ErrUnauthorized, ErrRejected}, e.Kind)
}

// RetryAfter returns how long to wait before another try, for origo/queue: Wait or, for
// ErrRateLimited without it, a minute.
func (e *Error) RetryAfter() time.Duration {
	if e.Wait == 0 && errors.Is(e.Kind, ErrRateLimited) {
		return time.Minute
	}
	return e.Wait
}

func toolError(agent, tool, problem string) error {
	return fmt.Errorf("ai: agent %q: tool %q: %s", agent, tool, problem)
}
