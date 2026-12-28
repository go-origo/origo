package billing

import (
	"slices"
	"time"
)

// Status is the state of a subscription at the provider.
type Status string

// The states of a subscription. Only StatusActive and StatusTrialing give access, and
// StatusPastDue with Config.KeepPastDue.
const (
	StatusActive   Status = "active"
	StatusTrialing Status = "trialing"
	// StatusPastDue: a renewal failed and the provider tries again.
	StatusPastDue Status = "past_due"
	// StatusUnpaid: a renewal failed for good, and the subscription still exists.
	StatusUnpaid Status = "unpaid"
	// StatusIncomplete: the first payment is missing.
	StatusIncomplete Status = "incomplete"
	StatusPaused     Status = "paused"
	StatusCanceled   Status = "canceled"
)

// Subscription is a subscription as the provider last reported it. Its methods answer for
// the time of the command that read it.
type Subscription struct {
	// ID is the ID at the provider.
	ID     string `json:"id"`
	Status Status `json:"status"`
	// Prices are the names of BILLING_PRICES, or the IDs of the provider for prices that
	// have no name.
	Prices []string `json:"prices"`
	// TrialEndsAt is set when the subscription has or had a trial.
	TrialEndsAt *time.Time `json:"trial_ends_at"`
	// EndsAt is set once the subscription is canceled: the end of the period paid for.
	EndsAt    *time.Time `json:"ends_at"`
	CreatedAt time.Time  `json:"created_at"`

	now         time.Time // zero for the wall clock
	keepPastDue bool
}

func (s Subscription) before(t *time.Time) bool {
	now := s.now
	if now.IsZero() {
		now = time.Now()
	}
	return t != nil && now.Before(*t)
}

// OnTrial reports whether the trial goes on.
func (s Subscription) OnTrial() bool { return s.Status == StatusTrialing && s.before(s.TrialEndsAt) }

// Canceled reports whether the subscription is canceled, also when it has not ended yet.
func (s Subscription) Canceled() bool { return s.EndsAt != nil || s.Status == StatusCanceled }

// OnGracePeriod reports whether the subscription is canceled but still in the period paid
// for. Resume undoes the cancellation.
func (s Subscription) OnGracePeriod() bool { return !s.Ended() && s.before(s.EndsAt) }

// Ended reports whether the subscription is canceled and its last period is over.
func (s Subscription) Ended() bool {
	return s.Status == StatusCanceled || s.EndsAt != nil && !s.before(s.EndsAt)
}

// PastDue reports whether a renewal failed and the provider tries again.
func (s Subscription) PastDue() bool { return s.Status == StatusPastDue }

// Recurring reports whether the subscription gives access, is past its trial and renews.
func (s Subscription) Recurring() bool { return s.valid() && !s.OnTrial() && !s.Canceled() }

// HasPrice reports whether the subscription is to one of prices, names of BILLING_PRICES.
func (s Subscription) HasPrice(prices ...string) bool {
	return slices.ContainsFunc(prices, func(p string) bool { return slices.Contains(s.Prices, p) })
}

// valid reports whether the subscription gives access.
func (s Subscription) valid() bool {
	switch s.Status {
	case StatusActive, StatusTrialing:
	case StatusPastDue:
		if !s.keepPastDue {
			return false
		}
	default:
		return false
	}
	return !s.Ended()
}

// open reports whether the subscription exists at the provider, paid or not.
func (s Subscription) open() bool { return !s.Ended() && s.Status != StatusIncomplete }

func (s Subscription) matches(prices []string) bool { return len(prices) == 0 || s.HasPrice(prices...) }
